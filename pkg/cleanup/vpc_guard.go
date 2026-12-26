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
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancing"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/smithy-go"

	internalaws "github.com/NVIDIA/holodeck/internal/aws"
)

// unverifiedError is a write the scope refused: its target is not one the
// cleanup verified before its first write.
type unverifiedError struct{ msg string }

func (e *unverifiedError) Error() string { return e.msg }

func notVerified(s *vpcScope, kind, id string) error {
	return &unverifiedError{msg: fmt.Sprintf("%s %s was not verified as part of vpc %s", kind, id, s.vpc)}
}

// isUnverified reports whether err is a write the scope refused.
func isUnverified(err error) bool {
	var unverified *unverifiedError
	return errors.As(err, &unverified)
}

// stopsCleanup reports whether err ends a VPC cleanup at the write that
// returned it, where other write errors are only logged: a write the scope
// refused, or one AWS denied. The cleanup then stops with what it did so
// far, and a later run resumes from what is left. A denied revoke of
// security group rules does not end it (deleteSecurityGroups).
func stopsCleanup(err error) bool {
	if isUnverified(err) || isAccessDenied(err) {
		return true
	}
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "UnauthorizedOperation"
}

// scoped returns a copy of c whose clients refuse every write the cleanup
// of s's VPC makes to a resource s did not verify.
func (c *Cleaner) scoped(s *vpcScope) *Cleaner {
	g := *c
	g.scope = s
	g.ec2 = scopedEC2{EC2Client: c.ec2, s: s}
	g.elbv2 = scopedELBv2{ELBv2Client: c.elbv2, s: s}
	g.elb = scopedELB{ELBClient: c.elb, s: s}
	g.eks = scopedEKS{EKSClient: c.eks, s: s}
	g.iam = scopedIAM{IAMClient: c.iam, s: s}
	return &g
}

func allow(s *vpcScope, set map[string]bool, kind, id string) error {
	if !set[id] {
		return notVerified(s, kind, id)
	}
	return nil
}

// scopedEC2 checks each EC2 write of a VPC cleanup against its scope.
type scopedEC2 struct {
	internalaws.EC2Client
	s *vpcScope
}

func (c scopedEC2) TerminateInstances(ctx context.Context, in *ec2.TerminateInstancesInput,
	opts ...func(*ec2.Options)) (*ec2.TerminateInstancesOutput, error) {
	for _, id := range in.InstanceIds {
		if err := allow(c.s, c.s.instances, "instance", id); err != nil {
			return nil, err
		}
	}
	return c.EC2Client.TerminateInstances(ctx, in, opts...)
}

// checkInterface describes network interface id and returns an error
// unless it is in the scope's VPC and account. A describe error is
// returned as it is, so a NotFound still reads as gone.
func (c scopedEC2) checkInterface(ctx context.Context, id string) error {
	out, err := c.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{NetworkInterfaceIds: []string{id}})
	if err != nil {
		return err
	}
	if len(out.NetworkInterfaces) != 1 || aws.ToString(out.NetworkInterfaces[0].NetworkInterfaceId) != id {
		return &unverifiedError{msg: fmt.Sprintf("network interface %s: %d interfaces described", id, len(out.NetworkInterfaces))}
	}
	eni := out.NetworkInterfaces[0]
	switch {
	case aws.ToString(eni.OwnerId) != c.s.account:
		return &unverifiedError{msg: fmt.Sprintf("network interface %s: owner account is %q, not %q", id, aws.ToString(eni.OwnerId), c.s.account)}
	case aws.ToString(eni.VpcId) != c.s.vpc:
		return &unverifiedError{msg: fmt.Sprintf("network interface %s: vpc is %q, not %q", id, aws.ToString(eni.VpcId), c.s.vpc)}
	case !c.s.subnets[aws.ToString(eni.SubnetId)]:
		return &unverifiedError{msg: fmt.Sprintf("network interface %s: subnet %q was not verified as part of vpc %s", id, aws.ToString(eni.SubnetId), c.s.vpc)}
	}
	return nil
}

