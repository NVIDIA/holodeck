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

package get

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/cmd/cli/common"
	"github.com/NVIDIA/holodeck/internal/instances"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	"github.com/NVIDIA/holodeck/pkg/provider/eks"
	"github.com/NVIDIA/holodeck/pkg/utils"

	cli "github.com/urfave/cli/v3"
)

type command struct {
	log       *logger.FunLogger
	cachePath string
	output    string
	node      string
	// eksOpts are passed to the eks provider that writes an eks
	// environment's kubeconfig; tests inject fake clients.
	eksOpts []eks.Option
}

// NewCommand constructs the get command with the specified logger. eksOpts
// are passed to the eks provider that writes an eks environment's
// kubeconfig.
func NewCommand(log *logger.FunLogger, eksOpts ...eks.Option) *cli.Command {
	c := command{
		log:     log,
		eksOpts: eksOpts,
	}
	return c.build()
}

func (m command) build() *cli.Command {
	// Create the 'get' command with subcommands
	getCmd := cli.Command{
		Name:  "get",
		Usage: "Get resources from a Holodeck instance",
		Commands: []*cli.Command{
			m.buildKubeconfigSubcommand(),
			m.buildSSHConfigSubcommand(),
		},
	}

	return &getCmd
}

func (m command) buildKubeconfigSubcommand() *cli.Command {
	return &cli.Command{
		Name:      "kubeconfig",
		Usage:     "Download kubeconfig from a Holodeck instance",
		ArgsUsage: "<instance-id>",
		Description: `Download the kubeconfig file from a Kubernetes-enabled Holodeck instance.

Examples:
  # Download kubeconfig to default location (~/.kube/config-<instance-id>)
  holodeck get kubeconfig abc123

  # Download kubeconfig to a specific file
  holodeck get kubeconfig abc123 -o ./my-kubeconfig

  # For multinode clusters, download from a specific control-plane
  holodeck get kubeconfig abc123 --node cp-0`,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:        "cachepath",
				Aliases:     []string{"c"},
				Usage:       "Path to the cache directory",
				Destination: &m.cachePath,
			},
			&cli.StringFlag{
				Name:        "output",
				Aliases:     []string{"o"},
				Usage:       "Output file path (default: ~/.kube/config-<instance-id>)",
				Destination: &m.output,
			},
			&cli.StringFlag{
				Name:        "node",
				Aliases:     []string{"n"},
				Usage:       "Node name for multinode clusters (default: first control-plane)",
				Destination: &m.node,
			},
		},
		Action: func(_ context.Context, cmd *cli.Command) error {
			if cmd.NArg() != 1 {
				return fmt.Errorf("instance ID is required")
			}
			//nolint:contextcheck // runKubeconfig -> GetKubeConfig -> provisioner.New has no ctx parameter (adoption boundary, follow-up per #851); threading requires New's signature change outside cmd/cli, out of scope here.
			return m.runKubeconfig(cmd.Args().Get(0))
		},
	}
}

func (m command) buildSSHConfigSubcommand() *cli.Command {
	return &cli.Command{
		Name:      "ssh-config",
		Usage:     "Generate SSH config entry for a Holodeck instance",
		ArgsUsage: "<instance-id>",
		Description: `Generate an SSH config entry that can be added to ~/.ssh/config.

Examples:
  # Print SSH config to stdout
  holodeck get ssh-config abc123

  # Append to SSH config file
  holodeck get ssh-config abc123 >> ~/.ssh/config`,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:        "cachepath",
				Aliases:     []string{"c"},
				Usage:       "Path to the cache directory",
				Destination: &m.cachePath,
			},
			&cli.StringFlag{
				Name:        "node",
				Aliases:     []string{"n"},
				Usage:       "Node name for multinode clusters (default: all nodes)",
				Destination: &m.node,
			},
		},
		Action: func(_ context.Context, cmd *cli.Command) error {
			if cmd.NArg() != 1 {
				return fmt.Errorf("instance ID is required")
			}
			return m.runSSHConfig(cmd.Args().Get(0))
		},
	}
}

func (m command) runKubeconfig(instanceID string) error {
	// Get instance details
	manager := instances.NewManager(m.log, m.cachePath)
	instance, err := manager.GetInstance(instanceID)
	if err != nil {
		return fmt.Errorf("failed to get instance: %w", err)
	}

	// Load environment
	env, err := jyaml.UnmarshalFromFile[v1alpha1.Environment](instance.CacheFile)
	if err != nil {
		return fmt.Errorf("failed to read environment: %w", err)
	}

	// The EKS API gives an eks environment's kubeconfig, whatever
	// spec.kubernetes.install says (Validate rejects it for eks).
	if env.Spec.Provider == v1alpha1.ProviderEKS {
		return m.writeEKSKubeconfig(instanceID, env, instance.CacheFile)
	}

	// Check if Kubernetes is installed
	if !env.Spec.Kubernetes.Install {
		return fmt.Errorf("instance %s does not have Kubernetes installed", instanceID)
	}

	// Determine host URL
	hostUrl, err := common.GetHostURL(&env, m.node, true)
	if err != nil {
		return fmt.Errorf("failed to get host URL: %w", err)
	}

	outputPath, err := m.kubeconfigOutputPath(instanceID)
	if err != nil {
		return err
	}

	// Download kubeconfig
	if err := utils.GetKubeConfig(m.log, &env, hostUrl, outputPath); err != nil {
		return fmt.Errorf("failed to download kubeconfig: %w", err)
	}
	if err := utils.ApplyRemoteAccess(&env, hostUrl, outputPath); err != nil {
		return fmt.Errorf("applying kubeconfig remote-access settings: %w", err)
	}

	m.log.Info("Kubeconfig saved to: %s", outputPath)
	m.log.Info("To use: export KUBECONFIG=%s", outputPath)

	return nil
}

