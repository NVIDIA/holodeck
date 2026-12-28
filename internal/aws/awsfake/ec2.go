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
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	elbv2types "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	internalaws "github.com/NVIDIA/holodeck/internal/aws"
)

// FakeEC2 is a stateful in-memory implementation of internalaws.EC2Client.
type FakeEC2 struct {
	store *Store
}

var _ internalaws.EC2Client = (*FakeEC2)(nil)

// EC2Error wraps apiErr in the operation and HTTP response errors that
// ec2.Client returns for a request EC2 answers with status 400.
func EC2Error(operation string, apiErr smithy.APIError) error {
	return &smithy.OperationError{
		ServiceID:     ec2.ServiceID,
		OperationName: operation,
		Err: &awshttp.ResponseError{
			ResponseError: &smithyhttp.ResponseError{
				Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusBadRequest}},
				Err:      apiErr,
			},
			RequestID: "fake-request-id",
		},
	}
}

// ---- VPC ----

func (f *FakeEC2) CreateVpc(ctx context.Context, params *ec2.CreateVpcInput, optFns ...func(*ec2.Options)) (*ec2.CreateVpcOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("CreateVpc", params)
	if err := f.store.failure("CreateVpc"); err != nil {
		return nil, err
	}
	id := f.store.nextID("vpc")
	v := ec2types.Vpc{
		VpcId:     aws.String(id),
		CidrBlock: params.CidrBlock,
		State:     ec2types.VpcStateAvailable,
		Tags:      tagsFromSpecs(params.TagSpecifications),
	}
	f.store.Vpcs[id] = &v
	return &ec2.CreateVpcOutput{Vpc: &v}, nil
}

func (f *FakeEC2) ModifyVpcAttribute(ctx context.Context, params *ec2.ModifyVpcAttributeInput, optFns ...func(*ec2.Options)) (*ec2.ModifyVpcAttributeOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("ModifyVpcAttribute", params)
	if err := f.store.failure("ModifyVpcAttribute"); err != nil {
		return nil, err
	}
	return &ec2.ModifyVpcAttributeOutput{}, nil
}

func (f *FakeEC2) DeleteVpc(ctx context.Context, params *ec2.DeleteVpcInput, optFns ...func(*ec2.Options)) (*ec2.DeleteVpcOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DeleteVpc", params)
	if err := f.store.failure("DeleteVpc"); err != nil {
		return nil, err
	}
	id := aws.ToString(params.VpcId)
	if _, ok := f.store.Vpcs[id]; !ok {
		return nil, notFound("InvalidVpcID.NotFound", id)
	}
	if f.store.strictSecurityGroups {
		for _, sg := range f.store.SecurityGroups {
			if aws.ToString(sg.VpcId) == id && aws.ToString(sg.GroupName) != "default" {
				return nil, fmt.Errorf("DependencyViolation: The vpc '%s' has dependencies and cannot be deleted", id)
			}
		}
	}
	delete(f.store.Vpcs, id)
	return &ec2.DeleteVpcOutput{}, nil
}

func (f *FakeEC2) DescribeVpcs(ctx context.Context, params *ec2.DescribeVpcsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeVpcsOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DescribeVpcs", params)
	if err := f.store.failure("DescribeVpcs"); err != nil {
		return nil, err
	}
	var out []ec2types.Vpc
	if len(params.VpcIds) > 0 {
		for _, id := range params.VpcIds {
			v, ok := f.store.Vpcs[id]
			if !ok {
				return nil, notFound("InvalidVpcID.NotFound", id)
			}
			out = append(out, *v)
		}
	} else {
		for _, v := range f.store.Vpcs {
			out = append(out, *v)
		}
	}
	for i := range out {
		out[i].OwnerId = f.store.ownerOf(out[i].OwnerId)
	}
	return &ec2.DescribeVpcsOutput{Vpcs: out}, nil
}

// ---- Subnet ----

func (f *FakeEC2) CreateSubnet(ctx context.Context, params *ec2.CreateSubnetInput, optFns ...func(*ec2.Options)) (*ec2.CreateSubnetOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("CreateSubnet", params)
	if err := f.store.failure("CreateSubnet"); err != nil {
		return nil, err
	}
	id := f.store.nextID("subnet")
	sn := ec2types.Subnet{
		SubnetId:         aws.String(id),
		VpcId:            params.VpcId,
		CidrBlock:        params.CidrBlock,
		AvailabilityZone: params.AvailabilityZone,
		State:            ec2types.SubnetStateAvailable,
		Tags:             tagsFromSpecs(params.TagSpecifications),
	}
	f.store.Subnets[id] = &sn
	return &ec2.CreateSubnetOutput{Subnet: &sn}, nil
}

func (f *FakeEC2) DeleteSubnet(ctx context.Context, params *ec2.DeleteSubnetInput, optFns ...func(*ec2.Options)) (*ec2.DeleteSubnetOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DeleteSubnet", params)
	if err := f.store.failure("DeleteSubnet"); err != nil {
		return nil, err
	}
	id := aws.ToString(params.SubnetId)
	if _, ok := f.store.Subnets[id]; !ok {
		return nil, notFound("InvalidSubnetID.NotFound", id)
	}
	if f.store.strictLoadBalancers {
		for _, lb := range f.store.LoadBalancers {
			if slices.ContainsFunc(lb.AvailabilityZones, func(az elbv2types.AvailabilityZone) bool {
				return aws.ToString(az.SubnetId) == id
			}) {
				return nil, fmt.Errorf("DependencyViolation: The subnet '%s' has dependencies and cannot be deleted", id)
			}
		}
	}
	delete(f.store.Subnets, id)
	// A deleted subnet takes its route-table associations with it, so a
	// route table associated only with deleted subnets can be deleted.
	for _, rt := range f.store.RouteTables {
		rt.Associations = slices.DeleteFunc(rt.Associations, func(a ec2types.RouteTableAssociation) bool {
			return aws.ToString(a.SubnetId) == id
		})
	}
	return &ec2.DeleteSubnetOutput{}, nil
}

func (f *FakeEC2) DescribeSubnets(ctx context.Context, params *ec2.DescribeSubnetsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeSubnetsOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DescribeSubnets", params)
	if err := f.store.failure("DescribeSubnets"); err != nil {
		return nil, err
	}
	var out []ec2types.Subnet
	switch {
	case len(params.SubnetIds) > 0:
		for _, id := range params.SubnetIds {
			sn, ok := f.store.Subnets[id]
			if !ok {
				return nil, notFound("InvalidSubnetID.NotFound", id)
			}
			out = append(out, *sn)
		}
	case len(params.Filters) > 0:
		vpcID := filterValue(params.Filters, "vpc-id")
		for _, sn := range f.store.Subnets {
			if vpcID == "" || aws.ToString(sn.VpcId) == vpcID {
				out = append(out, *sn)
			}
		}
	default:
		for _, sn := range f.store.Subnets {
			out = append(out, *sn)
		}
	}
	for i := range out {
		out[i].OwnerId = f.store.ownerOf(out[i].OwnerId)
	}
	return &ec2.DescribeSubnetsOutput{Subnets: out}, nil
}

