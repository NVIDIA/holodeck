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

package eks

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awseks "github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"golang.org/x/sync/errgroup"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
)

// createNodegroups creates every node group in parallel, with the AMI type
// amiTypes holds for it, and waits until each is ACTIVE. A node group's name
// goes into st.NodeGroups, kept sorted, and st into the cache file (intend),
// before its CreateNodegroup is called, so a node group that the call made
// although it returned an error is recorded. The first failure cancels the
// other waits.
func (p *Provider) createNodegroups(ctx context.Context, st *v1alpha1.EKSStatus, amiTypes map[string]ekstypes.AMITypes) error {
	// mu guards st, which the cache write reads, against the other
	// goroutines' records.
	var mu sync.Mutex
	record := func(name string) error {
		mu.Lock()
		defer mu.Unlock()
		return p.intend(st, "node group "+name, func() {
			st.NodeGroups = append(st.NodeGroups, name)
			slices.Sort(st.NodeGroups)
		})
	}

	g, gctx := errgroup.WithContext(ctx)
	for _, ng := range p.env.Spec.EKS.NodeGroups {
		// Built before the goroutines start: they only read it.
		in := p.nodegroupInput(st, ng, amiTypes[ng.Name])
		g.Go(func() error {
			if err := record(ng.Name); err != nil {
				return err
			}
			if _, err := retryIAMPropagation(gctx, p, p.nodeRoleARN, func() (*awseks.CreateNodegroupOutput, error) {
				return p.eks.CreateNodegroup(gctx, in)
			}); err != nil {
				return fmt.Errorf("create node group %s: %w", ng.Name, err)
			}
			p.log.Info("Created EKS node group %s; waiting for it to be active", ng.Name)

			if err := awseks.NewNodegroupActiveWaiter(p.eks, func(o *awseks.NodegroupActiveWaiterOptions) {
				if p.waiterDelay > 0 {
					o.MinDelay, o.MaxDelay = p.waiterDelay, p.waiterDelay
				}
			}).Wait(gctx, &awseks.DescribeNodegroupInput{
				ClusterName: in.ClusterName, NodegroupName: in.NodegroupName,
			}, WaitTimeout); err != nil {
				return fmt.Errorf("wait for node group %s to be active: %w", ng.Name, err)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return fmt.Errorf("create node groups: %w", err)
	}
	return nil
}

// nodegroupInput returns the CreateNodegroup input of ng: count nodes
// (min = max = desired) of its instance type, on demand, in st's subnets,
// with the node role. An NVIDIA AMI type adds DevicePluginLabel "true" to
// the user's labels.
func (p *Provider) nodegroupInput(st *v1alpha1.EKSStatus, ng v1alpha1.EKSNodeGroupSpec, ami ekstypes.AMITypes) *awseks.CreateNodegroupInput {
	labels := maps.Clone(ng.Labels)
	if isNVIDIAAMI(ami) {
		if labels == nil {
			labels = map[string]string{}
		}
		labels[DevicePluginLabel] = "true"
	}
	in := &awseks.CreateNodegroupInput{
		ClusterName:   aws.String(st.ClusterName),
		NodegroupName: aws.String(ng.Name),
		NodeRole:      aws.String(p.nodeRoleARN),
		Subnets:       slices.Clone(st.SubnetIDs),
		InstanceTypes: []string{ng.InstanceType},
		AmiType:       ami,
		CapacityType:  ekstypes.CapacityTypesOnDemand,
		Labels:        labels,
		ScalingConfig: &ekstypes.NodegroupScalingConfig{
			MinSize:     aws.Int32(ng.Count),
			MaxSize:     aws.Int32(ng.Count),
			DesiredSize: aws.Int32(ng.Count),
		},
		Tags: p.tagMap(),
	}
	if ng.DiskSizeGB > 0 {
		in.DiskSize = aws.Int32(ng.DiskSizeGB)
	}
	return in
}
