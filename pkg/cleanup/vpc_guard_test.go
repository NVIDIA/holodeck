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

package cleanup_test

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancing"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/pkg/cleanup"
)

// TestScopedWritesRefuseUnverifiedTargets: each write a VPC cleanup makes
// checks its own target against what the cleanup verified, so a write to
// a resource of another environment, in or out of the VPC, is refused with
// the resource named and never reaches AWS, whatever the delete steps ask.
// Each row targets what a mutated check lets through.
// Mutations: drop any allow() check of instances, subnets, route tables,
// associations, internet gateways, load balancers, listeners, target
// groups, classic load balancers, eks clusters, node groups or roles ->
// its row writes -> RED; drop the VPC check of DetachInternetGateway or
// DeleteVpc, the main route table check, the network interface vpc,
// subnet or security group checks, or the volume owner check -> its row
// writes -> RED.
func TestScopedWritesRefuseUnverifiedTargets(t *testing.T) {
	notVerified := func(kind, id string, e guardEnv) string {
		return kind + " " + id + " was not verified as part of vpc " + e.main.vpc
	}
	const (
		foreignLB       = "arn:aws:elasticloadbalancing:us-west-2:123456789012:loadbalancer/net/ci-other-nlb/abc"
		foreignListener = "arn:aws:elasticloadbalancing:us-west-2:123456789012:listener/net/ci-other-nlb/abc/def"
		foreignTG       = "arn:aws:elasticloadbalancing:us-west-2:123456789012:targetgroup/ci-other-tg/abc"
	)
	tests := []struct {
		name string
		// seed adds what the row writes to, after the cleanup verified the
		// VPC, and returns its ID.
		seed func(f *awsfake.Fake, e guardEnv) string
		call func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, id string) error
		want func(e guardEnv, id string) string
	}{
		{
			name: "instance of another environment",
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, _ string) error {
				_, err := c.EC2.TerminateInstances(ctx, &ec2.TerminateInstancesInput{InstanceIds: []string{e.main.instance, e.foreign.instance}})
				return err
			},
			want: func(e guardEnv, _ string) string { return notVerified("instance", e.foreign.instance, e) },
		},
		{
			name: "network interface moved to another security group",
			seed: func(f *awsfake.Fake, e guardEnv) string {
				return putInterface(f, "eni-main", e.main.vpc, e.main.subnet)
			},
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, id string) error {
				_, err := c.EC2.ModifyNetworkInterfaceAttribute(ctx, &ec2.ModifyNetworkInterfaceAttributeInput{
					NetworkInterfaceId: aws.String(id), Groups: []string{e.main.defaultSG, e.foreign.sg},
				})
				return err
			},
			want: func(e guardEnv, _ string) string { return notVerified("security group", e.foreign.sg, e) },
		},
		{
			name: "network interface in a subnet that was not verified",
			seed: func(f *awsfake.Fake, e guardEnv) string {
				return putInterface(f, "eni-loose", e.main.vpc, "subnet-loose")
			},
			call: deleteInterface,
			want: func(e guardEnv, id string) string {
				return "network interface " + id + `: subnet "subnet-loose" was not verified as part of vpc ` + e.main.vpc
			},
		},
		{
			name: "network interface in another vpc",
			seed: func(f *awsfake.Fake, e guardEnv) string {
				return putInterface(f, "eni-elsewhere", e.foreign.vpc, e.foreign.subnet)
			},
			call: deleteInterface,
			want: func(e guardEnv, id string) string {
				return "network interface " + id + `: vpc is "` + e.foreign.vpc + `", not "` + e.main.vpc + `"`
			},
		},
		{
			name: "ingress of another security group",
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, _ string) error {
				_, err := c.EC2.RevokeSecurityGroupIngress(ctx, &ec2.RevokeSecurityGroupIngressInput{GroupId: aws.String(e.foreign.sg)})
				return err
			},
			want: func(e guardEnv, _ string) string { return notVerified("security group", e.foreign.sg, e) },
		},
		{
			name: "egress of another security group",
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, _ string) error {
				_, err := c.EC2.RevokeSecurityGroupEgress(ctx, &ec2.RevokeSecurityGroupEgressInput{GroupId: aws.String(e.foreign.sg)})
				return err
			},
			want: func(e guardEnv, _ string) string { return notVerified("security group", e.foreign.sg, e) },
		},
		{
			name: "another security group",
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, _ string) error {
				_, err := c.EC2.DeleteSecurityGroup(ctx, &ec2.DeleteSecurityGroupInput{GroupId: aws.String(e.foreign.sg)})
				return err
			},
			want: func(e guardEnv, _ string) string { return notVerified("security group", e.foreign.sg, e) },
		},
		{
			name: "subnet of another environment",
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, _ string) error {
				_, err := c.EC2.DeleteSubnet(ctx, &ec2.DeleteSubnetInput{SubnetId: aws.String(e.foreign.subnet)})
				return err
			},
			want: func(e guardEnv, _ string) string { return notVerified("subnet", e.foreign.subnet, e) },
		},
		{
			name: "association moved to a route table that is not main",
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, _ string) error {
				_, err := c.EC2.ReplaceRouteTableAssociation(ctx, &ec2.ReplaceRouteTableAssociationInput{
					AssociationId: aws.String(e.main.assoc), RouteTableId: aws.String(e.foreign.rtb),
				})
				return err
			},
			want: func(e guardEnv, _ string) string { return notVerified("main route table", e.foreign.rtb, e) },
		},
		{
			name: "association of another environment replaced",
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, _ string) error {
				_, err := c.EC2.ReplaceRouteTableAssociation(ctx, &ec2.ReplaceRouteTableAssociationInput{
					AssociationId: aws.String(e.foreign.assoc), RouteTableId: aws.String(e.main.mainRtb),
				})
				return err
			},
			want: func(e guardEnv, _ string) string { return notVerified("route table association", e.foreign.assoc, e) },
		},
		{
			name: "association of another environment removed",
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, _ string) error {
				_, err := c.EC2.DisassociateRouteTable(ctx, &ec2.DisassociateRouteTableInput{AssociationId: aws.String(e.foreign.assoc)})
				return err
			},
			want: func(e guardEnv, _ string) string { return notVerified("route table association", e.foreign.assoc, e) },
		},
		{
			name: "route table of another environment",
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, _ string) error {
				_, err := c.EC2.DeleteRouteTable(ctx, &ec2.DeleteRouteTableInput{RouteTableId: aws.String(e.foreign.rtb)})
				return err
			},
			want: func(e guardEnv, _ string) string { return notVerified("route table", e.foreign.rtb, e) },
		},
		{
			name: "internet gateway of another environment detached",
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, _ string) error {
				_, err := c.EC2.DetachInternetGateway(ctx, &ec2.DetachInternetGatewayInput{
					InternetGatewayId: aws.String(e.foreign.igw), VpcId: aws.String(e.main.vpc),
				})
				return err
			},
			want: func(e guardEnv, _ string) string { return notVerified("internet gateway", e.foreign.igw, e) },
		},
		{
			name: "internet gateway detached from another vpc",
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, _ string) error {
				_, err := c.EC2.DetachInternetGateway(ctx, &ec2.DetachInternetGatewayInput{
					InternetGatewayId: aws.String(e.main.igw), VpcId: aws.String(e.foreign.vpc),
				})
				return err
			},
			want: func(e guardEnv, _ string) string { return notVerified("vpc", e.foreign.vpc, e) },
		},
		{
			name: "internet gateway of another environment deleted",
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, _ string) error {
				_, err := c.EC2.DeleteInternetGateway(ctx, &ec2.DeleteInternetGatewayInput{InternetGatewayId: aws.String(e.foreign.igw)})
				return err
			},
			want: func(e guardEnv, _ string) string { return notVerified("internet gateway", e.foreign.igw, e) },
		},
		{
			name: "another vpc",
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, _ string) error {
				_, err := c.EC2.DeleteVpc(ctx, &ec2.DeleteVpcInput{VpcId: aws.String(e.foreign.vpc)})
				return err
			},
			want: func(e guardEnv, _ string) string { return notVerified("vpc", e.foreign.vpc, e) },
		},
		{
			name: "volume of another cluster",
			seed: func(f *awsfake.Fake, e guardEnv) string {
				return f.Store.SeedVolume(ec2types.Volume{
					AvailabilityZone: aws.String(testRegion + "a"), State: ec2types.VolumeStateAvailable,
					Tags: []ec2types.Tag{{Key: aws.String("kubernetes.io/cluster/ci-other"), Value: aws.String("owned")}},
				})
			},
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, id string) error {
				_, err := c.EC2.DeleteVolume(ctx, &ec2.DeleteVolumeInput{VolumeId: aws.String(id)})
				return err
			},
			want: func(e guardEnv, id string) string { return notVerified("volume", id, e) },
		},
		{
			name: "load balancer of another environment",
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, _ string) error {
				_, err := c.ELBv2.DeleteLoadBalancer(ctx, &elasticloadbalancingv2.DeleteLoadBalancerInput{LoadBalancerArn: aws.String(foreignLB)})
				return err
			},
			want: func(e guardEnv, _ string) string { return notVerified("load balancer", foreignLB, e) },
		},
		{
			name: "listener of another environment",
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, _ string) error {
				_, err := c.ELBv2.DeleteListener(ctx, &elasticloadbalancingv2.DeleteListenerInput{ListenerArn: aws.String(foreignListener)})
				return err
			},
			want: func(e guardEnv, _ string) string { return notVerified("listener", foreignListener, e) },
		},
		{
			name: "target group of another environment",
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, _ string) error {
				_, err := c.ELBv2.DeleteTargetGroup(ctx, &elasticloadbalancingv2.DeleteTargetGroupInput{TargetGroupArn: aws.String(foreignTG)})
				return err
			},
			want: func(e guardEnv, _ string) string { return notVerified("target group", foreignTG, e) },
		},
		{
			name: "classic load balancer of another environment",
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, _ string) error {
				_, err := c.ELB.DeleteLoadBalancer(ctx, &elasticloadbalancing.DeleteLoadBalancerInput{LoadBalancerName: aws.String("ci-other-classic")})
				return err
			},
			want: func(e guardEnv, _ string) string { return notVerified("classic load balancer", "ci-other-classic", e) },
		},
		{
			name: "eks cluster of another environment",
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, _ string) error {
				_, err := c.EKS.DeleteCluster(ctx, &eks.DeleteClusterInput{Name: aws.String("ci-other")})
				return err
			},
			want: func(e guardEnv, _ string) string { return notVerified("eks cluster", "ci-other", e) },
		},
		{
			name: "node group of another environment",
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, _ string) error {
				_, err := c.EKS.DeleteNodegroup(ctx, &eks.DeleteNodegroupInput{ClusterName: aws.String("ci-other"), NodegroupName: aws.String("ng")})
				return err
			},
			want: func(e guardEnv, _ string) string { return notVerified("node group", "ci-other/ng", e) },
		},
		{
			name: "policy of a role of another environment",
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, _ string) error {
				_, err := c.IAM.DetachRolePolicy(ctx, &iam.DetachRolePolicyInput{
					RoleName: aws.String("ci-other-eks-node"), PolicyArn: aws.String(clusterPolicy),
				})
				return err
			},
			want: func(e guardEnv, _ string) string { return notVerified("iam role", "ci-other-eks-node", e) },
		},
		{
			name: "role of another environment",
			call: func(ctx context.Context, c cleanup.ScopedClients, e guardEnv, _ string) error {
				_, err := c.IAM.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: aws.String("ci-other-eks-node")})
				return err
			},
			want: func(e guardEnv, _ string) string { return notVerified("iam role", "ci-other-eks-node", e) },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			main, foreign := seedSweep(t, f, nil)
			e := guardEnv{main: main, foreign: foreign}
			clients, err := newSweepCleaner(t, f, serveGitHub(t, finishedRun())).VerifiedClients(t.Context(), main.vpc)
			require.NoError(t, err)
			var id string
			if tc.seed != nil {
				id = tc.seed(f, e)
			}
			from := len(f.Store.CallLog())

			err = tc.call(t.Context(), clients, e, id)

			require.EqualError(t, err, tc.want(e, id))
			assert.Equal(t, []string{}, writesSince(f, from))
			requireIntact(t, f, main)
			requireIntact(t, f, foreign)
		})
	}
}

// guardEnv is the environment under test and another run's.
type guardEnv struct{ main, foreign sweepEnv }

// putInterface stores an available network interface of sweepAccount
// with ID id in vpc and subnet, and returns id.
func putInterface(f *awsfake.Fake, id, vpc, subnet string) string {
	f.Store.NetworkInterfaces[id] = &ec2types.NetworkInterface{
		NetworkInterfaceId: aws.String(id), VpcId: aws.String(vpc), SubnetId: aws.String(subnet),
		Status: ec2types.NetworkInterfaceStatusAvailable, OwnerId: aws.String(sweepAccount),
	}
	return id
}

func deleteInterface(ctx context.Context, c cleanup.ScopedClients, _ guardEnv, id string) error {
	_, err := c.EC2.DeleteNetworkInterface(ctx, &ec2.DeleteNetworkInterfaceInput{NetworkInterfaceId: aws.String(id)})
	return err
}
