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
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancing"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/smithy-go"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
)

const (
	// EKSWaitTimeout bounds each wait for a node group or a cluster to be
	// deleted.
	EKSWaitTimeout = 30 * time.Minute
	// ENIDrainTimeout bounds the wait for the VPC's in-use network
	// interfaces to be released.
	ENIDrainTimeout = 10 * time.Minute

	// eniPollInterval is the delay between two ENI drain polls.
	eniPollInterval = 15 * time.Second
	// clusterTagPrefix starts the tag key that marks a resource as created
	// for a Kubernetes cluster; the value "owned" means the cluster owns it.
	clusterTagPrefix = "kubernetes.io/cluster/"
)

// TeardownEKS deletes an eks environment: what its workloads left in its VPC,
// its node groups, cluster, owned volumes and IAM roles (TeardownEKSCluster),
// then its VPC, and finally runs VerifyEKSTeardown. Every destructive call
// targets a resource that the VPC filter, the
// kubernetes.io/cluster/<cluster>=owned tag or an ID recorded in s selects.
// Each step describes before it deletes and treats NotFound as done, so a
// second run is a no-op and a re-run after a failure continues where the
// first one stopped. It stops at the first error.
//
// When s records a VPC but no cluster, the clusters in that VPC are torn
// down first, found as TeardownEKSClustersInVPC finds them, and each is
// leak-checked with the rest: CreateCluster can make a cluster while its
// caller sees an error, or the caller can be killed during the call, and the
// name is then never recorded. A cluster in the environment's own VPC is the
// environment's. A failed discovery deletes nothing and reads
// "find eks clusters in vpc <vpc>: <cause>". An eks:ListClusters
// AccessDenied fails it too, unlike in TeardownEKSClustersInVPC: the caller
// created an eks environment, so it must be able to see EKS, and a cluster
// that this discovery missed would keep billing.
func (c *Cleaner) TeardownEKS(ctx context.Context, s *v1alpha1.EKSStatus) error {
	var unrecorded []eksCluster
	if s.VpcID != "" && s.ClusterName == "" {
		found, err := c.eksClustersInVPC(ctx, s.VpcID)
		if err != nil {
			return fmt.Errorf("find eks clusters in vpc %s: %w", s.VpcID, err)
		}
		unrecorded = found
	}
	for i := range unrecorded {
		if err := c.teardownDiscoveredEKSCluster(ctx, &unrecorded[i]); err != nil {
			return err
		}
	}
	if err := c.TeardownEKSCluster(ctx, s); err != nil {
		return err
	}
	if err := c.teardownEKSVPC(ctx, s); err != nil {
		return err
	}
	for i := range unrecorded {
		if err := c.VerifyEKSTeardown(ctx, &unrecorded[i].status); err != nil {
			return err
		}
	}
	return c.VerifyEKSTeardown(ctx, s)
}

// TeardownEKSCluster deletes, in order, the ELBv2 and Classic load balancers
// in s.VpcID, the cluster's node groups (recorded or listed) and the cluster
// (waiting for each to be gone), the cluster's owned volumes in state
// available, and the two IAM roles (policies detached first). Steps whose ID
// s does not record are skipped. Errors read
// "teardown eks cluster <name>: <op>: <cause>".
func (c *Cleaner) TeardownEKSCluster(ctx context.Context, s *v1alpha1.EKSStatus) error {
	if err := c.teardownEKSCluster(ctx, s); err != nil {
		return fmt.Errorf("teardown eks cluster %s: %w", s.ClusterName, err)
	}
	return nil
}

