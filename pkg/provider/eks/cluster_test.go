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
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	awseks "github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	internalaws "github.com/NVIDIA/holodeck/internal/aws"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// The ARNs the fake gives the two roles of cluster test-eks (account
// 123456789012, path /holodeck/).
const (
	testClusterRoleARN = "arn:aws:iam::123456789012:role/holodeck/test-eks-eks-cluster"
	testNodeRoleARN    = "arn:aws:iam::123456789012:role/holodeck/test-eks-eks-node"
)

// stepClock is a clock that moves only when sleep is called, by the slept
// duration, and records every sleep. It is safe for concurrent use.
type stepClock struct {
	mu     sync.Mutex
	t      time.Time
	sleeps []time.Duration
}

func newStepClock() *stepClock {
	return &stepClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *stepClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *stepClock) sleep(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
	c.sleeps = append(c.sleeps, d)
}

func (c *stepClock) slept() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.sleeps)
}

// tenSeconds returns n sleeps of 10s.
func tenSeconds(n int) []time.Duration {
	return slices.Repeat([]time.Duration{10 * time.Second}, n)
}

// TestCreateClusterInput: the cluster gets the cluster role, the subnets,
// both endpoint kinds with the caller's IP first in the allowlist, the
// API_AND_CONFIG_MAP access mode and the standard tags; its ARN, endpoint and
// resolved version are recorded.
// Mutations: drop EndpointPrivateAccess -> RED; put the caller's IP last or
// keep duplicates -> RED; send the spec version when unset -> the default
// row RED; record the spec version instead of the resolved one -> the
// default row RED.
func TestCreateClusterInput(t *testing.T) {
	const endpoint = "https://ABCD1234.gr7.us-west-2.eks.amazonaws.com"
	cases := []struct {
		name        string
		version     string
		wantVersion *string
		recorded    string
	}{
		{name: "no version: the EKS default is recorded", wantVersion: nil, recorded: "1.37"},
		{name: "the spec version is sent and recorded", version: "1.35", wantVersion: aws.String("1.35"), recorded: "1.35"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testutil.ValidEKSEnvironment()
			env.Spec.EKS.KubernetesVersion = tc.version
			env.Spec.EKS.EndpointAccessCIDRs = []string{"198.51.100.0/24", "203.0.113.7/32"}
			f := awsfake.New()
			f.Store.SeedNextClusterEndpoint(endpoint, "Y2E=")
			p, cache := newTestProvider(t, env, f)

			require.NoError(t, p.Create())
			st := readCache(t, cache).Status.EKS
			require.NotNil(t, st)
			ins := inputs[*awseks.CreateClusterInput](t, f, "CreateCluster")
			require.Len(t, ins, 1)
			in := ins[0]
			require.Equal(t, "test-eks", aws.ToString(in.Name))
			require.Equal(t, testClusterRoleARN, aws.ToString(in.RoleArn))
			require.Equal(t, tc.wantVersion, in.Version)
			require.NotNil(t, in.ResourcesVpcConfig)
			require.Len(t, st.SubnetIDs, 2)
			require.Equal(t, st.SubnetIDs, in.ResourcesVpcConfig.SubnetIds)
			require.Equal(t, aws.Bool(true), in.ResourcesVpcConfig.EndpointPublicAccess)
			require.Equal(t, aws.Bool(true), in.ResourcesVpcConfig.EndpointPrivateAccess)
			require.Equal(t, []string{"203.0.113.7/32", "198.51.100.0/24"}, in.ResourcesVpcConfig.PublicAccessCidrs)
			require.NotNil(t, in.AccessConfig)
			require.Equal(t, ekstypes.AuthenticationModeApiAndConfigMap, in.AccessConfig.AuthenticationMode)
			require.Equal(t, aws.Bool(true), in.AccessConfig.BootstrapClusterCreatorAdminPermissions)
			require.Equal(t, "holodeck", in.Tags["Project"])
			require.Equal(t, "test-eks", in.Tags["Name"])

			require.Equal(t, "test-eks", st.ClusterName)
			require.Equal(t, "arn:aws:eks:us-west-2:123456789012:cluster/test-eks", st.ClusterARN)
			require.Equal(t, endpoint, st.Endpoint)
			require.Equal(t, tc.recorded, st.KubernetesVersion)
		})
	}
}

