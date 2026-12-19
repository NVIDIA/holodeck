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
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	"github.com/aws/aws-sdk-go-v2/service/iam"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
)

// OrphanRoleFloor is how old an IAM role must be before the periodic sweep
// may delete it as an orphan: older than any create still in progress.
const OrphanRoleFloor = 6 * time.Hour

// The IAM path and role tags the eks provider sets (pkg/provider/eks
// RolePath, TagCluster and TagRegion; that package imports this one).
const (
	eksRolePath       = "/holodeck/"
	eksRoleTagCluster = "holodeck.nvidia.com/cluster"
	eksRoleTagRegion  = "holodeck.nvidia.com/region"
)

// eksCluster is what discovery found of one cluster in a VPC: a status for
// TeardownEKSCluster and VerifyEKSTeardown, and the /holodeck/ node roles
// beyond the one the status holds.
type eksCluster struct {
	status     v1alpha1.EKSStatus
	extraRoles []string
	// arn and tags are the cluster's, and nodegroups the node groups
	// discovery described: what the ownership check of a VPC reads.
	arn        string
	tags       map[string]string
	nodegroups []eksNodegroup
}

// eksNodegroup is a node group discovery described.
type eksNodegroup struct {
	name, arn string
	tags      map[string]string
}

// TeardownEKSClustersInVPC tears down every EKS cluster in vpcID and reports
// whether there was one. Each cluster goes through TeardownEKSCluster, which
// lists its node groups itself, on a status built by discovery: the cluster,
// its VPC and subnets, and its roles from the cluster's roleArn and the
// nodeRole of each node group ListNodegroups returns, kept only when the ARN
// path is /holodeck/. Then the VPC goes through the EKS VPC teardown, and
// VerifyEKSTeardown checks each cluster's status. With no cluster in the
// VPC, nothing is deleted. It stops at the first error.
//
// A caller whose eks:ListClusters is denied cannot see EKS: holodeck is open
// source and each user runs it with their own AWS identity, which may hold
// only the EC2 and ELB permissions of the cleanup before EKS support. It
// gets a warning and reports no cluster, so DeleteVPCResources cleans the
// VPC as that code did. That cannot delete a cluster it does not see:
// deleting the subnets of a VPC that still holds a live EKS cluster fails
// with DependencyViolation, so it is no worse than the code before EKS
// support. Any other ListClusters error is returned. So is an AccessDenied
// from describing a listed cluster or its node groups: the cluster is
// visible, and its VPC must not be deleted blindly.
func (c *Cleaner) TeardownEKSClustersInVPC(ctx context.Context, vpcID string) (bool, error) {
	clusters, err := c.findEKSClustersInVPC(ctx, vpcID)
	if err != nil {
		return false, err
	}
	return c.teardownEKSClusters(ctx, vpcID, clusters)
}

