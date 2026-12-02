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
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
)

const (
	// vpcCIDR is the VPC's address range; zone i of the subnets gets the
	// i-th /19 of it.
	vpcCIDR = "10.0.0.0/16"
	// defaultRouteCIDR is the destination of the route to the internet
	// gateway.
	defaultRouteCIDR = "0.0.0.0/0"
)

// instanceTypes returns the node groups' instance types, each once, in node
// group order.
func (p *Provider) instanceTypes() []string {
	var types []string
	for _, ng := range p.env.Spec.EKS.NodeGroups {
		if !slices.Contains(types, ng.InstanceType) {
			types = append(types, ng.InstanceType)
		}
	}
	return types
}

// selectZones returns, in name order, the first two available standard
// zones of the region that offer every requested instance type. A nil
// allowed means any zone; otherwise only the zones in allowed count.
func (p *Provider) selectZones(ctx context.Context, allowed []string) ([]string, error) {
	types := p.instanceTypes()
	zonesOut, err := p.ec2.DescribeAvailabilityZones(ctx, &ec2.DescribeAvailabilityZonesInput{
		Filters: []ec2types.Filter{
			{Name: aws.String("zone-type"), Values: []string{"availability-zone"}},
			{Name: aws.String("state"), Values: []string{string(ec2types.AvailabilityZoneStateAvailable)}},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("describe availability zones: %w", err)
	}

	offered := map[string]map[ec2types.InstanceType]bool{}
	pages := ec2.NewDescribeInstanceTypeOfferingsPaginator(p.ec2, &ec2.DescribeInstanceTypeOfferingsInput{
		LocationType: ec2types.LocationTypeAvailabilityZone,
		Filters:      []ec2types.Filter{{Name: aws.String("instance-type"), Values: types}},
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("describe instance type offerings: %w", err)
		}
		for _, offering := range page.InstanceTypeOfferings {
			zone := aws.ToString(offering.Location)
			if offered[zone] == nil {
				offered[zone] = map[ec2types.InstanceType]bool{}
			}
			offered[zone][offering.InstanceType] = true
		}
	}

	var zones []string
	for _, z := range zonesOut.AvailabilityZones {
		zone := aws.ToString(z.ZoneName)
		if allowed != nil && !slices.Contains(allowed, zone) {
			continue
		}
		if len(offered[zone]) == len(types) {
			zones = append(zones, zone)
		}
	}
	slices.Sort(zones)
	if len(zones) < 2 {
		return nil, &tooFewZonesError{region: p.region, types: types}
	}
	return zones[:2], nil
}

// tooFewZonesError is selectZones' error when fewer than two zones qualify.
type tooFewZonesError struct {
	region string
	types  []string
}

func (e *tooFewZonesError) Error() string {
	return fmt.Sprintf("no two availability zones in %s offer every requested instance type (%s)",
		e.region, strings.Join(e.types, ", "))
}

// createNetwork creates the VPC with DNS support and hostnames on, an
// attached internet gateway, a route table whose default route goes to it,
// and then the subnets in zones (createSubnets). Each ID goes into st, and
// st into the cache file (checkpoint), as soon as its create call returns.
func (p *Provider) createNetwork(ctx context.Context, st *v1alpha1.EKSStatus, zones []string) error {
	vpc, err := p.ec2.CreateVpc(ctx, &ec2.CreateVpcInput{
		CidrBlock:         aws.String(vpcCIDR),
		TagSpecifications: p.tagSpecifications(ec2types.ResourceTypeVpc),
	})
	if err != nil {
		return fmt.Errorf("create network: create vpc: %w", err)
	}
	st.VpcID = aws.ToString(vpc.Vpc.VpcId)
	if err := p.checkpoint(st, "vpc "+st.VpcID); err != nil {
		return fmt.Errorf("create network: %w", err)
	}
	p.log.Info("Created VPC %s", st.VpcID)

	if _, err := p.ec2.ModifyVpcAttribute(ctx, &ec2.ModifyVpcAttributeInput{
		VpcId:            aws.String(st.VpcID),
		EnableDnsSupport: &ec2types.AttributeBooleanValue{Value: aws.Bool(true)},
	}); err != nil {
		return fmt.Errorf("create network: set EnableDnsSupport on %s: %w", st.VpcID, err)
	}
	if _, err := p.ec2.ModifyVpcAttribute(ctx, &ec2.ModifyVpcAttributeInput{
		VpcId:              aws.String(st.VpcID),
		EnableDnsHostnames: &ec2types.AttributeBooleanValue{Value: aws.Bool(true)},
	}); err != nil {
		return fmt.Errorf("create network: set EnableDnsHostnames on %s: %w", st.VpcID, err)
	}

	igw, err := p.ec2.CreateInternetGateway(ctx, &ec2.CreateInternetGatewayInput{
		TagSpecifications: p.tagSpecifications(ec2types.ResourceTypeInternetGateway),
	})
	if err != nil {
		return fmt.Errorf("create network: create internet gateway: %w", err)
	}
	st.InternetGatewayID = aws.ToString(igw.InternetGateway.InternetGatewayId)
	if err := p.checkpoint(st, "internet gateway "+st.InternetGatewayID); err != nil {
		return fmt.Errorf("create network: %w", err)
	}
	if _, err := p.ec2.AttachInternetGateway(ctx, &ec2.AttachInternetGatewayInput{
		InternetGatewayId: aws.String(st.InternetGatewayID),
		VpcId:             aws.String(st.VpcID),
	}); err != nil {
		return fmt.Errorf("create network: attach internet gateway %s to %s: %w", st.InternetGatewayID, st.VpcID, err)
	}

	rt, err := p.ec2.CreateRouteTable(ctx, &ec2.CreateRouteTableInput{
		VpcId:             aws.String(st.VpcID),
		TagSpecifications: p.tagSpecifications(ec2types.ResourceTypeRouteTable),
	})
	if err != nil {
		return fmt.Errorf("create network: create route table: %w", err)
	}
	st.RouteTableID = aws.ToString(rt.RouteTable.RouteTableId)
	if err := p.checkpoint(st, "route table "+st.RouteTableID); err != nil {
		return fmt.Errorf("create network: %w", err)
	}
	if _, err := p.ec2.CreateRoute(ctx, &ec2.CreateRouteInput{
		RouteTableId:         aws.String(st.RouteTableID),
		DestinationCidrBlock: aws.String(defaultRouteCIDR),
		GatewayId:            aws.String(st.InternetGatewayID),
	}); err != nil {
		return fmt.Errorf("create network: create default route in %s: %w", st.RouteTableID, err)
	}

	return p.createSubnets(ctx, st, zones)
}

// createSubnets creates one public subnet per zone in st.VpcID (zone i gets
// 10.0.<32*i>.0/19), turns MapPublicIpOnLaunch on and associates it with
// st.RouteTableID. Each subnet ID is appended to st.SubnetIDs, and st
// written to the cache file (checkpoint), as soon as CreateSubnet returns.
func (p *Provider) createSubnets(ctx context.Context, st *v1alpha1.EKSStatus, zones []string) error {
	for i, zone := range zones {
		cidr := fmt.Sprintf("10.0.%d.0/19", 32*i)
		sn, err := p.ec2.CreateSubnet(ctx, &ec2.CreateSubnetInput{
			VpcId:             aws.String(st.VpcID),
			CidrBlock:         aws.String(cidr),
			AvailabilityZone:  aws.String(zone),
			TagSpecifications: p.tagSpecifications(ec2types.ResourceTypeSubnet),
		})
		if err != nil {
			return fmt.Errorf("create network: create subnet in %s: %w", zone, err)
		}
		id := aws.ToString(sn.Subnet.SubnetId)
		st.SubnetIDs = append(st.SubnetIDs, id)
		if err := p.checkpoint(st, "subnet "+id); err != nil {
			return fmt.Errorf("create network: %w", err)
		}
		p.log.Info("Created subnet %s (%s) in %s", id, cidr, zone)

		if _, err := p.ec2.ModifySubnetAttribute(ctx, &ec2.ModifySubnetAttributeInput{
			SubnetId:            aws.String(id),
			MapPublicIpOnLaunch: &ec2types.AttributeBooleanValue{Value: aws.Bool(true)},
		}); err != nil {
			return fmt.Errorf("create network: enable public IPs on %s: %w", id, err)
		}
		if _, err := p.ec2.AssociateRouteTable(ctx, &ec2.AssociateRouteTableInput{
			RouteTableId: aws.String(st.RouteTableID),
			SubnetId:     aws.String(id),
		}); err != nil {
			return fmt.Errorf("create network: associate route table with %s: %w", id, err)
		}
	}
	return nil
}

// tagSpecifications tags a resource of type rt with the standard tags.
func (p *Provider) tagSpecifications(rt ec2types.ResourceType) []ec2types.TagSpecification {
	std := p.standardTags()
	tags := make([]ec2types.Tag, 0, len(std))
	for _, t := range std {
		tags = append(tags, ec2types.Tag{Key: aws.String(t.Key), Value: aws.String(t.Value)})
	}
	return []ec2types.TagSpecification{{ResourceType: rt, Tags: tags}}
}