// TestCreateCallerCIDRFailure: without the caller's IP there is no cluster
// and no open allowlist, and the rollback leaves nothing.
// Mutation: fall back to 0.0.0.0/0 -> Create succeeds -> RED.
func TestCreateCallerCIDRFailure(t *testing.T) {
	f := awsfake.New()
	f.Store.StrictDependencies()
	p, cache := newTestProvider(t, testutil.ValidEKSEnvironment(), f,
		WithCallerCIDR(func() (string, error) { return "", errors.New("injected: no route") }))

	require.EqualError(t, p.Create(), "create eks environment test-eks: create cluster: "+
		"detect caller public IP for the API allowlist: injected: no route")
	require.Zero(t, f.Store.CallsTo("CreateCluster"))
	require.True(t, f.Store.Empty(), "left after the rollback: %v", f.Store.ResourceCounts())
	require.Equal(t, terminatedStates, conditionStates(readCache(t, cache).Status.Conditions))
}

// TestCreateRetriesIAMPropagation (RF 1): a create that EKS refuses because
// the role it passes is not assumable yet is retried every 10s for up to 2
// minutes, for CreateCluster and CreateNodegroup alike; other errors are not
// retried.
// Mutations: remove the retry -> the retried rows RED; retry an
// InvalidParameterException that does not name the role ARN, or any error
// naming it -> the no-retry rows RED; pass the cluster role ARN to the node
// group retry -> the CreateNodegroup row RED; change the 10s interval or the
// 2m bound -> the give-up rows RED.
func TestCreateRetriesIAMPropagation(t *testing.T) {
	notAssumable := func(arn string) error {
		return &ekstypes.InvalidParameterException{Message: aws.String("Role with arn: " + arn + " could not be assumed")}
	}
	clusterInjected := notAssumable(testClusterRoleARN)
	nodeInjected := notAssumable(testNodeRoleARN)
	cases := []struct {
		name   string
		method string
		errs   []error
		// calls is how many calls method gets.
		calls  int
		sleeps []time.Duration
		// wantErr empty means Create succeeds.
		wantErr string
	}{
		{
			name: "CreateCluster: two refusals, then the cluster", method: "CreateCluster",
			errs: []error{clusterInjected, clusterInjected}, calls: 3, sleeps: tenSeconds(2),
		},
		{
			name: "CreateNodegroup: two refusals, then the node group", method: "CreateNodegroup",
			errs: []error{nodeInjected, nodeInjected}, calls: 3, sleeps: tenSeconds(2),
		},
		{
			name: "an InvalidParameterException without the role ARN is not retried", method: "CreateCluster",
			errs:    []error{&ekstypes.InvalidParameterException{Message: aws.String("Subnets are in one zone")}},
			calls:   1,
			wantErr: "create eks environment test-eks: create cluster: InvalidParameterException: Subnets are in one zone",
		},
		{
			name: "another error naming the role ARN is not retried", method: "CreateCluster",
			errs:    []error{errors.New("injected: " + testClusterRoleARN)},
			calls:   1,
			wantErr: "create eks environment test-eks: create cluster: injected: " + testClusterRoleARN,
		},
		{
			name: "CreateCluster gives up once 2m have passed", method: "CreateCluster",
			errs:    slices.Repeat([]error{clusterInjected}, 20),
			calls:   13,
			sleeps:  tenSeconds(12),
			wantErr: "create eks environment test-eks: create cluster: " + clusterInjected.Error(),
		},
		{
			name: "CreateNodegroup gives up once 2m have passed", method: "CreateNodegroup",
			errs:    slices.Repeat([]error{nodeInjected}, 20),
			calls:   13,
			sleeps:  tenSeconds(12),
			wantErr: "create eks environment test-eks: create node groups: create node group cpu: " + nodeInjected.Error(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			f.Store.StrictDependencies()
			for _, err := range tc.errs {
				f.Store.FailNext(tc.method, err)
			}
			clock := newStepClock()
			p, _ := newTestProvider(t, testutil.ValidEKSEnvironment(), f, WithSleep(clock.sleep), WithClock(clock.now))

			err := p.Create()
			require.Equal(t, tc.calls, f.Store.CallsTo(tc.method))
			require.Equal(t, tc.sleeps, clock.slept())
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				require.True(t, f.Store.Empty(), "left after the rollback: %v", f.Store.ResourceCounts())
				return
			}
			require.NoError(t, err)
		})
	}
}