func (c *Cleaner) teardownEKSCluster(ctx context.Context, s *v1alpha1.EKSStatus) error {
	c.log.Info("Tearing down EKS cluster %s", s.ClusterName)
	if s.VpcID != "" {
		if err := c.deleteLoadBalancers(ctx, s.VpcID); err != nil {
			return fmt.Errorf("delete load balancers: %w", err)
		}
		if err := c.deleteClassicLoadBalancers(ctx, s.VpcID); err != nil {
			return err
		}
	}
	if s.ClusterName != "" {
		if err := c.deleteEKSCluster(ctx, s); err != nil {
			return err
		}
		if err := c.deleteOwnedVolumes(ctx, s.ClusterName); err != nil {
			return err
		}
	}
	for _, role := range []string{s.ClusterRoleName, s.NodeRoleName} {
		if role == "" {
			continue
		}
		if err := c.deleteEKSRole(ctx, role); err != nil {
			return err
		}
	}
	return nil
}

// deleteClassicLoadBalancers deletes every Classic ELB in vpcID.
func (c *Cleaner) deleteClassicLoadBalancers(ctx context.Context, vpcID string) error {
	names, err := c.classicLoadBalancersIn(ctx, vpcID)
	if err != nil {
		return fmt.Errorf("describe classic load balancers: %w", err)
	}
	for _, name := range names {
		c.log.Info("Deleting classic load balancer %s", name)
		// Deleting a load balancer that is already gone succeeds.
		if _, err := c.elb.DeleteLoadBalancer(ctx, &elasticloadbalancing.DeleteLoadBalancerInput{
			LoadBalancerName: aws.String(name),
		}); err != nil {
			return fmt.Errorf("delete classic load balancer %s: %w", name, err)
		}
	}
	return nil
}

// classicLoadBalancersIn returns the names of the Classic ELBs in vpcID. The
// API has no VPC filter, so it lists all of them and filters here.
func (c *Cleaner) classicLoadBalancersIn(ctx context.Context, vpcID string) ([]string, error) {
	var names []string
	p := elasticloadbalancing.NewDescribeLoadBalancersPaginator(c.elb, &elasticloadbalancing.DescribeLoadBalancersInput{})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, lb := range page.LoadBalancerDescriptions {
			if aws.ToString(lb.VPCId) == vpcID {
				names = append(names, aws.ToString(lb.LoadBalancerName))
			}
		}
	}
	return names, nil
}

// loadBalancersIn returns the ARNs of the ELBv2 load balancers in vpcID.
func (c *Cleaner) loadBalancersIn(ctx context.Context, vpcID string) ([]string, error) {
	var arns []string
	p := elasticloadbalancingv2.NewDescribeLoadBalancersPaginator(c.elbv2, &elasticloadbalancingv2.DescribeLoadBalancersInput{})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, lb := range page.LoadBalancers {
			if aws.ToString(lb.VpcId) == vpcID {
				arns = append(arns, aws.ToString(lb.LoadBalancerArn))
			}
		}
	}
	return arns, nil
}

