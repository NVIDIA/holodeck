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
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	awseks "github.com/aws/aws-sdk-go-v2/service/eks"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// killPoint stands in for a process killed at the start of one call: the
// nth call of method copies the cache file to snapshot, closes fired and
// blocks until release is closed, then fails with "killed". Every other
// call goes through.
type killPoint struct {
	method   string
	nth      int
	cache    string
	snapshot string
	fired    chan struct{}
	release  chan struct{}

	mu    sync.Mutex
	calls int
	// copyErr is the snapshot copy's error, set before fired is closed.
	copyErr error
}

// hit counts a call of method and reports whether it is the kill point.
func (k *killPoint) hit(method string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if method != k.method {
		return false
	}
	k.calls++
	return k.calls == k.nth
}

func (k *killPoint) at(method string) error {
	if !k.hit(method) {
		return nil
	}
	data, err := os.ReadFile(k.cache)
	if err == nil {
		err = os.WriteFile(k.snapshot, data, 0o600) //nolint:gosec // G703: a path under t.TempDir()
	}
	k.copyErr = err
	close(k.fired)
	<-k.release
	return errors.New("killed")
}

// killEC2, killIAM and killEKS are the fake clients with a killPoint at the
// call that follows each create call of a create.
type killEC2 struct {
	*awsfake.FakeEC2
	k *killPoint
}

func (c killEC2) ModifyVpcAttribute(ctx context.Context, in *ec2.ModifyVpcAttributeInput, optFns ...func(*ec2.Options)) (*ec2.ModifyVpcAttributeOutput, error) {
	if err := c.k.at("ModifyVpcAttribute"); err != nil {
		return nil, err
	}
	return c.FakeEC2.ModifyVpcAttribute(ctx, in, optFns...)
}

func (c killEC2) AttachInternetGateway(ctx context.Context, in *ec2.AttachInternetGatewayInput, optFns ...func(*ec2.Options)) (*ec2.AttachInternetGatewayOutput, error) {
	if err := c.k.at("AttachInternetGateway"); err != nil {
		return nil, err
	}
	return c.FakeEC2.AttachInternetGateway(ctx, in, optFns...)
}

func (c killEC2) CreateRoute(ctx context.Context, in *ec2.CreateRouteInput, optFns ...func(*ec2.Options)) (*ec2.CreateRouteOutput, error) {
	if err := c.k.at("CreateRoute"); err != nil {
		return nil, err
	}
	return c.FakeEC2.CreateRoute(ctx, in, optFns...)
}

func (c killEC2) ModifySubnetAttribute(ctx context.Context, in *ec2.ModifySubnetAttributeInput, optFns ...func(*ec2.Options)) (*ec2.ModifySubnetAttributeOutput, error) {
	if err := c.k.at("ModifySubnetAttribute"); err != nil {
		return nil, err
	}
	return c.FakeEC2.ModifySubnetAttribute(ctx, in, optFns...)
}

type killIAM struct {
	*awsfake.FakeIAM
	k *killPoint
}

func (c killIAM) AttachRolePolicy(ctx context.Context, in *iam.AttachRolePolicyInput, optFns ...func(*iam.Options)) (*iam.AttachRolePolicyOutput, error) {
	if err := c.k.at("AttachRolePolicy"); err != nil {
		return nil, err
	}
	return c.FakeIAM.AttachRolePolicy(ctx, in, optFns...)
}

type killEKS struct {
	*awsfake.FakeEKS
	k *killPoint
}

func (c killEKS) DescribeCluster(ctx context.Context, in *awseks.DescribeClusterInput, optFns ...func(*awseks.Options)) (*awseks.DescribeClusterOutput, error) {
	if err := c.k.at("DescribeCluster"); err != nil {
		return nil, err
	}
	return c.FakeEKS.DescribeCluster(ctx, in, optFns...)
}

func (c killEKS) DescribeNodegroup(ctx context.Context, in *awseks.DescribeNodegroupInput, optFns ...func(*awseks.Options)) (*awseks.DescribeNodegroupOutput, error) {
	if err := c.k.at("DescribeNodegroup"); err != nil {
		return nil, err
	}
	return c.FakeEKS.DescribeNodegroup(ctx, in, optFns...)
}

