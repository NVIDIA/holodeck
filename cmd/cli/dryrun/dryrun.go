/*
 * Copyright (c) 2023, NVIDIA CORPORATION.  All rights reserved.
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

package dryrun

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/cmd/cli/common"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	"github.com/NVIDIA/holodeck/pkg/provider/aws"
	"github.com/NVIDIA/holodeck/pkg/provider/eks"
	"github.com/NVIDIA/holodeck/pkg/provisioner"
	"github.com/NVIDIA/holodeck/pkg/provisioner/templates"
	"github.com/NVIDIA/holodeck/pkg/sshutil"

	cli "github.com/urfave/cli/v3"
)

type options struct {
	envFile string

	cfg v1alpha1.Environment
}

type command struct {
	log *logger.FunLogger
	// eksOpts are passed to the eks provider that checks an eks
	// environment; tests inject fake clients.
	eksOpts []eks.Option
}

// NewCommand constructs the DryRun command with the specified logger.
// eksOpts are passed to the eks provider that checks an eks environment.
func NewCommand(log *logger.FunLogger, eksOpts ...eks.Option) *cli.Command {
	c := command{
		log:     log,
		eksOpts: eksOpts,
	}
	return c.build()
}

func (m command) build() *cli.Command {
	opts := options{}

	// Create the 'dryrun' command
	dryrun := cli.Command{
		Name:  "dryrun",
		Usage: "dryrun a test environment based on config file",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:        "envFile",
				Aliases:     []string{"f"},
				Usage:       "Path to the Environment file",
				Destination: &opts.envFile,
			},
		},
		Before: func(ctx context.Context, _ *cli.Command) (context.Context, error) {
			// Read the config file
			var err error
			opts.cfg, err = jyaml.UnmarshalFromFile[v1alpha1.Environment](opts.envFile)
			if err != nil {
				return ctx, fmt.Errorf("failed to read config file %s: %w", opts.envFile, err)
			}

			// Reject an invalid environment before any cloud or SSH call.
			if err := opts.cfg.Validate(); err != nil {
				return ctx, fmt.Errorf("invalid environment in %s: %w", opts.envFile, err)
			}

			// Environment.Validate does not check the driver for every
			// provider; reject a bad driver source before any cloud or SSH call.
			if err := opts.cfg.Spec.NVIDIADriver.Validate(); err != nil {
				return ctx, fmt.Errorf("invalid nvidiaDriver in %s: %w", opts.envFile, err)
			}

			// Reject a malformed sshConfig up front, before any SSH action.
			if err := opts.cfg.Spec.SSHConfig.Validate(); err != nil {
				return ctx, fmt.Errorf("invalid sshConfig in %s: %w", opts.envFile, err)
			}

			// Environment.Validate does not check the toolkit for every
			// provider; reject a bad toolkit source before any cloud or SSH
			// call.
			if err := opts.cfg.Spec.NVIDIAContainerToolkit.Validate(); err != nil {
				return ctx, fmt.Errorf("invalid nvidiaContainerToolkit in %s: %w", opts.envFile, err)
			}

			// Cluster-mode sshConfig semantics (bastion, agent, per-node
			// host-key policy) are undesigned (#851); reject rather than
			// silently ignore.
			if err := opts.cfg.Spec.ValidateSSHConfigMode(); err != nil {
				return ctx, err
			}

			// Environment.Validate does not check Kubernetes for every
			// provider; reject a Calico release holodeck cannot pin before
			// any cloud or SSH call.
			if err := templates.ValidateCalicoManifests(opts.cfg); err != nil {
				return ctx, fmt.Errorf("invalid kubernetes in %s: %w", opts.envFile, err)
			}

			return ctx, nil
		},
		Action: func(_ context.Context, _ *cli.Command) error {
			//nolint:contextcheck // provisioner.Dryrun -> logger.Loading (pkg/provisioner, internal/logger) have no ctx parameter by design; threading requires a signature change outside cmd/cli, out of scope here.
			return m.run(&opts)
		},
	}

	return &dryrun
}

func (m command) run(opts *options) error {
	m.log.Info("Dryrun environment %s \U0001f50d", opts.cfg.Name)

	// Check Provider
	switch opts.cfg.Spec.Provider {
	case v1alpha1.ProviderAWS:
		err := validateAWS(m.log, opts)
		if err != nil {
			return err
		}
	case v1alpha1.ProviderSSH:
		// if username is not provided, use the current user
		if opts.cfg.Spec.Username == "" {
			opts.cfg.Spec.Username = os.Getenv("USER")
		}
		if err := connectOrDie(opts.cfg.Spec.PrivateKey, opts.cfg.Spec.Username, opts.cfg.Spec.HostUrl, opts.cfg.Spec.SSHConfig); err != nil {
			return err
		}
	case v1alpha1.ProviderEKS:
		if err := validateEKS(m.log, opts, m.eksOpts); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown provider %s", opts.cfg.Spec.Provider)
	}

	// Check Provisioner. Nothing is provisioned over SSH in an eks
	// environment, so its checks do not apply there.
	if opts.cfg.Spec.Provider != v1alpha1.ProviderEKS {
		if err := provisioner.Dryrun(m.log, opts.cfg); err != nil {
			return err
		}
	}

	m.log.Info("Dryrun succeeded \U0001F389")

	return nil
}

func validateAWS(log *logger.FunLogger, opts *options) error {
	client, err := aws.New(log, opts.cfg, opts.envFile)
	if err != nil {
		return err
	}

	if err = client.DryRun(); err != nil {
		return err
	}

	return nil
}

// dryrunClusterName names the cluster an eks dryrun checks. create names the
// cluster after the instance ID it draws, which has 8 characters, so the eks
// provider checks IAM role names of the length create will use; the default,
// metadata.name, can be longer than any name create uses.
const dryrunClusterName = "<new-id>"

// validateEKS runs the eks provider's read-only checks (zones, AMI types and
// quotas) on the environment. It writes no cache file.
func validateEKS(log *logger.FunLogger, opts *options, eksOpts []eks.Option) error {
	p, err := eks.New(log, opts.cfg, "", append([]eks.Option{eks.WithClusterName(dryrunClusterName)}, eksOpts...)...)
	if err != nil {
		return err
	}
	return p.DryRun()
}

// dryrunDialer builds the sshutil.Dialer used by connectOrDie. Extracted so
// it is independently testable: it must carry a non-zero handshake timeout
// (the reported bug — dryrun previously set none and could block forever on
// an unresponsive host) while keeping the historical 20x1s retry envelope.
// It applies the knownHostsPolicy of cfg, which may be nil, as create does,
// so a dryrun records a host key only when that policy would.
func dryrunDialer(keyPath, userName string, cfg *v1alpha1.SSHConfig, log *logger.FunLogger) *sshutil.Dialer {
	return &sshutil.Dialer{
		Auth:     sshutil.AuthConfig{User: userName, KeyPath: keyPath},
		HostKey:  provisioner.HostKeyPolicy(cfg),
		Retry:    sshutil.RetryPolicy{MaxAttempts: 20, Delay: 1 * time.Second},
		Timeouts: sshutil.TimeoutConfig{Handshake: 15 * time.Second},
		Log:      log,
	}
}

// connectOrDie creates a ssh client, and retries if it fails to connect. It
// takes the route create takes: through the bastion cfg names, checking the
// host key of each hop.
func connectOrDie(keyPath, userName, hostUrl string, cfg *v1alpha1.SSHConfig) error {
	client, err := common.DialSSH(dryrunDialer(keyPath, userName, cfg, logger.NewLogger()), hostUrl, cfg)
	if err != nil {
		return err
	}
	_ = client.Close()
	return nil
}
