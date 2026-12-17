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
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awseks "github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// nodegroupInputs returns the CreateNodegroup inputs by node group name.
func nodegroupInputs(t *testing.T, f *awsfake.Fake) map[string]*awseks.CreateNodegroupInput {
	t.Helper()
	byName := map[string]*awseks.CreateNodegroupInput{}
	for _, in := range inputs[*awseks.CreateNodegroupInput](t, f, "CreateNodegroup") {
		byName[aws.ToString(in.NodegroupName)] = in
	}
	return byName
}

// TestCreateNodegroupsInput: each node group is sized min = max = desired =
// count, on its instance type and resolved AMI type, in the cluster's
// subnets with the node role, on demand and tagged; NVIDIA groups carry the
// device plugin label next to the user's labels, and every name is recorded.
// Mutations: min 1 instead of count -> RED; label every group -> the cpu row
// RED; recognise only x86_64 NVIDIA AMIs -> the arm row RED; drop the user's
// labels on an NVIDIA group -> the gpu row RED; send DiskSize 0 when unset ->
// the cpu row RED; add the label to the user's own map instead of a copy ->
// the cached spec check RED.
func TestCreateNodegroupsInput(t *testing.T) {
	env := testutil.ValidEKSEnvironment()
	env.Spec.EKS.NodeGroups = []v1alpha1.EKSNodeGroupSpec{
		{Name: "cpu", InstanceType: "t3.medium", Count: 2, Labels: map[string]string{"role": "cpu"}},
		{Name: "gpu", InstanceType: "g4dn.xlarge", Count: 1, DiskSizeGB: 100, Labels: map[string]string{"team": "gpu"}},
		{Name: "arm", InstanceType: "g5g.xlarge", Count: 3},
	}
	// The fake cluster has no Kubernetes API; the device plugin install is
	// TestInstallDevicePlugin's subject, and the label goes on either way.
	env.Spec.EKS.DevicePlugin = &v1alpha1.EKSDevicePluginSpec{Install: aws.Bool(false)}
	f := awsfake.New()
	p, cache := newTestProvider(t, env, f)

	require.NoError(t, p.Create())
	st := readCache(t, cache).Status.EKS
	require.NotNil(t, st)
	require.Equal(t, []string{"arm", "cpu", "gpu"}, st.NodeGroups)
	require.Equal(t, "holodeck.nvidia.com/nvidia-device-plugin", DevicePluginLabel)

	ins := nodegroupInputs(t, f)
	require.Len(t, ins, 3)
	for _, want := range []struct {
		name     string
		count    int32
		instance string
		ami      ekstypes.AMITypes
		disk     *int32
		labels   map[string]string
	}{
		{"cpu", 2, "t3.medium", ekstypes.AMITypesAl2023X8664Standard, nil, map[string]string{"role": "cpu"}},
		{"gpu", 1, "g4dn.xlarge", ekstypes.AMITypesAl2023X8664Nvidia, aws.Int32(100),
			map[string]string{"team": "gpu", "holodeck.nvidia.com/nvidia-device-plugin": "true"}},
		{"arm", 3, "g5g.xlarge", ekstypes.AMITypesAl2023Arm64Nvidia, nil,
			map[string]string{"holodeck.nvidia.com/nvidia-device-plugin": "true"}},
	} {
		in := ins[want.name]
		require.NotNil(t, in, want.name)
		require.Equal(t, "test-eks", aws.ToString(in.ClusterName), want.name)
		require.Equal(t, &ekstypes.NodegroupScalingConfig{
			MinSize: aws.Int32(want.count), MaxSize: aws.Int32(want.count), DesiredSize: aws.Int32(want.count),
		}, in.ScalingConfig, want.name)
		require.Equal(t, []string{want.instance}, in.InstanceTypes, want.name)
		require.Equal(t, want.ami, in.AmiType, want.name)
		require.Equal(t, want.disk, in.DiskSize, want.name)
		require.Equal(t, want.labels, in.Labels, want.name)
		require.Equal(t, st.SubnetIDs, in.Subnets, want.name)
		require.Len(t, in.Subnets, 2, want.name)
		require.Equal(t, testNodeRoleARN, aws.ToString(in.NodeRole), want.name)
		require.Equal(t, ekstypes.CapacityTypesOnDemand, in.CapacityType, want.name)
		require.Equal(t, "holodeck", in.Tags["Project"], want.name)
	}
	// The spec the cache records keeps the user's labels as written.
	require.Equal(t, map[string]string{"team": "gpu"}, readCache(t, cache).Spec.EKS.NodeGroups[1].Labels)
}