// liveIDs returns the status.eks that names every resource f holds for the
// environment test-eks in us-west-2. f holds at most one VPC, internet
// gateway and route table.
func liveIDs(t *testing.T, f *awsfake.Fake) v1alpha1.EKSStatus {
	t.Helper()
	st := v1alpha1.EKSStatus{
		Region:            "us-west-2",
		VpcID:             keyOrEmpty(t, f.Store.Vpcs),
		SubnetIDs:         sortedKeys(f.Store.Subnets),
		InternetGatewayID: keyOrEmpty(t, f.Store.InternetGateways),
		RouteTableID:      keyOrEmpty(t, f.Store.RouteTables),
	}
	if _, ok := f.Store.Roles["test-eks-eks-cluster"]; ok {
		st.ClusterRoleName = "test-eks-eks-cluster"
	}
	if _, ok := f.Store.Roles["test-eks-eks-node"]; ok {
		st.NodeRoleName = "test-eks-eks-node"
	}
	if c, ok := f.Store.Clusters["test-eks"]; ok {
		st.ClusterName = "test-eks"
		st.ClusterARN = aws.ToString(c.Arn)
	}
	for key := range f.Store.Nodegroups {
		st.NodeGroups = append(st.NodeGroups, strings.TrimPrefix(key, "test-eks/"))
	}
	slices.Sort(st.NodeGroups)
	return st
}

// recordedIDs returns st without the fields that describe a resource
// rather than name one.
func recordedIDs(st *v1alpha1.EKSStatus) v1alpha1.EKSStatus {
	ids := *st
	ids.Endpoint = ""
	ids.KubernetesVersion = ""
	return ids
}

