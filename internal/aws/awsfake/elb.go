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

package awsfake

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancing"
	elbtypes "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancing/types"

	internalaws "github.com/NVIDIA/holodeck/internal/aws"
)

// FakeELB is a stateful in-memory implementation of internalaws.ELBClient
// (Classic Load Balancers). It records its calls under the keys
// "DescribeClassicLoadBalancers" and "DeleteClassicLoadBalancer", so FailNext,
// CallsTo, Inputs and CallLog tell them apart from FakeELBv2's
// "DescribeLoadBalancers" and "DeleteLoadBalancer".
type FakeELB struct {
	store *Store
}

var _ internalaws.ELBClient = (*FakeELB)(nil)

// SeedClassicLoadBalancer adds a Classic Load Balancer named name in vpcID,
// with tags, as the Kubernetes AWS cloud provider creates for a Service of
// type LoadBalancer.
func (s *Store) SeedClassicLoadBalancer(vpcID, name string, tags ...elbtypes.Tag) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ClassicLoadBalancerTags[name] = slices.Clone(tags)
	s.ClassicLoadBalancers[name] = &elbtypes.LoadBalancerDescription{
		LoadBalancerName: aws.String(name),
		VPCId:            aws.String(vpcID),
		DNSName:          aws.String(fmt.Sprintf("%s-%s.%s.elb.amazonaws.com", name, s.nextID("elb"), fakeEKSRegion)),
		Scheme:           aws.String("internet-facing"),
		CreatedTime:      aws.Time(s.now()),
	}
}

// DescribeLoadBalancers returns the named load balancers, or all of them
// sorted by name, in one page. A name that does not exist fails with
// AccessPointNotFoundException (wire code LoadBalancerNotFound).
func (f *FakeELB) DescribeLoadBalancers(ctx context.Context, params *elasticloadbalancing.DescribeLoadBalancersInput, optFns ...func(*elasticloadbalancing.Options)) (*elasticloadbalancing.DescribeLoadBalancersOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DescribeClassicLoadBalancers", params)
	if err := f.store.failure("DescribeClassicLoadBalancers"); err != nil {
		return nil, err
	}
	names := params.LoadBalancerNames
	if len(names) == 0 {
		names = slices.Sorted(maps.Keys(f.store.ClassicLoadBalancers))
	}
	var out []elbtypes.LoadBalancerDescription
	for _, name := range names {
		lb, ok := f.store.ClassicLoadBalancers[name]
		if !ok {
			return nil, &elbtypes.AccessPointNotFoundException{
				Message: aws.String(fmt.Sprintf("There is no ACTIVE Load Balancer named '%s'", name)),
			}
		}
		out = append(out, *lb)
	}
	return &elasticloadbalancing.DescribeLoadBalancersOutput{LoadBalancerDescriptions: out}, nil
}

// DeleteLoadBalancer deletes a load balancer by name. Deleting a name that
// does not exist succeeds: the Classic ELB API reference (2012-06-01) says
// "If the load balancer does not exist or has already been deleted, the call
// to DeleteLoadBalancer still succeeds."
func (f *FakeELB) DeleteLoadBalancer(ctx context.Context, params *elasticloadbalancing.DeleteLoadBalancerInput, optFns ...func(*elasticloadbalancing.Options)) (*elasticloadbalancing.DeleteLoadBalancerOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DeleteClassicLoadBalancer", params)
	if err := f.store.failure("DeleteClassicLoadBalancer"); err != nil {
		return nil, err
	}
	delete(f.store.ClassicLoadBalancers, aws.ToString(params.LoadBalancerName))
	delete(f.store.ClassicLoadBalancerTags, aws.ToString(params.LoadBalancerName))
	return &elasticloadbalancing.DeleteLoadBalancerOutput{}, nil
}

// DescribeTags returns the tags of each load balancer in LoadBalancerNames,
// in that order. It records its calls under "DescribeClassicTags". A name
// that does not exist fails the call with AccessPointNotFoundException.
func (f *FakeELB) DescribeTags(ctx context.Context, params *elasticloadbalancing.DescribeTagsInput, optFns ...func(*elasticloadbalancing.Options)) (*elasticloadbalancing.DescribeTagsOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DescribeClassicTags", params)
	if err := f.store.failure("DescribeClassicTags"); err != nil {
		return nil, err
	}
	out := make([]elbtypes.TagDescription, 0, len(params.LoadBalancerNames))
	for _, name := range params.LoadBalancerNames {
		if _, ok := f.store.ClassicLoadBalancers[name]; !ok {
			return nil, &elbtypes.AccessPointNotFoundException{
				Message: aws.String(fmt.Sprintf("There is no ACTIVE Load Balancer named '%s'", name)),
			}
		}
		out = append(out, elbtypes.TagDescription{
			LoadBalancerName: aws.String(name),
			Tags:             slices.Clone(f.store.ClassicLoadBalancerTags[name]),
		})
	}
	return &elasticloadbalancing.DescribeTagsOutput{TagDescriptions: out}, nil
}