// ---- Internet Gateway ----

func (f *FakeEC2) CreateInternetGateway(ctx context.Context, params *ec2.CreateInternetGatewayInput, optFns ...func(*ec2.Options)) (*ec2.CreateInternetGatewayOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("CreateInternetGateway", params)
	if err := f.store.failure("CreateInternetGateway"); err != nil {
		return nil, err
	}
	id := f.store.nextID("igw")
	igw := ec2types.InternetGateway{
		InternetGatewayId: aws.String(id),
		Tags:              tagsFromSpecs(params.TagSpecifications),
	}
	f.store.InternetGateways[id] = &igw
	return &ec2.CreateInternetGatewayOutput{InternetGateway: &igw}, nil
}

func (f *FakeEC2) AttachInternetGateway(ctx context.Context, params *ec2.AttachInternetGatewayInput, optFns ...func(*ec2.Options)) (*ec2.AttachInternetGatewayOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("AttachInternetGateway", params)
	if err := f.store.failure("AttachInternetGateway"); err != nil {
		return nil, err
	}
	id := aws.ToString(params.InternetGatewayId)
	if igw, ok := f.store.InternetGateways[id]; ok {
		igw.Attachments = append(igw.Attachments, ec2types.InternetGatewayAttachment{
			State: ec2types.AttachmentStatusAttached,
			VpcId: params.VpcId,
		})
	}
	return &ec2.AttachInternetGatewayOutput{}, nil
}

func (f *FakeEC2) DetachInternetGateway(ctx context.Context, params *ec2.DetachInternetGatewayInput, optFns ...func(*ec2.Options)) (*ec2.DetachInternetGatewayOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DetachInternetGateway", params)
	if err := f.store.failure("DetachInternetGateway"); err != nil {
		return nil, err
	}
	id := aws.ToString(params.InternetGatewayId)
	igw, ok := f.store.InternetGateways[id]
	if !ok {
		return nil, notFound("InvalidInternetGatewayID.NotFound", id)
	}
	if len(igw.Attachments) == 0 {
		return nil, notFound("Gateway.NotAttached", id)
	}
	igw.Attachments = nil
	return &ec2.DetachInternetGatewayOutput{}, nil
}

func (f *FakeEC2) DeleteInternetGateway(ctx context.Context, params *ec2.DeleteInternetGatewayInput, optFns ...func(*ec2.Options)) (*ec2.DeleteInternetGatewayOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DeleteInternetGateway", params)
	if err := f.store.failure("DeleteInternetGateway"); err != nil {
		return nil, err
	}
	id := aws.ToString(params.InternetGatewayId)
	if _, ok := f.store.InternetGateways[id]; !ok {
		return nil, notFound("InvalidInternetGatewayID.NotFound", id)
	}
	delete(f.store.InternetGateways, id)
	return &ec2.DeleteInternetGatewayOutput{}, nil
}

func (f *FakeEC2) DescribeInternetGateways(ctx context.Context, params *ec2.DescribeInternetGatewaysInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInternetGatewaysOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DescribeInternetGateways", params)
	if err := f.store.failure("DescribeInternetGateways"); err != nil {
		return nil, err
	}
	var out []ec2types.InternetGateway
	if len(params.InternetGatewayIds) > 0 {
		for _, id := range params.InternetGatewayIds {
			igw, ok := f.store.InternetGateways[id]
			if !ok {
				return nil, notFound("InvalidInternetGatewayID.NotFound", id)
			}
			out = append(out, *igw)
		}
	} else {
		// Honour only the "attachment.vpc-id" filter.
		vpcID := filterValue(params.Filters, "attachment.vpc-id")
		for _, igw := range f.store.InternetGateways {
			if vpcID == "" || slices.ContainsFunc(igw.Attachments, func(a ec2types.InternetGatewayAttachment) bool {
				return aws.ToString(a.VpcId) == vpcID
			}) {
				out = append(out, *igw)
			}
		}
	}
	for i := range out {
		out[i].OwnerId = f.store.ownerOf(out[i].OwnerId)
	}
	return &ec2.DescribeInternetGatewaysOutput{InternetGateways: out}, nil
}

// ---- Route Table ----

func (f *FakeEC2) CreateRouteTable(ctx context.Context, params *ec2.CreateRouteTableInput, optFns ...func(*ec2.Options)) (*ec2.CreateRouteTableOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("CreateRouteTable", params)
	if err := f.store.failure("CreateRouteTable"); err != nil {
		return nil, err
	}
	id := f.store.nextID("rtb")
	rt := ec2types.RouteTable{
		RouteTableId: aws.String(id),
		VpcId:        params.VpcId,
		Tags:         tagsFromSpecs(params.TagSpecifications),
	}
	f.store.RouteTables[id] = &rt
	return &ec2.CreateRouteTableOutput{RouteTable: &rt}, nil
}

func (f *FakeEC2) AssociateRouteTable(ctx context.Context, params *ec2.AssociateRouteTableInput, optFns ...func(*ec2.Options)) (*ec2.AssociateRouteTableOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("AssociateRouteTable", params)
	if err := f.store.failure("AssociateRouteTable"); err != nil {
		return nil, err
	}
	assocID := f.store.nextID("rtbassoc")
	if rt, ok := f.store.RouteTables[aws.ToString(params.RouteTableId)]; ok {
		rt.Associations = append(rt.Associations, ec2types.RouteTableAssociation{
			RouteTableAssociationId: aws.String(assocID),
			RouteTableId:            params.RouteTableId,
			SubnetId:                params.SubnetId,
			Main:                    aws.Bool(false),
		})
	}
	return &ec2.AssociateRouteTableOutput{AssociationId: aws.String(assocID)}, nil
}

func (f *FakeEC2) CreateRoute(ctx context.Context, params *ec2.CreateRouteInput, optFns ...func(*ec2.Options)) (*ec2.CreateRouteOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("CreateRoute", params)
	if err := f.store.failure("CreateRoute"); err != nil {
		return nil, err
	}
	return &ec2.CreateRouteOutput{Return: aws.Bool(true)}, nil
}

