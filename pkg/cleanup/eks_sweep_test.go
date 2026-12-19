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
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/pkg/cleanup"
)

// clusterPolicy is the managed policy every seeded sweep role has attached,
// so a delete must detach it first.
const clusterPolicy = "arn:aws:iam::aws:policy/AmazonEKSClusterPolicy"

// testRole is an IAM role for the tests below.
type testRole struct {
	name, path string
	// cluster and region are the holodeck.nvidia.com/cluster and
	// holodeck.nvidia.com/region tags; an empty value omits the tag.
	cluster, region string
	// age is how long before now the role was created.
	age time.Duration
}

// seedRole creates r through the fake, created r.age before now, with its
// tags and clusterPolicy attached, and returns its ARN.
func seedRole(t *testing.T, f *awsfake.Fake, now time.Time, r testRole) string {
	t.Helper()
	f.Store.SetClock(func() time.Time { return now.Add(-r.age) })
	defer f.Store.SetClock(nil)
	var tags []iamtypes.Tag
	if r.cluster != "" {
		tags = append(tags, iamtypes.Tag{Key: aws.String("holodeck.nvidia.com/cluster"), Value: aws.String(r.cluster)})
	}
	if r.region != "" {
		tags = append(tags, iamtypes.Tag{Key: aws.String("holodeck.nvidia.com/region"), Value: aws.String(r.region)})
	}
	out, err := f.IAM.CreateRole(t.Context(), &iam.CreateRoleInput{
		RoleName: aws.String(r.name), Path: aws.String(r.path),
		AssumeRolePolicyDocument: aws.String(`{"Version":"2012-10-17"}`), Tags: tags,
	})
	require.NoError(t, err)
	_, err = f.IAM.AttachRolePolicy(t.Context(), &iam.AttachRolePolicyInput{
		RoleName: aws.String(r.name), PolicyArn: aws.String(clusterPolicy),
	})
	require.NoError(t, err)
	return aws.ToString(out.Role.Arn)
}

// roleNames returns the names of the roles left in the fake, sorted.
func roleNames(f *awsfake.Fake) []string {
	return slices.Sorted(maps.Keys(f.Store.Roles))
}

// assertCalledBefore checks that every call to before in log precedes every
// call to after, and that both were called.
func assertCalledBefore(t *testing.T, log []string, before, after string) {
	t.Helper()
	last := -1
	for i, m := range log {
		if m == before {
			last = i
		}
	}
	first := slices.Index(log, after)
	require.NotEqual(t, -1, last, "%s never called: %v", before, log)
	require.NotEqual(t, -1, first, "%s never called: %v", after, log)
	assert.Less(t, last, first, "%s before %s: %v", before, after, log)
}

// TestDeleteVPCResourcesTearsDownEKS: a VPC that holds an eks cluster, its
// workloads' load balancers and volume, and an ENI the VPC CNI leaked in
// state available is torn down by the EKS path, which drains and deletes the
// ENI, and the legacy steps do not run after it.
// Mutations: remove the EKS pre-step from DeleteVPCResources -> the cluster
// and roles remain -> RED; run the legacy VPC steps instead of the EKS VPC
// teardown after the clusters -> the available ENI remains -> RED; fall
// through to the legacy steps after the EKS path -> DescribeInstances is
// called -> RED; leave the VPC ID out of the discovered status -> the load
// balancers remain -> RED.
func TestDeleteVPCResourcesTearsDownEKS(t *testing.T) {
	t.Parallel()
	f := awsfake.New()
	f.Store.StrictDependencies()
	s := f.SeedEKSEnvironment(testRegion, testCluster)
	seedWorkload(t, f, s)
	eni := f.Store.SeedNetworkInterface(s.VpcID, ec2types.NetworkInterfaceStatusAvailable)

	require.NoError(t, newTestCleaner(t, f).DeleteVPCResources(t.Context(), s.VpcID))

	require.True(t, f.Store.Empty(), "%v", f.Store.ResourceCounts())
	assert.Equal(t, []string{eni}, inputIDs(f, "DeleteNetworkInterface",
		func(in *ec2.DeleteNetworkInterfaceInput) *string { return in.NetworkInterfaceId }))
	assert.LessOrEqual(t, f.Store.CallsTo("DescribeInstances"), 1, "the legacy steps ran")
	log := f.Store.CallLog()
	assertCalledBefore(t, log, "DeleteNodegroup", "DeleteCluster")
	assertCalledBefore(t, log, "DeleteCluster", "DeleteSubnet")
}

