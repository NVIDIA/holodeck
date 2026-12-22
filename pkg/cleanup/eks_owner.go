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

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	internalaws "github.com/NVIDIA/holodeck/internal/aws"
)

// nameTag is the tag that carries the environment name on every resource
// the eks provider creates (internal/aws StandardTags).
const nameTag = "Name"

// OwnershipError is the error TeardownEKS returns when it deletes nothing
// because the status and the account disagree about what the environment
// owns. Each problem names a resource that the status records but that is
// not the environment's, or a resource in the environment's VPC or cluster
// that the status does not record and that is not tagged as the
// environment's.
type OwnershipError struct {
	// Owner is the environment name the resources were checked against.
	Owner string
	// Problems are the disagreements, in the order the check found them.
	Problems []string
}

func (e *OwnershipError) Error() string {
	return "eks environment " + e.Owner + ": deleted nothing: " + strings.Join(e.Problems, "; ")
}

// checkEKSOwnership checks, with read-only calls, that every resource s
// records belongs to the environment named owner, and that the
// environment's VPC and cluster hold nothing s does not record:
//
//   - the VPC carries Name=owner; only then are its subnets, non-main route
//     tables, route table associations, attached internet gateways and EKS
//     clusters checked against s. A subnet or non-main route table s does
//     not record is the environment's when it carries Name=owner: the
//     create tags each in its create call but records it only once the call
//     returns, so a lost response leaves it unrecorded;
//   - a recorded subnet, route table or internet gateway outside that VPC,
//     or an unattached recorded gateway without Name=owner, is not owned;
//   - the recorded cluster is in that VPC, carries Name=owner and has no
//     node group s does not record;
//   - each recorded IAM role is under /holodeck/, carries Name=owner,
//     passed through internalaws.IAMTagValue as create tags it, and is the
//     cluster or node role of the recorded cluster by name and by its
//     holodeck.nvidia.com/cluster tag (checkRoles).
//
// A recorded resource that is gone passes. It returns an *OwnershipError
// listing every problem, or "check eks environment <owner>: <op>: <cause>"
// when a call fails. An empty owner is refused before any call: it would
// match every resource without a Name tag.
func (c *Cleaner) checkEKSOwnership(ctx context.Context, s *v1alpha1.EKSStatus, owner string) error {
	if owner == "" {
		return errors.New("check eks environment: the owner name is empty")
	}
	o := &ownershipCheck{c: c, s: s, owner: owner}
	if err := o.run(ctx); err != nil {
		return fmt.Errorf("check eks environment %s: %w", owner, err)
	}
	if len(o.problems) > 0 {
		return &OwnershipError{Owner: owner, Problems: o.problems}
	}
	return nil
}

// ownershipCheck collects the problems checkEKSOwnership finds.
type ownershipCheck struct {
	c     *Cleaner
	s     *v1alpha1.EKSStatus
	owner string
	// subnets are the subnets in the VPC that are the environment's: the
	// ones s records and the ones that carry Name=owner.
	subnets  []string
	problems []string
}

func (o *ownershipCheck) problem(format string, args ...any) {
	o.problems = append(o.problems, fmt.Sprintf(format, args...))
}

func (o *ownershipCheck) run(ctx context.Context) error {
	vpcOwned := false
	if o.s.VpcID != "" {
		owned, err := o.checkVPC(ctx)
		if err != nil {
			return err
		}
		vpcOwned = owned
	}
	if vpcOwned {
		for _, check := range []func(context.Context) error{o.checkSubnets, o.checkRouteTables, o.checkInternetGateways} {
			if err := check(ctx); err != nil {
				return err
			}
		}
	}
	if err := o.checkClusters(ctx, vpcOwned); err != nil {
		return err
	}
	return o.checkRoles(ctx)
}

// checkVPC reports whether the recorded VPC is the environment's: it carries
// Name=owner, or it is gone.
func (o *ownershipCheck) checkVPC(ctx context.Context) (bool, error) {
	id := o.s.VpcID
	out, err := o.c.ec2.DescribeVpcs(ctx, &ec2.DescribeVpcsInput{VpcIds: []string{id}})
	switch {
	case err != nil && ec2NotFound("InvalidVpcID.NotFound")(err):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("describe vpc %s: %w", id, err)
	}
	for _, vpc := range out.Vpcs {
		if name := ec2TagValue(vpc.Tags, nameTag); name != o.owner {
			o.problem("vpc %s is tagged Name=%q, not %q", id, name, o.owner)
			return false, nil
		}
	}
	return true, nil
}