// findEKSClustersInVPC lists the clusters of the cleaner's region and
// returns those in vpcID, as TeardownEKSClustersInVPC finds them: a denied
// eks:ListClusters is a warning and no cluster.
func (c *Cleaner) findEKSClustersInVPC(ctx context.Context, vpcID string) ([]eksCluster, error) {
	names, err := c.eksClusterNames(ctx)
	if isAccessDenied(err) {
		c.log.Warning("VPC %s: eks:ListClusters is denied, so it is cleaned without looking for EKS clusters: %v", vpcID, err)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return c.discoverEKSClusters(ctx, names, vpcID)
}

// teardownEKSClusters tears down clusters, found in vpcID, then the VPC, as
// TeardownEKSClustersInVPC documents.
func (c *Cleaner) teardownEKSClusters(ctx context.Context, vpcID string, clusters []eksCluster) (bool, error) {
	if len(clusters) == 0 {
		return false, nil
	}
	for i := range clusters {
		if err := c.teardownDiscoveredEKSCluster(ctx, &clusters[i]); err != nil {
			return true, err
		}
	}
	if err := c.teardownEKSVPC(ctx, &v1alpha1.EKSStatus{VpcID: vpcID}); err != nil {
		return true, err
	}
	for i := range clusters {
		if err := c.VerifyEKSTeardown(ctx, &clusters[i].status); err != nil {
			return true, err
		}
	}
	return true, nil
}

// teardownDiscoveredEKSCluster runs TeardownEKSCluster on the status that
// discovery built for cl, then deletes cl's node roles beyond the one that
// status holds.
func (c *Cleaner) teardownDiscoveredEKSCluster(ctx context.Context, cl *eksCluster) error {
	s := &cl.status
	if err := c.TeardownEKSCluster(ctx, s); err != nil {
		return err
	}
	for _, role := range cl.extraRoles {
		if err := c.deleteEKSRole(ctx, role); err != nil {
			return fmt.Errorf("teardown eks cluster %s: %w", s.ClusterName, err)
		}
	}
	return nil
}

// eksClustersInVPC lists the clusters in the cleaner's region and returns
// those in vpcID (eksClusterNames, then discoverEKSClusters). Every error,
// an AccessDenied included, is returned.
func (c *Cleaner) eksClustersInVPC(ctx context.Context, vpcID string) ([]eksCluster, error) {
	names, err := c.eksClusterNames(ctx)
	if err != nil {
		return nil, err
	}
	return c.discoverEKSClusters(ctx, names, vpcID)
}

// eksClusterNames returns the names of the clusters in the cleaner's region.
// Errors read "list clusters: <cause>".
func (c *Cleaner) eksClusterNames(ctx context.Context) ([]string, error) {
	var names []string
	p := eks.NewListClustersPaginator(c.eks, &eks.ListClustersInput{})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list clusters: %w", err)
		}
		names = append(names, page.Clusters...)
	}
	return names, nil
}

// discoverEKSClusters describes the clusters names and returns those in
// vpcID. A cluster or a node group that is gone by the time it is described
// was deleted during the sweep and is skipped; a skipped node group's node
// role is not found. Every other error is returned.
func (c *Cleaner) discoverEKSClusters(ctx context.Context, names []string, vpcID string) ([]eksCluster, error) {
	var found []eksCluster
	for _, name := range names {
		cl, ok, err := c.discoverEKSCluster(ctx, name, vpcID)
		if err != nil {
			return nil, fmt.Errorf("discover eks cluster %s: %w", name, err)
		}
		if ok {
			found = append(found, cl)
		}
	}
	return found, nil
}

// discoverEKSCluster describes cluster name and, when it is in vpcID, builds
// what its teardown needs. It reports false for a cluster in another VPC or
// one that is gone.
func (c *Cleaner) discoverEKSCluster(ctx context.Context, name, vpcID string) (eksCluster, bool, error) {
	out, err := c.eks.DescribeCluster(ctx, &eks.DescribeClusterInput{Name: aws.String(name)})
	switch {
	case isEKSNotFound(err):
		c.log.Info("EKS cluster %s was deleted during the sweep", name)
		return eksCluster{}, false, nil
	case err != nil:
		return eksCluster{}, false, fmt.Errorf("describe cluster: %w", err)
	}
	cluster := out.Cluster
	if cluster == nil || cluster.ResourcesVpcConfig == nil || aws.ToString(cluster.ResourcesVpcConfig.VpcId) != vpcID {
		return eksCluster{}, false, nil
	}

	s := v1alpha1.EKSStatus{
		ClusterName: name,
		VpcID:       vpcID,
		SubnetIDs:   slices.Clone(cluster.ResourcesVpcConfig.SubnetIds),
	}
	if role, ok := holodeckRoleName(aws.ToString(cluster.RoleArn)); ok {
		s.ClusterRoleName = role
	}
	nodegroups, err := c.nodegroupNames(ctx, &v1alpha1.EKSStatus{ClusterName: name})
	if err != nil {
		return eksCluster{}, false, err
	}
	var nodeRoles []string
	var described []eksNodegroup
	for _, ng := range nodegroups {
		out, err := c.eks.DescribeNodegroup(ctx, &eks.DescribeNodegroupInput{
			ClusterName: aws.String(name), NodegroupName: aws.String(ng),
		})
		switch {
		case isEKSNotFound(err):
			// Deleted during the sweep: its node role is not learned here.
			c.log.Info("EKS node group %s of cluster %s was deleted during the sweep", ng, name)
			continue
		case err != nil:
			return eksCluster{}, false, fmt.Errorf("describe node group %s: %w", ng, err)
		}
		if out.Nodegroup == nil {
			continue
		}
		described = append(described, eksNodegroup{
			name: ng, arn: aws.ToString(out.Nodegroup.NodegroupArn), tags: out.Nodegroup.Tags,
		})
		role, ok := holodeckRoleName(aws.ToString(out.Nodegroup.NodeRole))
		if ok && role != s.ClusterRoleName && !slices.Contains(nodeRoles, role) {
			nodeRoles = append(nodeRoles, role)
		}
	}
	cl := eksCluster{status: s, arn: aws.ToString(cluster.Arn), tags: cluster.Tags, nodegroups: described}
	if len(nodeRoles) > 0 {
		cl.status.NodeRoleName = nodeRoles[0]
		cl.extraRoles = nodeRoles[1:]
	}
	return cl, true, nil
}

