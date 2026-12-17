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
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
)

// destructive reports whether method changes or removes a resource.
func destructive(method string) bool {
	for _, prefix := range []string{"Delete", "Detach", "Disassociate", "Terminate", "Revoke", "Release", "Deregister"} {
		if strings.HasPrefix(method, prefix) {
			return true
		}
	}
	return false
}

// destructiveCalls returns the destructive methods in the fake's call log
// from the from-th call on.
func destructiveCalls(f *awsfake.Fake, from int) []string {
	calls := []string{}
	for _, m := range f.Store.CallLog()[from:] {
		if destructive(m) {
			calls = append(calls, m)
		}
	}
	return calls
}

// nameTagSpec is the tag specification of a resource of type rt that
// carries Name=name.
func nameTagSpec(rt ec2types.ResourceType, name string) []ec2types.TagSpecification {
	return []ec2types.TagSpecification{{ResourceType: rt, Tags: []ec2types.Tag{{Key: aws.String("Name"), Value: aws.String(name)}}}}
}

// refused is the error TeardownEKS returns for owner when it deletes nothing
// because of problems.
func refused(owner string, problems ...string) string {
	return "eks environment " + owner + ": deleted nothing: " + strings.Join(problems, "; ")
}

// TestTeardownEKSDeletesNothingItDoesNotOwn: next to the environment under
// test sits a second, complete eks environment. Each row makes the status
// name a resource that is not the environment's, or puts into its VPC or
// cluster a resource the status does not record. The teardown then sends no
// destructive request, leaves both environments as they were, and names
// every problem.
// Mutations: drop the ownership check -> each row deletes -> RED; skip the
// unrecorded node group check -> the node group row deletes the cluster's
// node groups -> RED; treat an association to an unrecorded subnet as the
// table's own -> RED; drop the VPC check of the cluster -> the cluster row
// tears down the other environment's cluster -> RED; accept a recorded role
// by its Name tag alone -> the rows whose names IAM stores the same delete
// the other environment's role -> RED; skip the role name check or the
// role's cluster tag check -> its own row RED; skip the binding when the
// status records no cluster -> the rows without a cluster RED; bind a node
// role recorded without the cluster role to the cluster its name derives
// from -> the row with one role of another environment RED.
// Accepted and not asserted: a status that records no cluster and names
// another environment's cluster role, or its whole role pair, passes the
// role check when the two environment names give one Name tag; only a
// value the status records before the roles could tell them apart.
func TestTeardownEKSDeletesNothingItDoesNotOwn(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// owner and otherOwner, when set, name the environment under test
		// and the second one; by default each is named after its cluster.
		owner, otherOwner string
		// setup edits the fake or the status s, and returns the problems
		// the teardown must report.
		setup func(t *testing.T, f *awsfake.Fake, s *v1alpha1.EKSStatus, other v1alpha1.EKSStatus) []string
	}{
		{
			name: "a node group the status does not record",
			setup: func(t *testing.T, f *awsfake.Fake, s *v1alpha1.EKSStatus, _ v1alpha1.EKSStatus) []string {
				_, err := f.EKS.CreateNodegroup(t.Context(), &eks.CreateNodegroupInput{
					ClusterName: aws.String(testCluster), NodegroupName: aws.String("extra"),
					NodeRole: aws.String("arn:aws:iam::123456789012:role/holodeck/" + s.NodeRoleName), Subnets: s.SubnetIDs,
				})
				require.NoError(t, err)
				return []string{"node group ci1-abc/extra is not recorded"}
			},
		},
		{
			name: "a route table association to a subnet the status does not record",
			setup: func(t *testing.T, f *awsfake.Fake, s *v1alpha1.EKSStatus, _ v1alpha1.EKSStatus) []string {
				sn, err := f.EC2.CreateSubnet(t.Context(), &ec2.CreateSubnetInput{
					VpcId: aws.String(s.VpcID), CidrBlock: aws.String("10.0.64.0/19"),
				})
				require.NoError(t, err)
				id := aws.ToString(sn.Subnet.SubnetId)
				out, err := f.EC2.AssociateRouteTable(t.Context(), &ec2.AssociateRouteTableInput{
					RouteTableId: aws.String(s.RouteTableID), SubnetId: aws.String(id),
				})
				require.NoError(t, err)
				return []string{
					fmt.Sprintf("subnet %s in vpc %s is not recorded", id, s.VpcID),
					fmt.Sprintf("route table %s has association %s to subnet %s, which is not recorded",
						s.RouteTableID, aws.ToString(out.AssociationId), id),
				}
			},
		},
		{
			name: "a second route table in the VPC",
			setup: func(t *testing.T, f *awsfake.Fake, s *v1alpha1.EKSStatus, _ v1alpha1.EKSStatus) []string {
				rt, err := f.EC2.CreateRouteTable(t.Context(), &ec2.CreateRouteTableInput{VpcId: aws.String(s.VpcID)})
				require.NoError(t, err)
				return []string{fmt.Sprintf("route table %s in vpc %s is not recorded", aws.ToString(rt.RouteTable.RouteTableId), s.VpcID)}
			},
		},
		{
			name: "another cluster in the VPC",
			setup: func(t *testing.T, f *awsfake.Fake, s *v1alpha1.EKSStatus, _ v1alpha1.EKSStatus) []string {
				_, err := f.EKS.CreateCluster(t.Context(), &eks.CreateClusterInput{
					Name:               aws.String("ci9-intruder"),
					RoleArn:            aws.String("arn:aws:iam::123456789012:role/holodeck/" + s.ClusterRoleName),
					ResourcesVpcConfig: &ekstypes.VpcConfigRequest{SubnetIds: s.SubnetIDs},
				})
				require.NoError(t, err)
				return []string{fmt.Sprintf("eks cluster ci9-intruder in vpc %s is not recorded", s.VpcID)}
			},
		},
		{
			// A create killed during CreateCluster, written before the
			// cluster name was recorded first.
			name: "the status records the VPC but not the cluster in it",
			setup: func(t *testing.T, _ *awsfake.Fake, s *v1alpha1.EKSStatus, _ v1alpha1.EKSStatus) []string {
				s.ClusterName, s.ClusterARN, s.NodeGroups = "", "", nil
				return []string{fmt.Sprintf("eks cluster ci1-abc in vpc %s is not recorded", s.VpcID)}
			},
		},
		{
			name: "the VPC is tagged for another environment",
			setup: func(t *testing.T, f *awsfake.Fake, s *v1alpha1.EKSStatus, _ v1alpha1.EKSStatus) []string {
				f.Store.Vpcs[s.VpcID].Tags = []ec2types.Tag{{Key: aws.String("Name"), Value: aws.String("someone-else")}}
				return []string{fmt.Sprintf(`vpc %s is tagged Name="someone-else", not "ci1-abc"`, s.VpcID)}
			},
		},
		{
			name: "the status names another environment's VPC",
			setup: func(t *testing.T, _ *awsfake.Fake, s *v1alpha1.EKSStatus, other v1alpha1.EKSStatus) []string {
				own := s.VpcID
				s.VpcID = other.VpcID
				return []string{
					fmt.Sprintf(`vpc %s is tagged Name="ci2-other", not "ci1-abc"`, other.VpcID),
					fmt.Sprintf("eks cluster ci1-abc is in vpc %s, not %s", own, other.VpcID),
				}
			},
		},
		{
			name: "the status names another environment's cluster",
			setup: func(t *testing.T, _ *awsfake.Fake, s *v1alpha1.EKSStatus, other v1alpha1.EKSStatus) []string {
				s.ClusterName = otherCluster
				return []string{
					fmt.Sprintf("eks cluster ci1-abc in vpc %s is not recorded", s.VpcID),
					fmt.Sprintf("eks cluster ci2-other is in vpc %s, not %s", other.VpcID, s.VpcID),
					"iam role ci1-abc-eks-cluster is not ci2-other-eks-cluster, the cluster role of eks cluster ci2-other",
					"iam role ci1-abc-eks-node is not ci2-other-eks-node, the node role of eks cluster ci2-other",
				}
			},
		},
		{
			// The subnet the status no longer names carries the
			// environment's Name tag in its VPC, so it is the environment's.
			name: "the status names another environment's subnet",
			setup: func(t *testing.T, _ *awsfake.Fake, s *v1alpha1.EKSStatus, other v1alpha1.EKSStatus) []string {
				s.SubnetIDs = []string{other.SubnetIDs[0], s.SubnetIDs[1]}
				return []string{
					fmt.Sprintf("subnet %s is in vpc %s, not %s", other.SubnetIDs[0], other.VpcID, s.VpcID),
				}
			},
		},
		{
			// The route table the status no longer names carries the
			// environment's Name tag in its VPC, so it is the environment's.
			name: "the status names another environment's route table",
			setup: func(t *testing.T, _ *awsfake.Fake, s *v1alpha1.EKSStatus, other v1alpha1.EKSStatus) []string {
				s.RouteTableID = other.RouteTableID
				return []string{
					fmt.Sprintf("route table %s is in vpc %s, not %s", other.RouteTableID, other.VpcID, s.VpcID),
				}
			},
		},
		{
			name: "a subnet in the VPC tagged for another environment",
			setup: func(t *testing.T, f *awsfake.Fake, s *v1alpha1.EKSStatus, _ v1alpha1.EKSStatus) []string {
				sn, err := f.EC2.CreateSubnet(t.Context(), &ec2.CreateSubnetInput{
					VpcId: aws.String(s.VpcID), CidrBlock: aws.String("10.0.64.0/19"),
					TagSpecifications: nameTagSpec(ec2types.ResourceTypeSubnet, otherCluster),
				})
				require.NoError(t, err)
				return []string{fmt.Sprintf("subnet %s in vpc %s is not recorded", aws.ToString(sn.Subnet.SubnetId), s.VpcID)}
			},
		},
		{
			name: "a route table in the VPC tagged for another environment",
			setup: func(t *testing.T, f *awsfake.Fake, s *v1alpha1.EKSStatus, _ v1alpha1.EKSStatus) []string {
				rt, err := f.EC2.CreateRouteTable(t.Context(), &ec2.CreateRouteTableInput{
					VpcId:             aws.String(s.VpcID),
					TagSpecifications: nameTagSpec(ec2types.ResourceTypeRouteTable, otherCluster),
				})
				require.NoError(t, err)
				return []string{fmt.Sprintf("route table %s in vpc %s is not recorded", aws.ToString(rt.RouteTable.RouteTableId), s.VpcID)}
			},
		},
		{
			name: "the status names another environment's internet gateway",
			setup: func(t *testing.T, _ *awsfake.Fake, s *v1alpha1.EKSStatus, other v1alpha1.EKSStatus) []string {
				own := s.InternetGatewayID
				s.InternetGatewayID = other.InternetGatewayID
				return []string{
					fmt.Sprintf("internet gateway %s attached to vpc %s is not recorded", own, s.VpcID),
					fmt.Sprintf("internet gateway %s is attached to vpc %s, not %s", other.InternetGatewayID, other.VpcID, s.VpcID),
				}
			},
		},
		{
			name: "the recorded internet gateway is detached and tagged for another environment",
			setup: func(t *testing.T, f *awsfake.Fake, s *v1alpha1.EKSStatus, _ v1alpha1.EKSStatus) []string {
				detachInternetGateway(t, f, *s)
				f.Store.InternetGateways[s.InternetGatewayID].Tags = []ec2types.Tag{{Key: aws.String("Name"), Value: aws.String("someone-else")}}
				return []string{fmt.Sprintf(`internet gateway %s is tagged Name="someone-else", not "ci1-abc"`, s.InternetGatewayID)}
			},
		},
		{
			// The recorded VPC being gone makes the check accept the VPC,
			// so the recorded gateway, which the teardown deletes by ID,
			// must still carry the environment's name.
			name: "the recorded VPC is gone and the recorded internet gateway is another environment's",
			setup: func(t *testing.T, f *awsfake.Fake, s *v1alpha1.EKSStatus, other v1alpha1.EKSStatus) []string {
				gone := *s
				require.NoError(t, newTestCleaner(t, f).TeardownEKS(t.Context(), &gone, testCluster))
				require.NotContains(t, f.Store.Vpcs, s.VpcID)
				detachInternetGateway(t, f, other)
				s.InternetGatewayID = other.InternetGatewayID
				return []string{fmt.Sprintf(`internet gateway %s is tagged Name="ci2-other", not "ci1-abc"`, other.InternetGatewayID)}
			},
		},
		{
			name: "the status names another environment's role",
			setup: func(t *testing.T, _ *awsfake.Fake, s *v1alpha1.EKSStatus, other v1alpha1.EKSStatus) []string {
				s.NodeRoleName = other.NodeRoleName
				return []string{`iam role ci2-other-eks-node is tagged Name="ci2-other", not "ci1-abc"`}
			},
		},
		{
			// IAM tag values allow fewer characters than names, so both
			// environments' roles carry Name="gpu-test_a100_".
			name:  "the status names the role of an environment whose name IAM stores the same",
			owner: "gpu-test[a100]", otherOwner: "gpu-test(a100)",
			setup: func(t *testing.T, _ *awsfake.Fake, s *v1alpha1.EKSStatus, other v1alpha1.EKSStatus) []string {
				s.NodeRoleName = other.NodeRoleName
				return []string{"iam role ci2-other-eks-node is not ci1-abc-eks-node, the node role of eks cluster ci1-abc"}
			},
		},
		{
			name:  "two environments of one name, each status naming the other's role",
			owner: "gpu-test", otherOwner: "gpu-test",
			setup: func(t *testing.T, f *awsfake.Fake, s *v1alpha1.EKSStatus, other v1alpha1.EKSStatus) []string {
				s.NodeRoleName, other.NodeRoleName = other.NodeRoleName, s.NodeRoleName
				from := f.Store.CallCount()
				err := newTestCleaner(t, f).TeardownEKS(t.Context(), &other, "gpu-test")
				require.EqualError(t, err, refused("gpu-test",
					"iam role ci1-abc-eks-node is not ci2-other-eks-node, the node role of eks cluster ci2-other"))
				require.Empty(t, destructiveCalls(f, from))
				return []string{"iam role ci2-other-eks-node is not ci1-abc-eks-node, the node role of eks cluster ci1-abc"}
			},
		},
		{
			// A status that records roles but no cluster, as a create that
			// stopped before the cluster step leaves, binds them to the
			// cluster the cluster role's name derives from.
			name:  "the status records no cluster and names roles of two clusters",
			owner: "gpu-test[a100]", otherOwner: "gpu-test(a100)",
			setup: func(t *testing.T, _ *awsfake.Fake, s *v1alpha1.EKSStatus, other v1alpha1.EKSStatus) []string {
				s.ClusterName = ""
				s.NodeRoleName = other.NodeRoleName
				return []string{
					fmt.Sprintf("eks cluster ci1-abc in vpc %s is not recorded", s.VpcID),
					"iam role ci2-other-eks-node is not ci1-abc-eks-node, the node role of eks cluster ci1-abc",
				}
			},
		},
		{
			name: "the status records no cluster and a role not named for one",
			setup: func(t *testing.T, f *awsfake.Fake, s *v1alpha1.EKSStatus, _ v1alpha1.EKSStatus) []string {
				_, err := f.IAM.CreateRole(t.Context(), &iam.CreateRoleInput{
					RoleName: aws.String("ci1-abc-admin"), Path: aws.String("/holodeck/"),
					AssumeRolePolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[]}`),
					Tags:                     []iamtypes.Tag{{Key: aws.String("Name"), Value: aws.String(testCluster)}},
				})
				require.NoError(t, err)
				s.ClusterName, s.ClusterRoleName, s.NodeRoleName = "", "ci1-abc-admin", ""
				return []string{
					fmt.Sprintf("eks cluster ci1-abc in vpc %s is not recorded", s.VpcID),
					"iam role ci1-abc-admin belongs to no recorded cluster",
				}
			},
		},
		{
			// Create records the cluster role first, so a node role alone
			// was never recorded by it.
			name:  "the status records no cluster and one role of another environment",
			owner: "gpu-test[a100]", otherOwner: "gpu-test(a100)",
			setup: func(t *testing.T, _ *awsfake.Fake, s *v1alpha1.EKSStatus, other v1alpha1.EKSStatus) []string {
				s.ClusterName, s.ClusterRoleName, s.NodeRoleName = "", "", other.NodeRoleName
				return []string{
					fmt.Sprintf("eks cluster ci1-abc in vpc %s is not recorded", s.VpcID),
					"iam role ci2-other-eks-node belongs to no recorded cluster",
				}
			},
		},
		{
			name: "the status records no cluster and a role without the cluster tag",
			setup: func(t *testing.T, f *awsfake.Fake, s *v1alpha1.EKSStatus, _ v1alpha1.EKSStatus) []string {
				role := f.Store.Roles[s.NodeRoleName]
				role.Tags = slices.DeleteFunc(role.Tags, func(tag iamtypes.Tag) bool {
					return aws.ToString(tag.Key) == "holodeck.nvidia.com/cluster"
				})
				s.ClusterName = ""
				return []string{
					fmt.Sprintf("eks cluster ci1-abc in vpc %s is not recorded", s.VpcID),
					`iam role ci1-abc-eks-node is tagged holodeck.nvidia.com/cluster="", not "ci1-abc"`,
				}
			},
		},
		{
			name: "a recorded role tagged for another cluster",
			setup: func(t *testing.T, f *awsfake.Fake, s *v1alpha1.EKSStatus, _ v1alpha1.EKSStatus) []string {
				for i, tag := range f.Store.Roles[s.NodeRoleName].Tags {
					if aws.ToString(tag.Key) == "holodeck.nvidia.com/cluster" {
						f.Store.Roles[s.NodeRoleName].Tags[i].Value = aws.String(otherCluster)
					}
				}
				return []string{`iam role ci1-abc-eks-node is tagged holodeck.nvidia.com/cluster="ci2-other", not "ci1-abc"`}
			},
		},
		{
			name: "a recorded role the create does not name for the cluster",
			setup: func(t *testing.T, f *awsfake.Fake, s *v1alpha1.EKSStatus, _ v1alpha1.EKSStatus) []string {
				_, err := f.IAM.CreateRole(t.Context(), &iam.CreateRoleInput{
					RoleName: aws.String("ci1-abc-admin"), Path: aws.String("/holodeck/"),
					AssumeRolePolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[]}`),
					Tags: []iamtypes.Tag{
						{Key: aws.String("Name"), Value: aws.String(testCluster)},
						{Key: aws.String("holodeck.nvidia.com/cluster"), Value: aws.String(testCluster)},
					},
				})
				require.NoError(t, err)
				s.NodeRoleName = "ci1-abc-admin"
				return []string{"iam role ci1-abc-admin is not ci1-abc-eks-node, the node role of eks cluster ci1-abc"}
			},
		},
		{
			name: "a recorded role outside the holodeck path",
			setup: func(t *testing.T, f *awsfake.Fake, s *v1alpha1.EKSStatus, _ v1alpha1.EKSStatus) []string {
				f.Store.Roles[s.ClusterRoleName].Path = aws.String("/")
				return []string{`iam role ci1-abc-eks-cluster has path "/", not "/holodeck/"`}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			owner, otherOwner := testCluster, otherCluster
			if tc.owner != "" {
				owner, otherOwner = tc.owner, tc.otherOwner
			}
			f := awsfake.New()
			f.Store.StrictDependencies()
			s := f.SeedEKSEnvironmentNamed(testRegion, testCluster, owner)
			other := f.SeedEKSEnvironmentNamed(testRegion, otherCluster, otherOwner)
			problems := tc.setup(t, f, &s, other)
			before := f.Store.ResourceCounts()
			from := f.Store.CallCount()

			err := newTestCleaner(t, f).TeardownEKS(t.Context(), &s, owner)

			require.EqualError(t, err, refused(owner, problems...))
			require.Empty(t, destructiveCalls(f, from))
			require.Equal(t, before, f.Store.ResourceCounts())
		})
	}
}

