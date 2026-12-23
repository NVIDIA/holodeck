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
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	internalaws "github.com/NVIDIA/holodeck/internal/aws"
	"github.com/NVIDIA/holodeck/internal/logger"
	cleanuppkg "github.com/NVIDIA/holodeck/pkg/cleanup"
	"github.com/NVIDIA/holodeck/pkg/provider/aws"
	"github.com/NVIDIA/holodeck/pkg/provider/eks"
)

// workspace is the directory GitHub Actions mounts into the Action
// container.
const workspace = "/github/workspace"

// PostProgram is the program name the Action image runs the post phase as
// (post-entrypoint in action.yml). Under any other name the binary runs the
// main phase.
const PostProgram = "holodeck-post"

// stateKey is the name the main phase saves the checkpoint handle under in
// GITHUB_STATE. The runner passes it to the post phase, and only to it, as
// STATE_<stateKey>.
const stateKey = "HOLODECK_CHECKPOINT"

// holodeckSSHKey is the file a workflow may place in the workspace instead
// of setting the aws_ssh_key input.
const holodeckSSHKey = "holodeck_ssh_key"

// sshKeyFile is the checkpoint file the main phase stages the SSH private
// key in for the provisioner.
const sshKeyFile = "ssh-key"

// kubeconfigFile is the name of the kubeconfig in the checkpoint, where the
// provider writes it, and in the workspace, where the main phase installs
// it for later steps.
const kubeconfigFile = "kubeconfig"

// runner runs the Action in a workspace. The main phase records what it
// creates in a checkpoint under stateBase, and the post phase deletes what
// that checkpoint records; neither reads state back from the workspace,
// which every workflow step can write. Its provider and cleaner options are
// passed to every provider and cleaner it builds; the Action passes none,
// tests pass fake clients.
type runner struct {
	log       *logger.FunLogger
	workspace string
	// stateBase is the directory the checkpoints live under: HOME, which
	// the runner keeps between the Action's two containers and does not
	// share with the workspace.
	stateBase   string
	eksOpts     []eks.Option
	awsOpts     []aws.Option
	cleanerOpts []cleanuppkg.CleanerOption
	// sts reads the caller's account; nil means a client from the default
	// AWS config of the environment's region.
	sts internalaws.STSClient
	// provision provisions the host of an aws environment with the SSH key
	// in keyFile and writes its kubeconfig, if any, to the file kubeconfig:
	// provisionHost, unless a test replaces it.
	provision func(cfg *v1alpha1.Environment, hostURL, keyFile, kubeconfig string) error
	// chown changes the owner and group of an open file: (*os.File).Chown,
	// unless a test replaces it.
	chown func(f *os.File, uid, gid int) error
	// openRoot opens the workspace the kubeconfig is installed in:
	// os.OpenRoot, unless a test replaces it.
	openRoot func(name string) (*os.Root, error)
	// beforeOpenKeyFile runs after the SSH key file is checked, before it
	// is opened: nil, unless a test sets it.
	beforeOpenKeyFile func()
}

// newRunner returns a runner on the GitHub Actions workspace that keeps its
// checkpoints under HOME.
func newRunner(log *logger.FunLogger) *runner {
	r := &runner{
		log: log, workspace: workspace, stateBase: os.Getenv("HOME"),
		chown: (*os.File).Chown, openRoot: os.OpenRoot,
	}
	r.provision = r.provisionHost
	return r
}

// kubeconfig is where the Action installs the environment's kubeconfig.
func (r *runner) kubeconfig() string { return filepath.Join(r.workspace, kubeconfigFile) }

// Main runs the Action as program, the path the container started it by:
// the post phase when its base name is PostProgram, otherwise the main
// phase, whose mode INPUT_ACTION selects: create (the default) or cleanup.
func Main(log *logger.FunLogger, program string) error {
	return newRunner(log).main(program)
}

func (r *runner) main(program string) error {
	if filepath.Base(program) == PostProgram {
		return r.post()
	}
	switch action := os.Getenv("INPUT_ACTION"); action {
	case "", "create":
		return r.create()
	case "cleanup":
		return r.runCleanup()
	default:
		return fmt.Errorf("unknown action: %s. Valid actions: create, cleanup", action)
	}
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
