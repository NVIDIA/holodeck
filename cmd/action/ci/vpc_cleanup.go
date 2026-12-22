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

package ci

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/NVIDIA/holodeck/internal/logger"
	cleanuppkg "github.com/NVIDIA/holodeck/pkg/cleanup"
)

// RunCleanup performs standalone VPC cleanup based on INPUT_VPC_IDS, then
// sweeps the orphaned eks IAM roles. This mode is used for periodic cleanup
// workflows.
func RunCleanup(log *logger.FunLogger) error {
	return newRunner(log).runCleanup()
}

// runCleanup is RunCleanup on the runner: its cleaner gets the runner's
// cleaner options and STS client, the GitHub token of INPUT_GITHUB_TOKEN
// (else GITHUB_TOKEN), the GitHub API of GITHUB_API_URL and the account of
// INPUT_AWS_ACCOUNT_ID. It cleans up
// each VPC in INPUT_VPC_IDS (which may be empty), then deletes the IAM roles
// of eks clusters that are gone (SweepOrphanEKSRoles with OrphanRoleFloor),
// also when a VPC failed. A sweep whose iam:ListRoles is denied is skipped
// with a warning and does not fail the run.
func (r *runner) runCleanup() error {
	r.log.Info("Running VPC Cleanup action")

	// Read AWS credentials from inputs
	if err := readInputs(); err != nil {
		return err
	}

	// Parse space-separated VPC IDs
	vpcIDs := strings.Fields(os.Getenv("INPUT_VPC_IDS"))
	if len(vpcIDs) == 0 {
		r.log.Info("No VPC IDs provided, sweeping orphaned EKS roles only")
	}

	// Determine AWS region
	region := os.Getenv("INPUT_AWS_REGION")
	if region == "" {
		region = os.Getenv("AWS_REGION")
		if region == "" {
			region = os.Getenv("AWS_DEFAULT_REGION")
			if region == "" {
				return fmt.Errorf(
					"AWS region must be specified via INPUT_AWS_REGION or " +
						"AWS_REGION environment variable")
			}
		}
	}

	// Check force cleanup flag
	forceCleanup := os.Getenv("INPUT_FORCE_CLEANUP") == "true"

	token := os.Getenv("INPUT_GITHUB_TOKEN")
	if token == "" {
		token = os.Getenv("GITHUB_TOKEN")
	}
	opts := slices.Clone(r.cleanerOpts)
	if r.sts != nil {
		opts = append(opts, cleanuppkg.WithSTSClient(r.sts))
	}
	opts = append(opts,
		cleanuppkg.WithGitHubToken(token),
		cleanuppkg.WithGitHubAPI(os.Getenv("GITHUB_API_URL"), nil),
		cleanuppkg.WithAccount(os.Getenv("INPUT_AWS_ACCOUNT_ID")))

	// Create the cleaner
	cleaner, err := cleanuppkg.New(r.log, region, opts...)
	if err != nil {
		return fmt.Errorf("failed to create cleaner: %w", err)
	}

	// Process each VPC ID
	successCount := 0
	failCount := 0

	for _, vpcID := range vpcIDs {
		vpcID = strings.TrimSpace(vpcID)
		if vpcID == "" {
			continue
		}

		r.log.Info("Processing VPC: %s", vpcID)

		var cleanupErr error
		if forceCleanup {
			// Skip job status check
			cleanupErr = cleaner.DeleteVPCResources(context.Background(), vpcID)
		} else {
			// Check job status first
			cleanupErr = cleaner.CleanupVPC(context.Background(), vpcID)
		}

		if cleanupErr != nil {
			r.log.Error(fmt.Errorf("failed to cleanup VPC %s: %w", vpcID, cleanupErr))
			failCount++
		} else {
			r.log.Info("Successfully cleaned up VPC %s", vpcID)
			successCount++
		}
	}

	var errs []error
	if failCount > 0 {
		errs = append(errs, fmt.Errorf(
			"cleanup completed with errors: %d succeeded, %d failed",
			successCount, failCount))
	}

	deleted, err := cleaner.SweepOrphanEKSRoles(context.Background(), cleanuppkg.OrphanRoleFloor)
	if len(deleted) > 0 {
		r.log.Info("Deleted %d orphaned EKS role(s): %s", len(deleted), strings.Join(deleted, ", "))
	}
	if err != nil {
		errs = append(errs, fmt.Errorf("sweep orphan eks roles: %w", err))
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	r.log.Info("Cleanup completed successfully: %d VPCs cleaned up", successCount)
	return nil
}