// TestDeleteVPCResourcesDeletesLeakedENIsAfterCluster: a provider delete that
// stopped after its cluster was gone but before its ENI drain leaves a VPC
// with no cluster and an ENI the VPC CNI leaked in state available, which
// blocks the subnets and the VPC. The sweep finds no cluster and takes the
// legacy steps, which delete the available ENI before the subnets. An in-use
// ENI in the VPC and an available ENI in another VPC are left alone.
// Mutations: drop the ENI step from the legacy steps -> the leaked ENI
// remains -> RED; run it after the subnets -> RED; delete in-use ENIs too ->
// RED.
func TestDeleteVPCResourcesDeletesLeakedENIsAfterCluster(t *testing.T) {
	t.Parallel()
	f := awsfake.New()
	s := f.SeedEKSEnvironment(testRegion, testCluster)
	c := newTestCleaner(t, f)
	require.NoError(t, c.TeardownEKSCluster(t.Context(), &s))
	leaked := f.Store.SeedNetworkInterface(s.VpcID, ec2types.NetworkInterfaceStatusAvailable)
	inUse := f.Store.SeedNetworkInterface(s.VpcID, ec2types.NetworkInterfaceStatusInUse)
	otherVPC := f.Store.SeedNetworkInterface("vpc-other", ec2types.NetworkInterfaceStatusAvailable)

	require.NoError(t, c.DeleteVPCResources(t.Context(), s.VpcID))

	assert.Equal(t, 2, f.Store.CallsTo("DescribeInstances"), "the legacy steps did not run")
	assert.Equal(t, []string{leaked}, inputIDs(f, "DeleteNetworkInterface",
		func(in *ec2.DeleteNetworkInterfaceInput) *string { return in.NetworkInterfaceId }))
	assert.Equal(t, counts(map[string]int{"networkinterfaces": 2}), f.Store.ResourceCounts())
	assert.Contains(t, f.Store.NetworkInterfaces, inUse)
	assert.Contains(t, f.Store.NetworkInterfaces, otherVPC)
	assertCalledBefore(t, f.Store.CallLog(), "DeleteNetworkInterface", "DeleteSubnet")
}

