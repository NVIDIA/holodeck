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
	"fmt"
	"os"
	"syscall"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	"github.com/NVIDIA/holodeck/pkg/provider/aws"
	"github.com/NVIDIA/holodeck/pkg/provisioner"
	"github.com/NVIDIA/holodeck/pkg/utils"
)

func (r *runner) entrypoint() error {
	r.log.Info("Running Entrypoint function")

	configFile, err := r.configPath()
	if err != nil {
		return err
	}

	// Read the config file
	cfg, err := jyaml.UnmarshalFromFile[v1alpha1.Environment](configFile)
	if err != nil {
		return fmt.Errorf("error reading config file: %w", err)
	}

	// Reject an environment that breaks a rule needing no cloud call (the
	// spec.eks rules among them) before creating anything.
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid environment in %s: %w", configFile, err)
	}

	// Reject a malformed sshConfig up front, before creating any cloud resources.
	if err := cfg.Spec.SSHConfig.Validate(); err != nil {
		return fmt.Errorf("invalid sshConfig in %s: %w", configFile, err)
	}

	// Cluster-mode sshConfig semantics (bastion, agent, per-node host-key
	// policy) are undesigned (#851); reject rather than silently ignore.
	if err := cfg.Spec.ValidateSSHConfigMode(); err != nil {
		return err
	}

	// If no containerruntime is specified, default to none
	if cfg.Spec.ContainerRuntime.Name == "" {
		cfg.Spec.ContainerRuntime.Name = v1alpha1.ContainerRuntimeNone
	}

	// Set default values for the environment
	setCfgName(&cfg)

	provider, err := r.newProvider(&cfg)
	if err != nil {
		return fmt.Errorf("failed to create provider: %w", err)
	}

	err = provider.Create()
	if err != nil {
		return err
	}

	// The nodes of an eks environment take no SSH, and Create wrote the
	// kubeconfig, so there is nothing to provision.
	if cfg.Spec.Provider == v1alpha1.ProviderEKS {
		return r.giveKubeconfigToWorkspaceOwner()
	}

	// Read cache after creating the environment
	cache, err := jyaml.UnmarshalFromFile[v1alpha1.Environment](r.cacheFile())
	if err != nil {
		return fmt.Errorf("failed to read cache file: %w", err)
	}

	// Get the host url
	var hostUrl string
	if cfg.Spec.Provider == v1alpha1.ProviderAWS {
		if err := r.getSSHKeyFile("AWS_SSH_KEY"); err != nil {
			return err
		}
		cfg.Spec.PrivateKey = r.sshKeyFile()
		cfg.Spec.Username = "ubuntu"
		for _, p := range cache.Status.Properties {
			if p.Name == aws.PublicDnsName {
				hostUrl = p.Value
				break
			}
		}
	}

	// Run the provisioner
	p, err := provisioner.New(r.log, r.sshKeyFile(), cfg.Spec.Username, hostUrl,
		provisioner.WithSSHConfig(cfg.Spec.SSHConfig))
	if err != nil {
		return err
	}
	defer p.Client.Close() // nolint: errcheck

	r.log.Info("Provisioning \u2699")
	if _, err = p.Run(cfg); err != nil {
		return fmt.Errorf("failed to run provisioner: %w", err)
	}

	if cfg.Spec.Kubernetes.Install {
		err = utils.GetKubeConfig(r.log, &cfg, hostUrl, r.kubeconfig())
		if err != nil {
			return fmt.Errorf("failed to get kubeconfig: %w", err)
		}
		if err := utils.ApplyRemoteAccess(&cfg, hostUrl, r.kubeconfig()); err != nil {
			return fmt.Errorf("applying kubeconfig remote-access settings: %w", err)
		}
	}

	return nil
}

// giveKubeconfigToWorkspaceOwner chowns the kubeconfig to the owner and
// group of the workspace directory. The Action runs as root in its
// container, so the kubeconfig the eks provider wrote, 0600, is root's,
// and the steps after the Action, which run on the runner host as the
// workspace's owner, could not read it. The file holds the endpoint, the
// CA and an exec stanza that runs `aws eks get-token`, no credential.
func (r *runner) giveKubeconfigToWorkspaceOwner() error {
	info, err := os.Stat(r.workspace)
	if err != nil {
		return fmt.Errorf("stat workspace: %w", err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("workspace %s reports no owner", r.workspace)
	}
	if err := r.chown(r.kubeconfig(), int(st.Uid), int(st.Gid)); err != nil {
		return fmt.Errorf("chown kubeconfig %s to the workspace owner %d:%d: %w", r.kubeconfig(), st.Uid, st.Gid, err)
	}
	return nil
}
