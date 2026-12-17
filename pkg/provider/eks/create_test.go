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
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	awseks "github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	internalaws "github.com/NVIDIA/holodeck/internal/aws"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// twoGroupEnv is the test environment with a CPU and a GPU node group.
func twoGroupEnv() *v1alpha1.Environment {
	env := testutil.ValidEKSEnvironment()
	env.Spec.EKS.NodeGroups = []v1alpha1.EKSNodeGroupSpec{
		{Name: "cpu", InstanceType: "t3.medium", Count: 1},
		{Name: "gpu", InstanceType: "g4dn.xlarge", Count: 1},
	}
	return env
}

// TestCreateRejectsBeforeCreatingAnything: an unsupported GPU vendor,
// whatever the amiType, and an amiType that does not match the architecture
// are refused by the read-only first step, before any create call.
// Mutations: resolve AMI types inside the node group step -> CreateVpc runs
// -> RED; check the GPU vendor only when amiType is unset -> the explicit
// NVIDIA row RED.
func TestCreateRejectsBeforeCreatingAnything(t *testing.T) {
	cases := []struct {
		name    string
		group   v1alpha1.EKSNodeGroupSpec
		wantErr string
	}{
		{
			// g4ad is retired in us-east-1 and us-west-2; g4ad.xlarge is a
			// fixture the fake seeds with an AMD GPU.
			name:    "AMD GPUs",
			group:   v1alpha1.EKSNodeGroupSpec{Name: "amd", InstanceType: "g4ad.xlarge", Count: 1},
			wantErr: "create eks environment test-eks: resolve AMI types: " + amdRefused,
		},
		{
			// Accepted, this would put the NVIDIA AMI and DevicePluginLabel
			// on a host whose GPUs are not NVIDIA ones.
			name:    "an explicit NVIDIA amiType on AMD GPUs",
			group:   v1alpha1.EKSNodeGroupSpec{Name: "amd", InstanceType: "g4ad.xlarge", Count: 1, AMIType: v1alpha1.EKSAMIAL2023X8664NVIDIA},
			wantErr: "create eks environment test-eks: resolve AMI types: " + amdRefused,
		},
		{
			name:  "an arm64 amiType on an x86_64 type",
			group: v1alpha1.EKSNodeGroupSpec{Name: "cpu", InstanceType: "t3.medium", Count: 1, AMIType: v1alpha1.EKSAMIAL2023ARM64Standard},
			wantErr: "create eks environment test-eks: resolve AMI types: node group cpu: amiType AL2023_ARM_64_STANDARD " +
				"does not match instance type t3.medium (x86_64)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testutil.ValidEKSEnvironment()
			env.Spec.EKS.NodeGroups = []v1alpha1.EKSNodeGroupSpec{tc.group}
			f := awsfake.New()
			p, cache := newTestProvider(t, env, f)

			require.EqualError(t, p.Create(), tc.wantErr)
			require.Zero(t, f.Store.CallsTo("CreateVpc"))
			require.Zero(t, f.Store.CallsTo("CreateCluster"))
			require.Equal(t, []string{"DescribeInstanceTypes"}, f.Store.CallLog())
			require.Equal(t, terminatedStates, conditionStates(readCache(t, cache).Status.Conditions))
		})
	}
}

// TestCreateRequiresAnEnvironmentName: every resource is tagged with the
// environment name, and the delete refuses an empty one, so create refuses
// it before any call. The CLI names the cluster after the instance ID, so
// the cluster name alone is never empty.
// Mutation: drop the check -> Create makes the environment -> RED.
func TestCreateRequiresAnEnvironmentName(t *testing.T) {
	f := awsfake.New()
	env := testutil.ValidEKSEnvironment()
	env.Name = ""
	p, _ := newTestProvider(t, env, f, WithClusterName("ci7-cluster"))

	err := p.Create()

	require.EqualError(t, err, "create eks environment ci7-cluster: the environment has no metadata.name")
	require.Zero(t, f.Store.CallCount())
	require.True(t, f.Store.Empty(), "created: %v", f.Store.ResourceCounts())
}