// holodeckRoleName returns the name of the IAM role that roleARN names
// (arn:<partition>:iam::<account>:role<path><name>) and whether its path is
// exactly /holodeck/, the only roles a teardown may detach and delete.
func holodeckRoleName(roleARN string) (string, bool) {
	_, resource, ok := strings.Cut(roleARN, ":role/")
	if !ok {
		return "", false
	}
	i := strings.LastIndex(resource, "/")
	path, name := "/"+resource[:i+1], resource[i+1:]
	return name, path == eksRolePath
}

// SweepOrphanEKSRoles deletes the IAM roles under /holodeck/ whose eks
// cluster is gone and returns their names, sorted. A role is deleted only
// when its holodeck.nvidia.com/region tag is the cleaner's region,
// DescribeCluster of its holodeck.nvidia.com/cluster tag in that region is
// NotFound, and it was created at least floor ago. A role whose tags or
// cluster cannot be read is kept with a warning. A failed delete keeps that
// role; the sweep goes on and returns the errors joined.
//
// A caller whose iam:ListRoles is denied cannot see the roles, as a
// principal with only the EC2 and ELB permissions of the cleanup before EKS
// support: the sweep is skipped with a warning, deletes nothing and returns
// no error. Any other ListRoles error is returned before any delete.
func (c *Cleaner) SweepOrphanEKSRoles(ctx context.Context, floor time.Duration) ([]string, error) {
	var names []string
	p := iam.NewListRolesPaginator(c.iam, &iam.ListRolesInput{PathPrefix: aws.String(eksRolePath)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if isAccessDenied(err) {
			c.log.Warning("Skipping the orphaned EKS role sweep in %s: iam:ListRoles is denied: %v", c.region, err)
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("list roles: %w", err)
		}
		for _, r := range page.Roles {
			names = append(names, aws.ToString(r.RoleName))
		}
	}
	slices.Sort(names)

	var deleted []string
	var errs []error
	for _, name := range names {
		if !c.orphanEKSRole(ctx, name, floor) {
			continue
		}
		c.log.Info("Deleting orphaned IAM role %s", name)
		if err := c.deleteEKSRole(ctx, name); err != nil {
			errs = append(errs, err)
			continue
		}
		deleted = append(deleted, name)
	}
	return deleted, errors.Join(errs...)
}

// orphanEKSRole reports whether role is an orphan the sweep may delete. Any
// error reading the role or its cluster keeps the role.
func (c *Cleaner) orphanEKSRole(ctx context.Context, role string, floor time.Duration) bool {
	out, err := c.iam.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(role)})
	if err != nil {
		c.log.Warning("Keeping IAM role %s: get role: %v", role, err)
		return false
	}
	if out.Role == nil {
		return false
	}
	tags := map[string]string{}
	for _, t := range out.Role.Tags {
		tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	cluster := tags[eksRoleTagCluster]
	if tags[eksRoleTagRegion] != c.region || cluster == "" {
		return false
	}
	if created := out.Role.CreateDate; created == nil || c.now().Sub(*created) < floor {
		return false
	}
	_, err = c.eks.DescribeCluster(ctx, &eks.DescribeClusterInput{Name: aws.String(cluster)})
	switch {
	case isEKSNotFound(err):
		return true
	case err != nil:
		c.log.Warning("Keeping IAM role %s: describe cluster %s: %v", role, cluster, err)
	}
	return false
}