// deleteEKSCluster deletes the cluster's node groups, waits until they are
// gone, then deletes the cluster and waits until it is gone. A cluster that
// is already gone ends the step.
func (c *Cleaner) deleteEKSCluster(ctx context.Context, s *v1alpha1.EKSStatus) error {
	out, err := c.eks.DescribeCluster(ctx, &eks.DescribeClusterInput{Name: aws.String(s.ClusterName)})
	switch {
	case isEKSNotFound(err):
		c.log.Info("EKS cluster %s is already deleted", s.ClusterName)
		return nil
	case err != nil:
		return fmt.Errorf("describe cluster: %w", err)
	}

	names, err := c.nodegroupNames(ctx, s)
	if err != nil {
		return err
	}
	var deleting []string
	for _, ng := range names {
		exists, err := c.startNodegroupDeletion(ctx, s.ClusterName, ng)
		if err != nil {
			return err
		}
		if exists {
			deleting = append(deleting, ng)
		}
	}
	for _, ng := range deleting {
		err := eks.NewNodegroupDeletedWaiter(c.eks, func(o *eks.NodegroupDeletedWaiterOptions) {
			if c.waiterDelay > 0 {
				o.MinDelay, o.MaxDelay = c.waiterDelay, c.waiterDelay
			}
		}).Wait(ctx, &eks.DescribeNodegroupInput{
			ClusterName: aws.String(s.ClusterName), NodegroupName: aws.String(ng),
		}, EKSWaitTimeout)
		if err != nil {
			return fmt.Errorf("wait for node group %s deletion: %w", ng, err)
		}
	}

	if !clusterDeleting(out) {
		c.log.Info("Deleting EKS cluster %s", s.ClusterName)
		if _, err := c.eks.DeleteCluster(ctx, &eks.DeleteClusterInput{Name: aws.String(s.ClusterName)}); err != nil && !isEKSNotFound(err) {
			return fmt.Errorf("delete cluster: %w", err)
		}
	}
	err = eks.NewClusterDeletedWaiter(c.eks, func(o *eks.ClusterDeletedWaiterOptions) {
		if c.waiterDelay > 0 {
			o.MinDelay, o.MaxDelay = c.waiterDelay, c.waiterDelay
		}
	}).Wait(ctx, &eks.DescribeClusterInput{Name: aws.String(s.ClusterName)}, EKSWaitTimeout)
	if err != nil {
		return fmt.Errorf("wait for cluster deletion: %w", err)
	}
	return nil
}

// clusterDeleting reports whether a DescribeCluster result shows the cluster
// already DELETING.
func clusterDeleting(out *eks.DescribeClusterOutput) bool {
	return out != nil && out.Cluster != nil && out.Cluster.Status == ekstypes.ClusterStatusDeleting
}

