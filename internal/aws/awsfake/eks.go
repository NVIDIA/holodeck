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
	"encoding/base64"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"

	internalaws "github.com/NVIDIA/holodeck/internal/aws"
)

// FakeEKS is a stateful in-memory implementation of internalaws.EKSClient.
// Clusters and node groups are created CREATING and deleted DELETING; they
// advance on Describe, as DescribeNatGateways does, so the SDK's waiters
// observe the transitions (SeedEKSTransitions sets how many describes each
// takes).
type FakeEKS struct {
	store *Store
}

var _ internalaws.EKSClient = (*FakeEKS)(nil)

const (
	// fakeAccount is the account ID in every ARN the fake builds.
	fakeAccount = "123456789012"
	// fakeEKSRegion is the region of clusters created through CreateCluster;
	// it matches the seeded Availability Zones. SeedEKSEnvironment takes its
	// region as an argument.
	fakeEKSRegion = "us-west-2"
	// defaultKubernetesVersion is reported when CreateCluster sets no Version.
	defaultKubernetesVersion = "1.37"
)

// clusterEndpoint is the API endpoint and CA data a cluster reports once it is
// ACTIVE.
type clusterEndpoint struct {
	endpoint string
	caData   string
}

// SeedEKSTransitions sets, for every cluster and node group created or deleted
// after the call, how many describes report CREATING (createPolls) or
// DELETING (deletePolls) before the resource is ACTIVE or gone. Zero makes the
// transition immediate. The default is 1 and 1.
func (s *Store) SeedEKSTransitions(createPolls, deletePolls int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.eksCreatePolls = createPolls
	s.eksDeletePolls = deletePolls
}

// SeedNextClusterEndpoint sets the endpoint and base64 CA data of the next
// cluster created (by CreateCluster or SeedEKSEnvironment). It is one-shot;
// later clusters get the default "https://<name>.fake-eks.local" and
// base64("fake-ca").
func (s *Store) SeedNextClusterEndpoint(endpoint, caData string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextEndpoint = &clusterEndpoint{endpoint: endpoint, caData: caData}
}

// takeClusterEndpoint consumes the one-shot seeded endpoint, or returns the
// default for name. Callers must hold mu.
func (s *Store) takeClusterEndpoint(name string) clusterEndpoint {
	if s.nextEndpoint != nil {
		ep := *s.nextEndpoint
		s.nextEndpoint = nil
		return ep
	}
	return clusterEndpoint{
		endpoint: fmt.Sprintf("https://%s.fake-eks.local", name),
		caData:   base64.StdEncoding.EncodeToString([]byte("fake-ca")),
	}
}

// activateCluster makes c ACTIVE with its endpoint. Callers must hold mu.
func (s *Store) activateCluster(c *ekstypes.Cluster, ep clusterEndpoint) {
	c.Status = ekstypes.ClusterStatusActive
	c.Endpoint = aws.String(ep.endpoint)
	c.CertificateAuthority = &ekstypes.Certificate{Data: aws.String(ep.caData)}
}

func clusterARN(region, name string) string {
	return fmt.Sprintf("arn:aws:eks:%s:%s:cluster/%s", region, fakeAccount, name)
}

// arnRegion returns the region field of an ARN.
func arnRegion(arn string) string {
	if parts := strings.Split(arn, ":"); len(parts) > 3 {
		return parts[3]
	}
	return ""
}

func nodegroupKey(cluster, nodegroup string) string { return cluster + "/" + nodegroup }

func clusterNotFound(name string) error {
	return &ekstypes.ResourceNotFoundException{
		Message:     aws.String(fmt.Sprintf("No cluster found for name: %s.", name)),
		ClusterName: aws.String(name),
	}
}

func nodegroupNotFound(cluster, name string) error {
	return &ekstypes.ResourceNotFoundException{
		Message:       aws.String(fmt.Sprintf("No node group found for name: %s.", name)),
		ClusterName:   aws.String(cluster),
		NodegroupName: aws.String(name),
	}
}

// ---- Clusters ----