// TestTeardownEKSOwnershipCheckErrors: a describe the ownership check needs
// that fails stops the teardown before any destructive request.
// Mutation: read a failed describe as "gone" -> the teardown deletes -> RED.
func TestTeardownEKSOwnershipCheckErrors(t *testing.T) {
	t.Parallel()
	const denied = ": api error AccessDeniedException: denied"
	// elsewhere records a resource of the second environment in s, so the
	// check describes it by ID after the VPC-wide describe.
	elsewhere := func(edit func(s *v1alpha1.EKSStatus, other v1alpha1.EKSStatus)) func(*testing.T, *awsfake.Fake, *v1alpha1.EKSStatus) {
		return func(_ *testing.T, f *awsfake.Fake, s *v1alpha1.EKSStatus) {
			edit(s, f.SeedEKSEnvironment(testRegion, otherCluster))
		}
	}
	tests := []struct {
		name   string
		method string
		// prepare, when set, edits the fake or s; passes is how many calls
		// to method go through before the failure.
		prepare func(t *testing.T, f *awsfake.Fake, s *v1alpha1.EKSStatus)
		passes  int
		want    func(s v1alpha1.EKSStatus) string
	}{
		{name: "DescribeVpcs", method: "DescribeVpcs",
			want: func(s v1alpha1.EKSStatus) string { return "describe vpc " + s.VpcID }},
		{name: "DescribeSubnets", method: "DescribeSubnets",
			want: func(s v1alpha1.EKSStatus) string { return "describe subnets in vpc " + s.VpcID }},
		{
			name: "DescribeSubnets of a recorded subnet outside the VPC", method: "DescribeSubnets", passes: 1,
			prepare: elsewhere(func(s *v1alpha1.EKSStatus, other v1alpha1.EKSStatus) {
				s.SubnetIDs = append(s.SubnetIDs, other.SubnetIDs[0])
			}),
			want: func(s v1alpha1.EKSStatus) string { return "describe subnet " + s.SubnetIDs[2] },
		},
		{name: "DescribeRouteTables", method: "DescribeRouteTables",
			want: func(s v1alpha1.EKSStatus) string { return "describe route tables in vpc " + s.VpcID }},
		{
			name: "DescribeRouteTables of a recorded table outside the VPC", method: "DescribeRouteTables", passes: 1,
			prepare: elsewhere(func(s *v1alpha1.EKSStatus, other v1alpha1.EKSStatus) {
				s.RouteTableID = other.RouteTableID
			}),
			want: func(s v1alpha1.EKSStatus) string { return "describe route table " + s.RouteTableID },
		},
		{name: "DescribeInternetGateways", method: "DescribeInternetGateways",
			want: func(s v1alpha1.EKSStatus) string { return "describe internet gateways attached to vpc " + s.VpcID }},
		{
			name: "DescribeInternetGateways of the detached recorded gateway", method: "DescribeInternetGateways", passes: 1,
			prepare: func(t *testing.T, f *awsfake.Fake, s *v1alpha1.EKSStatus) { detachInternetGateway(t, f, *s) },
			want:    func(s v1alpha1.EKSStatus) string { return "describe internet gateway " + s.InternetGatewayID },
		},
		{name: "ListClusters", method: "ListClusters",
			want: func(v1alpha1.EKSStatus) string { return "list clusters" }},
		{name: "DescribeCluster", method: "DescribeCluster",
			want: func(v1alpha1.EKSStatus) string { return "describe eks cluster ci1-abc" }},
		{name: "ListNodegroups", method: "ListNodegroups",
			want: func(v1alpha1.EKSStatus) string { return "list node groups of eks cluster ci1-abc" }},
		{name: "GetRole", method: "GetRole",
			want: func(v1alpha1.EKSStatus) string { return "get iam role ci1-abc-eks-cluster" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := awsfake.New()
			s := f.SeedEKSEnvironment(testRegion, testCluster)
			if tc.prepare != nil {
				tc.prepare(t, f, &s)
			}
			for range tc.passes {
				f.Store.FailNext(tc.method, nil)
			}
			f.Store.FailNext(tc.method, accessDenied())
			before := f.Store.ResourceCounts()
			from := f.Store.CallCount()

			err := newTestCleaner(t, f).TeardownEKS(t.Context(), &s, testCluster)

			require.EqualError(t, err, "check eks environment ci1-abc: "+tc.want(s)+denied)
			require.Empty(t, destructiveCalls(f, from))
			require.Equal(t, before, f.Store.ResourceCounts())
		})
	}
}

