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

	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancing"
)

// ELBClient defines the Classic Load Balancer (ELB v1) operations holodeck
// uses to delete the load balancers that the Kubernetes AWS cloud provider
// creates for Services of type LoadBalancer. It enables dependency injection
// so tests can substitute a fake for the real client. ELBv2Client covers
// Application and Network Load Balancers.
type ELBClient interface {
	// Load Balancer operations
	DescribeLoadBalancers(ctx context.Context, params *elasticloadbalancing.DescribeLoadBalancersInput,
		optFns ...func(*elasticloadbalancing.Options)) (*elasticloadbalancing.DescribeLoadBalancersOutput, error)
	DeleteLoadBalancer(ctx context.Context, params *elasticloadbalancing.DeleteLoadBalancerInput,
		optFns ...func(*elasticloadbalancing.Options)) (*elasticloadbalancing.DeleteLoadBalancerOutput, error)
	// DescribeTags reads the tags that tell whose a load balancer is.
	DescribeTags(ctx context.Context, params *elasticloadbalancing.DescribeTagsInput,
		optFns ...func(*elasticloadbalancing.Options)) (*elasticloadbalancing.DescribeTagsOutput, error)
}

// Ensure *elasticloadbalancing.Client implements ELBClient at compile time.
var _ ELBClient = (*elasticloadbalancing.Client)(nil)