func (f *FakeEKS) CreateCluster(ctx context.Context, params *eks.CreateClusterInput, optFns ...func(*eks.Options)) (*eks.CreateClusterOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("CreateCluster", params)
	if err := f.store.failure("CreateCluster"); err != nil {
		return nil, err
	}
	name := aws.ToString(params.Name)
	if _, ok := f.store.Clusters[name]; ok {
		return nil, &ekstypes.ResourceInUseException{
			Message:     aws.String("Cluster already exists with name: " + name),
			ClusterName: aws.String(name),
		}
	}
	version := aws.ToString(params.Version)
	if version == "" {
		version = defaultKubernetesVersion
	}
	vpc := &ekstypes.VpcConfigResponse{}
	if req := params.ResourcesVpcConfig; req != nil {
		vpc.SubnetIds = req.SubnetIds
		vpc.SecurityGroupIds = req.SecurityGroupIds
		vpc.PublicAccessCidrs = req.PublicAccessCidrs
		vpc.EndpointPublicAccess = aws.ToBool(req.EndpointPublicAccess)
		vpc.EndpointPrivateAccess = aws.ToBool(req.EndpointPrivateAccess)
		// The API derives the VPC from the subnets.
		if len(req.SubnetIds) > 0 {
			if sn, ok := f.store.Subnets[req.SubnetIds[0]]; ok {
				vpc.VpcId = sn.VpcId
			}
		}
	}
	c := &ekstypes.Cluster{
		Name:               aws.String(name),
		Arn:                aws.String(clusterARN(fakeEKSRegion, name)),
		Status:             ekstypes.ClusterStatusCreating,
		Version:            aws.String(version),
		RoleArn:            params.RoleArn,
		ResourcesVpcConfig: vpc,
		Tags:               params.Tags,
		CreatedAt:          aws.Time(f.store.now()),
	}
	if ac := params.AccessConfig; ac != nil {
		c.AccessConfig = &ekstypes.AccessConfigResponse{
			AuthenticationMode:                      ac.AuthenticationMode,
			BootstrapClusterCreatorAdminPermissions: ac.BootstrapClusterCreatorAdminPermissions,
		}
	}
	ep := f.store.takeClusterEndpoint(name)
	if f.store.eksCreatePolls <= 0 {
		f.store.activateCluster(c, ep)
	} else {
		// The endpoint and CA data appear once the cluster is ACTIVE.
		f.store.clusterPolls[name] = f.store.eksCreatePolls
		f.store.clusterEndpoints[name] = ep
	}
	f.store.Clusters[name] = c
	out := *c
	return &eks.CreateClusterOutput{Cluster: &out}, nil
}

func (f *FakeEKS) DescribeCluster(ctx context.Context, params *eks.DescribeClusterInput, optFns ...func(*eks.Options)) (*eks.DescribeClusterOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DescribeCluster", params)
	if err := f.store.failure("DescribeCluster"); err != nil {
		return nil, err
	}
	name := aws.ToString(params.Name)
	c, ok := f.store.Clusters[name]
	if !ok {
		return nil, clusterNotFound(name)
	}
	seen := f.advanceCluster(name, c)
	return &eks.DescribeClusterOutput{Cluster: &seen}, nil
}

// advanceCluster returns the cluster as this describe observes it and spends
// one scripted CREATING or DELETING observation: when they run out, a
// CREATING cluster becomes ACTIVE and a DELETING one is removed, so the next
// describe sees the change. Callers must hold mu.
func (f *FakeEKS) advanceCluster(name string, c *ekstypes.Cluster) ekstypes.Cluster {
	seen := *c
	rem, ok := f.store.clusterPolls[name]
	if !ok {
		return seen
	}
	if rem--; rem > 0 {
		f.store.clusterPolls[name] = rem
		return seen
	}
	delete(f.store.clusterPolls, name)
	switch c.Status {
	case ekstypes.ClusterStatusCreating:
		f.store.activateCluster(c, f.store.clusterEndpoints[name])
		delete(f.store.clusterEndpoints, name)
	case ekstypes.ClusterStatusDeleting:
		delete(f.store.Clusters, name)
	}
	return seen
}