// TestCreateKilledAfterACreateCallLeavesACacheDeleteFinishes (RF 1): a
// create killed at the start of the call that follows any create call (a
// cancelled CI job, Ctrl-C: no rollback runs) leaves a cache file that
// names every resource created so far, so the Action's post step, which
// runs Delete with a provider of another name, deletes them all, the
// cluster among them.
// Mutations: write the cache only after each step -> every row RED; drop
// the write after any one create call -> that call's row RED.
func TestCreateKilledAfterACreateCallLeavesACacheDeleteFinishes(t *testing.T) {
	const prefix = "create eks environment test-eks: "
	cases := []struct {
		// created is the create call; method and nth the call after it.
		created string
		method  string
		nth     int
		// wantErr is the create's error once it is let go, given what
		// existed at the kill.
		wantErr func(live v1alpha1.EKSStatus) string
	}{
		{"CreateVpc", "ModifyVpcAttribute", 1, func(live v1alpha1.EKSStatus) string {
			return "create network: set EnableDnsSupport on " + live.VpcID + ": killed"
		}},
		{"CreateInternetGateway", "AttachInternetGateway", 1, func(live v1alpha1.EKSStatus) string {
			return "create network: attach internet gateway " + live.InternetGatewayID + " to " + live.VpcID + ": killed"
		}},
		{"CreateRouteTable", "CreateRoute", 1, func(live v1alpha1.EKSStatus) string {
			return "create network: create default route in " + live.RouteTableID + ": killed"
		}},
		{"the first CreateSubnet", "ModifySubnetAttribute", 1, func(live v1alpha1.EKSStatus) string {
			return "create network: enable public IPs on " + live.SubnetIDs[0] + ": killed"
		}},
		{"the second CreateSubnet", "ModifySubnetAttribute", 2, func(live v1alpha1.EKSStatus) string {
			return "create network: enable public IPs on " + live.SubnetIDs[1] + ": killed"
		}},
		{"CreateRole of the cluster role", "AttachRolePolicy", 1, func(v1alpha1.EKSStatus) string {
			return "create iam roles: attach policy " + clusterPolicyARN + " to test-eks-eks-cluster: killed"
		}},
		{"CreateRole of the node role", "AttachRolePolicy", 2, func(v1alpha1.EKSStatus) string {
			return "create iam roles: attach policy " + workerPolicyARN + " to test-eks-eks-node: killed"
		}},
		{"CreateCluster", "DescribeCluster", 1, func(v1alpha1.EKSStatus) string {
			return "create cluster: wait for cluster test-eks to be active: killed"
		}},
		{"CreateNodegroup", "DescribeNodegroup", 1, func(v1alpha1.EKSStatus) string {
			return "create node groups: wait for node group cpu to be active: killed"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.created, func(t *testing.T) {
			f := awsfake.New()
			f.Store.StrictDependencies()
			k := &killPoint{
				method:   tc.method,
				nth:      tc.nth,
				snapshot: filepath.Join(t.TempDir(), "snapshot.yaml"),
				fired:    make(chan struct{}),
				release:  make(chan struct{}),
			}
			p, cache := newTestProvider(t, testutil.ValidEKSEnvironment(), f,
				WithEC2Client(killEC2{f.EC2, k}), WithIAMClient(killIAM{f.IAM, k}), WithEKSClient(killEKS{f.EKS, k}))
			k.cache = cache

			createErr := make(chan error, 1)
			created := make(chan struct{})
			go func() {
				defer close(created)
				createErr <- p.Create()
			}()
			// A failed require must not leave the create blocked while
			// t.TempDir is removed: let it go and wait for it first.
			var once sync.Once
			release := func() { once.Do(func() { close(k.release) }) }
			t.Cleanup(func() {
				release()
				<-created
			})
			select {
			case <-k.fired:
			case err := <-createErr:
				t.Fatalf("create returned before the kill point: %v", err)
			}
			require.NoError(t, k.copyErr)

			live := liveIDs(t, f)
			snapshot := readCache(t, k.snapshot)
			require.NotNil(t, snapshot.Status.EKS)
			postStep, err := New(testLogger(), *renamedEnv(), k.snapshot, testOptions(f)...)
			require.NoError(t, err)
			require.NoError(t, postStep.Delete())
			require.True(t, f.Store.Empty(), "left after delete: %v", f.Store.ResourceCounts())
			// Delete also finds node groups it lists, so the names are
			// compared too.
			require.Equal(t, live, recordedIDs(snapshot.Status.EKS))

			release()
			require.EqualError(t, <-createErr, prefix+tc.wantErr(live))
		})
	}
}

// killAfterCreateClusterEKS is the fake EKS client with a killPoint at the
// end of CreateCluster: the fake creates the cluster, then the process is
// killed before the response reaches the provider, so the cluster's ARN is
// never written to the cache.
type killAfterCreateClusterEKS struct {
	*awsfake.FakeEKS
	k *killPoint
}

func (c killAfterCreateClusterEKS) CreateCluster(ctx context.Context, in *awseks.CreateClusterInput,
	optFns ...func(*awseks.Options)) (*awseks.CreateClusterOutput, error) {
	out, err := c.FakeEKS.CreateCluster(ctx, in, optFns...)
	if err != nil {
		return nil, err
	}
	if err := c.k.at("CreateCluster"); err != nil {
		return nil, err
	}
	return out, nil
}

// TestCreateKilledInCreateClusterDeleteFindsTheCluster (blind review of
// #961, finding 2): a create killed after AWS made the cluster but before
// CreateCluster returned leaves a cache that records the VPC, the roles and
// the cluster's name, written before the call. Delete from that cache, as
// the Action's post step runs it, deletes the cluster and leaves nothing.
// Mutation: record the name only once CreateCluster returns -> the teardown
// finds an unrecorded cluster in the VPC and deletes nothing -> RED.
func TestCreateKilledInCreateClusterDeleteFindsTheCluster(t *testing.T) {
	f := awsfake.New()
	f.Store.StrictDependencies()
	k := &killPoint{
		method:   "CreateCluster",
		nth:      1,
		snapshot: filepath.Join(t.TempDir(), "snapshot.yaml"),
		fired:    make(chan struct{}),
		release:  make(chan struct{}),
	}
	p, cache := newTestProvider(t, testutil.ValidEKSEnvironment(), f, WithEKSClient(killAfterCreateClusterEKS{f.EKS, k}))
	k.cache = cache

	createErr := make(chan error, 1)
	created := make(chan struct{})
	go func() {
		defer close(created)
		createErr <- p.Create()
	}()
	// A failed require must not leave the create blocked while t.TempDir is
	// removed: let it go and wait for it first.
	var once sync.Once
	release := func() { once.Do(func() { close(k.release) }) }
	t.Cleanup(func() {
		release()
		<-created
	})
	select {
	case <-k.fired:
	case err := <-createErr:
		t.Fatalf("create returned before the kill point: %v", err)
	}
	require.NoError(t, k.copyErr)

	require.Contains(t, f.Store.Clusters, "test-eks")
	snapshot := readCache(t, k.snapshot)
	require.NotNil(t, snapshot.Status.EKS)
	require.Equal(t, "test-eks", snapshot.Status.EKS.ClusterName)
	require.Empty(t, snapshot.Status.EKS.ClusterARN)
	require.Equal(t, keyOrEmpty(t, f.Store.Vpcs), snapshot.Status.EKS.VpcID)
	postStep, err := New(testLogger(), *renamedEnv(), k.snapshot, testOptions(f)...)
	require.NoError(t, err)
	require.NoError(t, postStep.Delete())
	require.True(t, f.Store.Empty(), "left after delete: %v", f.Store.ResourceCounts())

	release()
	require.EqualError(t, <-createErr, "create eks environment test-eks: create cluster: killed")
}
