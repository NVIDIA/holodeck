/*
 * Copyright (c) 2025, NVIDIA CORPORATION.  All rights reserved.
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

package cleanup

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"github.com/NVIDIA/holodeck/internal/logger"
	pkgcleanup "github.com/NVIDIA/holodeck/pkg/cleanup"

	cli "github.com/urfave/cli/v3"
)

// defaultCleanupTimeout bounds the cleanup of one VPC. It covers the EKS
// teardown that cleanup runs for a VPC that holds a cluster when every wait
// runs to its bound: 30m for the node groups, 30m for the cluster, 10m for
// the network interfaces, 1.5m of VPC delete retries and about 2m for the
// rest, 73.5m in all.
const defaultCleanupTimeout = 75 * time.Minute

type command struct {
	log         *logger.FunLogger
	region      string
	account     string
	forceDelete bool
	timeout     time.Duration
	// cleanerOpts are passed to the cleaner; tests inject fake clients.
	cleanerOpts []pkgcleanup.CleanerOption
}

// NewCommand constructs the cleanup command with the specified logger. opts
// are passed to the cleaner it builds.
func NewCommand(log *logger.FunLogger, opts ...pkgcleanup.CleanerOption) *cli.Command {
	c := &command{
		log:         log,
		cleanerOpts: opts,
	}
	return c.build()
}

func (m *command) build() *cli.Command {
	// Create the 'cleanup' command
	cleanup := cli.Command{
		Name:  "cleanup",
		Usage: "Clean up AWS VPC resources",
		Description: `Clean up AWS VPC resources by VPC ID.

This command will:
- Verify that the VPC and each resource in it belong to holodeck, to the
  account of the credentials (--account pins it) and to the region, and
  keep the VPC otherwise
- Without --force, verify through the GitHub API (token from GITHUB_TOKEN,
  API at GITHUB_API_URL, default https://api.github.com) that the GitHub
  Actions run named by the VPC's tags finished, and keep the VPC otherwise
- Delete all resources in the VPC including:
  * EC2 instances
  * Network interfaces in state available
  * Security groups
  * Subnets
  * Route tables
  * Internet gateways
  * The VPC itself

Examples:
  # Clean up a single VPC
  holodeck cleanup vpc-12345678

  # Clean up multiple VPCs
  holodeck cleanup vpc-12345678 vpc-87654321

  # Force cleanup without job status check
  holodeck cleanup --force vpc-12345678

  # Refuse unless the credentials are for account 123456789012
  holodeck cleanup --account 123456789012 vpc-12345678

  # Clean up in a specific region
  holodeck cleanup --region us-west-2 vpc-12345678

  # Clean up with custom timeout (per VPC)
  holodeck cleanup --timeout 90m vpc-12345678`,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:        "region",
				Aliases:     []string{"r"},
				Usage:       "AWS region (overrides AWS_REGION env var)",
				Destination: &m.region,
			},
			&cli.BoolFlag{
				Name:        "force",
				Aliases:     []string{"f"},
				Usage:       "Force cleanup without checking job status (ownership is still verified)",
				Destination: &m.forceDelete,
			},
			&cli.StringFlag{
				Name:        "account",
				Usage:       "AWS account ID the credentials must belong to",
				Destination: &m.account,
			},
			&cli.DurationFlag{
				Name:        "timeout",
				Aliases:     []string{"t"},
				Usage:       "Timeout per VPC cleanup operation (default: 75m)",
				Value:       defaultCleanupTimeout,
				Destination: &m.timeout,
			},
		},
		Action: func(_ context.Context, cmd *cli.Command) error {
			if cmd.NArg() == 0 {
				return fmt.Errorf("at least one VPC ID is required")
			}
			//nolint:contextcheck // cleanup.New (pkg/cleanup) is a top-level initializer with no ctx parameter by design; threading requires a pkg/ signature change, out of scope here.
			return m.run(cmd)
		},
	}

	return &cleanup
}

func (m *command) run(cmd *cli.Command) error {
	// Determine the region
	region := m.region
	if region == "" {
		region = os.Getenv("AWS_REGION")
		if region == "" {
			region = os.Getenv("AWS_DEFAULT_REGION")
			if region == "" {
				return fmt.Errorf("AWS region must be specified via --region flag or AWS_REGION environment variable")
			}
		}
	}

	// Set default timeout if not specified
	timeout := m.timeout
	if timeout == 0 {
		timeout = defaultCleanupTimeout
	}

	// Create a context that is cancelled by SIGINT/SIGTERM
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Create the cleaner
	opts := append(slices.Clone(m.cleanerOpts),
		pkgcleanup.WithGitHubToken(os.Getenv("GITHUB_TOKEN")),
		pkgcleanup.WithGitHubAPI(os.Getenv("GITHUB_API_URL"), nil),
		pkgcleanup.WithAccount(m.account))
	cleaner, err := pkgcleanup.New(m.log, region, opts...)
	if err != nil {
		return fmt.Errorf("failed to create cleaner: %w", err)
	}

	// Process each VPC ID
	successCount := 0
	failCount := 0

	for _, vpcID := range cmd.Args().Slice() {
		// Check if context was cancelled before starting next VPC
		if ctx.Err() != nil {
			m.log.Warning("Cleanup cancelled, skipping remaining VPCs")
			break
		}

		m.log.Info("Processing VPC: %s (timeout: %v)", vpcID, timeout)

		// Create a context with timeout for this specific VPC cleanup
		vpcCtx, vpcCancel := context.WithTimeout(ctx, timeout)

		var cleanupErr error
		if m.forceDelete {
			// Skip job status check
			cleanupErr = cleaner.DeleteVPCResources(vpcCtx, vpcID)
		} else {
			// Check job status first
			cleanupErr = cleaner.CleanupVPC(vpcCtx, vpcID)
		}

		vpcCancel() // Clean up the VPC-specific context

		if cleanupErr != nil {
			if ctx.Err() != nil {
				m.log.Error(fmt.Errorf("cleanup of VPC %s was cancelled: %w", vpcID, cleanupErr))
			} else {
				m.log.Error(fmt.Errorf("failed to cleanup VPC %s: %w", vpcID, cleanupErr))
			}
			failCount++
		} else {
			m.log.Info("Successfully cleaned up VPC %s", vpcID)
			successCount++
		}
	}

	if failCount > 0 {
		return fmt.Errorf("cleanup completed with errors: %d succeeded, %d failed", successCount, failCount)
	}

	m.log.Info("Cleanup completed successfully: %d VPCs cleaned up", successCount)
	return nil
}
