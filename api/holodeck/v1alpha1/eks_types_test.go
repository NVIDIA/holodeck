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

package v1alpha1_test

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// designExampleEnv is the example environment of the design spec
// (docs/plans/2026-11-26-eks-provider-design.md), verbatim.
const designExampleEnv = `apiVersion: holodeck.nvidia.com/v1alpha1
kind: Environment
metadata:
  name: eks-gpu
spec:
  provider: eks
  eks:
    region: us-east-1
    kubernetesVersion: "1.37"        # optional; unset means EKS's default, and the resolved value is recorded in status
    endpointAccessCidrs: []          # optional; the caller's public IP /32 is always added
    nodeGroups:
      - name: cpu
        instanceType: t3.medium
        count: 2
      - name: gpu
        instanceType: g4dn.xlarge
        count: 1
        amiType: AL2023_x86_64_NVIDIA # optional; see defaults
        diskSizeGB: 100               # optional
        labels: {nvidia.com/gpu.present: "true"}
`

// TestEKSSpecYAML pins the spec.eks field names against the design's example.
// encoding/json (under sigs.k8s.io/yaml) matches keys case-insensitively, so
// the unmarshal subtest alone cannot catch a mistyped tag; the marshal subtest
// compares the exact keys. Mutation: tag diskSizeGB as diskSizeGb -> the
// marshal subtest RED.
func TestEKSSpecYAML(t *testing.T) {
	var env v1alpha1.Environment
	require.NoError(t, yaml.Unmarshal([]byte(designExampleEnv), &env))
	require.NotNil(t, env.Spec.EKS)

	t.Run("unmarshal", func(t *testing.T) {
		require.Equal(t, v1alpha1.ProviderEKS, env.Spec.Provider)
		require.Equal(t, "us-east-1", env.Spec.EKS.Region)
		require.Equal(t, "1.37", env.Spec.EKS.KubernetesVersion)
		require.Equal(t, []string{}, env.Spec.EKS.EndpointAccessCIDRs)
		require.Equal(t, []v1alpha1.EKSNodeGroupSpec{
			{Name: "cpu", InstanceType: "t3.medium", Count: 2},
			{Name: "gpu", InstanceType: "g4dn.xlarge", Count: 1, AMIType: "AL2023_x86_64_NVIDIA", DiskSizeGB: 100,
				Labels: map[string]string{"nvidia.com/gpu.present": "true"}},
		}, env.Spec.EKS.NodeGroups)
		require.Nil(t, env.Spec.EKS.DevicePlugin)
		require.NoError(t, env.Validate())
	})

	t.Run("marshal", func(t *testing.T) {
		b, err := json.Marshal(env.Spec.EKS)
		require.NoError(t, err)
		require.JSONEq(t, `{"region":"us-east-1","kubernetesVersion":"1.37","nodeGroups":[`+
			`{"name":"cpu","instanceType":"t3.medium","count":2},`+
			`{"name":"gpu","instanceType":"g4dn.xlarge","count":1,"amiType":"AL2023_x86_64_NVIDIA",`+
			`"diskSizeGB":100,"labels":{"nvidia.com/gpu.present":"true"}}]}`, string(b))
	})
}

// eksOptOutEnv sets the two spec.eks keys the design example leaves out: a
// non-empty endpointAccessCidrs and the devicePlugin.install opt-out that CI
// consumers must set.
const eksOptOutEnv = `apiVersion: holodeck.nvidia.com/v1alpha1
kind: Environment
metadata:
  name: eks-ci
spec:
  provider: eks
  eks:
    region: us-west-2
    endpointAccessCidrs: [192.0.2.0/24]
    devicePlugin: {install: false}
    nodeGroups:
      - name: cpu
        instanceType: t3.medium
        count: 1
`

// TestEKSEnvironmentKeys pins the keys TestEKSSpecYAML and TestEKSStatusJSON
// do not reach: spec.eks and status.eks themselves, endpointAccessCidrs,
// devicePlugin and install. A mistyped devicePlugin or install tag makes the
// opt-out silently ignored, so the device plugin is installed anyway. The
// yaml subtest catches a misspelled key (mutations: devicePlugin ->
// devicePlugins, install -> installed). encoding/json matches keys
// case-insensitively, so only the marshal subtest catches a key that differs
// in case or is renamed (mutations: endpointAccessCidrs ->
// endpointAccessCIDRs, devicePlugin -> deviceplugin, install -> Install,
// spec eks -> EKS, status eks -> EKS, status eks -> eksStatus).
func TestEKSEnvironmentKeys(t *testing.T) {
	t.Run("yaml opt-out", func(t *testing.T) {
		var env v1alpha1.Environment
		require.NoError(t, yaml.Unmarshal([]byte(eksOptOutEnv), &env))
		require.NotNil(t, env.Spec.EKS)
		require.Equal(t, []string{"192.0.2.0/24"}, env.Spec.EKS.EndpointAccessCIDRs)
		require.False(t, env.Spec.EKS.DevicePluginEnabled())
		require.NoError(t, env.Validate())
	})

	t.Run("marshal whole environment", func(t *testing.T) {
		install := false
		env := testutil.ValidEKSEnvironment()
		env.Spec.EKS.EndpointAccessCIDRs = []string{"192.0.2.0/24"}
		env.Spec.EKS.DevicePlugin = &v1alpha1.EKSDevicePluginSpec{Install: &install}
		env.Status.EKS = &v1alpha1.EKSStatus{ClusterName: "test-eks"}
		b, err := json.Marshal(env)
		require.NoError(t, err)

		// Maps keep every key lookup exact; a struct would match case-insensitively.
		var doc, spec, status map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(b, &doc))
		require.NoError(t, json.Unmarshal(doc["spec"], &spec))
		require.NoError(t, json.Unmarshal(doc["status"], &status))
		require.Contains(t, slices.Sorted(maps.Keys(spec)), "eks")
		require.JSONEq(t, `{"region":"us-west-2","endpointAccessCidrs":["192.0.2.0/24"],`+
			`"nodeGroups":[{"name":"cpu","instanceType":"t3.medium","count":1}],"devicePlugin":{"install":false}}`,
			string(spec["eks"]))
		require.Contains(t, slices.Sorted(maps.Keys(status)), "eks")
		require.JSONEq(t, `{"clusterName":"test-eks"}`, string(status["eks"]))
	})
}