// checkSubnets finds the subnets in the VPC that s does not record and
// that do not carry Name=owner, then the recorded subnets that are in
// another VPC.
func (o *ownershipCheck) checkSubnets(ctx context.Context) error {
	var subnets []ec2types.Subnet
	p := ec2.NewDescribeSubnetsPaginator(o.c.ec2, &ec2.DescribeSubnetsInput{Filters: vpcFilter(o.s.VpcID)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("describe subnets in vpc %s: %w", o.s.VpcID, err)
		}
		subnets = append(subnets, page.Subnets...)
	}
	slices.SortFunc(subnets, func(a, b ec2types.Subnet) int {
		return strings.Compare(aws.ToString(a.SubnetId), aws.ToString(b.SubnetId))
	})
	inVPC := make([]string, 0, len(subnets))
	for _, sn := range subnets {
		id := aws.ToString(sn.SubnetId)
		inVPC = append(inVPC, id)
		if !slices.Contains(o.s.SubnetIDs, id) && ec2TagValue(sn.Tags, nameTag) != o.owner {
			o.problem("subnet %s in vpc %s is not recorded", id, o.s.VpcID)
			continue
		}
		o.subnets = append(o.subnets, id)
	}
	for _, id := range o.s.SubnetIDs {
		if slices.Contains(inVPC, id) {
			continue
		}
		out, err := o.c.ec2.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{SubnetIds: []string{id}})
		switch {
		case err != nil && ec2NotFound("InvalidSubnetID.NotFound")(err):
			continue
		case err != nil:
			return fmt.Errorf("describe subnet %s: %w", id, err)
		}
		for _, sn := range out.Subnets {
			o.problem("subnet %s is in vpc %s, not %s", id, orNone(aws.ToString(sn.VpcId)), o.s.VpcID)
		}
	}
	return nil
}

// checkRouteTables finds the non-main route tables in the VPC that s does
// not record and that do not carry Name=owner, then a recorded route table
// in another VPC, then the associations of the recorded table with subnets
// that are not the environment's.
func (o *ownershipCheck) checkRouteTables(ctx context.Context) error {
	var rts []ec2types.RouteTable
	p := ec2.NewDescribeRouteTablesPaginator(o.c.ec2, &ec2.DescribeRouteTablesInput{Filters: vpcFilter(o.s.VpcID)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("describe route tables in vpc %s: %w", o.s.VpcID, err)
		}
		rts = append(rts, page.RouteTables...)
	}
	slices.SortFunc(rts, func(a, b ec2types.RouteTable) int {
		return strings.Compare(aws.ToString(a.RouteTableId), aws.ToString(b.RouteTableId))
	})
	var recorded *ec2types.RouteTable
	for i, rt := range rts {
		id := aws.ToString(rt.RouteTableId)
		switch {
		case id == o.s.RouteTableID:
			recorded = &rts[i]
		case !isMainRouteTable(rt) && ec2TagValue(rt.Tags, nameTag) != o.owner:
			o.problem("route table %s in vpc %s is not recorded", id, o.s.VpcID)
		}
	}
	if id := o.s.RouteTableID; id != "" && recorded == nil {
		out, err := o.c.ec2.DescribeRouteTables(ctx, &ec2.DescribeRouteTablesInput{RouteTableIds: []string{id}})
		switch {
		case err != nil && ec2NotFound("InvalidRouteTableID.NotFound")(err):
		case err != nil:
			return fmt.Errorf("describe route table %s: %w", id, err)
		default:
			for _, rt := range out.RouteTables {
				o.problem("route table %s is in vpc %s, not %s", id, orNone(aws.ToString(rt.VpcId)), o.s.VpcID)
			}
		}
		return nil
	}
	if recorded == nil {
		return nil
	}
	for _, a := range recorded.Associations {
		subnet := aws.ToString(a.SubnetId)
		if subnet != "" && !slices.Contains(o.subnets, subnet) {
			o.problem("route table %s has association %s to subnet %s, which is not recorded",
				o.s.RouteTableID, aws.ToString(a.RouteTableAssociationId), subnet)
		}
	}
	return nil
}

// isMainRouteTable reports whether rt is its VPC's main route table, which
// the VPC owns and the teardown leaves to the VPC delete.
func isMainRouteTable(rt ec2types.RouteTable) bool {
	return slices.ContainsFunc(rt.Associations, func(a ec2types.RouteTableAssociation) bool { return aws.ToBool(a.Main) })
}