// nodegroupNames returns, sorted and without duplicates, the node groups s
// records and those EKS lists for the cluster, so a node group created
// before its name was recorded is not missed. A cluster that is gone lists
// none.
func (c *Cleaner) nodegroupNames(ctx context.Context, s *v1alpha1.EKSStatus) ([]string, error) {
	names := slices.Clone(s.NodeGroups)
	p := eks.NewListNodegroupsPaginator(c.eks, &eks.ListNodegroupsInput{ClusterName: aws.String(s.ClusterName)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if isEKSNotFound(err) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("list node groups: %w", err)
		}
		names = append(names, page.Nodegroups...)
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

// startNodegroupDeletion describes the node group and deletes it unless it is
// gone or already DELETING. It reports whether the node group still exists.
func (c *Cleaner) startNodegroupDeletion(ctx context.Context, cluster, ng string) (bool, error) {
	out, err := c.eks.DescribeNodegroup(ctx, &eks.DescribeNodegroupInput{
		ClusterName: aws.String(cluster), NodegroupName: aws.String(ng),
	})
	switch {
	case isEKSNotFound(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("describe node group %s: %w", ng, err)
	}
	if out.Nodegroup != nil && out.Nodegroup.Status == ekstypes.NodegroupStatusDeleting {
		return true, nil
	}
	c.log.Info("Deleting EKS node group %s", ng)
	if _, err := c.eks.DeleteNodegroup(ctx, &eks.DeleteNodegroupInput{
		ClusterName: aws.String(cluster), NodegroupName: aws.String(ng),
	}); err != nil {
		if isEKSNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("delete node group %s: %w", ng, err)
	}
	return true, nil
}

// deleteOwnedVolumes deletes the volumes tagged
// kubernetes.io/cluster/<cluster>=owned in state available, which a PVC
// leaves behind after its cluster is gone.
func (c *Cleaner) deleteOwnedVolumes(ctx context.Context, cluster string) error {
	ids, err := c.ownedVolumes(ctx, cluster, ec2types.VolumeStateAvailable)
	if err != nil {
		return fmt.Errorf("describe volumes: %w", err)
	}
	for _, id := range ids {
		c.log.Info("Deleting volume %s", id)
		if _, err := c.ec2.DeleteVolume(ctx, &ec2.DeleteVolumeInput{VolumeId: aws.String(id)}); err != nil &&
			!strings.Contains(err.Error(), "InvalidVolume.NotFound") {
			return fmt.Errorf("delete volume %s: %w", id, err)
		}
	}
	return nil
}

// ownedVolumes returns the IDs of the volumes tagged
// kubernetes.io/cluster/<cluster>=owned in one of states.
func (c *Cleaner) ownedVolumes(ctx context.Context, cluster string, states ...ec2types.VolumeState) ([]string, error) {
	values := make([]string, 0, len(states))
	for _, state := range states {
		values = append(values, string(state))
	}
	var ids []string
	p := ec2.NewDescribeVolumesPaginator(c.ec2, &ec2.DescribeVolumesInput{Filters: []ec2types.Filter{
		{Name: aws.String("tag:" + clusterTagPrefix + cluster), Values: []string{"owned"}},
		{Name: aws.String("status"), Values: values},
	}})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, v := range page.Volumes {
			ids = append(ids, aws.ToString(v.VolumeId))
		}
	}
	return ids, nil
}

// deleteEKSRole detaches every managed policy from the role, then deletes
// it. A role that is already gone ends the step.
func (c *Cleaner) deleteEKSRole(ctx context.Context, role string) error {
	var arns []string
	p := iam.NewListAttachedRolePoliciesPaginator(c.iam, &iam.ListAttachedRolePoliciesInput{RoleName: aws.String(role)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if isIAMNotFound(err) {
			c.log.Info("IAM role %s is already deleted", role)
			return nil
		}
		if err != nil {
			return fmt.Errorf("list attached policies of %s: %w", role, err)
		}
		for _, policy := range page.AttachedPolicies {
			arns = append(arns, aws.ToString(policy.PolicyArn))
		}
	}
	for _, arn := range arns {
		if _, err := c.iam.DetachRolePolicy(ctx, &iam.DetachRolePolicyInput{
			RoleName: aws.String(role), PolicyArn: aws.String(arn),
		}); err != nil && !isIAMNotFound(err) {
			return fmt.Errorf("detach policy %s from %s: %w", arn, role, err)
		}
	}
	c.log.Info("Deleting IAM role %s", role)
	if _, err := c.iam.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: aws.String(role)}); err != nil && !isIAMNotFound(err) {
		return fmt.Errorf("delete role %s: %w", role, err)
	}
	return nil
}

// teardownEKSVPC deletes the environment's VPC: it drains the network
// interfaces (waiting for in-use ones, deleting available ones), detaches
// and deletes the internet gateways, disassociates and deletes the non-main
// route tables, then deletes the subnets, the non-default security groups
// and the VPC. A status without a VPC ID has nothing to delete. Errors read
// "teardown eks vpc <vpc>: <op>: <cause>".
func (c *Cleaner) teardownEKSVPC(ctx context.Context, s *v1alpha1.EKSStatus) error {
	if s.VpcID == "" {
		return nil
	}
	if err := c.teardownEKSVPCResources(ctx, s); err != nil {
		return fmt.Errorf("teardown eks vpc %s: %w", s.VpcID, err)
	}
	return nil
}

func (c *Cleaner) teardownEKSVPCResources(ctx context.Context, s *v1alpha1.EKSStatus) error {
	c.log.Info("Tearing down VPC %s", s.VpcID)
	if err := c.drainNetworkInterfaces(ctx, s.VpcID); err != nil {
		return err
	}
	if err := c.deleteEKSInternetGateways(ctx, s); err != nil {
		return err
	}
	if err := c.deleteEKSRouteTables(ctx, s.VpcID); err != nil {
		return err
	}
	if err := c.deleteSubnets(ctx, s.VpcID); err != nil {
		return fmt.Errorf("delete subnets: %w", err)
	}
	if err := c.deleteSecurityGroups(ctx, s.VpcID); err != nil {
		return fmt.Errorf("delete security groups: %w", err)
	}
	if err := c.deleteVPC(ctx, s.VpcID); err != nil {
		return fmt.Errorf("delete vpc: %w", err)
	}
	return nil
}

// vpcFilter selects the resources in vpcID.
func vpcFilter(vpcID string) []ec2types.Filter {
	return []ec2types.Filter{{Name: aws.String("vpc-id"), Values: []string{vpcID}}}
}

// drainNetworkInterfaces deletes the VPC's available network interfaces
// (the VPC CNI leaks some) and waits, polling every 15s for up to
// ENIDrainTimeout, until no in-use one remains: load balancers and the
// cluster release theirs minutes after they are deleted.
func (c *Cleaner) drainNetworkInterfaces(ctx context.Context, vpcID string) error {
	start := c.now()
	for {
		inUse, err := c.deleteAvailableNetworkInterfaces(ctx, vpcID)
		if err != nil {
			return err
		}
		if len(inUse) == 0 {
			return nil
		}
		if c.now().Sub(start) >= ENIDrainTimeout {
			return fmt.Errorf("network interfaces still in use after %s: %s", ENIDrainTimeout, strings.Join(inUse, ", "))
		}
		c.log.Info("Waiting for %d network interface(s) in VPC %s to be released", len(inUse), vpcID)
		if err := c.sleep(ctx, eniPollInterval); err != nil {
			return fmt.Errorf("wait for network interfaces: %w", err)
		}
	}
}

// deleteAvailableNetworkInterfaces deletes the VPC's available network
// interfaces and returns the IDs of the others, sorted.
func (c *Cleaner) deleteAvailableNetworkInterfaces(ctx context.Context, vpcID string) ([]string, error) {
	var enis []ec2types.NetworkInterface
	p := ec2.NewDescribeNetworkInterfacesPaginator(c.ec2, &ec2.DescribeNetworkInterfacesInput{Filters: vpcFilter(vpcID)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("describe network interfaces: %w", err)
		}
		enis = append(enis, page.NetworkInterfaces...)
	}
	var inUse []string
	for _, eni := range enis {
		id := aws.ToString(eni.NetworkInterfaceId)
		if eni.Status != ec2types.NetworkInterfaceStatusAvailable {
			inUse = append(inUse, id)
			continue
		}
		c.log.Info("Deleting network interface %s", id)
		if _, err := c.ec2.DeleteNetworkInterface(ctx, &ec2.DeleteNetworkInterfaceInput{
			NetworkInterfaceId: aws.String(id),
		}); err != nil && !strings.Contains(err.Error(), "InvalidNetworkInterfaceID.NotFound") {
			return nil, fmt.Errorf("delete network interface %s: %w", id, err)
		}
	}
	slices.Sort(inUse)
	return inUse, nil
}

// deleteEKSInternetGateways detaches and deletes every internet gateway
// attached to the VPC, and also s.InternetGatewayID by ID, so a gateway
// whose attach failed is not orphaned. A gateway is detached only from this
// VPC and only if it is attached to it.
func (c *Cleaner) deleteEKSInternetGateways(ctx context.Context, s *v1alpha1.EKSStatus) error {
	var igws []ec2types.InternetGateway
	p := ec2.NewDescribeInternetGatewaysPaginator(c.ec2, &ec2.DescribeInternetGatewaysInput{
		Filters: []ec2types.Filter{{Name: aws.String("attachment.vpc-id"), Values: []string{s.VpcID}}},
	})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("describe internet gateways: %w", err)
		}
		igws = append(igws, page.InternetGateways...)
	}
	if id := s.InternetGatewayID; id != "" && !slices.ContainsFunc(igws, func(igw ec2types.InternetGateway) bool {
		return aws.ToString(igw.InternetGatewayId) == id
	}) {
		out, err := c.ec2.DescribeInternetGateways(ctx, &ec2.DescribeInternetGatewaysInput{InternetGatewayIds: []string{id}})
		switch {
		case err != nil && strings.Contains(err.Error(), "InvalidInternetGatewayID.NotFound"):
		case err != nil:
			return fmt.Errorf("describe internet gateway %s: %w", id, err)
		default:
			igws = append(igws, out.InternetGateways...)
		}
	}

	for _, igw := range igws {
		id := aws.ToString(igw.InternetGatewayId)
		if slices.ContainsFunc(igw.Attachments, func(a ec2types.InternetGatewayAttachment) bool {
			return aws.ToString(a.VpcId) == s.VpcID
		}) {
			c.log.Info("Detaching internet gateway %s from VPC %s", id, s.VpcID)
			if _, err := c.ec2.DetachInternetGateway(ctx, &ec2.DetachInternetGatewayInput{
				InternetGatewayId: aws.String(id), VpcId: aws.String(s.VpcID),
			}); err != nil && !strings.Contains(err.Error(), "Gateway.NotAttached") &&
				!strings.Contains(err.Error(), "InvalidInternetGatewayID.NotFound") {
				return fmt.Errorf("detach internet gateway %s: %w", id, err)
			}
		}
		c.log.Info("Deleting internet gateway %s", id)
		if _, err := c.ec2.DeleteInternetGateway(ctx, &ec2.DeleteInternetGatewayInput{
			InternetGatewayId: aws.String(id),
		}); err != nil && !strings.Contains(err.Error(), "InvalidInternetGatewayID.NotFound") {
			return fmt.Errorf("delete internet gateway %s: %w", id, err)
		}
	}
	return nil
}