// TestDeleteVPCResourcesFailsClosedOnEKSError: an error while finding or
// tearing down the VPC's clusters is returned and nothing else in the VPC is
// deleted: deleting subnets under a live cluster only fails later and leaves
// the cluster billing. The first four rows fail the discovery, before any
// delete; the last four fail the teardown of the cluster, of an extra node
// role, of the VPC and the leak check.
// Mutations: log the error and continue with the legacy steps -> DeleteSubnet
// is called and the error is lost -> RED; read a discovery DescribeCluster or
// DescribeNodegroup error as NotFound -> nil -> RED.
func TestDeleteVPCResourcesFailsClosedOnEKSError(t *testing.T) {
	t.Parallel()
	const denied = "api error AccessDeniedException: denied"
	tests := []struct {
		name string
		// prepare, when set, runs after the seed and before the failures
		// are queued.
		prepare func(t *testing.T, f *awsfake.Fake, s v1alpha1.EKSStatus)
		fail    func(f *awsfake.Fake)
		want    func(s v1alpha1.EKSStatus) string
		// counts is what is left, or nil for the seeded environment.
		counts map[string]int
	}{
		{
			name: "list clusters",
			fail: func(f *awsfake.Fake) { f.Store.FailNext("ListClusters", errors.New("injected")) },
			want: func(v1alpha1.EKSStatus) string { return "list clusters: injected" },
		},
		{
			name: "describe cluster",
			fail: func(f *awsfake.Fake) { f.Store.FailNext("DescribeCluster", accessDenied()) },
			want: func(v1alpha1.EKSStatus) string {
				return "discover eks cluster ci1-abc: describe cluster: " + denied
			},
		},
		{
			name: "list node groups",
			fail: func(f *awsfake.Fake) { f.Store.FailNext("ListNodegroups", accessDenied()) },
			want: func(v1alpha1.EKSStatus) string {
				return "discover eks cluster ci1-abc: list node groups: " + denied
			},
		},
		{
			name: "describe node group",
			fail: func(f *awsfake.Fake) { f.Store.FailNext("DescribeNodegroup", accessDenied()) },
			want: func(v1alpha1.EKSStatus) string {
				return "discover eks cluster ci1-abc: describe node group ng: " + denied
			},
		},
		{
			name: "delete cluster",
			fail: func(f *awsfake.Fake) { f.Store.FailNext("DeleteCluster", accessDenied()) },
			want: func(v1alpha1.EKSStatus) string {
				return "teardown eks cluster ci1-abc: delete cluster: " + denied
			},
			counts: map[string]int{
				"vpcs": 1, "subnets": 2, "internetgateways": 1, "routetables": 1, "clusters": 1, "roles": 2,
			},
		},
		{
			// Node roles are taken in node group order, gpu before ng, so
			// ci1-abc-eks-node is the extra one and the third DeleteRole:
			// the nil entries let the cluster role and the gpu node role
			// deletes through.
			name: "delete an extra node role",
			prepare: func(t *testing.T, f *awsfake.Fake, s v1alpha1.EKSStatus) {
				addNodegroup(t, f, s, "gpu", seedRole(t, f, time.Now(), testRole{name: "ci1-abc-eks-gpu-node", path: "/holodeck/", cluster: testCluster}))
			},
			fail: func(f *awsfake.Fake) {
				f.Store.FailNext("DeleteRole", nil)
				f.Store.FailNext("DeleteRole", nil)
				f.Store.FailNext("DeleteRole", accessDenied())
			},
			want: func(v1alpha1.EKSStatus) string {
				return "teardown eks cluster ci1-abc: delete role ci1-abc-eks-node: " + denied
			},
			counts: map[string]int{"vpcs": 1, "subnets": 2, "internetgateways": 1, "routetables": 1, "roles": 1},
		},
		{
			name: "delete the route table",
			fail: func(f *awsfake.Fake) { f.Store.FailNext("DeleteRouteTable", accessDenied()) },
			want: func(s v1alpha1.EKSStatus) string {
				return "teardown eks vpc " + s.VpcID + ": delete route table " + s.RouteTableID + ": " + denied
			},
			counts: map[string]int{"vpcs": 1, "subnets": 2, "routetables": 1},
		},
		{
			// A volume the cluster owns that is still in use is kept by the
			// teardown and named by the leak check.
			name: "leak check",
			prepare: func(t *testing.T, f *awsfake.Fake, _ v1alpha1.EKSStatus) {
				f.Store.SeedVolume(ec2types.Volume{
					VolumeId: aws.String("vol-inuse"), State: ec2types.VolumeStateInUse,
					Tags: []ec2types.Tag{{Key: aws.String("kubernetes.io/cluster/" + testCluster), Value: aws.String("owned")}},
				})
			},
			want:   func(v1alpha1.EKSStatus) string { return "leak check failed: volume vol-inuse still exists" },
			counts: map[string]int{"volumes": 1},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := awsfake.New()
			s := f.SeedEKSEnvironment(testRegion, testCluster)
			if tc.prepare != nil {
				tc.prepare(t, f, s)
			}
			before := f.Store.ResourceCounts()
			if tc.fail != nil {
				tc.fail(f)
			}

			err := newTestCleaner(t, f).DeleteVPCResources(t.Context(), s.VpcID)

			require.EqualError(t, err, "find and tear down eks clusters in "+s.VpcID+": "+tc.want(s))
			if tc.counts == nil {
				assert.Equal(t, before, f.Store.ResourceCounts())
			} else {
				assert.Equal(t, counts(tc.counts), f.Store.ResourceCounts())
			}
			assert.LessOrEqual(t, f.Store.CallsTo("DescribeInstances"), 1, "the legacy steps ran")
			if tc.counts == nil || tc.counts["subnets"] > 0 {
				assert.Zero(t, f.Store.CallsTo("DeleteSubnet"), "DeleteSubnet")
			}
		})
	}
}