func (f *FakeEC2) DeleteRouteTable(ctx context.Context, params *ec2.DeleteRouteTableInput, optFns ...func(*ec2.Options)) (*ec2.DeleteRouteTableOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DeleteRouteTable", params)
	if err := f.store.failure("DeleteRouteTable"); err != nil {
		return nil, err
	}
	id := aws.ToString(params.RouteTableId)
	rt, ok := f.store.RouteTables[id]
	if !ok {
		return nil, notFound("InvalidRouteTableID.NotFound", id)
	}
	if f.store.strictDependencies && slices.ContainsFunc(rt.Associations, func(a ec2types.RouteTableAssociation) bool {
		return !aws.ToBool(a.Main)
	}) {
		return nil, fmt.Errorf("DependencyViolation: route table %s has associations", id)
	}
	delete(f.store.RouteTables, id)
	return &ec2.DeleteRouteTableOutput{}, nil
}

// DisassociateRouteTable removes the association from its route table.
func (f *FakeEC2) DisassociateRouteTable(ctx context.Context, params *ec2.DisassociateRouteTableInput, optFns ...func(*ec2.Options)) (*ec2.DisassociateRouteTableOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DisassociateRouteTable", params)
	if err := f.store.failure("DisassociateRouteTable"); err != nil {
		return nil, err
	}
	id := aws.ToString(params.AssociationId)
	for _, rt := range f.store.RouteTables {
		i := slices.IndexFunc(rt.Associations, func(a ec2types.RouteTableAssociation) bool {
			return aws.ToString(a.RouteTableAssociationId) == id
		})
		if i >= 0 {
			rt.Associations = slices.Delete(rt.Associations, i, i+1)
			return &ec2.DisassociateRouteTableOutput{}, nil
		}
	}
	return nil, notFound("InvalidAssociationID.NotFound", id)
}

func (f *FakeEC2) DescribeRouteTables(ctx context.Context, params *ec2.DescribeRouteTablesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeRouteTablesOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DescribeRouteTables", params)
	if err := f.store.failure("DescribeRouteTables"); err != nil {
		return nil, err
	}
	var out []ec2types.RouteTable
	if len(params.RouteTableIds) > 0 {
		for _, id := range params.RouteTableIds {
			rt, ok := f.store.RouteTables[id]
			if !ok {
				return nil, notFound("InvalidRouteTableID.NotFound", id)
			}
			out = append(out, *rt)
		}
	} else {
		// Honour only the "vpc-id" filter.
		vpcID := filterValue(params.Filters, "vpc-id")
		for _, rt := range f.store.RouteTables {
			if vpcID == "" || aws.ToString(rt.VpcId) == vpcID {
				out = append(out, *rt)
			}
		}
	}
	for i := range out {
		out[i].OwnerId = f.store.ownerOf(out[i].OwnerId)
	}
	return &ec2.DescribeRouteTablesOutput{RouteTables: out}, nil
}

func (f *FakeEC2) ReplaceRouteTableAssociation(ctx context.Context, params *ec2.ReplaceRouteTableAssociationInput, optFns ...func(*ec2.Options)) (*ec2.ReplaceRouteTableAssociationOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("ReplaceRouteTableAssociation", params)
	if err := f.store.failure("ReplaceRouteTableAssociation"); err != nil {
		return nil, err
	}
	return &ec2.ReplaceRouteTableAssociationOutput{NewAssociationId: aws.String(f.store.nextID("rtbassoc"))}, nil
}

// ---- Security Group ----

func (f *FakeEC2) CreateSecurityGroup(ctx context.Context, params *ec2.CreateSecurityGroupInput, optFns ...func(*ec2.Options)) (*ec2.CreateSecurityGroupOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("CreateSecurityGroup", params)
	if err := f.store.failure("CreateSecurityGroup"); err != nil {
		return nil, err
	}
	id := f.store.nextID("sg")
	sg := ec2types.SecurityGroup{
		GroupId:     aws.String(id),
		GroupName:   params.GroupName,
		Description: params.Description,
		VpcId:       params.VpcId,
		Tags:        tagsFromSpecs(params.TagSpecifications),
	}
	f.store.SecurityGroups[id] = &sg
	return &ec2.CreateSecurityGroupOutput{GroupId: aws.String(id)}, nil
}

func (f *FakeEC2) AuthorizeSecurityGroupIngress(ctx context.Context, params *ec2.AuthorizeSecurityGroupIngressInput, optFns ...func(*ec2.Options)) (*ec2.AuthorizeSecurityGroupIngressOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("AuthorizeSecurityGroupIngress", params)
	if err := f.store.failure("AuthorizeSecurityGroupIngress"); err != nil {
		return nil, err
	}
	id := aws.ToString(params.GroupId)
	if sg, ok := f.store.SecurityGroups[id]; ok {
		sg.IpPermissions = append(sg.IpPermissions, params.IpPermissions...)
	}
	return &ec2.AuthorizeSecurityGroupIngressOutput{Return: aws.Bool(true)}, nil
}

func (f *FakeEC2) DeleteSecurityGroup(ctx context.Context, params *ec2.DeleteSecurityGroupInput, optFns ...func(*ec2.Options)) (*ec2.DeleteSecurityGroupOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DeleteSecurityGroup", params)
	if err := f.store.failure("DeleteSecurityGroup"); err != nil {
		return nil, err
	}
	id := aws.ToString(params.GroupId)
	if _, ok := f.store.SecurityGroups[id]; !ok {
		return nil, notFound("InvalidGroup.NotFound", id)
	}
	if f.store.strictSecurityGroups {
		for other, sg := range f.store.SecurityGroups {
			if other != id && (namesGroup(sg.IpPermissions, id) || namesGroup(sg.IpPermissionsEgress, id)) {
				return nil, fmt.Errorf("DependencyViolation: resource %s has a dependent object", id)
			}
		}
		for _, eni := range f.store.NetworkInterfaces {
			if slices.ContainsFunc(eni.Groups, func(g ec2types.GroupIdentifier) bool { return aws.ToString(g.GroupId) == id }) {
				return nil, fmt.Errorf("DependencyViolation: resource %s has a dependent object", id)
			}
		}
	}
	delete(f.store.SecurityGroups, id)
	return &ec2.DeleteSecurityGroupOutput{}, nil
}

// namesGroup reports whether one of perms names security group id.
func namesGroup(perms []ec2types.IpPermission, id string) bool {
	return slices.ContainsFunc(perms, func(p ec2types.IpPermission) bool {
		return slices.ContainsFunc(p.UserIdGroupPairs, func(g ec2types.UserIdGroupPair) bool {
			return aws.ToString(g.GroupId) == id
		})
	})
}

