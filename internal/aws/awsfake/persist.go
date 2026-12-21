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
	"encoding/json"
	"fmt"
	"io"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	elbtypes "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancing/types"
	elbv2types "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
)

// snapshot is the part of a Store that Save writes and Load reads: the
// resources, the ID counter and the account. Call logs, injected failures,
// scripted transitions and seed catalogs are not part of it.
type snapshot struct {
	Counter int    `json:"counter"`
	Account string `json:"account"`

	Vpcs              map[string]*ec2types.Vpc              `json:"vpcs"`
	Subnets           map[string]*ec2types.Subnet           `json:"subnets"`
	InternetGateways  map[string]*ec2types.InternetGateway  `json:"internetGateways"`
	RouteTables       map[string]*ec2types.RouteTable       `json:"routeTables"`
	SecurityGroups    map[string]*ec2types.SecurityGroup    `json:"securityGroups"`
	Instances         map[string]*ec2types.Instance         `json:"instances"`
	NatGateways       map[string]*ec2types.NatGateway       `json:"natGateways"`
	Addresses         map[string]*ec2types.Address          `json:"addresses"`
	NetworkInterfaces map[string]*ec2types.NetworkInterface `json:"networkInterfaces"`
	Volumes           map[string]*ec2types.Volume           `json:"volumes"`

	Clusters   map[string]*ekstypes.Cluster   `json:"clusters"`
	Nodegroups map[string]*ekstypes.Nodegroup `json:"nodegroups"`

	Roles            map[string]*iamtypes.Role `json:"roles"`
	AttachedPolicies map[string][]string       `json:"attachedPolicies"`

	ClassicLoadBalancers map[string]*elbtypes.LoadBalancerDescription `json:"classicLoadBalancers"`

	LoadBalancers     map[string]*elbv2types.LoadBalancer       `json:"loadBalancers"`
	TargetGroups      map[string]*elbv2types.TargetGroup        `json:"targetGroups"`
	Listeners         map[string]*elbv2types.Listener           `json:"listeners"`
	RegisteredTargets map[string][]elbv2types.TargetDescription `json:"registeredTargets"`
}

// Save writes the fake's resources, ID counter and account to w as JSON,
// so a fake in another process can continue from them (Load). Resources in
// a scripted transition are saved in their current state.
func (f *Fake) Save(w io.Writer) error {
	s := f.Store
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := snapshot{
		Counter: s.counter, Account: s.account,
		Vpcs: s.Vpcs, Subnets: s.Subnets, InternetGateways: s.InternetGateways, RouteTables: s.RouteTables,
		SecurityGroups: s.SecurityGroups, Instances: s.Instances, NatGateways: s.NatGateways,
		Addresses: s.Addresses, NetworkInterfaces: s.NetworkInterfaces, Volumes: s.Volumes,
		Clusters: s.Clusters, Nodegroups: s.Nodegroups,
		Roles: s.Roles, AttachedPolicies: s.AttachedPolicies,
		ClassicLoadBalancers: s.ClassicLoadBalancers,
		LoadBalancers:        s.LoadBalancers, TargetGroups: s.TargetGroups, Listeners: s.Listeners,
		RegisteredTargets: s.RegisteredTargets,
	}
	if err := json.NewEncoder(w).Encode(snap); err != nil {
		return fmt.Errorf("save fake: %w", err)
	}
	return nil
}

// Load returns a new Fake with the default seeds and the resources, ID
// counter and account Save wrote to r. Its call log starts empty.
func Load(r io.Reader) (*Fake, error) {
	var snap snapshot
	if err := json.NewDecoder(r).Decode(&snap); err != nil {
		return nil, fmt.Errorf("load fake: %w", err)
	}
	f := New()
	s := f.Store
	s.counter, s.account = snap.Counter, snap.Account
	load(&s.Vpcs, snap.Vpcs)
	load(&s.Subnets, snap.Subnets)
	load(&s.InternetGateways, snap.InternetGateways)
	load(&s.RouteTables, snap.RouteTables)
	load(&s.SecurityGroups, snap.SecurityGroups)
	load(&s.Instances, snap.Instances)
	load(&s.NatGateways, snap.NatGateways)
	load(&s.Addresses, snap.Addresses)
	load(&s.NetworkInterfaces, snap.NetworkInterfaces)
	load(&s.Volumes, snap.Volumes)
	load(&s.Clusters, snap.Clusters)
	load(&s.Nodegroups, snap.Nodegroups)
	load(&s.Roles, snap.Roles)
	load(&s.AttachedPolicies, snap.AttachedPolicies)
	load(&s.ClassicLoadBalancers, snap.ClassicLoadBalancers)
	load(&s.LoadBalancers, snap.LoadBalancers)
	load(&s.TargetGroups, snap.TargetGroups)
	load(&s.Listeners, snap.Listeners)
	load(&s.RegisteredTargets, snap.RegisteredTargets)
	return f, nil
}

// load sets *dst to src unless src is nil, keeping the empty map New made.
func load[V any](dst *map[string]V, src map[string]V) {
	if src != nil {
		*dst = src
	}
}