// TestDeleteVPCResourcesNodegroupGoneDuringDiscovery: a node group that is
// listed and then reported NotFound by its describe is skipped by discovery,
// as a cluster that is gone is skipped, so discovery does not fail. A node
// group that discovery could not describe is not verified, so when the
// cluster's teardown lists it again, its delete is refused and nothing is
// deleted. (A node group that is really gone is not listed again.)
// Mutation: return the NotFound as an error, as before -> the error reads
// "describe node group ng" -> RED.
func TestDeleteVPCResourcesNodegroupGoneDuringDiscovery(t *testing.T) {
	t.Parallel()
	f := awsfake.New()
	s := f.SeedEKSEnvironment(testRegion, testCluster)
	before := f.Store.ResourceCounts()
	f.Store.FailNext("DescribeNodegroup", &ekstypes.ResourceNotFoundException{Message: aws.String("gone")})

	err := newTestCleaner(t, f).DeleteVPCResources(t.Context(), s.VpcID)

	require.EqualError(t, err, "find and tear down eks clusters in "+s.VpcID+": teardown eks cluster "+testCluster+
		": delete node group ng: node group "+testCluster+"/ng was not verified as part of vpc "+s.VpcID)
	assert.Equal(t, before, f.Store.ResourceCounts())
	assert.Zero(t, f.Store.CallsTo("DeleteNodegroup"))
}

// addNodegroup adds to s's cluster an ACTIVE node group name whose node role
// is nodeRoleARN.
func addNodegroup(t *testing.T, f *awsfake.Fake, s v1alpha1.EKSStatus, name, nodeRoleARN string) {
	t.Helper()
	f.Store.SeedEKSTransitions(0, 1)
	_, err := f.EKS.CreateNodegroup(t.Context(), &eks.CreateNodegroupInput{
		ClusterName: aws.String(s.ClusterName), NodegroupName: aws.String(name),
		NodeRole: aws.String(nodeRoleARN), Subnets: s.SubnetIDs,
		Tags: f.Store.Clusters[s.ClusterName].Tags,
	})
	require.NoError(t, err)
	f.Store.SeedEKSTransitions(1, 1)
}