func (f *FakeEC2) DescribeSecurityGroups(ctx context.Context, params *ec2.DescribeSecurityGroupsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeSecurityGroupsOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DescribeSecurityGroups", params)
	if err := f.store.failure("DescribeSecurityGroups"); err != nil {
		return nil, err
	}
	var out []ec2types.SecurityGroup
	switch {
	case len(params.GroupIds) > 0:
		for _, id := range params.GroupIds {
			sg, ok := f.store.SecurityGroups[id]
			if !ok {
				return nil, notFound("InvalidGroup.NotFound", id)
			}
			out = append(out, *sg)
		}
	case len(params.Filters) > 0:
		vpcID := filterValue(params.Filters, "vpc-id")
		for _, sg := range f.store.SecurityGroups {
			if vpcID == "" || aws.ToString(sg.VpcId) == vpcID {
				out = append(out, *sg)
			}
		}
	default:
		for _, sg := range f.store.SecurityGroups {
			out = append(out, *sg)
		}
	}
	for i := range out {
		out[i].OwnerId = f.store.ownerOf(out[i].OwnerId)
	}
	return &ec2.DescribeSecurityGroupsOutput{SecurityGroups: out}, nil
}

// withoutRules returns perms without the sources and destinations that
// revoked names for the same protocol and ports. A permission it leaves with
// none is dropped. It modifies neither argument: describe outputs and
// recorded inputs share them.
func withoutRules(perms, revoked []ec2types.IpPermission) []ec2types.IpPermission {
	var out []ec2types.IpPermission
	for _, p := range perms {
		matched := false
		for _, r := range revoked {
			if aws.ToString(p.IpProtocol) != aws.ToString(r.IpProtocol) ||
				aws.ToInt32(p.FromPort) != aws.ToInt32(r.FromPort) || aws.ToInt32(p.ToPort) != aws.ToInt32(r.ToPort) {
				continue
			}
			matched = true
			p.IpRanges = without(p.IpRanges, r.IpRanges, func(v ec2types.IpRange) string { return aws.ToString(v.CidrIp) })
			p.Ipv6Ranges = without(p.Ipv6Ranges, r.Ipv6Ranges, func(v ec2types.Ipv6Range) string { return aws.ToString(v.CidrIpv6) })
			p.PrefixListIds = without(p.PrefixListIds, r.PrefixListIds, func(v ec2types.PrefixListId) string { return aws.ToString(v.PrefixListId) })
			p.UserIdGroupPairs = without(p.UserIdGroupPairs, r.UserIdGroupPairs, func(v ec2types.UserIdGroupPair) string { return aws.ToString(v.GroupId) })
		}
		if matched && len(p.IpRanges)+len(p.Ipv6Ranges)+len(p.PrefixListIds)+len(p.UserIdGroupPairs) == 0 {
			continue
		}
		out = append(out, p)
	}
	return out
}

// without returns the elements of have whose key no element of drop has.
func without[T any](have, drop []T, key func(T) string) []T {
	var out []T
	for _, h := range have {
		if !slices.ContainsFunc(drop, func(d T) bool { return key(d) == key(h) }) {
			out = append(out, h)
		}
	}
	return out
}

func (f *FakeEC2) RevokeSecurityGroupIngress(ctx context.Context, params *ec2.RevokeSecurityGroupIngressInput, optFns ...func(*ec2.Options)) (*ec2.RevokeSecurityGroupIngressOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("RevokeSecurityGroupIngress", params)
	if err := f.store.failure("RevokeSecurityGroupIngress"); err != nil {
		return nil, err
	}
	if sg, ok := f.store.SecurityGroups[aws.ToString(params.GroupId)]; ok {
		sg.IpPermissions = withoutRules(sg.IpPermissions, params.IpPermissions)
	}
	return &ec2.RevokeSecurityGroupIngressOutput{Return: aws.Bool(true)}, nil
}

func (f *FakeEC2) RevokeSecurityGroupEgress(ctx context.Context, params *ec2.RevokeSecurityGroupEgressInput, optFns ...func(*ec2.Options)) (*ec2.RevokeSecurityGroupEgressOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("RevokeSecurityGroupEgress", params)
	if err := f.store.failure("RevokeSecurityGroupEgress"); err != nil {
		return nil, err
	}
	if sg, ok := f.store.SecurityGroups[aws.ToString(params.GroupId)]; ok {
		sg.IpPermissionsEgress = withoutRules(sg.IpPermissionsEgress, params.IpPermissions)
	}
	return &ec2.RevokeSecurityGroupEgressOutput{Return: aws.Bool(true)}, nil
}

// ---- Instances ----

func (f *FakeEC2) RunInstances(ctx context.Context, params *ec2.RunInstancesInput, optFns ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("RunInstances", params)
	if err := f.store.failure("RunInstances"); err != nil {
		return nil, err
	}

	count := int32(1)
	if params.MinCount != nil && *params.MinCount > 0 {
		count = *params.MinCount
	}

	subnetID, groupIDs := aws.ToString(params.SubnetId), params.SecurityGroupIds
	if len(params.NetworkInterfaces) > 0 {
		subnetID, groupIDs = aws.ToString(params.NetworkInterfaces[0].SubnetId), params.NetworkInterfaces[0].Groups
	}
	var groups []ec2types.GroupIdentifier
	for _, id := range groupIDs {
		groups = append(groups, ec2types.GroupIdentifier{GroupId: aws.String(id)})
	}
	vpcID := ""
	if sn, ok := f.store.Subnets[subnetID]; ok {
		vpcID = aws.ToString(sn.VpcId)
	}
	tags := tagsFromSpecs(params.TagSpecifications)

	var instances []ec2types.Instance
	for i := int32(0); i < count; i++ {
		instID := f.store.nextID("i")
		eniID := f.store.nextID("eni")

		f.store.NetworkInterfaces[eniID] = &ec2types.NetworkInterface{
			NetworkInterfaceId: aws.String(eniID),
			VpcId:              aws.String(vpcID),
			SubnetId:           aws.String(subnetID),
			Groups:             groups,
			Status:             ec2types.NetworkInterfaceStatusInUse,
		}

		inst := ec2types.Instance{
			InstanceId:       aws.String(instID),
			ImageId:          params.ImageId,
			InstanceType:     params.InstanceType,
			State:            &ec2types.InstanceState{Name: ec2types.InstanceStateNameRunning, Code: aws.Int32(16)},
			PublicDnsName:    aws.String(fmt.Sprintf("ec2-%s.compute.amazonaws.com", instID)),
			PublicIpAddress:  aws.String(fmt.Sprintf("203.0.113.%d", f.store.counter%254+1)),
			PrivateIpAddress: aws.String(fmt.Sprintf("10.0.0.%d", f.store.counter%254+1)),
			SubnetId:         aws.String(subnetID),
			VpcId:            aws.String(vpcID),
			NetworkInterfaces: []ec2types.InstanceNetworkInterface{
				{NetworkInterfaceId: aws.String(eniID), SubnetId: aws.String(subnetID)},
			},
			Tags: tags,
		}
		f.store.Instances[instID] = &inst
		instances = append(instances, inst)
	}
	return &ec2.RunInstancesOutput{Instances: instances}, nil
}