// checkInternetGateways finds the gateways attached to the VPC that s does
// not record, then checks a recorded gateway that is not attached to it: it
// must be detached and carry Name=owner.
func (o *ownershipCheck) checkInternetGateways(ctx context.Context) error {
	var attached []string
	p := ec2.NewDescribeInternetGatewaysPaginator(o.c.ec2, &ec2.DescribeInternetGatewaysInput{
		Filters: []ec2types.Filter{{Name: aws.String("attachment.vpc-id"), Values: []string{o.s.VpcID}}},
	})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("describe internet gateways attached to vpc %s: %w", o.s.VpcID, err)
		}
		for _, igw := range page.InternetGateways {
			attached = append(attached, aws.ToString(igw.InternetGatewayId))
		}
	}
	slices.Sort(attached)
	for _, id := range attached {
		if id != o.s.InternetGatewayID {
			o.problem("internet gateway %s attached to vpc %s is not recorded", id, o.s.VpcID)
		}
	}
	id := o.s.InternetGatewayID
	if id == "" || slices.Contains(attached, id) {
		return nil
	}
	out, err := o.c.ec2.DescribeInternetGateways(ctx, &ec2.DescribeInternetGatewaysInput{InternetGatewayIds: []string{id}})
	switch {
	case err != nil && ec2NotFound("InvalidInternetGatewayID.NotFound")(err):
		return nil
	case err != nil:
		return fmt.Errorf("describe internet gateway %s: %w", id, err)
	}
	for _, igw := range out.InternetGateways {
		if len(igw.Attachments) > 0 {
			o.problem("internet gateway %s is attached to vpc %s, not %s",
				id, orNone(aws.ToString(igw.Attachments[0].VpcId)), o.s.VpcID)
			continue
		}
		if name := ec2TagValue(igw.Tags, nameTag); name != o.owner {
			o.problem("internet gateway %s is tagged Name=%q, not %q", id, name, o.owner)
		}
	}
	return nil
}

// checkClusters finds, when the VPC is the environment's, the EKS clusters
// in it that s does not record, then checks the recorded cluster: it must
// be in the recorded VPC, carry Name=owner and hold no node group s does
// not record.
func (o *ownershipCheck) checkClusters(ctx context.Context, vpcOwned bool) error {
	var recorded *ekstypes.Cluster
	described := false
	if vpcOwned {
		names, err := o.c.eksClusterNames(ctx)
		if err != nil {
			return err
		}
		slices.Sort(names)
		for _, name := range names {
			cluster, err := o.describeCluster(ctx, name)
			if err != nil {
				return err
			}
			if name == o.s.ClusterName {
				recorded, described = cluster, true
				continue
			}
			if cluster != nil && clusterVPC(cluster) == o.s.VpcID {
				o.problem("eks cluster %s in vpc %s is not recorded", name, o.s.VpcID)
			}
		}
	}
	if o.s.ClusterName == "" {
		return nil
	}
	if !described {
		cluster, err := o.describeCluster(ctx, o.s.ClusterName)
		if err != nil {
			return err
		}
		recorded = cluster
	}
	if recorded == nil {
		return nil
	}
	if vpc := clusterVPC(recorded); vpc != o.s.VpcID {
		o.problem("eks cluster %s is in vpc %s, not %s", o.s.ClusterName, orNone(vpc), orNone(o.s.VpcID))
		return nil
	}
	if name := recorded.Tags[nameTag]; name != o.owner {
		o.problem("eks cluster %s is tagged Name=%q, not %q", o.s.ClusterName, name, o.owner)
		return nil
	}
	return o.checkNodegroups(ctx)
}