// TestDeleteVPCResourcesTeardownErrorPaths covers, through DeleteVPCResources
// on a VPC with an eks environment and its workloads, the teardown calls that
// the Task 4 tests in eks_test.go do not fail: the ELBv2 describe and delete,
// the two deleted-waiters, and the subnet, security group and VPC steps. A
// failure is returned with the step's error and what the step did not delete
// is kept. The ELBv2 and subnet deletes only log their error, so the leak
// check is what names what they left. Waiter rows let the earlier calls of
// the same method through with nil entries: DescribeNodegroup is called by
// discovery and before the delete, DescribeCluster by discovery and before
// the node groups.
// Mutations: return nil on a failed waiter (node group or cluster) -> that
// row RED; skip the load balancer leak check -> the DeleteLoadBalancer row
// RED; skip the subnet leak check -> the DeleteSubnet row RED; return nil
// after the last DeleteVpc attempt -> the DeleteVpc row RED.
func TestDeleteVPCResourcesTeardownErrorPaths(t *testing.T) {
	t.Parallel()
	const denied = ": api error AccessDeniedException: denied"
	tests := []struct {
		name string
		fail func(f *awsfake.Fake)
		want func(s v1alpha1.EKSStatus, w workload, f *awsfake.Fake) string
		// check asserts what the failed step kept.
		check func(t *testing.T, s v1alpha1.EKSStatus, w workload, f *awsfake.Fake, before map[string]int)
	}{
		{
			name: "describe load balancers",
			// The nil entry lets the ownership check's describe through.
			fail: func(f *awsfake.Fake) {
				f.Store.FailNext("DescribeLoadBalancers", nil)
				f.Store.FailNext("DescribeLoadBalancers", accessDenied())
			},
			want: func(v1alpha1.EKSStatus, workload, *awsfake.Fake) string {
				return "teardown eks cluster ci1-abc: delete load balancers: failed to describe load balancers" + denied
			},
			check: func(t *testing.T, _ v1alpha1.EKSStatus, _ workload, f *awsfake.Fake, before map[string]int) {
				assert.Equal(t, before, f.Store.ResourceCounts())
			},
		},
		{
			name: "delete load balancer",
			fail: func(f *awsfake.Fake) { f.Store.FailNext("DeleteLoadBalancer", errors.New("injected")) },
			want: func(_ v1alpha1.EKSStatus, w workload, _ *awsfake.Fake) string {
				return "leak check failed: load balancer " + w.nlbARN + " still exists"
			},
			check: func(t *testing.T, _ v1alpha1.EKSStatus, w workload, f *awsfake.Fake, _ map[string]int) {
				assert.Contains(t, f.Store.LoadBalancers, w.nlbARN)
			},
		},
		{
			name: "wait for node group deletion",
			fail: func(f *awsfake.Fake) {
				f.Store.FailNext("DescribeNodegroup", nil)
				f.Store.FailNext("DescribeNodegroup", nil)
				f.Store.FailNext("DescribeNodegroup", accessDenied())
			},
			want: func(v1alpha1.EKSStatus, workload, *awsfake.Fake) string {
				return "teardown eks cluster ci1-abc: wait for node group ng deletion" + denied
			},
			check: func(t *testing.T, _ v1alpha1.EKSStatus, _ workload, f *awsfake.Fake, _ map[string]int) {
				assert.Contains(t, f.Store.Nodegroups, testCluster+"/ng")
				assert.Contains(t, f.Store.Clusters, testCluster)
				assert.Zero(t, f.Store.CallsTo("DeleteCluster"), "DeleteCluster")
			},
		},
		{
			name: "wait for cluster deletion",
			fail: func(f *awsfake.Fake) {
				f.Store.FailNext("DescribeCluster", nil)
				f.Store.FailNext("DescribeCluster", nil)
				f.Store.FailNext("DescribeCluster", accessDenied())
			},
			want: func(v1alpha1.EKSStatus, workload, *awsfake.Fake) string {
				return "teardown eks cluster ci1-abc: wait for cluster deletion" + denied
			},
			check: func(t *testing.T, _ v1alpha1.EKSStatus, _ workload, f *awsfake.Fake, _ map[string]int) {
				assert.Contains(t, f.Store.Clusters, testCluster)
				assert.Len(t, f.Store.Roles, 2)
			},
		},
		{
			name: "describe subnets",
			fail: func(f *awsfake.Fake) {
				f.Store.FailNext("DescribeSubnets", nil)
				f.Store.FailNext("DescribeSubnets", accessDenied())
			},
			want: func(s v1alpha1.EKSStatus, _ workload, _ *awsfake.Fake) string {
				return "teardown eks vpc " + s.VpcID + ": delete subnets: failed to describe subnets" + denied
			},
			check: func(t *testing.T, _ v1alpha1.EKSStatus, _ workload, f *awsfake.Fake, _ map[string]int) {
				assert.Equal(t, counts(map[string]int{"vpcs": 1, "subnets": 2}), f.Store.ResourceCounts())
			},
		},
		{
			name: "delete subnet",
			fail: func(f *awsfake.Fake) { f.Store.FailNext("DeleteSubnet", errors.New("injected")) },
			want: func(_ v1alpha1.EKSStatus, _ workload, f *awsfake.Fake) string {
				// The one subnet left, whichever the fake listed first.
				var left string
				for id := range f.Store.Subnets {
					left = id
				}
				return "leak check failed: subnet " + left + " still exists"
			},
			check: func(t *testing.T, _ v1alpha1.EKSStatus, _ workload, f *awsfake.Fake, _ map[string]int) {
				assert.Equal(t, counts(map[string]int{"subnets": 1}), f.Store.ResourceCounts())
			},
		},
		{
			name: "describe security groups",
			fail: func(f *awsfake.Fake) {
				f.Store.FailNext("DescribeSecurityGroups", nil)
				f.Store.FailNext("DescribeSecurityGroups", accessDenied())
			},
			want: func(s v1alpha1.EKSStatus, _ workload, _ *awsfake.Fake) string {
				return "teardown eks vpc " + s.VpcID + ": delete security groups: failed to describe security groups" + denied
			},
			check: func(t *testing.T, _ v1alpha1.EKSStatus, _ workload, f *awsfake.Fake, _ map[string]int) {
				assert.Equal(t, counts(map[string]int{"vpcs": 1}), f.Store.ResourceCounts())
			},
		},
		{
			name: "delete vpc",
			fail: func(f *awsfake.Fake) {
				for range 3 {
					f.Store.FailNext("DeleteVpc", errors.New("DependencyViolation: injected"))
				}
			},
			want: func(s v1alpha1.EKSStatus, _ workload, _ *awsfake.Fake) string {
				return "teardown eks vpc " + s.VpcID + ": delete vpc: failed to delete VPC " + s.VpcID + " after 3 attempts"
			},
			check: func(t *testing.T, _ v1alpha1.EKSStatus, _ workload, f *awsfake.Fake, _ map[string]int) {
				assert.Equal(t, counts(map[string]int{"vpcs": 1}), f.Store.ResourceCounts())
				assert.Equal(t, 3, f.Store.CallsTo("DeleteVpc"))
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := awsfake.New()
			s := f.SeedEKSEnvironment(testRegion, testCluster)
			w := seedWorkload(t, f, s)
			before := f.Store.ResourceCounts()
			tc.fail(f)

			err := newTestCleaner(t, f).DeleteVPCResources(t.Context(), s.VpcID)

			require.EqualError(t, err, "find and tear down eks clusters in "+s.VpcID+": "+tc.want(s, w, f))
			tc.check(t, s, w, f, before)
			assert.LessOrEqual(t, f.Store.CallsTo("DescribeInstances"), 1, "the legacy steps ran")
		})
	}
}