func (f *FakeEC2) TerminateInstances(ctx context.Context, params *ec2.TerminateInstancesInput, optFns ...func(*ec2.Options)) (*ec2.TerminateInstancesOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("TerminateInstances", params)
	if err := f.store.failure("TerminateInstances"); err != nil {
		return nil, err
	}
	if aws.ToBool(params.SkipOsShutdown) {
		for _, id := range params.InstanceIds {
			if inst, ok := f.store.Instances[id]; ok && f.store.xenInstanceTypes[string(inst.InstanceType)] {
				return nil, EC2Error("TerminateInstances", &smithy.GenericAPIError{
					Code:    "OperationNotPermitted",
					Message: "SkipOsShutdown is not supported on Xen instance types.",
				})
			}
		}
	}
	var changes []ec2types.InstanceStateChange
	for _, id := range params.InstanceIds {
		inst, ok := f.store.Instances[id]
		if !ok {
			return nil, notFound("InvalidInstanceID.NotFound", id)
		}
		// Detach and remove the instance's ENIs so waitForENIsDrained's vpc-id
		// query reports zero in-use interfaces on the first poll.
		for _, ni := range inst.NetworkInterfaces {
			delete(f.store.NetworkInterfaces, aws.ToString(ni.NetworkInterfaceId))
		}
		// Keep the instance in the map in terminated state so the
		// terminated-waiter / isInstanceTerminated observe it.
		inst.State = &ec2types.InstanceState{Name: ec2types.InstanceStateNameTerminated, Code: aws.Int32(48)}
		changes = append(changes, ec2types.InstanceStateChange{
			InstanceId:    aws.String(id),
			CurrentState:  &ec2types.InstanceState{Name: ec2types.InstanceStateNameTerminated, Code: aws.Int32(48)},
			PreviousState: &ec2types.InstanceState{Name: ec2types.InstanceStateNameRunning, Code: aws.Int32(16)},
		})
	}
	return &ec2.TerminateInstancesOutput{TerminatingInstances: changes}, nil
}

func (f *FakeEC2) DescribeInstances(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DescribeInstances", params)
	if err := f.store.failure("DescribeInstances"); err != nil {
		return nil, err
	}
	var insts []ec2types.Instance
	if len(params.InstanceIds) > 0 {
		for _, id := range params.InstanceIds {
			inst, ok := f.store.Instances[id]
			if !ok {
				return nil, notFound("InvalidInstanceID.NotFound", id)
			}
			insts = append(insts, *inst)
		}
	} else {
		// Honour only the "vpc-id" and "instance-state-name" filters.
		vpcIDs := filterValues(params.Filters, "vpc-id")
		states := filterValues(params.Filters, "instance-state-name")
		for _, inst := range f.store.Instances {
			if len(vpcIDs) > 0 && !slices.Contains(vpcIDs, aws.ToString(inst.VpcId)) {
				continue
			}
			if len(states) > 0 && (inst.State == nil || !slices.Contains(states, string(inst.State.Name))) {
				continue
			}
			insts = append(insts, *inst)
		}
	}
	// Group into a single reservation (matches the provider's single-page
	// reads) of the store's account.
	return &ec2.DescribeInstancesOutput{
		Reservations: []ec2types.Reservation{
			{ReservationId: aws.String("r-fake"), OwnerId: aws.String(f.store.account), Instances: insts},
		},
	}, nil
}

func (f *FakeEC2) DescribeInstanceTypes(ctx context.Context, params *ec2.DescribeInstanceTypesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstanceTypesOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DescribeInstanceTypes", params)
	if err := f.store.failure("DescribeInstanceTypes"); err != nil {
		return nil, err
	}
	var infos []ec2types.InstanceTypeInfo
	if len(params.InstanceTypes) > 0 {
		// Permissive echo by default: every requested type "exists". Types
		// marked absent are omitted (region-unavailable); types with seeded
		// explicit architectures report those instead of the prefix heuristic.
		for _, it := range params.InstanceTypes {
			name := string(it)
			if f.store.absentInstanceTypes[name] {
				continue
			}
			info := f.store.instanceTypeInfo(name)
			if archs, ok := f.store.instanceTypeArchs[name]; ok {
				info.ProcessorInfo = &ec2types.ProcessorInfo{SupportedArchitectures: archs}
			}
			infos = append(infos, info)
		}
	} else {
		// Full catalog (checkInstanceTypes lists all types with no filter).
		for name := range f.store.InstanceTypes {
			infos = append(infos, f.store.instanceTypeInfo(name))
		}
	}
	return &ec2.DescribeInstanceTypesOutput{InstanceTypes: infos, NextToken: nil}, nil
}

// instanceTypeOfferingsPageSize is deliberately small so callers must follow
// NextToken to see every offering, as they must against the real API.
const instanceTypeOfferingsPageSize = 2

// DescribeInstanceTypeOfferings models only the availability-zone location
// type, honouring the "instance-type" filter.
func (f *FakeEC2) DescribeInstanceTypeOfferings(_ context.Context, params *ec2.DescribeInstanceTypeOfferingsInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstanceTypeOfferingsOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DescribeInstanceTypeOfferings", params)
	if err := f.store.failure("DescribeInstanceTypeOfferings"); err != nil {
		return nil, err
	}
	instanceTypes := filterValues(params.Filters, "instance-type")
	if len(instanceTypes) == 0 {
		instanceTypes = slices.Sorted(maps.Keys(f.store.InstanceTypes))
	}
	var offerings []ec2types.InstanceTypeOffering
	for _, instanceType := range instanceTypes {
		for _, zoneName := range f.store.zonesOffering(instanceType) {
			offerings = append(offerings, ec2types.InstanceTypeOffering{
				InstanceType: ec2types.InstanceType(instanceType),
				LocationType: ec2types.LocationTypeAvailabilityZone,
				Location:     aws.String(zoneName),
			})
		}
	}

	start := 0
	if params.NextToken != nil {
		var err error
		if start, err = strconv.Atoi(*params.NextToken); err != nil || start < 0 || start > len(offerings) {
			return nil, fmt.Errorf("InvalidNextToken: %q", *params.NextToken)
		}
	}
	end := min(start+instanceTypeOfferingsPageSize, len(offerings))
	out := &ec2.DescribeInstanceTypeOfferingsOutput{InstanceTypeOfferings: offerings[start:end]}
	if end < len(offerings) {
		out.NextToken = aws.String(strconv.Itoa(end))
	}
	return out, nil
}

