/*
 * Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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
	"errors"

	internalaws "github.com/NVIDIA/holodeck/internal/aws"
)

// ScopedClients are the clients the writes of a VPC cleanup go through.
type ScopedClients struct {
	EC2   internalaws.EC2Client
	ELBv2 internalaws.ELBv2Client
	ELB   internalaws.ELBClient
	EKS   internalaws.EKSClient
	IAM   internalaws.IAMClient
}

// VerifiedClients verifies vpcID as a VPC cleanup does before its first
// write and returns the clients its writes then go through, for the tests
// of each write's own check.
func (c *Cleaner) VerifiedClients(ctx context.Context, vpcID string) (ScopedClients, error) {
	s, _, err := c.checkVPC(ctx, vpcID)
	if err != nil {
		return ScopedClients{}, err
	}
	if s == nil {
		return ScopedClients{}, errors.New("vpc " + vpcID + " is gone")
	}
	if err := c.inventory(ctx, s); err != nil {
		return ScopedClients{}, err
	}
	g := c.scoped(s)
	return ScopedClients{EC2: g.ec2, ELBv2: g.elbv2, ELB: g.elb, EKS: g.eks, IAM: g.iam}, nil
}

// TeardownEKSClustersInVPC finds the EKS clusters in vpcID and tears them
// down, then the VPC, without the checks of a VPC cleanup, and reports
// whether there was one. It exists for the tests of discovery and teardown
// only: no production caller runs a teardown without those checks.
func (c *Cleaner) TeardownEKSClustersInVPC(ctx context.Context, vpcID string) (bool, error) {
	clusters, err := c.findEKSClustersInVPC(ctx, vpcID)
	if err != nil {
		return false, err
	}
	return c.teardownEKSClusters(ctx, vpcID, clusters)
}