func (c scopedEC2) ModifyNetworkInterfaceAttribute(ctx context.Context, in *ec2.ModifyNetworkInterfaceAttributeInput,
	opts ...func(*ec2.Options)) (*ec2.ModifyNetworkInterfaceAttributeOutput, error) {
	if err := c.checkInterface(ctx, aws.ToString(in.NetworkInterfaceId)); err != nil {
		return nil, err
	}
	for _, g := range in.Groups {
		if g != c.s.defaultGroup && !c.s.groups[g] {
			return nil, notVerified(c.s, "security group", g)
		}
	}
	return c.EC2Client.ModifyNetworkInterfaceAttribute(ctx, in, opts...)
}

func (c scopedEC2) DeleteNetworkInterface(ctx context.Context, in *ec2.DeleteNetworkInterfaceInput,
	opts ...func(*ec2.Options)) (*ec2.DeleteNetworkInterfaceOutput, error) {
	if err := c.checkInterface(ctx, aws.ToString(in.NetworkInterfaceId)); err != nil {
		return nil, err
	}
	return c.EC2Client.DeleteNetworkInterface(ctx, in, opts...)
}

func (c scopedEC2) RevokeSecurityGroupIngress(ctx context.Context, in *ec2.RevokeSecurityGroupIngressInput,
	opts ...func(*ec2.Options)) (*ec2.RevokeSecurityGroupIngressOutput, error) {
	if err := allow(c.s, c.s.groups, "security group", aws.ToString(in.GroupId)); err != nil {
		return nil, err
	}
	return c.EC2Client.RevokeSecurityGroupIngress(ctx, in, opts...)
}

func (c scopedEC2) RevokeSecurityGroupEgress(ctx context.Context, in *ec2.RevokeSecurityGroupEgressInput,
	opts ...func(*ec2.Options)) (*ec2.RevokeSecurityGroupEgressOutput, error) {
	if err := allow(c.s, c.s.groups, "security group", aws.ToString(in.GroupId)); err != nil {
		return nil, err
	}
	return c.EC2Client.RevokeSecurityGroupEgress(ctx, in, opts...)
}

func (c scopedEC2) DeleteSecurityGroup(ctx context.Context, in *ec2.DeleteSecurityGroupInput,
	opts ...func(*ec2.Options)) (*ec2.DeleteSecurityGroupOutput, error) {
	if err := allow(c.s, c.s.groups, "security group", aws.ToString(in.GroupId)); err != nil {
		return nil, err
	}
	return c.EC2Client.DeleteSecurityGroup(ctx, in, opts...)
}

func (c scopedEC2) DeleteSubnet(ctx context.Context, in *ec2.DeleteSubnetInput,
	opts ...func(*ec2.Options)) (*ec2.DeleteSubnetOutput, error) {
	if err := allow(c.s, c.s.subnets, "subnet", aws.ToString(in.SubnetId)); err != nil {
		return nil, err
	}
	return c.EC2Client.DeleteSubnet(ctx, in, opts...)
}

func (c scopedEC2) ReplaceRouteTableAssociation(ctx context.Context, in *ec2.ReplaceRouteTableAssociationInput,
	opts ...func(*ec2.Options)) (*ec2.ReplaceRouteTableAssociationOutput, error) {
	if err := allow(c.s, c.s.associations, "route table association", aws.ToString(in.AssociationId)); err != nil {
		return nil, err
	}
	if rt := aws.ToString(in.RouteTableId); rt == "" || rt != c.s.mainRouteTable {
		return nil, notVerified(c.s, "main route table", rt)
	}
	return c.EC2Client.ReplaceRouteTableAssociation(ctx, in, opts...)
}

func (c scopedEC2) DisassociateRouteTable(ctx context.Context, in *ec2.DisassociateRouteTableInput,
	opts ...func(*ec2.Options)) (*ec2.DisassociateRouteTableOutput, error) {
	if err := allow(c.s, c.s.associations, "route table association", aws.ToString(in.AssociationId)); err != nil {
		return nil, err
	}
	return c.EC2Client.DisassociateRouteTable(ctx, in, opts...)
}