// deleteEKSRouteTables disassociates every non-main route table in the VPC
// from its subnets, then deletes it. The main route table goes with the VPC.
func (c *Cleaner) deleteEKSRouteTables(ctx context.Context, vpcID string) error {
	var rts []ec2types.RouteTable
	p := ec2.NewDescribeRouteTablesPaginator(c.ec2, &ec2.DescribeRouteTablesInput{Filters: vpcFilter(vpcID)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("describe route tables: %w", err)
		}
		rts = append(rts, page.RouteTables...)
	}
	for _, rt := range rts {
		if slices.ContainsFunc(rt.Associations, func(a ec2types.RouteTableAssociation) bool { return aws.ToBool(a.Main) }) {
			continue
		}
		id := aws.ToString(rt.RouteTableId)
		// Collect the IDs before the first disassociation: the slice may
		// share its array with the client's state.
		var assocs []string
		for _, a := range rt.Associations {
			if assoc := aws.ToString(a.RouteTableAssociationId); assoc != "" {
				assocs = append(assocs, assoc)
			}
		}
		for _, assoc := range assocs {
			if _, err := c.ec2.DisassociateRouteTable(ctx, &ec2.DisassociateRouteTableInput{
				AssociationId: aws.String(assoc),
			}); err != nil && !strings.Contains(err.Error(), "InvalidAssociationID.NotFound") {
				return fmt.Errorf("disassociate route table %s (%s): %w", id, assoc, err)
			}
		}
		c.log.Info("Deleting route table %s", id)
		if _, err := c.ec2.DeleteRouteTable(ctx, &ec2.DeleteRouteTableInput{RouteTableId: aws.String(id)}); err != nil &&
			!strings.Contains(err.Error(), "InvalidRouteTableID.NotFound") {
			return fmt.Errorf("delete route table %s: %w", id, err)
		}
	}
	return nil
}