// writeEKSKubeconfig writes the kubeconfig of the eks environment env, whose
// cache is cacheFile, through the eks provider: the cluster and region come
// from the cache's status.eks, the endpoint and CA from the EKS API. The
// provider is named after the cluster create made (instances.EKSClusterName).
func (m command) writeEKSKubeconfig(instanceID string, env v1alpha1.Environment, cacheFile string) error {
	p, err := eks.New(m.log, env, cacheFile, append([]eks.Option{
		eks.WithClusterName(instances.EKSClusterName(env.Status.EKS, instanceID)),
	}, m.eksOpts...)...)
	if err != nil {
		return fmt.Errorf("failed to create EKS provider: %w", err)
	}

	outputPath, err := m.kubeconfigOutputPath(instanceID)
	if err != nil {
		return err
	}

	if err := p.WriteKubeconfig(outputPath); err != nil {
		return fmt.Errorf("failed to write kubeconfig: %w", err)
	}

	m.log.Info("Kubeconfig saved to: %s", outputPath)
	m.log.Info("To use: export KUBECONFIG=%s", outputPath)

	return nil
}

// kubeconfigOutputPath returns the --output path, or by default
// ~/.kube/config-<instance-id>, creating ~/.kube.
func (m command) kubeconfigOutputPath(instanceID string) (string, error) {
	if m.output != "" {
		return m.output, nil
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to get home directory: %w", err)
	}
	kubeDir := filepath.Join(homeDir, ".kube")
	if err := os.MkdirAll(kubeDir, 0750); err != nil {
		return "", fmt.Errorf("failed to create .kube directory: %w", err)
	}
	return filepath.Join(kubeDir, fmt.Sprintf("config-%s", instanceID)), nil
}

//nolint:errcheck // stdout writes for SSH config output
func (m command) runSSHConfig(instanceID string) error {
	// Get instance details
	manager := instances.NewManager(m.log, m.cachePath)
	instance, err := manager.GetInstance(instanceID)
	if err != nil {
		return fmt.Errorf("failed to get instance: %w", err)
	}
	// An eks environment has no node to SSH into; reject it before
	// printing any Host block.
	if instance.Provider == v1alpha1.ProviderEKS {
		return errors.New("get ssh-config is not supported for provider eks")
	}

	// Load environment
	env, err := jyaml.UnmarshalFromFile[v1alpha1.Environment](instance.CacheFile)
	if err != nil {
		return fmt.Errorf("failed to read environment: %w", err)
	}

	userName := env.Spec.Username
	if userName == "" {
		userName = "ubuntu"
	}
	keyPath := env.Spec.PrivateKey

	// The printed options make the system ssh client check host keys, and
	// reach the host, as holodeck does for the environment's sshConfig.
	sshOpts, err := common.NewSystemSSHOptions(keyPath, userName, env.Spec.SSHConfig)
	if err != nil {
		return err
	}
	identityFile, err := common.SSHConfigIdentityFile(keyPath)
	if err != nil {
		return err
	}

	// For multinode clusters, generate config for all or specific nodes
	if env.Spec.Cluster != nil && env.Status.Cluster != nil && len(env.Status.Cluster.Nodes) > 0 {
		return m.generateClusterSSHConfig(instanceID, &env, userName, identityFile, sshOpts)
	}

	// Single node
	hostUrl, err := common.GetHostURL(&env, m.node, false)
	if err != nil {
		return fmt.Errorf("failed to get host URL: %w", err)
	}

	fmt.Printf("# Holodeck instance: %s\n", instanceID)
	fmt.Printf("Host holodeck-%s\n", instanceID)
	fmt.Printf("    HostName %s\n", hostUrl)
	fmt.Printf("    User %s\n", userName)
	fmt.Printf("    IdentityFile %s\n", identityFile)
	printHostKeyOptions(sshOpts)
	fmt.Printf("\n")

	return nil
}

// printHostKeyOptions prints the host-key options, and the bastion route if
// any, of one Host block.
//
//nolint:errcheck // stdout writes for SSH config output
func printHostKeyOptions(opts common.SystemSSHOptions) {
	fmt.Printf("    StrictHostKeyChecking %s\n", opts.StrictHostKeyChecking)
	fmt.Printf("    UserKnownHostsFile %s\n", opts.UserKnownHostsFile)
	if opts.ProxyCommand != "" {
		fmt.Printf("    ProxyCommand %s\n", opts.ProxyCommand)
	}
}

//nolint:errcheck // stdout writes for SSH config output
func (m command) generateClusterSSHConfig(instanceID string, env *v1alpha1.Environment, userName, identityFile string, sshOpts common.SystemSSHOptions) error {
	fmt.Printf("# Holodeck cluster: %s\n", instanceID)

	for _, node := range env.Status.Cluster.Nodes {
		// If a specific node was requested, only show that one
		if m.node != "" && node.Name != m.node {
			continue
		}

		fmt.Printf("Host holodeck-%s-%s\n", instanceID, node.Name)
		fmt.Printf("    HostName %s\n", node.PublicIP)
		fmt.Printf("    User %s\n", userName)
		fmt.Printf("    IdentityFile %s\n", identityFile)
		printHostKeyOptions(sshOpts)
		fmt.Printf("\n")
	}

	return nil
}
