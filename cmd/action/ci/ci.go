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
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/logger"
	cleanuppkg "github.com/NVIDIA/holodeck/pkg/cleanup"
	"github.com/NVIDIA/holodeck/pkg/provider/eks"
)

// workspace is the directory GitHub Actions mounts into the Action
// container.
const workspace = "/github/workspace"

// runner runs the Action in a workspace. Its eks provider and cleaner
// options are passed to every eks provider and cleaner it builds; the
// Action passes none, tests pass fake clients.
type runner struct {
	log         *logger.FunLogger
	workspace   string
	eksOpts     []eks.Option
	cleanerOpts []cleanuppkg.CleanerOption
	// chown changes a file's owner and group: os.Chown, unless a test
	// replaces it.
	chown func(name string, uid, gid int) error
}

// newRunner returns a runner on the GitHub Actions workspace.
func newRunner(log *logger.FunLogger) *runner {
	return &runner{log: log, workspace: workspace, chown: os.Chown}
}

// cacheDir holds the cache file and the SSH key. The main step creates it,
// so the post step, finding it, cleans up instead of creating again.
func (r *runner) cacheDir() string { return filepath.Join(r.workspace, ".cache") }

// cacheFile is the provider's cache file.
func (r *runner) cacheFile() string { return filepath.Join(r.cacheDir(), "holodeck.yaml") }

// kubeconfig is where the Action writes the environment's kubeconfig.
func (r *runner) kubeconfig() string { return filepath.Join(r.workspace, "kubeconfig") }

// sshKeyFile is the SSH private key the provisioner uses.
func (r *runner) sshKeyFile() string { return filepath.Join(r.cacheDir(), "key") }

// holodeckSSHKeyFile is the SSH private key a workflow may place in the
// workspace instead of setting AWS_SSH_KEY.
func (r *runner) holodeckSSHKeyFile() string { return filepath.Join(r.workspace, "holodeck_ssh_key") }

// configPath returns the path of the environment file INPUT_HOLODECK_CONFIG
// names in the workspace.
func (r *runner) configPath() (string, error) {
	name := os.Getenv("INPUT_HOLODECK_CONFIG")
	if name == "" {
		return "", errors.New("config file not provided")
	}
	return filepath.Join(r.workspace, name), nil
}

// Run runs the Action's create mode: the main step creates the environment,
// and the post step deletes it.
func Run(log *logger.FunLogger) error {
	return newRunner(log).run()
}

// run creates the environment when the cache directory does not exist (the
// main step), cleaning up after a failed create; otherwise (the post step)
// it deletes the environment unless the cache says it is Terminated.
func (r *runner) run() error {
	// Get GitHub Actions INPUT_* vars
	err := readInputs()
	if err != nil {
		return err
	}

	_, err = os.Stat(r.cacheDir())
	if os.IsNotExist(err) {
		if err := r.entrypoint(); err != nil {
			r.log.Error(err)
			if err := r.cleanup(); err != nil {
				return err
			}
			return err
		}
		return nil
	}

	// Check if cache condition is Terminated
	if ok, err := r.isTerminated(); ok {
		r.log.Info("Environment condition is Terminated no need to run Holodeck")
		return nil
	} else if err != nil {
		r.log.Warning("%s", err.Error())
	}
	if err := r.cleanup(); err != nil {
		return err
	}

	return nil
}