// ---- Availability Zones ----

// DescribeAvailabilityZones honours only the "zone-type" and "state" filters;
// ZoneNames, ZoneIds and AllAvailabilityZones are ignored.
func (f *FakeEC2) DescribeAvailabilityZones(_ context.Context, params *ec2.DescribeAvailabilityZonesInput, _ ...func(*ec2.Options)) (*ec2.DescribeAvailabilityZonesOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DescribeAvailabilityZones", params)
	if err := f.store.failure("DescribeAvailabilityZones"); err != nil {
		return nil, err
	}
	zoneTypes := filterValues(params.Filters, "zone-type")
	states := filterValues(params.Filters, "state")
	var zones []ec2types.AvailabilityZone
	for _, zone := range f.store.AvailabilityZones {
		if len(zoneTypes) > 0 && !slices.Contains(zoneTypes, aws.ToString(zone.ZoneType)) {
			continue
		}
		if len(states) > 0 && !slices.Contains(states, string(zone.State)) {
			continue
		}
		zones = append(zones, zone)
	}
	return &ec2.DescribeAvailabilityZonesOutput{AvailabilityZones: zones}, nil
}

// gpuSeed is the GPU and vCPU data DescribeInstanceTypes reports for a type.
type gpuSeed struct {
	manufacturer string
	gpus         int32
	vcpus        int32
}

// defaultVCPUs is what DescribeInstanceTypes reports for a type without a
// gpuSeed.
const defaultVCPUs = 2

// instanceTypeInfo describes a type: architectures from the prefix heuristic,
// and the seeded vCPU and GPU data (2 vCPUs and no GPU when unseeded).
// Callers must hold mu.
func (s *Store) instanceTypeInfo(name string) ec2types.InstanceTypeInfo {
	info := ec2types.InstanceTypeInfo{
		InstanceType:  ec2types.InstanceType(name),
		ProcessorInfo: &ec2types.ProcessorInfo{SupportedArchitectures: archsFor(name)},
		VCpuInfo:      &ec2types.VCpuInfo{DefaultVCpus: aws.Int32(defaultVCPUs)},
	}
	seed, ok := s.instanceTypeGPUs[name]
	if !ok {
		return info
	}
	info.VCpuInfo = &ec2types.VCpuInfo{DefaultVCpus: aws.Int32(seed.vcpus)}
	if seed.gpus > 0 {
		info.GpuInfo = &ec2types.GpuInfo{Gpus: []ec2types.GpuDeviceInfo{{
			Manufacturer: aws.String(seed.manufacturer),
			Count:        aws.Int32(seed.gpus),
		}}}
	}
	return info
}

// SeedInstanceTypeGPU sets the GPU and vCPU data DescribeInstanceTypes
// reports for an instance type. gpus == 0 reports no GpuInfo. It does not add
// the type to the no-filter catalog; SeedInstanceType does that.
func (s *Store) SeedInstanceTypeGPU(name, manufacturer string, gpus, vcpus int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.instanceTypeGPUs[name] = gpuSeed{manufacturer: manufacturer, gpus: gpus, vcpus: vcpus}
}

// ---- Images ----

func (f *FakeEC2) DescribeImages(ctx context.Context, params *ec2.DescribeImagesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeImagesOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DescribeImages", params)
	if err := f.store.failure("DescribeImages"); err != nil {
		return nil, err
	}
	var out []ec2types.Image
	if len(params.ImageIds) > 0 {
		want := map[string]bool{}
		for _, id := range params.ImageIds {
			want[id] = true
		}
		for _, img := range f.store.Images {
			if want[aws.ToString(img.ImageId)] {
				out = append(out, img)
			}
		}
	} else {
		// Permissive: return the full seeded catalog for any filter set.
		out = append(out, f.store.Images...)
	}
	return &ec2.DescribeImagesOutput{Images: out, NextToken: nil}, nil
}

// ---- Network Interfaces ----

func (f *FakeEC2) DescribeNetworkInterfaces(ctx context.Context, params *ec2.DescribeNetworkInterfacesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeNetworkInterfacesOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DescribeNetworkInterfaces", params)
	if err := f.store.failure("DescribeNetworkInterfaces"); err != nil {
		return nil, err
	}
	var out []ec2types.NetworkInterface
	switch {
	case len(params.NetworkInterfaceIds) > 0:
		for _, id := range params.NetworkInterfaceIds {
			if ni, ok := f.store.NetworkInterfaces[id]; ok {
				out = append(out, *ni)
			}
		}
	case len(params.Filters) > 0:
		// Honour only the "vpc-id" and "group-id" filters.
		vpcID := filterValue(params.Filters, "vpc-id")
		groupID := filterValue(params.Filters, "group-id")
		for id, ni := range f.store.NetworkInterfaces {
			if vpcID != "" && aws.ToString(ni.VpcId) != vpcID {
				continue
			}
			if groupID != "" && !slices.ContainsFunc(ni.Groups, func(g ec2types.GroupIdentifier) bool {
				return aws.ToString(g.GroupId) == groupID
			}) {
				continue
			}
			out = append(out, *ni)
			f.advanceENIDrain(id)
		}
	default:
		for _, ni := range f.store.NetworkInterfaces {
			out = append(out, *ni)
		}
	}
	for i := range out {
		out[i].OwnerId = f.store.ownerOf(out[i].OwnerId)
	}
	return &ec2.DescribeNetworkInterfacesOutput{NetworkInterfaces: out}, nil
}

// advanceENIDrain decrements a scripted-draining interface's remaining blocking
// observations, removing it once exhausted so a later poll reports it drained.
// Interfaces without a script are untouched. Callers must hold mu.
func (f *FakeEC2) advanceENIDrain(id string) {
	rem, ok := f.store.eniDraining[id]
	if !ok {
		return
	}
	rem--
	if rem <= 0 {
		delete(f.store.NetworkInterfaces, id)
		delete(f.store.eniDraining, id)
		return
	}
	f.store.eniDraining[id] = rem
}

func (f *FakeEC2) ModifyNetworkInterfaceAttribute(ctx context.Context, params *ec2.ModifyNetworkInterfaceAttributeInput, optFns ...func(*ec2.Options)) (*ec2.ModifyNetworkInterfaceAttributeOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("ModifyNetworkInterfaceAttribute", params)
	if err := f.store.failure("ModifyNetworkInterfaceAttribute"); err != nil {
		return nil, err
	}
	return &ec2.ModifyNetworkInterfaceAttributeOutput{}, nil
}

