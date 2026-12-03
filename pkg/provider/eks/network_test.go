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
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// TestSelectZones: two available standard zones, in name order, that offer
// every requested instance type, optionally only among allowed ones. The fake
// pages offerings 2 at a time.
// Mutations: ignore NextToken -> the first row RED (the first page holds
// only t3.medium); skip the availability-zone state check -> the impaired
// row RED; count a type twice -> the duplicate row RED; drop the zone-type
// filter -> the Local Zone row RED (us-west-2-lax-1a sorts before
// us-west-2a, and EKS rejects a Local Zone); drop the sort -> the reversed
// row RED.
func TestSelectZones(t *testing.T) {
	const noTwoZones = "no two availability zones in us-west-2 offer every requested instance type " +
		"(t3.medium, g4dn.xlarge)"
	const offeringsDenied = "describe instance type offerings: api error AccessDeniedException: denied"
	cases := []struct {
		name    string
		extra   []v1alpha1.EKSNodeGroupSpec
		seed    func(f *awsfake.Fake)
		allowed []string
		want    []string
		wantErr string
	}{
		{
			name: "any zone: the first two that offer every type",
			want: []string{"us-west-2b", "us-west-2c"},
		},
		{
			name:    "only allowed zones",
			allowed: []string{"us-west-2a", "us-west-2c", "us-west-2d"},
			want:    []string{"us-west-2c", "us-west-2d"},
		},
		{
			name:    "one allowed zone is too few",
			allowed: []string{"us-west-2d"},
			wantErr: noTwoZones,
		},
		{
			name: "a zone that is not available is skipped",
			seed: func(f *awsfake.Fake) {
				f.Store.SeedAvailabilityZoneState("us-west-2b", ec2types.AvailabilityZoneStateImpaired)
			},
			want: []string{"us-west-2c", "us-west-2d"},
		},
		{
			name: "a Local Zone that offers every type is skipped",
			seed: func(f *awsfake.Fake) {
				f.Store.SeedAvailabilityZone(ec2types.AvailabilityZone{
					ZoneName: aws.String("us-west-2-lax-1a"),
					ZoneType: aws.String("local-zone"),
					State:    ec2types.AvailabilityZoneStateAvailable,
				})
				// SeedInstanceTypeZones replaces a type's zones, so the
				// standard zones are named too.
				f.Store.SeedInstanceTypeZones("t3.medium",
					"us-west-2-lax-1a", "us-west-2a", "us-west-2b", "us-west-2c", "us-west-2d")
				f.Store.SeedInstanceTypeZones("g4dn.xlarge",
					"us-west-2-lax-1a", "us-west-2b", "us-west-2c", "us-west-2d")
			},
			want: []string{"us-west-2b", "us-west-2c"},
		},
		{
			name: "zones listed in reverse name order come back in name order",
			seed: func(f *awsfake.Fake) { slices.Reverse(f.Store.AvailabilityZones) },
			want: []string{"us-west-2b", "us-west-2c"},
		},
		{
			name:  "a type two node groups use counts once",
			extra: []v1alpha1.EKSNodeGroupSpec{{Name: "cpu2", InstanceType: "t3.medium", Count: 1}},
			want:  []string{"us-west-2b", "us-west-2c"},
		},
		{
			name:    "access denied on the availability zones",
			seed:    func(f *awsfake.Fake) { f.Store.FailNext("DescribeAvailabilityZones", accessDenied()) },
			wantErr: "describe availability zones: api error AccessDeniedException: denied",
		},
		{
			name:    "access denied on the offerings",
			seed:    func(f *awsfake.Fake) { f.Store.FailNext("DescribeInstanceTypeOfferings", accessDenied()) },
			wantErr: offeringsDenied,
		},
		{
			name: "access denied on a later offerings page",
			seed: func(f *awsfake.Fake) {
				f.Store.FailNext("DescribeInstanceTypeOfferings", nil)
				f.Store.FailNext("DescribeInstanceTypeOfferings", accessDenied())
			},
			wantErr: offeringsDenied,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testutil.ValidEKSEnvironment()
			env.Spec.EKS.NodeGroups = append(env.Spec.EKS.NodeGroups,
				v1alpha1.EKSNodeGroupSpec{Name: "gpu", InstanceType: "g4dn.xlarge", Count: 1})
			env.Spec.EKS.NodeGroups = append(env.Spec.EKS.NodeGroups, tc.extra...)
			f := awsfake.New()
			f.Store.SeedInstanceTypeZones("g4dn.xlarge", "us-west-2b", "us-west-2c", "us-west-2d")
			if tc.seed != nil {
				tc.seed(f)
			}
			p, _ := newTestProvider(t, env, f)

			zones, err := p.selectZones(t.Context(), tc.allowed)
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				require.Nil(t, zones)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, zones)
		})
	}
}