// describeCluster returns the cluster called name, or nil when it is gone.
func (o *ownershipCheck) describeCluster(ctx context.Context, name string) (*ekstypes.Cluster, error) {
	out, err := o.c.eks.DescribeCluster(ctx, &eks.DescribeClusterInput{Name: aws.String(name)})
	switch {
	case isEKSNotFound(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("describe eks cluster %s: %w", name, err)
	}
	return out.Cluster, nil
}

// checkNodegroups finds the node groups of the recorded cluster that s does
// not record.
func (o *ownershipCheck) checkNodegroups(ctx context.Context) error {
	var names []string
	p := eks.NewListNodegroupsPaginator(o.c.eks, &eks.ListNodegroupsInput{ClusterName: aws.String(o.s.ClusterName)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if isEKSNotFound(err) {
			break
		}
		if err != nil {
			return fmt.Errorf("list node groups of eks cluster %s: %w", o.s.ClusterName, err)
		}
		names = append(names, page.Nodegroups...)
	}
	slices.Sort(names)
	for _, ng := range names {
		if !slices.Contains(o.s.NodeGroups, ng) {
			o.problem("node group %s/%s is not recorded", o.s.ClusterName, ng)
		}
	}
	return nil
}

// checkRoles checks each recorded IAM role: it is under /holodeck/, carries
// Name=owner as IAM stores it (create writes role tags through
// internalaws.IAMTagValue), and belongs to the environment's cluster
// (roleCluster): its name is the one create gives that cluster's cluster or
// node role, and its holodeck.nvidia.com/cluster tag names that cluster.
// The Name tag alone does not bind a role to the environment: two
// environments can share a name, and IAMTagValue maps distinct names to one
// value. A role name is unique in the account.
func (o *ownershipCheck) checkRoles(ctx context.Context) error {
	cluster := o.roleCluster()
	for _, r := range []struct{ kind, name, want string }{
		{"cluster", o.s.ClusterRoleName, cluster + eksClusterRoleSuffix},
		{"node", o.s.NodeRoleName, cluster + eksNodeRoleSuffix},
	} {
		if r.name == "" {
			continue
		}
		out, err := o.c.iam.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(r.name)})
		switch {
		case isIAMNotFound(err):
			continue
		case err != nil:
			return fmt.Errorf("get iam role %s: %w", r.name, err)
		}
		if out.Role == nil {
			continue
		}
		if path := aws.ToString(out.Role.Path); path != eksRolePath {
			o.problem("iam role %s has path %q, not %q", r.name, path, eksRolePath)
			continue
		}
		if name, want := iamTagValue(out.Role.Tags, nameTag), internalaws.IAMTagValue(o.owner); name != want {
			o.problem("iam role %s is tagged Name=%q, not %q", r.name, name, want)
			continue
		}
		if cluster == "" {
			o.problem("iam role %s belongs to no recorded cluster", r.name)
			continue
		}
		if r.name != r.want {
			o.problem("iam role %s is not %s, the %s role of eks cluster %s", r.name, r.want, r.kind, cluster)
			continue
		}
		if tag, want := iamTagValue(out.Role.Tags, eksRoleTagCluster), internalaws.IAMTagValue(cluster); tag != want {
			o.problem("iam role %s is tagged %s=%q, not %q", r.name, eksRoleTagCluster, tag, want)
		}
	}
	return nil
}

// roleCluster returns the cluster the recorded roles must belong to: the
// recorded cluster or, when the status records none, the cluster X whose
// cluster role, X-eks-cluster, it records. Create makes the roles before it
// records the cluster, and the cluster role before the node role, so a
// create that stopped between them, or found the cluster name taken,
// leaves roles and no cluster; it never leaves a node role without the
// cluster role. roleCluster returns "" when neither names a cluster.
func (o *ownershipCheck) roleCluster() string {
	if o.s.ClusterName != "" {
		return o.s.ClusterName
	}
	if cluster, ok := strings.CutSuffix(o.s.ClusterRoleName, eksClusterRoleSuffix); ok && cluster != "" {
		return cluster
	}
	return ""
}

// iamTagValue returns the value of the tag key in tags, or "".
func iamTagValue(tags []iamtypes.Tag, key string) string {
	for _, t := range tags {
		if aws.ToString(t.Key) == key {
			return aws.ToString(t.Value)
		}
	}
	return ""
}

// clusterVPC returns the ID of the VPC cluster is in, or "".
func clusterVPC(cluster *ekstypes.Cluster) string {
	if cluster.ResourcesVpcConfig == nil {
		return ""
	}
	return aws.ToString(cluster.ResourcesVpcConfig.VpcId)
}

// ec2TagValue returns the value of the tag key in tags, or "".
func ec2TagValue(tags []ec2types.Tag, key string) string {
	for _, t := range tags {
		if aws.ToString(t.Key) == key {
			return aws.ToString(t.Value)
		}
	}
	return ""
}

// orNone returns id, or "none" when it is empty.
func orNone(id string) string {
	if id == "" {
		return "none"
	}
	return id
}