func (c scopedEC2) DeleteRouteTable(ctx context.Context, in *ec2.DeleteRouteTableInput,
	opts ...func(*ec2.Options)) (*ec2.DeleteRouteTableOutput, error) {
	if err := allow(c.s, c.s.routeTables, "route table", aws.ToString(in.RouteTableId)); err != nil {
		return nil, err
	}
	return c.EC2Client.DeleteRouteTable(ctx, in, opts...)
}

func (c scopedEC2) DetachInternetGateway(ctx context.Context, in *ec2.DetachInternetGatewayInput,
	opts ...func(*ec2.Options)) (*ec2.DetachInternetGatewayOutput, error) {
	if err := allow(c.s, c.s.gateways, "internet gateway", aws.ToString(in.InternetGatewayId)); err != nil {
		return nil, err
	}
	if v := aws.ToString(in.VpcId); v != c.s.vpc {
		return nil, notVerified(c.s, "vpc", v)
	}
	return c.EC2Client.DetachInternetGateway(ctx, in, opts...)
}

func (c scopedEC2) DeleteInternetGateway(ctx context.Context, in *ec2.DeleteInternetGatewayInput,
	opts ...func(*ec2.Options)) (*ec2.DeleteInternetGatewayOutput, error) {
	if err := allow(c.s, c.s.gateways, "internet gateway", aws.ToString(in.InternetGatewayId)); err != nil {
		return nil, err
	}
	return c.EC2Client.DeleteInternetGateway(ctx, in, opts...)
}

func (c scopedEC2) DeleteVpc(ctx context.Context, in *ec2.DeleteVpcInput,
	opts ...func(*ec2.Options)) (*ec2.DeleteVpcOutput, error) {
	if v := aws.ToString(in.VpcId); v != c.s.vpc {
		return nil, notVerified(c.s, "vpc", v)
	}
	return c.EC2Client.DeleteVpc(ctx, in, opts...)
}

// DeleteVolume deletes only an available volume in the scope's region that
// one of its verified clusters owns. A describe error is returned as it is,
// so a NotFound still reads as gone.
func (c scopedEC2) DeleteVolume(ctx context.Context, in *ec2.DeleteVolumeInput,
	opts ...func(*ec2.Options)) (*ec2.DeleteVolumeOutput, error) {
	id := aws.ToString(in.VolumeId)
	out, err := c.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{VolumeIds: []string{id}})
	if err != nil {
		return nil, err
	}
	if len(out.Volumes) != 1 || aws.ToString(out.Volumes[0].VolumeId) != id {
		return nil, notVerified(c.s, "volume", id)
	}
	v := out.Volumes[0]
	owned := false
	for _, t := range v.Tags {
		k := aws.ToString(t.Key)
		if strings.HasPrefix(k, clusterTagPrefix) && aws.ToString(t.Value) == "owned" &&
			c.s.eksClusters[strings.TrimPrefix(k, clusterTagPrefix)] {
			owned = true
		}
	}
	if az := aws.ToString(v.AvailabilityZone); !owned || (az != "" && !strings.HasPrefix(az, c.s.region)) {
		return nil, notVerified(c.s, "volume", id)
	}
	return c.EC2Client.DeleteVolume(ctx, in, opts...)
}

// scopedELBv2 checks each ELBv2 write of a VPC cleanup against its scope.
type scopedELBv2 struct {
	internalaws.ELBv2Client
	s *vpcScope
}

func (c scopedELBv2) DeleteLoadBalancer(ctx context.Context, in *elasticloadbalancingv2.DeleteLoadBalancerInput,
	opts ...func(*elasticloadbalancingv2.Options)) (*elasticloadbalancingv2.DeleteLoadBalancerOutput, error) {
	if err := allow(c.s, c.s.loadBalancers, "load balancer", aws.ToString(in.LoadBalancerArn)); err != nil {
		return nil, err
	}
	return c.ELBv2Client.DeleteLoadBalancer(ctx, in, opts...)
}