// TestCreateRollsBackAtEveryStep: a failure at any call of the create
// returns the step's error and the rollback leaves nothing behind.
// Mutations: skip node-group deletion in the rollback (pkg/cleanup) -> the
// CreateNodegroup row RED (ResourceInUseException); record the IGW only
// after attach -> the AttachInternetGateway row RED; record a node group
// only after its CreateNodegroup returns -> the CreateNodegroup row RED;
// record it only after its wait -> the CreateNodegroup and DescribeNodegroup
// rows RED; drop any one error check -> its row RED.
func TestCreateRollsBackAtEveryStep(t *testing.T) {
	const prefix = "create eks environment test-eks: "
	vpc := func(t *testing.T, f *awsfake.Fake) string {
		return aws.ToString(inputs[*ec2.ModifyVpcAttributeInput](t, f, "ModifyVpcAttribute")[0].VpcId)
	}
	igw := func(t *testing.T, f *awsfake.Fake) string {
		return aws.ToString(inputs[*ec2.AttachInternetGatewayInput](t, f, "AttachInternetGateway")[0].InternetGatewayId)
	}
	rtb := func(t *testing.T, f *awsfake.Fake) string {
		return aws.ToString(inputs[*ec2.CreateRouteInput](t, f, "CreateRoute")[0].RouteTableId)
	}
	subnet := func(t *testing.T, f *awsfake.Fake, method string) string {
		switch method {
		case "ModifySubnetAttribute":
			return aws.ToString(inputs[*ec2.ModifySubnetAttributeInput](t, f, method)[0].SubnetId)
		default:
			return aws.ToString(inputs[*ec2.AssociateRouteTableInput](t, f, method)[0].SubnetId)
		}
	}
	cases := []struct {
		method string
		// passes is how many calls to method succeed before the failure.
		passes int
		want   func(t *testing.T, f *awsfake.Fake) string
	}{
		{"DescribeInstanceTypes", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "resolve AMI types: describe instance types: injected"
		}},
		{"DescribeAvailabilityZones", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: describe availability zones: injected"
		}},
		{"DescribeInstanceTypeOfferings", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: describe instance type offerings: injected"
		}},
		{"CreateVpc", 0, func(t *testing.T, f *awsfake.Fake) string { return "create network: create vpc: injected" }},
		{"ModifyVpcAttribute", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: set EnableDnsSupport on " + vpc(t, f) + ": injected"
		}},
		{"CreateInternetGateway", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: create internet gateway: injected"
		}},
		{"AttachInternetGateway", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: attach internet gateway " + igw(t, f) + " to " +
				aws.ToString(inputs[*ec2.AttachInternetGatewayInput](t, f, "AttachInternetGateway")[0].VpcId) + ": injected"
		}},
		{"CreateRouteTable", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: create route table: injected"
		}},
		{"CreateRoute", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: create default route in " + rtb(t, f) + ": injected"
		}},
		{"CreateSubnet", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: create subnet in us-west-2a: injected"
		}},
		{"ModifySubnetAttribute", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: enable public IPs on " + subnet(t, f, "ModifySubnetAttribute") + ": injected"
		}},
		{"AssociateRouteTable", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create network: associate route table with " + subnet(t, f, "AssociateRouteTable") + ": injected"
		}},
		{"CreateRole", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create iam roles: create role test-eks-eks-cluster: injected"
		}},
		{"AttachRolePolicy", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create iam roles: attach policy " + clusterPolicyARN + " to test-eks-eks-cluster: injected"
		}},
		{"CreateCluster", 0, func(t *testing.T, f *awsfake.Fake) string { return "create cluster: injected" }},
		{"DescribeCluster", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create cluster: wait for cluster test-eks to be active: injected"
		}},
		// One node group exists when the other fails; which one is up to
		// the scheduler, so the name comes from the failed call's input.
		{"CreateNodegroup", 1, func(t *testing.T, f *awsfake.Fake) string {
			return "create node groups: create node group " +
				aws.ToString(inputs[*awseks.CreateNodegroupInput](t, f, "CreateNodegroup")[1].NodegroupName) + ": injected"
		}},
		{"DescribeNodegroup", 0, func(t *testing.T, f *awsfake.Fake) string {
			return "create node groups: wait for node group " +
				aws.ToString(inputs[*awseks.DescribeNodegroupInput](t, f, "DescribeNodegroup")[0].NodegroupName) +
				" to be active: injected"
		}},
	}
	// The node groups the cache names after the rollback, by failed method
	// (none for the others): a name is recorded before its CreateNodegroup
	// is called, so the failed one is recorded too.
	recordedNodeGroups := map[string]func(t *testing.T, f *awsfake.Fake) []string{
		"CreateNodegroup":   func(t *testing.T, f *awsfake.Fake) []string { return []string{"cpu", "gpu"} },
		"DescribeNodegroup": func(t *testing.T, f *awsfake.Fake) []string { return []string{"cpu", "gpu"} },
	}
	for _, tc := range cases {
		t.Run(tc.method, func(t *testing.T) {
			f := awsfake.New()
			f.Store.StrictDependencies()
			for range tc.passes {
				f.Store.FailNext(tc.method, nil)
			}
			f.Store.FailNext(tc.method, errors.New("injected"))
			p, cache := newTestProvider(t, twoGroupEnv(), f)

			err := p.Create()
			require.EqualError(t, err, prefix+tc.want(t, f))
			require.True(t, f.Store.Empty(), "left after the rollback: %v", f.Store.ResourceCounts())
			got := readCache(t, cache)
			require.Equal(t, terminatedStates, conditionStates(got.Status.Conditions))
			var recorded []string
			if fn, ok := recordedNodeGroups[tc.method]; ok {
				recorded = fn(t, f)
			}
			require.Equal(t, recorded, got.Status.EKS.NodeGroups)
		})
	}
}