// DeleteCluster fails with ResourceInUseException while the cluster has node
// groups, as the API does; otherwise the cluster is DELETING.
func (f *FakeEKS) DeleteCluster(ctx context.Context, params *eks.DeleteClusterInput, optFns ...func(*eks.Options)) (*eks.DeleteClusterOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DeleteCluster", params)
	if err := f.store.failure("DeleteCluster"); err != nil {
		return nil, err
	}
	name := aws.ToString(params.Name)
	c, ok := f.store.Clusters[name]
	if !ok {
		return nil, clusterNotFound(name)
	}
	for key := range f.store.Nodegroups {
		if strings.HasPrefix(key, name+"/") {
			return nil, &ekstypes.ResourceInUseException{
				Message:     aws.String("Cluster has nodegroups attached"),
				ClusterName: aws.String(name),
			}
		}
	}
	c.Status = ekstypes.ClusterStatusDeleting
	delete(f.store.clusterEndpoints, name)
	out := *c
	if f.store.eksDeletePolls <= 0 {
		delete(f.store.Clusters, name)
		delete(f.store.clusterPolls, name)
	} else {
		f.store.clusterPolls[name] = f.store.eksDeletePolls
	}
	return &eks.DeleteClusterOutput{Cluster: &out}, nil
}

// ListClusters returns every cluster name, sorted, in one page.
func (f *FakeEKS) ListClusters(ctx context.Context, params *eks.ListClustersInput, optFns ...func(*eks.Options)) (*eks.ListClustersOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("ListClusters", params)
	if err := f.store.failure("ListClusters"); err != nil {
		return nil, err
	}
	return &eks.ListClustersOutput{Clusters: slices.Sorted(maps.Keys(f.store.Clusters))}, nil
}

// ---- Node groups ----

// CreateNodegroup requires an ACTIVE cluster (InvalidRequestException
// otherwise) and a name not already used in that cluster.
func (f *FakeEKS) CreateNodegroup(ctx context.Context, params *eks.CreateNodegroupInput, optFns ...func(*eks.Options)) (*eks.CreateNodegroupOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("CreateNodegroup", params)
	if err := f.store.failure("CreateNodegroup"); err != nil {
		return nil, err
	}
	cluster := aws.ToString(params.ClusterName)
	name := aws.ToString(params.NodegroupName)
	c, ok := f.store.Clusters[cluster]
	if !ok {
		return nil, clusterNotFound(cluster)
	}
	if c.Status != ekstypes.ClusterStatusActive {
		return nil, &ekstypes.InvalidRequestException{
			Message:     aws.String(fmt.Sprintf("Cluster %s is %s, not ACTIVE", cluster, c.Status)),
			ClusterName: aws.String(cluster),
		}
	}
	key := nodegroupKey(cluster, name)
	if _, ok := f.store.Nodegroups[key]; ok {
		return nil, &ekstypes.ResourceInUseException{
			Message:       aws.String(fmt.Sprintf("NodeGroup already exists with name %s and cluster name %s", name, cluster)),
			ClusterName:   aws.String(cluster),
			NodegroupName: aws.String(name),
		}
	}
	ng := &ekstypes.Nodegroup{
		ClusterName:   aws.String(cluster),
		NodegroupName: aws.String(name),
		NodegroupArn: aws.String(fmt.Sprintf("arn:aws:eks:%s:%s:nodegroup/%s/%s/%s",
			arnRegion(aws.ToString(c.Arn)), fakeAccount, cluster, name, f.store.nextID("ng"))),
		Status:        ekstypes.NodegroupStatusCreating,
		NodeRole:      params.NodeRole,
		Subnets:       params.Subnets,
		InstanceTypes: params.InstanceTypes,
		AmiType:       params.AmiType,
		CapacityType:  params.CapacityType,
		DiskSize:      params.DiskSize,
		Labels:        params.Labels,
		ScalingConfig: params.ScalingConfig,
		Tags:          params.Tags,
		Version:       c.Version,
		CreatedAt:     aws.Time(f.store.now()),
	}
	if f.store.eksCreatePolls <= 0 {
		ng.Status = ekstypes.NodegroupStatusActive
	} else {
		f.store.nodegroupPolls[key] = f.store.eksCreatePolls
	}
	f.store.Nodegroups[key] = ng
	out := *ng
	return &eks.CreateNodegroupOutput{Nodegroup: &out}, nil
}