// readInputs reads GitHub Actions Inputs
// INPUT_* vars are optional since v0.2 of the action
// Users can set the variables on self hosted runners.
func readInputs() error {
	// Get INPUT_AWS_SSH_KEY to set AWS_SSH_KEY
	awsSshKey := os.Getenv("INPUT_AWS_SSH_KEY")
	if awsSshKey != "" {
		err := os.Setenv("AWS_SSH_KEY", awsSshKey)
		if err != nil {
			return fmt.Errorf("failed to set AWS_SSH_KEY: %w", err)
		}
	}
	if err := readAWSCredentialInputs(); err != nil {
		return err
	}

	// For vSphere
	vsphereSshKey := os.Getenv("INPUT_VSPHERE_SSH_KEY")
	if vsphereSshKey != "" {
		err := os.Setenv("VSPHERE_SSH_KEY", vsphereSshKey)
		if err != nil {
			return fmt.Errorf("failed to set VSPHERE_SSH_KEY: %w", err)
		}
	}
	// Map INPUT_VSPHERE_USERNAME and INPUT_VSPHERE_PASSWORD
	// to HOLODECK_VCENTER_USERNAME and HOLODECK_VCENTER_PASSWORD
	vsphereUsername := os.Getenv("INPUT_VSPHERE_USERNAME")
	if vsphereUsername != "" {
		err := os.Setenv("HOLODECK_VCENTER_USERNAME", vsphereUsername)
		if err != nil {
			return fmt.Errorf("failed to set HOLODECK_VCENTER_USERNAME: %w", err)
		}
	}
	vspherePassword := os.Getenv("INPUT_VSPHERE_PASSWORD")
	if vspherePassword != "" {
		err := os.Setenv("HOLODECK_VCENTER_PASSWORD", vspherePassword)
		if err != nil {
			return fmt.Errorf("failed to set HOLODECK_VCENTER_PASSWORD: %w", err)
		}
	}

	return nil
}

// readAWSCredentialInputs maps INPUT_AWS_ACCESS_KEY_ID,
// INPUT_AWS_SECRET_ACCESS_KEY and INPUT_AWS_SESSION_TOKEN to the
// environment variables the AWS SDK default chain reads. The session token
// carries the temporary credentials of an assumed IAM role, for example from
// aws-actions/configure-aws-credentials with role-to-assume and
// output-credentials.
func readAWSCredentialInputs() error {
	accessKeyID := os.Getenv("INPUT_AWS_ACCESS_KEY_ID")
	secretAccessKey := os.Getenv("INPUT_AWS_SECRET_ACCESS_KEY")
	sessionToken := os.Getenv("INPUT_AWS_SESSION_TOKEN")

	if sessionToken != "" && (accessKeyID == "" || secretAccessKey == "") {
		return fmt.Errorf("input aws_session_token requires aws_access_key_id and aws_secret_access_key")
	}
	if accessKeyID != "" {
		if err := os.Setenv("AWS_ACCESS_KEY_ID", accessKeyID); err != nil {
			return fmt.Errorf("failed to set AWS_ACCESS_KEY_ID: %w", err)
		}
		if sessionToken != "" {
			if err := os.Setenv("AWS_SESSION_TOKEN", sessionToken); err != nil {
				return fmt.Errorf("failed to set AWS_SESSION_TOKEN: %w", err)
			}
		} else if err := os.Unsetenv("AWS_SESSION_TOKEN"); err != nil {
			return fmt.Errorf("failed to unset AWS_SESSION_TOKEN: %w", err)
		}
	}
	if secretAccessKey != "" {
		if err := os.Setenv("AWS_SECRET_ACCESS_KEY", secretAccessKey); err != nil {
			return fmt.Errorf("failed to set AWS_SECRET_ACCESS_KEY: %w", err)
		}
	}
	return nil
}

func setCfgName(cfg *v1alpha1.Environment) {
	sha := os.Getenv("GITHUB_SHA")
	attempt := os.Getenv("GITHUB_RUN_ATTEMPT")
	// short sha
	if len(sha) > 8 {
		sha = sha[:8]
	}
	// uid is unique for each run
	uid := generateUID()

	cfg.Name = fmt.Sprintf("ci%s-%s-%s", attempt, sha, uid)
}

func generateUID() string {
	const charset = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 8)

	_, err := rand.Read(b)
	if err != nil {
		log.Fatalf("failed to generate secure random UID: %v", err)
	}

	for i := range b {
		b[i] = charset[int(b[i])%len(charset)]
	}

	return string(b)
}