// lostResponse is the fake's EC2 client with a CreateSubnet and a
// CreateRouteTable that, for the method named, make the resource and then
// fail once, as a call whose response is lost: the resource exists, and the
// create never learns its ID.
type lostResponse struct {
	internalaws.EC2Client
	method string
}

func (c *lostResponse) lose(method string) bool {
	if c.method != method {
		return false
	}
	c.method = ""
	return true
}

func (c *lostResponse) CreateSubnet(ctx context.Context, in *ec2.CreateSubnetInput,
	opts ...func(*ec2.Options)) (*ec2.CreateSubnetOutput, error) {
	out, err := c.EC2Client.CreateSubnet(ctx, in, opts...)
	if err == nil && c.lose("CreateSubnet") {
		return nil, errors.New("connection reset")
	}
	return out, err
}

func (c *lostResponse) CreateRouteTable(ctx context.Context, in *ec2.CreateRouteTableInput,
	opts ...func(*ec2.Options)) (*ec2.CreateRouteTableOutput, error) {
	out, err := c.EC2Client.CreateRouteTable(ctx, in, opts...)
	if err == nil && c.lose("CreateRouteTable") {
		return nil, errors.New("connection reset")
	}
	return out, err
}

// TestCreateRollsBackAfterALostResponse: a subnet or route table whose
// create response is lost exists in the environment's VPC with the
// environment's Name tag, but the cache never records it. The rollback
// deletes it with the rest, so nothing is left.
// Mutation: refuse every subnet or route table in the VPC that the status
// does not record -> the rollback deletes nothing -> RED.
func TestCreateRollsBackAfterALostResponse(t *testing.T) {
	cases := []struct {
		method  string
		wantErr string
	}{
		{"CreateSubnet", "create eks environment test-eks: create network: create subnet in us-west-2a: connection reset"},
		{"CreateRouteTable", "create eks environment test-eks: create network: create route table: connection reset"},
	}
	for _, tc := range cases {
		t.Run(tc.method, func(t *testing.T) {
			f := awsfake.New()
			f.Store.StrictDependencies()
			p, cache := newTestProvider(t, testutil.ValidEKSEnvironment(), f,
				WithEC2Client(&lostResponse{EC2Client: f.EC2, method: tc.method}))

			require.EqualError(t, p.Create(), tc.wantErr)

			require.Equal(t, 1, f.Store.CallsTo(tc.method))
			require.True(t, f.Store.Empty(), "left after the rollback: %v", f.Store.ResourceCounts())
			require.Equal(t, terminatedStates, conditionStates(readCache(t, cache).Status.Conditions))
		})
	}
}