// TestTeardownEKSClustersInVPCScope: only the clusters in the given VPC are
// torn down, a VPC without a cluster is left to the legacy steps, and a
// cluster that is gone by the time it is described (deleted during the sweep)
// is skipped.
// Mutations: ignore the vpcId match -> the other environment's cluster and
// roles go -> RED; report true for a VPC without a cluster -> RED; tear down
// the VPC when no cluster was found -> DeleteVpc is called -> RED; read a
// discovery DescribeCluster NotFound as an error -> RED.
func TestTeardownEKSClustersInVPCScope(t *testing.T) {
	t.Parallel()

	t.Run("only the target vpc's cluster", func(t *testing.T) {
		t.Parallel()
		f := awsfake.New()
		s := f.SeedEKSEnvironment(testRegion, testCluster)
		other := f.SeedEKSEnvironment(testRegion, otherCluster)

		found, err := newTestCleaner(t, f).TeardownEKSClustersInVPC(t.Context(), s.VpcID)

		require.NoError(t, err)
		assert.True(t, found)
		assert.Equal(t, counts(seededEnvironment), f.Store.ResourceCounts())
		assert.Contains(t, f.Store.Clusters, otherCluster)
		assert.Contains(t, f.Store.Nodegroups, otherCluster+"/ng")
		assert.Equal(t, []string{other.ClusterRoleName, other.NodeRoleName}, roleNames(f))
		assert.Contains(t, f.Store.Vpcs, other.VpcID)
	})

	t.Run("a vpc without a cluster", func(t *testing.T) {
		t.Parallel()
		f := awsfake.New()
		f.SeedEKSEnvironment(testRegion, otherCluster)
		vpc, err := f.EC2.CreateVpc(t.Context(), &ec2.CreateVpcInput{CidrBlock: aws.String("10.1.0.0/16")})
		require.NoError(t, err)
		before := f.Store.ResourceCounts()

		found, err := newTestCleaner(t, f).TeardownEKSClustersInVPC(t.Context(), aws.ToString(vpc.Vpc.VpcId))

		require.NoError(t, err)
		assert.False(t, found)
		assert.Equal(t, before, f.Store.ResourceCounts())
		assert.Zero(t, f.Store.CallsTo("DeleteVpc"), "DeleteVpc")
	})

	t.Run("a cluster deleted during the sweep", func(t *testing.T) {
		t.Parallel()
		f := awsfake.New()
		s := f.SeedEKSEnvironment(testRegion, testCluster)
		f.Store.FailNext("DescribeCluster", &ekstypes.ResourceNotFoundException{Message: aws.String("gone")})
		before := f.Store.ResourceCounts()

		found, err := newTestCleaner(t, f).TeardownEKSClustersInVPC(t.Context(), s.VpcID)

		require.NoError(t, err)
		assert.False(t, found)
		assert.Equal(t, before, f.Store.ResourceCounts())
	})
}

// TestTeardownEKSClustersInVPCDeletesEveryNodeRole: a cluster whose node
// groups use two different /holodeck/ node roles loses both, and each role
// is torn down once although a second node group shares the gpu node role
// and a third runs under the cluster role. A role delete lists its policies
// first and stops there when the role is gone, so a second teardown of a
// role shows as a fourth ListAttachedRolePolicies, not as a DeleteRole.
// Mutations: delete only the first node role found (gpu's, node groups are
// taken in name order) -> ci1-abc-eks-node remains -> RED; keep a node role
// that is already in the list -> ListAttachedRolePolicies 4 -> RED; keep a
// node role that is the cluster role -> ListAttachedRolePolicies 4 -> RED.
func TestTeardownEKSClustersInVPCDeletesEveryNodeRole(t *testing.T) {
	t.Parallel()
	f := awsfake.New()
	s := f.SeedEKSEnvironment(testRegion, testCluster)
	gpuRole := seedRole(t, f, time.Now(), testRole{name: "ci1-abc-eks-gpu-node", path: "/holodeck/"})
	addNodegroup(t, f, s, "gpu", gpuRole)
	addNodegroup(t, f, s, "gpu2", gpuRole)
	addNodegroup(t, f, s, "odd", aws.ToString(f.Store.Clusters[testCluster].RoleArn))

	found, err := newTestCleaner(t, f).TeardownEKSClustersInVPC(t.Context(), s.VpcID)

	require.NoError(t, err)
	assert.True(t, found)
	require.True(t, f.Store.Empty(), "%v", f.Store.ResourceCounts())
	assert.Equal(t, 3, f.Store.CallsTo("ListAttachedRolePolicies"), "ListAttachedRolePolicies")
	assert.Equal(t, 3, f.Store.CallsTo("DeleteRole"), "DeleteRole")
}