// TestCreateNetwork: the VPC, its DNS attributes, the internet gateway and
// default route, and two public subnets associated with the route table, all
// tagged and all recorded. Mutation: drop MapPublicIpOnLaunch -> RED.
func TestCreateNetwork(t *testing.T) {
	zones := []string{"us-west-2a", "us-west-2b"}
	f := awsfake.New()
	p, _ := newTestProvider(t, testutil.ValidEKSEnvironment(), f)
	st := &v1alpha1.EKSStatus{}
	require.NoError(t, p.createNetwork(t.Context(), st, zones))

	// Everything created is recorded, and nothing else was created.
	require.Equal(t, []string{st.VpcID}, sortedKeys(f.Store.Vpcs))
	require.Equal(t, []string{st.InternetGatewayID}, sortedKeys(f.Store.InternetGateways))
	require.Equal(t, []string{st.RouteTableID}, sortedKeys(f.Store.RouteTables))
	require.Len(t, st.SubnetIDs, 2)
	require.Equal(t, sortedKeys(f.Store.Subnets), st.SubnetIDs)

	vpcs := inputs[*ec2.CreateVpcInput](t, f, "CreateVpc")
	require.Len(t, vpcs, 1)
	require.Equal(t, "10.0.0.0/16", aws.ToString(vpcs[0].CidrBlock))

	var vpcAttributes []string
	for _, in := range inputs[*ec2.ModifyVpcAttributeInput](t, f, "ModifyVpcAttribute") {
		if in.EnableDnsSupport != nil {
			vpcAttributes = append(vpcAttributes, fmt.Sprintf("%s EnableDnsSupport=%t",
				aws.ToString(in.VpcId), aws.ToBool(in.EnableDnsSupport.Value)))
		}
		if in.EnableDnsHostnames != nil {
			vpcAttributes = append(vpcAttributes, fmt.Sprintf("%s EnableDnsHostnames=%t",
				aws.ToString(in.VpcId), aws.ToBool(in.EnableDnsHostnames.Value)))
		}
	}
	require.Equal(t, []string{st.VpcID + " EnableDnsSupport=true", st.VpcID + " EnableDnsHostnames=true"}, vpcAttributes)

	var attachments []string
	for _, in := range inputs[*ec2.AttachInternetGatewayInput](t, f, "AttachInternetGateway") {
		attachments = append(attachments, aws.ToString(in.InternetGatewayId)+" -> "+aws.ToString(in.VpcId))
	}
	require.Equal(t, []string{st.InternetGatewayID + " -> " + st.VpcID}, attachments)

	routeTables := inputs[*ec2.CreateRouteTableInput](t, f, "CreateRouteTable")
	require.Len(t, routeTables, 1)
	require.Equal(t, st.VpcID, aws.ToString(routeTables[0].VpcId))
	var routes []string
	for _, in := range inputs[*ec2.CreateRouteInput](t, f, "CreateRoute") {
		routes = append(routes, aws.ToString(in.RouteTableId)+" "+aws.ToString(in.DestinationCidrBlock)+
			" -> "+aws.ToString(in.GatewayId))
	}
	require.Equal(t, []string{st.RouteTableID + " 0.0.0.0/0 -> " + st.InternetGatewayID}, routes)

	var subnets []string
	for _, in := range inputs[*ec2.CreateSubnetInput](t, f, "CreateSubnet") {
		subnets = append(subnets, aws.ToString(in.VpcId)+" "+aws.ToString(in.CidrBlock)+" "+aws.ToString(in.AvailabilityZone))
	}
	require.Equal(t, []string{st.VpcID + " 10.0.0.0/19 us-west-2a", st.VpcID + " 10.0.32.0/19 us-west-2b"}, subnets)
	for i, id := range st.SubnetIDs {
		require.Equal(t, zones[i], aws.ToString(f.Store.Subnets[id].AvailabilityZone))
	}

	var publicIPs []string
	for _, in := range inputs[*ec2.ModifySubnetAttributeInput](t, f, "ModifySubnetAttribute") {
		if in.MapPublicIpOnLaunch != nil && aws.ToBool(in.MapPublicIpOnLaunch.Value) {
			publicIPs = append(publicIPs, aws.ToString(in.SubnetId))
		}
	}
	require.Equal(t, st.SubnetIDs, publicIPs)

	var associations []string
	for _, in := range inputs[*ec2.AssociateRouteTableInput](t, f, "AssociateRouteTable") {
		associations = append(associations, aws.ToString(in.RouteTableId)+" -> "+aws.ToString(in.SubnetId))
	}
	require.Equal(t, []string{
		st.RouteTableID + " -> " + st.SubnetIDs[0],
		st.RouteTableID + " -> " + st.SubnetIDs[1],
	}, associations)

	// Every tag specification carries the standard tags.
	var specs []ec2types.TagSpecification
	for _, in := range inputs[*ec2.CreateVpcInput](t, f, "CreateVpc") {
		specs = append(specs, in.TagSpecifications...)
	}
	for _, in := range inputs[*ec2.CreateInternetGatewayInput](t, f, "CreateInternetGateway") {
		specs = append(specs, in.TagSpecifications...)
	}
	for _, in := range inputs[*ec2.CreateRouteTableInput](t, f, "CreateRouteTable") {
		specs = append(specs, in.TagSpecifications...)
	}
	for _, in := range inputs[*ec2.CreateSubnetInput](t, f, "CreateSubnet") {
		specs = append(specs, in.TagSpecifications...)
	}
	var tagged []string
	for _, spec := range specs {
		tags := map[string]string{}
		for _, tag := range spec.Tags {
			tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
		}
		tagged = append(tagged, fmt.Sprintf("%s Project=%s Environment=%s Name=%s",
			spec.ResourceType, tags["Project"], tags["Environment"], tags["Name"]))
	}
	require.Equal(t, []string{
		"vpc Project=holodeck Environment=cicd Name=test-eks",
		"internet-gateway Project=holodeck Environment=cicd Name=test-eks",
		"route-table Project=holodeck Environment=cicd Name=test-eks",
		"subnet Project=holodeck Environment=cicd Name=test-eks",
		"subnet Project=holodeck Environment=cicd Name=test-eks",
	}, tagged)
}