func (c scopedELBv2) DeleteListener(ctx context.Context, in *elasticloadbalancingv2.DeleteListenerInput,
	opts ...func(*elasticloadbalancingv2.Options)) (*elasticloadbalancingv2.DeleteListenerOutput, error) {
	if err := allow(c.s, c.s.listeners, "listener", aws.ToString(in.ListenerArn)); err != nil {
		return nil, err
	}
	return c.ELBv2Client.DeleteListener(ctx, in, opts...)
}

func (c scopedELBv2) DeleteTargetGroup(ctx context.Context, in *elasticloadbalancingv2.DeleteTargetGroupInput,
	opts ...func(*elasticloadbalancingv2.Options)) (*elasticloadbalancingv2.DeleteTargetGroupOutput, error) {
	if err := allow(c.s, c.s.targetGroups, "target group", aws.ToString(in.TargetGroupArn)); err != nil {
		return nil, err
	}
	return c.ELBv2Client.DeleteTargetGroup(ctx, in, opts...)
}

// scopedELB checks each Classic ELB write of a VPC cleanup against its
// scope.
type scopedELB struct {
	internalaws.ELBClient
	s *vpcScope
}

func (c scopedELB) DeleteLoadBalancer(ctx context.Context, in *elasticloadbalancing.DeleteLoadBalancerInput,
	opts ...func(*elasticloadbalancing.Options)) (*elasticloadbalancing.DeleteLoadBalancerOutput, error) {
	if err := allow(c.s, c.s.classicLoadBalancers, "classic load balancer", aws.ToString(in.LoadBalancerName)); err != nil {
		return nil, err
	}
	return c.ELBClient.DeleteLoadBalancer(ctx, in, opts...)
}

// scopedEKS checks each EKS write of a VPC cleanup against its scope.
type scopedEKS struct {
	internalaws.EKSClient
	s *vpcScope
}

func (c scopedEKS) DeleteCluster(ctx context.Context, in *eks.DeleteClusterInput,
	opts ...func(*eks.Options)) (*eks.DeleteClusterOutput, error) {
	if err := allow(c.s, c.s.eksClusters, "eks cluster", aws.ToString(in.Name)); err != nil {
		return nil, err
	}
	return c.EKSClient.DeleteCluster(ctx, in, opts...)
}

func (c scopedEKS) DeleteNodegroup(ctx context.Context, in *eks.DeleteNodegroupInput,
	opts ...func(*eks.Options)) (*eks.DeleteNodegroupOutput, error) {
	id := aws.ToString(in.ClusterName) + "/" + aws.ToString(in.NodegroupName)
	if err := allow(c.s, c.s.nodegroups, "node group", id); err != nil {
		return nil, err
	}
	return c.EKSClient.DeleteNodegroup(ctx, in, opts...)
}

// scopedIAM checks each IAM write of a VPC cleanup against its scope.
type scopedIAM struct {
	internalaws.IAMClient
	s *vpcScope
}

func (c scopedIAM) DetachRolePolicy(ctx context.Context, in *iam.DetachRolePolicyInput,
	opts ...func(*iam.Options)) (*iam.DetachRolePolicyOutput, error) {
	if err := allow(c.s, c.s.roles, "iam role", aws.ToString(in.RoleName)); err != nil {
		return nil, err
	}
	return c.IAMClient.DetachRolePolicy(ctx, in, opts...)
}

func (c scopedIAM) DeleteRole(ctx context.Context, in *iam.DeleteRoleInput,
	opts ...func(*iam.Options)) (*iam.DeleteRoleOutput, error) {
	if err := allow(c.s, c.s.roles, "iam role", aws.ToString(in.RoleName)); err != nil {
		return nil, err
	}
	return c.IAMClient.DeleteRole(ctx, in, opts...)
}