// TestIsIAMPropagation: only an InvalidParameterException naming a
// non-empty role ARN is a propagation delay. Mutation: drop the empty-ARN
// guard -> the empty row RED (every message contains "").
func TestIsIAMPropagation(t *testing.T) {
	cases := []struct {
		name string
		err  error
		arn  string
		want bool
	}{
		{"names the ARN", &ekstypes.InvalidParameterException{Message: aws.String("Role " + testNodeRoleARN + " not assumable")}, testNodeRoleARN, true},
		{"names another ARN", &ekstypes.InvalidParameterException{Message: aws.String("Role " + testNodeRoleARN + " not assumable")}, testClusterRoleARN, false},
		{"no ARN to look for", &ekstypes.InvalidParameterException{Message: aws.String("anything")}, "", false},
		{"not an InvalidParameterException", errors.New(testNodeRoleARN), testNodeRoleARN, false},
		{"nil", nil, testNodeRoleARN, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isIAMPropagation(tc.err, tc.arn))
		})
	}
}

// TestCreateReselectsZonesOnUnsupportedAZ (RF 5): when EKS refuses a zone,
// the subnets move once to two of the zones it names that offer every type,
// and the cluster is created there; otherwise the create rolls back and
// names the valid zones.
// Mutations: return the error instead of re-selecting -> the first row RED;
// create the new subnets before deleting the old ones -> the first row's
// order check RED; skip the disassociation -> the first row's count RED;
// re-select more than once -> the twice row RED; pass a nil ValidZones on
// (selectZones reads nil as any zone) -> the none row RED; drop any one
// error check -> its row RED.
func TestCreateReselectsZonesOnUnsupportedAZ(t *testing.T) {
	unsupported := func(zones ...string) error {
		return &ekstypes.UnsupportedAvailabilityZoneException{Message: aws.String("unsupported"), ValidZones: zones}
	}
	const prefix = "create eks environment test-eks: create cluster: "
	rtb := func(t *testing.T, f *awsfake.Fake) string {
		return aws.ToString(inputs[*ec2.CreateRouteInput](t, f, "CreateRoute")[0].RouteTableId)
	}
	firstSubnet := func(t *testing.T, f *awsfake.Fake) string {
		return aws.ToString(inputs[*ec2.ModifySubnetAttributeInput](t, f, "ModifySubnetAttribute")[0].SubnetId)
	}

	t.Run("the subnets move to the valid zones", func(t *testing.T) {
		f := awsfake.New()
		f.Store.StrictDependencies()
		f.Store.FailNext("CreateCluster", unsupported("us-west-2c", "us-west-2d"))
		p, cache := newTestProvider(t, testutil.ValidEKSEnvironment(), f)

		require.NoError(t, p.Create())
		require.Equal(t, 2, f.Store.CallsTo("CreateCluster"))
		clusters := inputs[*awseks.CreateClusterInput](t, f, "CreateCluster")
		last := clusters[len(clusters)-1].ResourcesVpcConfig.SubnetIds
		var zones []string
		for _, id := range last {
			zones = append(zones, aws.ToString(f.Store.Subnets[id].AvailabilityZone))
		}
		require.Equal(t, []string{"us-west-2c", "us-west-2d"}, zones)
		require.Equal(t, 2, f.Store.ResourceCounts()["subnets"])
		st := readCache(t, cache).Status.EKS
		require.Equal(t, last, st.SubnetIDs)
		require.Equal(t, last, inputs[*awseks.CreateNodegroupInput](t, f, "CreateNodegroup")[0].Subnets)

		// The old subnets were disassociated, then deleted, before the new
		// ones were created: their CIDRs are the same.
		require.Len(t, inputs[*ec2.DisassociateRouteTableInput](t, f, "DisassociateRouteTable"), 2)
		require.Len(t, inputs[*ec2.DeleteSubnetInput](t, f, "DeleteSubnet"), 2)
		log := f.Store.CallLog()
		lastDelete, thirdCreate, creates := -1, -1, 0
		for i, method := range log {
			switch method {
			case "DeleteSubnet":
				lastDelete = i
			case "CreateSubnet":
				if creates++; creates == 3 {
					thirdCreate = i
				}
			}
		}
		require.Equal(t, 4, creates)
		require.Greater(t, thirdCreate, lastDelete, "a new subnet was created before the old ones were deleted: %v", log)
	})

	cases := []struct {
		name string
		seed func(f *awsfake.Fake)
		// calls is how many CreateCluster calls the create makes.
		calls int
		want  func(t *testing.T, f *awsfake.Fake) string
	}{
		{
			name:  "one valid zone is too few",
			seed:  func(f *awsfake.Fake) { f.Store.FailNext("CreateCluster", unsupported("us-west-2d")) },
			calls: 1,
			want: func(t *testing.T, f *awsfake.Fake) string {
				return prefix + "no two availability zones in us-west-2 offer every requested instance type " +
					"(t3.medium) and support EKS (valid zones: us-west-2d)"
			},
		},
		{
			name:  "no valid zones listed",
			seed:  func(f *awsfake.Fake) { f.Store.FailNext("CreateCluster", unsupported()) },
			calls: 1,
			want: func(t *testing.T, f *awsfake.Fake) string {
				return prefix + "no two availability zones in us-west-2 offer every requested instance type " +
					"(t3.medium) and support EKS (valid zones: none)"
			},
		},
		{
			name: "refused again after the move",
			seed: func(f *awsfake.Fake) {
				f.Store.FailNext("CreateCluster", unsupported("us-west-2c", "us-west-2d"))
				f.Store.FailNext("CreateCluster", unsupported("us-west-2a", "us-west-2b"))
			},
			calls: 2,
			want: func(t *testing.T, f *awsfake.Fake) string {
				return prefix + "UnsupportedAvailabilityZoneException: unsupported"
			},
		},
		{
			name: "access denied on the zones",
			seed: func(f *awsfake.Fake) {
				f.Store.FailNext("CreateCluster", unsupported("us-west-2c", "us-west-2d"))
				f.Store.FailNext("DescribeAvailabilityZones", nil)
				f.Store.FailNext("DescribeAvailabilityZones", accessDenied())
			},
			calls: 1,
			want: func(t *testing.T, f *awsfake.Fake) string {
				return prefix + "reselect zones: describe availability zones: api error AccessDeniedException: denied"
			},
		},
		{
			name: "describe route table fails",
			seed: func(f *awsfake.Fake) {
				f.Store.FailNext("CreateCluster", unsupported("us-west-2c", "us-west-2d"))
				f.Store.FailNext("DescribeRouteTables", errors.New("injected"))
			},
			calls: 1,
			want: func(t *testing.T, f *awsfake.Fake) string {
				return prefix + "replace subnets: describe route table " + rtb(t, f) + ": injected"
			},
		},
		{
			name: "disassociate fails",
			seed: func(f *awsfake.Fake) {
				f.Store.FailNext("CreateCluster", unsupported("us-west-2c", "us-west-2d"))
				f.Store.FailNext("DisassociateRouteTable", errors.New("injected"))
			},
			calls: 1,
			want: func(t *testing.T, f *awsfake.Fake) string {
				return prefix + "replace subnets: disassociate route table " + rtb(t, f) + " from " + firstSubnet(t, f) + ": injected"
			},
		},
		{
			name: "delete subnet fails",
			seed: func(f *awsfake.Fake) {
				f.Store.FailNext("CreateCluster", unsupported("us-west-2c", "us-west-2d"))
				f.Store.FailNext("DeleteSubnet", errors.New("injected"))
			},
			calls: 1,
			want: func(t *testing.T, f *awsfake.Fake) string {
				return prefix + "replace subnets: delete subnet " + firstSubnet(t, f) + ": injected"
			},
		},
		{
			name: "create subnet in a valid zone fails",
			seed: func(f *awsfake.Fake) {
				f.Store.FailNext("CreateCluster", unsupported("us-west-2c", "us-west-2d"))
				f.Store.FailNext("CreateSubnet", nil)
				f.Store.FailNext("CreateSubnet", nil)
				f.Store.FailNext("CreateSubnet", errors.New("injected"))
			},
			calls: 1,
			want: func(t *testing.T, f *awsfake.Fake) string {
				return prefix + "replace subnets: create network: create subnet in us-west-2c: injected"
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			f.Store.StrictDependencies()
			tc.seed(f)
			p, cache := newTestProvider(t, testutil.ValidEKSEnvironment(), f)

			err := p.Create()
			require.EqualError(t, err, tc.want(t, f))
			require.Equal(t, tc.calls, f.Store.CallsTo("CreateCluster"))
			require.True(t, f.Store.Empty(), "left after the rollback: %v", f.Store.ResourceCounts())
			require.Equal(t, terminatedStates, conditionStates(readCache(t, cache).Status.Conditions))
		})
	}
}

