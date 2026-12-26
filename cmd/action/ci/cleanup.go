/*
 * Copyright (c) 2024, NVIDIA CORPORATION.  All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package ci

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/aws/aws-sdk-go-v2/service/sts"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	internalaws "github.com/NVIDIA/holodeck/internal/aws"
	"github.com/NVIDIA/holodeck/internal/checkpoint"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	"github.com/NVIDIA/holodeck/pkg/provider/aws"
)

// post runs the post phase. It deletes the environment recorded in the
// checkpoint whose handle the runner passes as STATE_HOLODECK_CHECKPOINT,
// and reads nothing from the workspace. It removes an SSH key left staged
// in the checkpoint first, whatever happens next. Without a handle or a checkpoint
// nothing was created, and a checkpoint marked deleted was handled before:
// in these cases post returns nil and sends no request. A checkpoint that
// fails its checks, or was recorded for another run, invocation, account or
// region, fails the phase before any delete.
func (r *runner) post() error {
	r.log.Info("Running the post phase")

	if err := readInputs(); err != nil {
		return err
	}
	handle := os.Getenv("STATE_" + stateKey)
	if handle == "" {
		r.log.Info("No checkpoint handle, nothing to delete")
		return nil
	}
	cp, err := checkpoint.NewStore(r.stateBase).Open(handle)
	if errors.Is(err, fs.ErrNotExist) {
		r.log.Info("Checkpoint %s does not exist, nothing to delete", handle)
		return nil
	}
	if err != nil {
		return fmt.Errorf("open checkpoint: %w", err)
	}
	defer cp.Close() //nolint:errcheck // Remove may have closed it
	// The main phase removes the SSH key it staged, unless it was stopped
	// first. Nothing here reads it, so it goes before anything can fail;
	// the record stays until the delete succeeds.
	r.removeStagedKey(cp)
	if cp.Deleted() {
		r.log.Info("The environment of checkpoint %s is already deleted", handle)
		return nil
	}

	current, err := checkpoint.RunFromEnv(os.Getenv)
	if err != nil {
		return err
	}
	current.Invocation = handle
	return r.deleteRecorded(cp, current)
}

// deleteRecorded deletes the environment the checkpoint cp records. First
// it completes current, whose run and invocation fields the caller sets,
// with the recorded environment's provider, name and region and the
// caller's account, and checks it against the checkpoint's binding. On
// success it marks the checkpoint deleted and removes it, with the
// workspace kubeconfig when this invocation installed it. A failed delete
// in the main phase keeps the checkpoint active, so that the post phase of
// the same step retries.
func (r *runner) deleteRecorded(cp *checkpoint.Checkpoint, current checkpoint.Binding) error {
	data, err := cp.ReadFile(checkpoint.EnvironmentFile)
	if errors.Is(err, fs.ErrNotExist) {
		r.log.Info("Checkpoint %s records no environment, nothing to delete", cp.Binding().Invocation)
		return r.finish(cp)
	}
	if err != nil {
		return fmt.Errorf("read checkpointed environment: %w", err)
	}
	env, err := jyaml.Unmarshal[v1alpha1.Environment](data)
	if err != nil {
		return fmt.Errorf("read checkpointed environment: %w", err)
	}

	current.Provider = string(env.Spec.Provider)
	current.Name = env.Name
	current.Region = environmentRegion(&env)
	if current.Account, err = r.account(current.Region); err != nil {
		return err
	}
	if err := cp.Binding().Check(current); err != nil {
		return fmt.Errorf("checkpoint does not match this run: %w", err)
	}

	// A provider that rolled back a failed create says so in its record.
	if conditionTrue(env.Status.Conditions, v1alpha1.ConditionTerminated) {
		r.log.Info("Environment %s is already deleted", env.Name)
		return r.finish(cp)
	}

	provider, err := r.newProvider(&env, cp)
	if err != nil {
		return fmt.Errorf("failed to create provider: %w", err)
	}
	if err := provider.Delete(); err != nil {
		return fmt.Errorf("failed to delete environment: %w", err)
	}
	r.log.Info("Successfully deleted environment %s", env.Name)
	return r.finish(cp)
}

// finish marks the checkpoint deleted, so that a replay of its handle
// deletes nothing, then removes the workspace kubeconfig, when the
// checkpoint records that this invocation installed it, and the
// checkpoint. Another Holodeck step of the job may own a kubeconfig there.
func (r *runner) finish(cp *checkpoint.Checkpoint) error {
	if err := cp.MarkDeleted(); err != nil {
		return fmt.Errorf("mark checkpoint deleted: %w", err)
	}
	if cp.KubeconfigInstalled() {
		if err := r.removeWorkspaceFile(kubeconfigFile); err != nil {
			r.log.Warning("Could not remove the kubeconfig: %v", err)
		}
	}
	if err := cp.Remove(); err != nil {
		r.log.Warning("%v", err)
	}
	return nil
}

// removeWorkspaceFile removes name from the workspace, opened by
// openWorkspace, so nothing is removed where a link at the workspace
// leads; a missing file is not an error.
func (r *runner) removeWorkspaceFile(name string) error {
	root, _, err := r.openWorkspace()
	if err != nil {
		return err
	}
	defer root.Close() //nolint:errcheck // closes the directory handle
	if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// environmentRegion is the region env's resources live in: for eks the
// status.eks.region the provider recorded, else spec.eks.region; for aws the
// region the provider acts in (aws.Region: the region env's status
// records, else AWS_REGION, else the spec's).
func environmentRegion(env *v1alpha1.Environment) string {
	if env.Spec.Provider == v1alpha1.ProviderEKS {
		if env.Status.EKS != nil && env.Status.EKS.Region != "" {
			return env.Status.EKS.Region
		}
		if env.Spec.EKS != nil {
			return env.Spec.EKS.Region
		}
		return ""
	}
	return aws.Region(*env)
}

// account returns the account of the caller's AWS credentials.
func (r *runner) account(region string) (string, error) {
	ctx := context.Background()
	client := r.sts
	if client == nil {
		cfg, err := internalaws.LoadConfig(ctx, r.log, region)
		if err != nil {
			return "", fmt.Errorf("get the AWS account: %w", err)
		}
		client = sts.NewFromConfig(cfg)
	}
	account, err := internalaws.CallerAccount(ctx, client)
	if err != nil {
		return "", fmt.Errorf("get the AWS account: %w", err)
	}
	return account, nil
}

// conditionTrue reports whether conditions hold condition t with status
// True.
func conditionTrue(conditions []metav1.Condition, t string) bool {
	for _, c := range conditions {
		if c.Type == t {
			return c.Status == metav1.ConditionTrue
		}
	}
	return false
}