// TestEKSStatusJSON pins the status.eks field names: later tasks and older
// binaries read them back from the cache file to tear the environment down.
// Mutation: tag VpcID as vpcID -> RED.
func TestEKSStatusJSON(t *testing.T) {
	s := v1alpha1.EKSStatus{
		Region: "us-west-2", ClusterName: "c", ClusterARN: "arn:c", Endpoint: "https://e",
		KubernetesVersion: "1.37", NodeGroups: []string{"cpu", "gpu"}, ClusterRoleName: "c-eks-cluster",
		NodeRoleName: "c-eks-node", VpcID: "vpc-1", SubnetIDs: []string{"subnet-1", "subnet-2"},
		InternetGatewayID: "igw-1", RouteTableID: "rtb-1",
	}
	b, err := json.Marshal(s)
	require.NoError(t, err)
	require.JSONEq(t, `{"region":"us-west-2","clusterName":"c","clusterArn":"arn:c","endpoint":"https://e",`+
		`"kubernetesVersion":"1.37","nodeGroups":["cpu","gpu"],"clusterRoleName":"c-eks-cluster",`+
		`"nodeRoleName":"c-eks-node","vpcId":"vpc-1","subnetIds":["subnet-1","subnet-2"],`+
		`"internetGatewayId":"igw-1","routeTableId":"rtb-1"}`, string(b))

	empty, err := json.Marshal(v1alpha1.EKSStatus{})
	require.NoError(t, err)
	require.JSONEq(t, `{}`, string(empty))
}

// TestEKSDevicePluginEnabled pins the opt-out default: the device plugin is
// installed unless spec.eks.devicePlugin.install is explicitly false.
// Mutation: return false for a nil DevicePlugin -> the "no block" row RED.
func TestEKSDevicePluginEnabled(t *testing.T) {
	yes, no := true, false
	tests := []struct {
		name string
		spec v1alpha1.EKSSpec
		want bool
	}{
		{"no block", v1alpha1.EKSSpec{}, true},
		{"block without install", v1alpha1.EKSSpec{DevicePlugin: &v1alpha1.EKSDevicePluginSpec{}}, true},
		{"install true", v1alpha1.EKSSpec{DevicePlugin: &v1alpha1.EKSDevicePluginSpec{Install: &yes}}, true},
		{"install false", v1alpha1.EKSSpec{DevicePlugin: &v1alpha1.EKSDevicePluginSpec{Install: &no}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, tt.spec.DevicePluginEnabled())
		})
	}
}

// TestEKSDeepCopy checks that DeepCopy shares no slice, map or pointer of
// spec.eks or status.eks with the original. Mutation: shallow-copy NodeGroups
// in EKSSpec.DeepCopyInto -> RED.
func TestEKSDeepCopy(t *testing.T) {
	build := func() *v1alpha1.Environment {
		install := false
		e := testutil.ValidEKSEnvironment()
		e.Spec.EKS.NodeGroups[0].Labels = map[string]string{"k": "v"}
		e.Spec.EKS.EndpointAccessCIDRs = []string{"192.0.2.0/24"}
		e.Spec.EKS.DevicePlugin = &v1alpha1.EKSDevicePluginSpec{Install: &install}
		e.Status.EKS = &v1alpha1.EKSStatus{
			ClusterName: "test-eks", NodeGroups: []string{"cpu"}, SubnetIDs: []string{"subnet-a", "subnet-b"},
		}
		return e
	}
	env := build()

	c := env.DeepCopy()
	c.Spec.EKS.NodeGroups[0].Labels["k"] = "changed"
	c.Spec.EKS.EndpointAccessCIDRs[0] = "198.51.100.0/24"
	*c.Spec.EKS.DevicePlugin.Install = true
	c.Status.EKS.SubnetIDs[0] = "subnet-changed"
	c.Status.EKS.NodeGroups[0] = "changed"

	require.Equal(t, build(), env)
}