// tokenFillingEKS is the fake EKS client plus what the SDK's idempotency
// middleware does to a CreateCluster input (vendored
// service/eks/api_op_CreateCluster.go): a nil ClientRequestToken is set, in
// the caller's input, to a new token. It records the token each call sends.
type tokenFillingEKS struct {
	internalaws.EKSClient

	mu     sync.Mutex
	tokens []string
}

func (c *tokenFillingEKS) CreateCluster(ctx context.Context, in *awseks.CreateClusterInput,
	optFns ...func(*awseks.Options)) (*awseks.CreateClusterOutput, error) {
	c.mu.Lock()
	if in.ClientRequestToken == nil {
		in.ClientRequestToken = aws.String(fmt.Sprintf("token-%d", len(c.tokens)+1))
	}
	c.tokens = append(c.tokens, aws.ToString(in.ClientRequestToken))
	c.mu.Unlock()
	return c.EKSClient.CreateCluster(ctx, in, optFns...)
}

// TestCreateClusterNewTokenAfterZoneMove (RF 5): the CreateCluster after the
// move to the valid zones sends a new idempotency token, since its subnets
// differ from the refused call's. The SDK writes the token into the input,
// so reusing the input would resend the first one.
// Mutation: keep the token when retrying after the move -> RED.
func TestCreateClusterNewTokenAfterZoneMove(t *testing.T) {
	f := awsfake.New()
	f.Store.FailNext("CreateCluster", &ekstypes.UnsupportedAvailabilityZoneException{
		Message: aws.String("unsupported"), ValidZones: []string{"us-west-2c", "us-west-2d"},
	})
	client := &tokenFillingEKS{EKSClient: f.EKS}
	p, _ := newTestProvider(t, testutil.ValidEKSEnvironment(), f, WithEKSClient(client))

	require.NoError(t, p.Create())
	require.Equal(t, []string{"token-1", "token-2"}, client.tokens)
}