// TestTeardownNeverDeletesNonHolodeckRoles: a cluster or node role whose ARN
// path is not exactly /holodeck/ is neither detached nor deleted; the other
// role, under /holodeck/, is deleted.
// Mutations: drop the /holodeck/ path guard -> AdminRole is deleted -> RED;
// accept any path that starts with /holodeck/ -> TeamNodeRole is deleted ->
// RED; guard only the cluster role -> TeamNodeRole is deleted -> RED.
func TestTeardownNeverDeletesNonHolodeckRoles(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// foreign is the role the cluster or its node group names instead
		// of the seeded one.
		foreign testRole
		// point makes the cluster or node group name arn.
		point func(f *awsfake.Fake, arn string)
		// deleted is the seeded role the teardown still deletes; kept is
		// the seeded role nothing names any more.
		deleted, kept string
	}{
		{
			name:    "cluster role at /",
			foreign: testRole{name: "AdminRole", path: "/"},
			point:   func(f *awsfake.Fake, arn string) { f.Store.Clusters[testCluster].RoleArn = aws.String(arn) },
			deleted: testCluster + "-eks-node",
			kept:    testCluster + "-eks-cluster",
		},
		{
			name:    "node role under /holodeck/team/",
			foreign: testRole{name: "TeamNodeRole", path: "/holodeck/team/"},
			point: func(f *awsfake.Fake, arn string) {
				f.Store.Nodegroups[testCluster+"/ng"].NodeRole = aws.String(arn)
			},
			deleted: testCluster + "-eks-cluster",
			kept:    testCluster + "-eks-node",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := awsfake.New()
			s := f.SeedEKSEnvironment(testRegion, testCluster)
			arn := seedRole(t, f, time.Now(), tc.foreign)
			tc.point(f, arn)

			found, err := newTestCleaner(t, f).TeardownEKSClustersInVPC(t.Context(), s.VpcID)

			require.NoError(t, err)
			assert.True(t, found)
			_, err = f.IAM.GetRole(t.Context(), &iam.GetRoleInput{RoleName: aws.String(tc.foreign.name)})
			require.NoError(t, err)
			assert.Equal(t, []string{clusterPolicy}, f.Store.AttachedPolicies[tc.foreign.name])
			assert.NotContains(t, f.Store.Roles, tc.deleted)
			assert.Contains(t, f.Store.Roles, tc.kept)
			assert.NotContains(t, f.Store.Clusters, testCluster)
		})
	}
}