// leakCheck finds the resources of one kind that still exist.
type leakCheck struct {
	kind string
	find func(ctx context.Context, s *v1alpha1.EKSStatus) ([]string, error)
}

// VerifyEKSTeardown checks, one resource kind at a time, that nothing of the
// environment is left: each recorded ID is gone, and no load balancer is in
// the VPC and no volume carries the cluster's owned tag. Leaks are reported as
// "leak check failed: <kind> <id> still exists", joined with "; ", kinds in
// the order cluster, node group, role, load balancer, classic load balancer,
// volume, internet gateway, route table, subnet, vpc. A describe that fails
// with anything but NotFound fails the check as "leak check: <op>: <cause>".
func (c *Cleaner) VerifyEKSTeardown(ctx context.Context, s *v1alpha1.EKSStatus) error {
	checks := []leakCheck{
		{"cluster", c.leakedCluster},
		{"node group", c.leakedNodegroups},
		{"role", c.leakedRoles},
		{"load balancer", c.leakedLoadBalancers},
		{"classic load balancer", c.leakedClassicLoadBalancers},
		{"volume", c.leakedVolumes},
		{"internet gateway", c.leakedInternetGateway},
		{"route table", c.leakedRouteTable},
		{"subnet", c.leakedSubnets},
		{"vpc", c.leakedVPC},
	}
	var leaks []string
	for _, check := range checks {
		ids, err := check.find(ctx, s)
		if err != nil {
			return fmt.Errorf("leak check: %w", err)
		}
		for _, id := range ids {
			leaks = append(leaks, fmt.Sprintf("leak check failed: %s %s still exists", check.kind, id))
		}
	}
	if len(leaks) > 0 {
		return errors.New(strings.Join(leaks, "; "))
	}
	return nil
}