func (f *FakeEC2) DeleteNetworkInterface(ctx context.Context, params *ec2.DeleteNetworkInterfaceInput, optFns ...func(*ec2.Options)) (*ec2.DeleteNetworkInterfaceOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DeleteNetworkInterface", params)
	if err := f.store.failure("DeleteNetworkInterface"); err != nil {
		return nil, err
	}
	id := aws.ToString(params.NetworkInterfaceId)
	if _, ok := f.store.NetworkInterfaces[id]; !ok {
		return nil, notFound("InvalidNetworkInterfaceID.NotFound", id)
	}
	delete(f.store.NetworkInterfaces, id)
	delete(f.store.eniDraining, id)
	return &ec2.DeleteNetworkInterfaceOutput{}, nil
}

// SeedNetworkInterface adds a network interface in vpcID with the given
// status, e.g. an "available" interface the VPC CNI leaked, and returns its id.
// As in EC2, the interface is in a subnet: the VPC's subnet with the lowest
// ID, or none when the VPC has no subnet.
func (s *Store) SeedNetworkInterface(vpcID string, status ec2types.NetworkInterfaceStatus) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var subnets []string
	for id, sn := range s.Subnets {
		if aws.ToString(sn.VpcId) == vpcID {
			subnets = append(subnets, id)
		}
	}
	slices.Sort(subnets)
	id := s.nextID("eni")
	eni := &ec2types.NetworkInterface{
		NetworkInterfaceId: aws.String(id),
		VpcId:              aws.String(vpcID),
		Status:             status,
	}
	if len(subnets) > 0 {
		eni.SubnetId = aws.String(subnets[0])
	}
	s.NetworkInterfaces[id] = eni
	return id
}

// ---- Volumes ----

// DescribeVolumes honours VolumeIds and the "status" and "tag:<key>" filters.
// Any other filter is an error rather than ignored, so a teardown never
// deletes volumes on a filter the fake did not apply.
func (f *FakeEC2) DescribeVolumes(ctx context.Context, params *ec2.DescribeVolumesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeVolumesOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DescribeVolumes", params)
	if err := f.store.failure("DescribeVolumes"); err != nil {
		return nil, err
	}
	for _, filter := range params.Filters {
		name := aws.ToString(filter.Name)
		if name != "status" && !strings.HasPrefix(name, "tag:") {
			return nil, fmt.Errorf("awsfake: DescribeVolumes filter %q is not modelled", name)
		}
	}
	var out []ec2types.Volume
	if len(params.VolumeIds) > 0 {
		for _, id := range params.VolumeIds {
			v, ok := f.store.Volumes[id]
			if !ok {
				return nil, notFound("InvalidVolume.NotFound", id)
			}
			out = append(out, *v)
		}
		return &ec2.DescribeVolumesOutput{Volumes: out}, nil
	}
	for _, id := range slices.Sorted(maps.Keys(f.store.Volumes)) {
		v := f.store.Volumes[id]
		if volumeMatches(v, params.Filters) {
			out = append(out, *v)
		}
	}
	return &ec2.DescribeVolumesOutput{Volumes: out}, nil
}

// volumeMatches reports whether v matches every filter (values within one
// filter are alternatives).
func volumeMatches(v *ec2types.Volume, filters []ec2types.Filter) bool {
	for _, filter := range filters {
		name := aws.ToString(filter.Name)
		var got string
		if name == "status" {
			got = string(v.State)
		} else {
			key := strings.TrimPrefix(name, "tag:")
			i := slices.IndexFunc(v.Tags, func(t ec2types.Tag) bool { return aws.ToString(t.Key) == key })
			if i < 0 {
				return false
			}
			got = aws.ToString(v.Tags[i].Value)
		}
		if !slices.Contains(filter.Values, got) {
			return false
		}
	}
	return true
}

func (f *FakeEC2) DeleteVolume(ctx context.Context, params *ec2.DeleteVolumeInput, optFns ...func(*ec2.Options)) (*ec2.DeleteVolumeOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DeleteVolume", params)
	if err := f.store.failure("DeleteVolume"); err != nil {
		return nil, err
	}
	id := aws.ToString(params.VolumeId)
	if _, ok := f.store.Volumes[id]; !ok {
		return nil, notFound("InvalidVolume.NotFound", id)
	}
	delete(f.store.Volumes, id)
	return &ec2.DeleteVolumeOutput{}, nil
}

// SeedVolume stores a copy of v, assigning a VolumeId when v has none, and
// returns the id.
func (s *Store) SeedVolume(v ec2types.Volume) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if aws.ToString(v.VolumeId) == "" {
		v.VolumeId = aws.String(s.nextID("vol"))
	}
	id := aws.ToString(v.VolumeId)
	s.Volumes[id] = &v
	return id
}

// ---- Tags ----

func (f *FakeEC2) CreateTags(ctx context.Context, params *ec2.CreateTagsInput, optFns ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("CreateTags", params)
	if err := f.store.failure("CreateTags"); err != nil {
		return nil, err
	}
	for _, id := range params.Resources {
		if inst, ok := f.store.Instances[id]; ok {
			inst.Tags = append(inst.Tags, params.Tags...)
			continue
		}
		if ni, ok := f.store.NetworkInterfaces[id]; ok {
			ni.TagSet = append(ni.TagSet, params.Tags...)
		}
	}
	return &ec2.CreateTagsOutput{}, nil
}

func (f *FakeEC2) DescribeTags(ctx context.Context, params *ec2.DescribeTagsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeTagsOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DescribeTags", params)
	if err := f.store.failure("DescribeTags"); err != nil {
		return nil, err
	}
	var descs []ec2types.TagDescription
	for id, inst := range f.store.Instances {
		for _, tag := range inst.Tags {
			descs = append(descs, ec2types.TagDescription{
				ResourceId: aws.String(id),
				Key:        tag.Key,
				Value:      tag.Value,
			})
		}
	}
	return &ec2.DescribeTagsOutput{Tags: descs}, nil
}

// ---- Elastic IP ----

func (f *FakeEC2) AllocateAddress(ctx context.Context, params *ec2.AllocateAddressInput, optFns ...func(*ec2.Options)) (*ec2.AllocateAddressOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("AllocateAddress", params)
	if err := f.store.failure("AllocateAddress"); err != nil {
		return nil, err
	}
	id := f.store.nextID("eipalloc")
	ip := fmt.Sprintf("203.0.113.%d", f.store.counter%254+1)
	f.store.Addresses[id] = &ec2types.Address{
		AllocationId: aws.String(id),
		PublicIp:     aws.String(ip),
		Domain:       ec2types.DomainTypeVpc,
	}
	return &ec2.AllocateAddressOutput{AllocationId: aws.String(id), PublicIp: aws.String(ip)}, nil
}