// TestSweepOrphanEKSRoles: the sweep deletes a /holodeck/ role only when its
// region tag is the cleaner's region, its cluster tag names a cluster that
// DescribeCluster reports NotFound, and it is at least the floor old. A role
// with no CreateDate has no known age, so it is kept.
// Mutations: drop the region guard -> other-region is deleted -> RED; treat
// any DescribeCluster error as gone -> denied is deleted -> RED; skip the
// DescribeCluster check -> live is deleted -> RED; drop the age guard ->
// young is deleted -> RED; keep a role exactly the floor old -> exactly-6h is
// kept -> RED; drop the ListRoles PathPrefix -> root-path is deleted -> RED;
// describe a role without a cluster tag -> the fake reports cluster "" gone ->
// no-cluster-tag is deleted -> RED; a floor other than 6h -> RED; X3, age-check
// only a role that has a CreateDate (created != nil && ...) -> no-create-date
// is deleted -> RED.
func TestSweepOrphanEKSRoles(t *testing.T) {
	t.Parallel()
	require.Equal(t, 6*time.Hour, cleanup.OrphanRoleFloor)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	f := awsfake.New()
	f.Store.Clusters["live-cluster"] = &ekstypes.Cluster{
		Name: aws.String("live-cluster"), Status: ekstypes.ClusterStatusActive,
	}
	const holodeck = "/holodeck/"
	for _, r := range []testRole{
		{name: "denied", path: holodeck, cluster: "denied-cluster", region: testRegion, age: 7 * time.Hour},
		{name: "exactly-6h", path: holodeck, cluster: "exactly-cluster", region: testRegion, age: 6 * time.Hour},
		{name: "gone-7h", path: holodeck, cluster: "gone-cluster", region: testRegion, age: 7 * time.Hour},
		{name: "live", path: holodeck, cluster: "live-cluster", region: testRegion, age: 7 * time.Hour},
		{name: "no-cluster-tag", path: holodeck, region: testRegion, age: 7 * time.Hour},
		{name: "no-create-date", path: holodeck, cluster: "nodate-cluster", region: testRegion, age: 7 * time.Hour},
		{name: "other-region", path: holodeck, cluster: "other-cluster", region: "us-east-1", age: 7 * time.Hour},
		{name: "root-path", path: "/", cluster: "root-cluster", region: testRegion, age: 7 * time.Hour},
		{name: "young", path: holodeck, cluster: "young-cluster", region: testRegion, age: time.Hour},
	} {
		seedRole(t, f, now, r)
	}
	// Otherwise an orphan: right path, region and tags, cluster absent.
	f.Store.Roles["no-create-date"].CreateDate = nil
	// The fake lists roles sorted by name, so denied's DescribeCluster is
	// the first one.
	f.Store.FailNext("DescribeCluster", accessDenied())
	c := newTestCleaner(t, f, cleanup.WithClock(func() time.Time { return now }))

	deleted, err := c.SweepOrphanEKSRoles(t.Context(), cleanup.OrphanRoleFloor)

	require.NoError(t, err)
	assert.Equal(t, []string{"exactly-6h", "gone-7h"}, deleted)
	assert.Equal(t, []string{"denied", "live", "no-cluster-tag", "no-create-date", "other-region", "root-path", "young"}, roleNames(f))
	described := inputIDs(f, "DescribeCluster", func(in *eks.DescribeClusterInput) *string { return in.Name })
	require.NotEmpty(t, described)
	assert.Equal(t, "denied-cluster", described[0])
}

// TestSweepOrphanEKSRolesErrors: a role whose GetRole fails is kept and the
// sweep goes on; a failed delete step keeps that role, the sweep goes on to
// the next orphan and returns the error. a-orphan and b-orphan are both
// orphans, a-orphan is swept first. A failed ListRoles is
// TestSweepOrphanEKSRolesListRolesDenied.
// Mutations: read a GetRole error as "no tags" and delete -> a-orphan goes
// -> RED; stop at the first failed delete -> b-orphan is kept -> RED; drop a
// delete error -> nil -> RED.
func TestSweepOrphanEKSRolesErrors(t *testing.T) {
	t.Parallel()
	const denied = ": api error AccessDeniedException: denied"
	tests := []struct {
		method  string
		want    string
		deleted []string
		kept    []string
	}{
		{"GetRole", "", []string{"b-orphan"}, []string{"a-orphan"}},
		{"ListAttachedRolePolicies", "list attached policies of a-orphan" + denied, []string{"b-orphan"}, []string{"a-orphan"}},
		{"DetachRolePolicy", "detach policy " + clusterPolicy + " from a-orphan" + denied, []string{"b-orphan"}, []string{"a-orphan"}},
		{"DeleteRole", "delete role a-orphan" + denied, []string{"b-orphan"}, []string{"a-orphan"}},
	}
	for _, tc := range tests {
		t.Run(tc.method, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
			f := awsfake.New()
			for _, name := range []string{"a-orphan", "b-orphan"} {
				seedRole(t, f, now, testRole{
					name: name, path: "/holodeck/", cluster: name + "-cluster", region: testRegion, age: 7 * time.Hour,
				})
			}
			f.Store.FailNext(tc.method, accessDenied())
			c := newTestCleaner(t, f, cleanup.WithClock(func() time.Time { return now }))

			deleted, err := c.SweepOrphanEKSRoles(t.Context(), cleanup.OrphanRoleFloor)

			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.want)
			}
			assert.Equal(t, tc.deleted, deleted)
			assert.Equal(t, tc.kept, roleNames(f))
		})
	}
}