// TestCreateHappyPath: the cluster and its node group are ACTIVE when Create
// returns, the cache says Available and names everything, and Delete removes
// it all. Mutations: skip the node group wait -> the node group is still
// CREATING -> RED; skip the cluster wait -> CreateNodegroup is refused (the
// cluster is CREATING) -> RED.
func TestCreateHappyPath(t *testing.T) {
	f := awsfake.New()
	f.Store.StrictDependencies()
	p, cache := newTestProvider(t, testutil.ValidEKSEnvironment(), f)

	require.NoError(t, p.Create())
	got := readCache(t, cache)
	require.Equal(t, availableStates, conditionStates(got.Status.Conditions))

	ng, err := f.EKS.DescribeNodegroup(t.Context(), &awseks.DescribeNodegroupInput{
		ClusterName: aws.String("test-eks"), NodegroupName: aws.String("cpu"),
	})
	require.NoError(t, err)
	require.Equal(t, ekstypes.NodegroupStatusActive, ng.Nodegroup.Status)
	cluster, err := f.EKS.DescribeCluster(t.Context(), &awseks.DescribeClusterInput{Name: aws.String("test-eks")})
	require.NoError(t, err)
	require.Equal(t, ekstypes.ClusterStatusActive, cluster.Cluster.Status)

	counts := f.Store.ResourceCounts()
	require.Equal(t, 1, counts["clusters"])
	require.Equal(t, 1, counts["nodegroups"])
	require.Equal(t, 2, counts["roles"])
	require.Equal(t, 2, counts["subnets"])
	require.Equal(t, 1, counts["vpcs"])

	require.Equal(t, &v1alpha1.EKSStatus{
		Region:            "us-west-2",
		ClusterName:       "test-eks",
		ClusterARN:        "arn:aws:eks:us-west-2:123456789012:cluster/test-eks",
		Endpoint:          "https://test-eks.fake-eks.local",
		KubernetesVersion: "1.37",
		NodeGroups:        []string{"cpu"},
		ClusterRoleName:   "test-eks-eks-cluster",
		NodeRoleName:      "test-eks-eks-node",
		VpcID:             keyOrEmpty(t, f.Store.Vpcs),
		SubnetIDs:         sortedKeys(f.Store.Subnets),
		InternetGatewayID: keyOrEmpty(t, f.Store.InternetGateways),
		RouteTableID:      keyOrEmpty(t, f.Store.RouteTables),
	}, got.Status.EKS)

	require.NoError(t, p.Delete())
	require.True(t, f.Store.Empty(), "left after delete: %v", f.Store.ResourceCounts())
}

// TestCreateWithoutAWSConfig: when the AWS config does not load, Create
// fails before any call and writes no cache. Mutation: ignore the
// ensureClients error -> nil clients -> panic -> RED.
func TestCreateWithoutAWSConfig(t *testing.T) {
	t.Setenv("AWS_PROFILE", "holodeck-missing-profile")
	cache := filepath.Join(t.TempDir(), "cache.yaml")
	p, err := New(testLogger(), *testutil.ValidEKSEnvironment(), cache)
	require.NoError(t, err)

	require.EqualError(t, p.Create(), "create eks environment test-eks: "+
		"load aws config for region us-west-2: failed to get shared config profile, holodeck-missing-profile")
	_, err = os.Stat(cache)
	require.ErrorIs(t, err, os.ErrNotExist)
}