// TestCreateNetworkErrors: each call's failure is returned in its shape, and
// every resource created before it is already recorded in the status, so the
// rollback finds it. Mutations: record the internet gateway only after the
// attach -> the attach row RED; drop any one error check -> its row RED.
func TestCreateNetworkErrors(t *testing.T) {
	zones := []string{"us-west-2a", "us-west-2b"}
	vpc := func(t *testing.T, f *awsfake.Fake) string { return keyOrEmpty(t, f.Store.Vpcs) }
	igw := func(t *testing.T, f *awsfake.Fake) string { return keyOrEmpty(t, f.Store.InternetGateways) }
	rtb := func(t *testing.T, f *awsfake.Fake) string { return keyOrEmpty(t, f.Store.RouteTables) }
	subnet := func(t *testing.T, f *awsfake.Fake, i int) string {
		t.Helper()
		ids := sortedKeys(f.Store.Subnets)
		require.Greater(t, len(ids), i)
		return ids[i]
	}
	cases := []struct {
		name   string
		method string
		// passes is how many calls to method succeed before the failure.
		passes int
		want   func(t *testing.T, f *awsfake.Fake) string
	}{
		{"create vpc", "CreateVpc", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: create vpc: injected"
		}},
		{"dns support", "ModifyVpcAttribute", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: set EnableDnsSupport on " + vpc(t, f) + ": injected"
		}},
		{"dns hostnames", "ModifyVpcAttribute", 1, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: set EnableDnsHostnames on " + vpc(t, f) + ": injected"
		}},
		{"create internet gateway", "CreateInternetGateway", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: create internet gateway: injected"
		}},
		{"attach internet gateway", "AttachInternetGateway", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: attach internet gateway " + igw(t, f) + " to " + vpc(t, f) + ": injected"
		}},
		{"create route table", "CreateRouteTable", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: create route table: injected"
		}},
		{"default route", "CreateRoute", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: create default route in " + rtb(t, f) + ": injected"
		}},
		{"first subnet", "CreateSubnet", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: create subnet in us-west-2a: injected"
		}},
		{"second subnet", "CreateSubnet", 1, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: create subnet in us-west-2b: injected"
		}},
		{"first subnet public IPs", "ModifySubnetAttribute", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: enable public IPs on " + subnet(t, f, 0) + ": injected"
		}},
		{"second subnet public IPs", "ModifySubnetAttribute", 1, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: enable public IPs on " + subnet(t, f, 1) + ": injected"
		}},
		{"first association", "AssociateRouteTable", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: associate route table with " + subnet(t, f, 0) + ": injected"
		}},
		{"second association", "AssociateRouteTable", 1, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: associate route table with " + subnet(t, f, 1) + ": injected"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			for range tc.passes {
				f.Store.FailNext(tc.method, nil)
			}
			f.Store.FailNext(tc.method, errors.New("injected"))
			p, _ := newTestProvider(t, testutil.ValidEKSEnvironment(), f)
			st := &v1alpha1.EKSStatus{}

			err := p.createNetwork(t.Context(), st, zones)
			require.EqualError(t, err, tc.want(t, f))
			require.Equal(t, v1alpha1.EKSStatus{
				VpcID:             vpc(t, f),
				InternetGatewayID: igw(t, f),
				RouteTableID:      rtb(t, f),
				SubnetIDs:         sortedKeys(f.Store.Subnets),
			}, *st)
		})
	}
}