func (f *FakeEKS) DescribeNodegroup(ctx context.Context, params *eks.DescribeNodegroupInput, optFns ...func(*eks.Options)) (*eks.DescribeNodegroupOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DescribeNodegroup", params)
	if err := f.store.failure("DescribeNodegroup"); err != nil {
		return nil, err
	}
	cluster := aws.ToString(params.ClusterName)
	name := aws.ToString(params.NodegroupName)
	if _, ok := f.store.Clusters[cluster]; !ok {
		return nil, clusterNotFound(cluster)
	}
	key := nodegroupKey(cluster, name)
	ng, ok := f.store.Nodegroups[key]
	if !ok {
		return nil, nodegroupNotFound(cluster, name)
	}
	seen := f.advanceNodegroup(key, ng)
	return &eks.DescribeNodegroupOutput{Nodegroup: &seen}, nil
}

// advanceNodegroup is advanceCluster for node groups. Callers must hold mu.
func (f *FakeEKS) advanceNodegroup(key string, ng *ekstypes.Nodegroup) ekstypes.Nodegroup {
	seen := *ng
	rem, ok := f.store.nodegroupPolls[key]
	if !ok {
		return seen
	}
	if rem--; rem > 0 {
		f.store.nodegroupPolls[key] = rem
		return seen
	}
	delete(f.store.nodegroupPolls, key)
	switch ng.Status {
	case ekstypes.NodegroupStatusCreating:
		ng.Status = ekstypes.NodegroupStatusActive
	case ekstypes.NodegroupStatusDeleting:
		delete(f.store.Nodegroups, key)
	}
	return seen
}

func (f *FakeEKS) DeleteNodegroup(ctx context.Context, params *eks.DeleteNodegroupInput, optFns ...func(*eks.Options)) (*eks.DeleteNodegroupOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DeleteNodegroup", params)
	if err := f.store.failure("DeleteNodegroup"); err != nil {
		return nil, err
	}
	cluster := aws.ToString(params.ClusterName)
	name := aws.ToString(params.NodegroupName)
	if _, ok := f.store.Clusters[cluster]; !ok {
		return nil, clusterNotFound(cluster)
	}
	key := nodegroupKey(cluster, name)
	ng, ok := f.store.Nodegroups[key]
	if !ok {
		return nil, nodegroupNotFound(cluster, name)
	}
	ng.Status = ekstypes.NodegroupStatusDeleting
	out := *ng
	if f.store.eksDeletePolls <= 0 {
		delete(f.store.Nodegroups, key)
		delete(f.store.nodegroupPolls, key)
	} else {
		f.store.nodegroupPolls[key] = f.store.eksDeletePolls
	}
	return &eks.DeleteNodegroupOutput{Nodegroup: &out}, nil
}

// ListNodegroups returns the cluster's node group names, sorted, in one page.
func (f *FakeEKS) ListNodegroups(ctx context.Context, params *eks.ListNodegroupsInput, optFns ...func(*eks.Options)) (*eks.ListNodegroupsOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("ListNodegroups", params)
	if err := f.store.failure("ListNodegroups"); err != nil {
		return nil, err
	}
	cluster := aws.ToString(params.ClusterName)
	if _, ok := f.store.Clusters[cluster]; !ok {
		return nil, clusterNotFound(cluster)
	}
	var names []string
	for _, key := range slices.Sorted(maps.Keys(f.store.Nodegroups)) {
		if name, ok := strings.CutPrefix(key, cluster+"/"); ok {
			names = append(names, name)
		}
	}
	return &eks.ListNodegroupsOutput{Nodegroups: names}, nil
}