// TestTeardownEKSRequiresOwner: an empty owner would match every resource
// that has no Name tag, so the teardown refuses it before any call.
// Mutation: drop the empty-owner guard -> AWS calls are made -> RED.
func TestTeardownEKSRequiresOwner(t *testing.T) {
	t.Parallel()
	f := awsfake.New()
	s := f.SeedEKSEnvironment(testRegion, testCluster)

	err := newTestCleaner(t, f).TeardownEKS(t.Context(), &s, "")

	require.EqualError(t, err, "check eks environment: the owner name is empty")
	require.Zero(t, f.Store.CallCount())
}

// TestTeardownEKSLeavesTheNeighbourIntact: the teardown of an environment
// whose status and tags are its own deletes it to the last resource
// (VerifyEKSTeardown passes), next to a second environment in the same
// region: the store holds after the teardown what it held with only the
// neighbour seeded.
// Mutation: count the neighbour's resources as unrecorded -> refused -> RED.
func TestTeardownEKSLeavesTheNeighbourIntact(t *testing.T) {
	t.Parallel()
	f := awsfake.New()
	f.Store.StrictDependencies()
	f.SeedEKSEnvironment(testRegion, otherCluster)
	before := f.Store.ResourceCounts()
	s := f.SeedEKSEnvironment(testRegion, testCluster)

	require.NoError(t, newTestCleaner(t, f).TeardownEKS(t.Context(), &s, testCluster))

	require.Equal(t, before, f.Store.ResourceCounts())
	require.NoError(t, newTestCleaner(t, f).VerifyEKSTeardown(t.Context(), &s))
}

// TestTeardownEKSComparesRoleTagsAsIAMStoresThem: IAM tag values allow
// fewer characters than EC2 and EKS ones, so the roles of an environment
// named "gpu-test[a100]" carry Name="gpu-test_a100_" while its VPC and
// cluster carry the name unchanged. The teardown compares each role with
// the name as IAM stores it and deletes the whole environment.
// Mutation: compare the role tag with the name unchanged -> deleted
// nothing -> RED.
func TestTeardownEKSComparesRoleTagsAsIAMStoresThem(t *testing.T) {
	t.Parallel()
	const owner = "gpu-test[a100]"
	f := awsfake.New()
	f.Store.StrictDependencies()
	s := f.SeedEKSEnvironmentNamed(testRegion, "ci7-cluster", owner)
	role := f.Store.Roles[s.ClusterRoleName]
	require.Contains(t, role.Tags, iamtypes.Tag{Key: aws.String("Name"), Value: aws.String("gpu-test_a100_")})

	require.NoError(t, newTestCleaner(t, f).TeardownEKS(t.Context(), &s, owner))

	require.True(t, f.Store.Empty(), "left after the teardown: %v", f.Store.ResourceCounts())
}