// stillExists turns the result of a describe of id into a leak: no error
// means id exists, a NotFound error means it is gone, and any other error
// fails the check with op.
func stillExists(id string, err error, notFound func(error) bool, op string) ([]string, error) {
	switch {
	case err == nil:
		return []string{id}, nil
	case notFound(err):
		return nil, nil
	default:
		return nil, fmt.Errorf("%s: %w", op, err)
	}
}

// ec2NotFound returns a NotFound check for an EC2 error code, matched by
// substring as everywhere in this package.
func ec2NotFound(code string) func(error) bool {
	return func(err error) bool { return strings.Contains(err.Error(), code) }
}

func (c *Cleaner) leakedCluster(ctx context.Context, s *v1alpha1.EKSStatus) ([]string, error) {
	if s.ClusterName == "" {
		return nil, nil
	}
	_, err := c.eks.DescribeCluster(ctx, &eks.DescribeClusterInput{Name: aws.String(s.ClusterName)})
	return stillExists(s.ClusterName, err, isEKSNotFound, "describe cluster "+s.ClusterName)
}

func (c *Cleaner) leakedNodegroups(ctx context.Context, s *v1alpha1.EKSStatus) ([]string, error) {
	if s.ClusterName == "" {
		return nil, nil
	}
	names, err := c.nodegroupNames(ctx, s)
	if err != nil {
		return nil, err
	}
	var leaked []string
	for _, ng := range names {
		_, err := c.eks.DescribeNodegroup(ctx, &eks.DescribeNodegroupInput{
			ClusterName: aws.String(s.ClusterName), NodegroupName: aws.String(ng),
		})
		ids, err := stillExists(ng, err, isEKSNotFound, "describe node group "+ng)
		if err != nil {
			return nil, err
		}
		leaked = append(leaked, ids...)
	}
	return leaked, nil
}

func (c *Cleaner) leakedRoles(ctx context.Context, s *v1alpha1.EKSStatus) ([]string, error) {
	var leaked []string
	for _, role := range []string{s.ClusterRoleName, s.NodeRoleName} {
		if role == "" {
			continue
		}
		_, err := c.iam.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(role)})
		ids, err := stillExists(role, err, isIAMNotFound, "get role "+role)
		if err != nil {
			return nil, err
		}
		leaked = append(leaked, ids...)
	}
	return leaked, nil
}

func (c *Cleaner) leakedLoadBalancers(ctx context.Context, s *v1alpha1.EKSStatus) ([]string, error) {
	if s.VpcID == "" {
		return nil, nil
	}
	arns, err := c.loadBalancersIn(ctx, s.VpcID)
	if err != nil {
		return nil, fmt.Errorf("describe load balancers: %w", err)
	}
	return arns, nil
}

