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

package aws

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/service/eks"
)

// EKSClient defines the EKS operations holodeck uses to manage a cluster
// and its managed node groups. It enables dependency injection so tests
// can substitute a fake for the real EKS client.
type EKSClient interface {
	// Cluster operations
	CreateCluster(ctx context.Context, params *eks.CreateClusterInput,
		optFns ...func(*eks.Options)) (*eks.CreateClusterOutput, error)
	DescribeCluster(ctx context.Context, params *eks.DescribeClusterInput,
		optFns ...func(*eks.Options)) (*eks.DescribeClusterOutput, error)
	DeleteCluster(ctx context.Context, params *eks.DeleteClusterInput,
		optFns ...func(*eks.Options)) (*eks.DeleteClusterOutput, error)
	ListClusters(ctx context.Context, params *eks.ListClustersInput,
		optFns ...func(*eks.Options)) (*eks.ListClustersOutput, error)

	// Managed node group operations
	CreateNodegroup(ctx context.Context, params *eks.CreateNodegroupInput,
		optFns ...func(*eks.Options)) (*eks.CreateNodegroupOutput, error)
	DescribeNodegroup(ctx context.Context, params *eks.DescribeNodegroupInput,
		optFns ...func(*eks.Options)) (*eks.DescribeNodegroupOutput, error)
	DeleteNodegroup(ctx context.Context, params *eks.DeleteNodegroupInput,
		optFns ...func(*eks.Options)) (*eks.DeleteNodegroupOutput, error)
	ListNodegroups(ctx context.Context, params *eks.ListNodegroupsInput,
		optFns ...func(*eks.Options)) (*eks.ListNodegroupsOutput, error)
}

// Ensure *eks.Client implements EKSClient at compile time.
var _ EKSClient = (*eks.Client)(nil)