// TestCreateClusterNameTakenKeepsTheOtherCluster: when a cluster of that name
// already exists, the create fails and its rollback deletes what it made but
// not that cluster: the name recorded before CreateCluster is dropped when
// the call reports that the name is taken.
// Mutation: keep the name after ResourceInUseException -> the teardown finds
// the other cluster outside the environment's VPC, deletes nothing and the
// rollback fails -> RED.
func TestCreateClusterNameTakenKeepsTheOtherCluster(t *testing.T) {
	f := awsfake.New()
	f.Store.StrictDependencies()
	f.Store.Clusters["test-eks"] = &ekstypes.Cluster{
		Name:   aws.String("test-eks"),
		Arn:    aws.String("arn:aws:eks:us-west-2:123456789012:cluster/test-eks"),
		Status: ekstypes.ClusterStatusActive,
	}
	p, cache := newTestProvider(t, testutil.ValidEKSEnvironment(), f)

	require.EqualError(t, p.Create(), "create eks environment test-eks: create cluster: "+
		"ResourceInUseException: Cluster already exists with name: test-eks")
	require.Contains(t, f.Store.Clusters, "test-eks")
	counts := f.Store.ResourceCounts()
	require.Equal(t, 1, counts["clusters"])
	counts["clusters"] = 0
	for kind, n := range counts {
		require.Zero(t, n, "%s left after the rollback", kind)
	}
	require.Empty(t, readCache(t, cache).Status.EKS.ClusterName)
}

// lostResponseEKS stands in for a CreateCluster that AWS completed but whose
// every response was lost: the fake creates the cluster, and the call then
// reports "connection reset".
type lostResponseEKS struct {
	*awsfake.FakeEKS
}

func (c lostResponseEKS) CreateCluster(ctx context.Context, in *awseks.CreateClusterInput,
	optFns ...func(*awseks.Options)) (*awseks.CreateClusterOutput, error) {
	if _, err := c.FakeEKS.CreateCluster(ctx, in, optFns...); err != nil {
		return nil, err
	}
	return nil, errors.New("connection reset")
}

// TestCreateClusterLostResponseIsRolledBack (blind review of #961, finding
// 2): the cluster's name is in the cache before CreateCluster is called, so
// the cluster that call made although it reported a failure is the
// environment's, and the rollback tears it down with everything else; Delete
// on the cache that is left finds nothing more.
// Mutation: record the name only once CreateCluster returns -> the teardown
// finds an unrecorded cluster in the VPC, deletes nothing and the rollback
// fails -> RED.
func TestCreateClusterLostResponseIsRolledBack(t *testing.T) {
	f := awsfake.New()
	f.Store.StrictDependencies()
	p, cache := newTestProvider(t, testutil.ValidEKSEnvironment(), f, WithEKSClient(lostResponseEKS{f.EKS}))

	require.EqualError(t, p.Create(), "create eks environment test-eks: create cluster: connection reset")
	assert.Empty(t, sortedKeys(f.Store.Clusters), "clusters left after the rollback")
	assert.True(t, f.Store.Empty(), "left after the rollback: %v", f.Store.ResourceCounts())
	env := readCache(t, cache)
	require.Equal(t, "test-eks", env.Status.EKS.ClusterName)
	require.Equal(t, terminatedStates, conditionStates(env.Status.Conditions))

	require.NoError(t, p.Delete())
	require.True(t, f.Store.Empty(), "left after delete: %v", f.Store.ResourceCounts())
}