// stuckEKS is the fake EKS client, except that node group "cpu" never
// reports ACTIVE (CREATING instead) and CreateNodegroup of "gpu" fails.
type stuckEKS struct {
	*awsfake.FakeEKS
}

func (e stuckEKS) CreateNodegroup(ctx context.Context, in *awseks.CreateNodegroupInput, optFns ...func(*awseks.Options)) (*awseks.CreateNodegroupOutput, error) {
	if aws.ToString(in.NodegroupName) == "gpu" {
		return nil, errors.New("injected")
	}
	return e.FakeEKS.CreateNodegroup(ctx, in, optFns...)
}

func (e stuckEKS) DescribeNodegroup(ctx context.Context, in *awseks.DescribeNodegroupInput, optFns ...func(*awseks.Options)) (*awseks.DescribeNodegroupOutput, error) {
	out, err := e.FakeEKS.DescribeNodegroup(ctx, in, optFns...)
	if err == nil && aws.ToString(in.NodegroupName) == "cpu" && out.Nodegroup.Status == ekstypes.NodegroupStatusActive {
		out.Nodegroup.Status = ekstypes.NodegroupStatusCreating
	}
	return out, err
}

// TestCreateNodegroupFailureStopsTheOtherWaits: when one node group fails,
// the create stops waiting for the others and rolls back at once, instead of
// waiting up to WaitTimeout for a node group it is about to delete.
// Mutation: wait with the parent context instead of the group's -> the cpu
// wait runs for 30m -> the test times out -> RED.
func TestCreateNodegroupFailureStopsTheOtherWaits(t *testing.T) {
	f := awsfake.New()
	f.Store.StrictDependencies()
	p, _ := newTestProvider(t, twoGroupEnv(), f, WithEKSClient(stuckEKS{f.EKS}))

	require.EqualError(t, p.Create(), "create eks environment test-eks: create node groups: create node group gpu: injected")
	require.True(t, f.Store.Empty(), "left after the rollback: %v", f.Store.ResourceCounts())
}

// lostNodegroupResponseEKS stands in for a CreateNodegroup that AWS
// completed but whose response was lost: the fake creates the node group,
// and the call then reports "connection reset".
type lostNodegroupResponseEKS struct {
	*awsfake.FakeEKS
}

func (c lostNodegroupResponseEKS) CreateNodegroup(ctx context.Context, in *awseks.CreateNodegroupInput,
	optFns ...func(*awseks.Options)) (*awseks.CreateNodegroupOutput, error) {
	if _, err := c.FakeEKS.CreateNodegroup(ctx, in, optFns...); err != nil {
		return nil, err
	}
	return nil, errors.New("connection reset")
}

// TestCreateNodegroupLostResponseIsRolledBack: the node group's name is in
// the cache before CreateNodegroup is called, so the node group that call
// made although it reported a failure is the environment's, and the
// rollback deletes it with everything else.
// Mutation: record the name only once CreateNodegroup returns -> the
// teardown finds an unrecorded node group, deletes nothing and the rollback
// fails -> RED.
func TestCreateNodegroupLostResponseIsRolledBack(t *testing.T) {
	f := awsfake.New()
	f.Store.StrictDependencies()
	p, cache := newTestProvider(t, testutil.ValidEKSEnvironment(), f, WithEKSClient(lostNodegroupResponseEKS{f.EKS}))

	require.EqualError(t, p.Create(),
		"create eks environment test-eks: create node groups: create node group cpu: connection reset")
	require.True(t, f.Store.Empty(), "left after the rollback: %v", f.Store.ResourceCounts())
	env := readCache(t, cache)
	require.Equal(t, []string{"cpu"}, env.Status.EKS.NodeGroups)
	require.Equal(t, terminatedStates, conditionStates(env.Status.Conditions))
}

// TestNodegroupExplicitAMI: an explicit amiType is sent as is, and STANDARD
// on an NVIDIA type gets no device plugin label. Mutation: ignore an explicit
// amiType -> RED.
func TestNodegroupExplicitAMI(t *testing.T) {
	env := testutil.ValidEKSEnvironment()
	env.Spec.EKS.NodeGroups = []v1alpha1.EKSNodeGroupSpec{
		{Name: "gpu", InstanceType: "g4dn.xlarge", Count: 1, AMIType: v1alpha1.EKSAMIAL2023X8664Standard},
	}
	f := awsfake.New()
	p, _ := newTestProvider(t, env, f)

	require.NoError(t, p.Create())
	in := nodegroupInputs(t, f)["gpu"]
	require.NotNil(t, in)
	require.Equal(t, ekstypes.AMITypesAl2023X8664Standard, in.AmiType)
	require.NotContains(t, in.Labels, DevicePluginLabel)
}