func (f *FakeEC2) ReleaseAddress(ctx context.Context, params *ec2.ReleaseAddressInput, optFns ...func(*ec2.Options)) (*ec2.ReleaseAddressOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("ReleaseAddress", params)
	if err := f.store.failure("ReleaseAddress"); err != nil {
		return nil, err
	}
	id := aws.ToString(params.AllocationId)
	if _, ok := f.store.Addresses[id]; !ok {
		return nil, notFound("InvalidAllocationID.NotFound", id)
	}
	delete(f.store.Addresses, id)
	return &ec2.ReleaseAddressOutput{}, nil
}

// ---- NAT Gateway ----

func (f *FakeEC2) CreateNatGateway(ctx context.Context, params *ec2.CreateNatGatewayInput, optFns ...func(*ec2.Options)) (*ec2.CreateNatGatewayOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("CreateNatGateway", params)
	if err := f.store.failure("CreateNatGateway"); err != nil {
		return nil, err
	}
	id := f.store.nextID("nat")
	// Default: gateways are created available. A one-shot SeedNextNatGatewayState
	// directive scripts a pending phase (or a non-available terminal state) so
	// createNATGateway's poll loop can be exercised.
	state := ec2types.NatGatewayStateAvailable
	if script := f.store.natScript; script != nil {
		if script.pendingPolls > 0 {
			state = ec2types.NatGatewayStatePending
			f.store.natPending[id] = script.pendingPolls
			f.store.natFinal[id] = script.final
		} else {
			state = script.final
		}
		f.store.natScript = nil
	}
	nat := ec2types.NatGateway{
		NatGatewayId: aws.String(id),
		SubnetId:     params.SubnetId,
		State:        state,
		Tags:         tagsFromSpecs(params.TagSpecifications),
	}
	if sn, ok := f.store.Subnets[aws.ToString(params.SubnetId)]; ok {
		nat.VpcId = sn.VpcId
	}
	if params.AllocationId != nil {
		nat.NatGatewayAddresses = []ec2types.NatGatewayAddress{{AllocationId: params.AllocationId}}
	}
	f.store.NatGateways[id] = &nat
	return &ec2.CreateNatGatewayOutput{NatGateway: &nat}, nil
}

func (f *FakeEC2) DeleteNatGateway(ctx context.Context, params *ec2.DeleteNatGatewayInput, optFns ...func(*ec2.Options)) (*ec2.DeleteNatGatewayOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DeleteNatGateway", params)
	if err := f.store.failure("DeleteNatGateway"); err != nil {
		return nil, err
	}
	id := aws.ToString(params.NatGatewayId)
	nat, ok := f.store.NatGateways[id]
	if !ok {
		return nil, notFound("NatGatewayNotFound", id)
	}
	// Default: remove immediately. A one-shot SeedNextNatGatewayDeleteState
	// directive keeps the gateway in "deleting" for a scripted number of
	// describe observations so deleteNATGateway's wait-for-deleted loop runs.
	if f.store.natDeleteScript != nil {
		nat.State = ec2types.NatGatewayStateDeleting
		f.store.natDeleting[id] = *f.store.natDeleteScript
		f.store.natDeleteScript = nil
		return &ec2.DeleteNatGatewayOutput{NatGatewayId: aws.String(id)}, nil
	}
	f.store.removeNatGateway(id)
	return &ec2.DeleteNatGatewayOutput{NatGatewayId: aws.String(id)}, nil
}

// removeNatGateway ends a NAT gateway delete: it removes the gateway, or
// leaves it in state deleted under RetainDeletedNatGateways. Callers must
// hold mu.
func (s *Store) removeNatGateway(id string) {
	if nat, ok := s.NatGateways[id]; ok && s.retainDeletedNATs {
		nat.State = ec2types.NatGatewayStateDeleted
		return
	}
	delete(s.NatGateways, id)
}

func (f *FakeEC2) DescribeNatGateways(ctx context.Context, params *ec2.DescribeNatGatewaysInput, optFns ...func(*ec2.Options)) (*ec2.DescribeNatGatewaysOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DescribeNatGateways", params)
	if err := f.store.failure("DescribeNatGateways"); err != nil {
		return nil, err
	}
	var out []ec2types.NatGateway
	if len(params.NatGatewayIds) > 0 {
		for _, id := range params.NatGatewayIds {
			if nat, ok := f.store.NatGateways[id]; ok {
				out = append(out, f.advanceNatState(id, nat))
			}
		}
	} else {
		for id, nat := range f.store.NatGateways {
			out = append(out, f.advanceNatState(id, nat))
		}
	}
	return &ec2.DescribeNatGatewaysOutput{NatGateways: out}, nil
}

// advanceNatState reports a scripted gateway transition for this observation:
// a create-time pending gateway reports pending until its count is exhausted
// (then flips to its final state), and a delete-time deleting gateway reports
// deleting until its count is exhausted (then is removed from the store, or
// kept in state deleted under RetainDeletedNatGateways).
// Gateways without a script are returned unchanged. Callers must hold mu.
func (f *FakeEC2) advanceNatState(id string, nat *ec2types.NatGateway) ec2types.NatGateway {
	if rem, ok := f.store.natDeleting[id]; ok {
		deleting := *nat
		deleting.State = ec2types.NatGatewayStateDeleting
		rem--
		if rem <= 0 {
			f.store.removeNatGateway(id)
			delete(f.store.natDeleting, id)
		} else {
			f.store.natDeleting[id] = rem
		}
		return deleting
	}
	rem, scripted := f.store.natPending[id]
	if !scripted || rem == 0 {
		return *nat
	}
	pending := *nat
	pending.State = ec2types.NatGatewayStatePending
	rem--
	f.store.natPending[id] = rem
	if rem == 0 {
		nat.State = f.store.natFinal[id]
	}
	return pending
}

// ---- Subnet attribute ----

func (f *FakeEC2) ModifySubnetAttribute(ctx context.Context, params *ec2.ModifySubnetAttributeInput, optFns ...func(*ec2.Options)) (*ec2.ModifySubnetAttributeOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("ModifySubnetAttribute", params)
	if err := f.store.failure("ModifySubnetAttribute"); err != nil {
		return nil, err
	}
	return &ec2.ModifySubnetAttributeOutput{}, nil
}

// filterValues returns every value of the named filter, or nil if absent.
func filterValues(filters []ec2types.Filter, name string) []string {
	for _, filter := range filters {
		if aws.ToString(filter.Name) == name {
			return filter.Values
		}
	}
	return nil
}

// filterValue returns the first value of the named filter, or "" if absent.
func filterValue(filters []ec2types.Filter, name string) string {
	for _, filter := range filters {
		if aws.ToString(filter.Name) == name && len(filter.Values) > 0 {
			return filter.Values[0]
		}
	}
	return ""
}