func (c *Cleaner) leakedClassicLoadBalancers(ctx context.Context, s *v1alpha1.EKSStatus) ([]string, error) {
	if s.VpcID == "" {
		return nil, nil
	}
	names, err := c.classicLoadBalancersIn(ctx, s.VpcID)
	if err != nil {
		return nil, fmt.Errorf("describe classic load balancers: %w", err)
	}
	return names, nil
}

// leakedVolumes reports the cluster's owned volumes in any state but
// deleting or deleted.
func (c *Cleaner) leakedVolumes(ctx context.Context, s *v1alpha1.EKSStatus) ([]string, error) {
	if s.ClusterName == "" {
		return nil, nil
	}
	ids, err := c.ownedVolumes(ctx, s.ClusterName, ec2types.VolumeStateCreating, ec2types.VolumeStateAvailable,
		ec2types.VolumeStateInUse, ec2types.VolumeStateError)
	if err != nil {
		return nil, fmt.Errorf("describe volumes: %w", err)
	}
	return ids, nil
}

func (c *Cleaner) leakedInternetGateway(ctx context.Context, s *v1alpha1.EKSStatus) ([]string, error) {
	id := s.InternetGatewayID
	if id == "" {
		return nil, nil
	}
	_, err := c.ec2.DescribeInternetGateways(ctx, &ec2.DescribeInternetGatewaysInput{InternetGatewayIds: []string{id}})
	return stillExists(id, err, ec2NotFound("InvalidInternetGatewayID.NotFound"), "describe internet gateway "+id)
}

func (c *Cleaner) leakedRouteTable(ctx context.Context, s *v1alpha1.EKSStatus) ([]string, error) {
	id := s.RouteTableID
	if id == "" {
		return nil, nil
	}
	_, err := c.ec2.DescribeRouteTables(ctx, &ec2.DescribeRouteTablesInput{RouteTableIds: []string{id}})
	return stillExists(id, err, ec2NotFound("InvalidRouteTableID.NotFound"), "describe route table "+id)
}

func (c *Cleaner) leakedSubnets(ctx context.Context, s *v1alpha1.EKSStatus) ([]string, error) {
	var leaked []string
	for _, id := range s.SubnetIDs {
		_, err := c.ec2.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{SubnetIds: []string{id}})
		ids, err := stillExists(id, err, ec2NotFound("InvalidSubnetID.NotFound"), "describe subnet "+id)
		if err != nil {
			return nil, err
		}
		leaked = append(leaked, ids...)
	}
	return leaked, nil
}

func (c *Cleaner) leakedVPC(ctx context.Context, s *v1alpha1.EKSStatus) ([]string, error) {
	if s.VpcID == "" {
		return nil, nil
	}
	_, err := c.ec2.DescribeVpcs(ctx, &ec2.DescribeVpcsInput{VpcIds: []string{s.VpcID}})
	return stillExists(s.VpcID, err, ec2NotFound("InvalidVpcID.NotFound"), "describe vpc "+s.VpcID)
}

// isEKSNotFound reports whether err is the EKS ResourceNotFoundException.
// Every other error, AccessDenied included, means the resource may exist.
func isEKSNotFound(err error) bool {
	var notFound *ekstypes.ResourceNotFoundException
	return errors.As(err, &notFound)
}

// isAccessDenied reports whether err is an AWS API error whose code says the
// caller may not make the call: AccessDeniedException, as EKS returns it, or
// AccessDenied, as IAM does. It compares the exact error code, never the
// message.
func isAccessDenied(err error) bool {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.ErrorCode() {
	case "AccessDeniedException", "AccessDenied":
		return true
	}
	return false
}

// isIAMNotFound reports whether err is the IAM NoSuchEntityException.
func isIAMNotFound(err error) bool {
	var notFound *iamtypes.NoSuchEntityException
	return errors.As(err, &notFound)
}
