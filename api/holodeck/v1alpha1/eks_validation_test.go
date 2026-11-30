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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// eksEnv returns testutil.ValidEKSEnvironment() after applying mutate.
func eksEnv(mutate func(e *v1alpha1.Environment)) func() *v1alpha1.Environment {
	return func() *v1alpha1.Environment {
		e := testutil.ValidEKSEnvironment()
		mutate(e)
		return e
	}
}

// TestEnvironmentValidateEKS pins every spec-only eks rule and its exact
// message, in the order Validate checks them. Mutations that turn it RED:
// delete the kubernetes.install rule (the "kubernetes.install" row); drop the
// empty-slice normalization of the spec.instance zero check (the
// "instance with only ingressIpRanges: []" row); narrow the spec.instance
// check to Instance.Type (the "instance with only region" row); narrow the
// spec.auth check to Auth.PrivateKey (the "auth.keyName" and
// "auth.sshConfig {}" rows); count a pointer to a zero struct as unset (the
// "auth.sshConfig {}" row); drop the 63-character bound on label values (the
// "label value 64 chars" row); make the label value bound off by one, `>=`
// instead of `>` (the "label value 63 chars allowed" row); drop the
// 1-character bound on label keys (the "label key empty" row); replace the
// generic zero check with a hand-written field list for spec.instance or
// spec.auth (the row for each leaf field it misses); check the unsupported
// fields before the spec.eks rules, or reorder the unsupported table (the
// two "order:" rows).
func TestEnvironmentValidateEKS(t *testing.T) {
	tests := []struct {
		name string
		env  func() *v1alpha1.Environment
		want string
	}{
		{"valid", eksEnv(func(*v1alpha1.Environment) {}), ""},
		{"no eks block", eksEnv(func(e *v1alpha1.Environment) { e.Spec.EKS = nil }),
			"spec.eks is required for provider eks"},
		{"no region", eksEnv(func(e *v1alpha1.Environment) { e.Spec.EKS.Region = "" }),
			"spec.eks.region is required"},
		{"no node groups", eksEnv(func(e *v1alpha1.Environment) { e.Spec.EKS.NodeGroups = nil }),
			"spec.eks.nodeGroups must have at least one entry"},
		{"empty name", eksEnv(func(e *v1alpha1.Environment) { e.Spec.EKS.NodeGroups[0].Name = "" }),
			"spec.eks.nodeGroups[0].name is required"},
		{"duplicate name", eksEnv(func(e *v1alpha1.Environment) {
			e.Spec.EKS.NodeGroups = append(e.Spec.EKS.NodeGroups,
				v1alpha1.EKSNodeGroupSpec{Name: "cpu", InstanceType: "t3.large", Count: 1})
		}), `spec.eks.nodeGroups[1].name "cpu" is duplicated`},
		{"no type", eksEnv(func(e *v1alpha1.Environment) { e.Spec.EKS.NodeGroups[0].InstanceType = "" }),
			"spec.eks.nodeGroups[0].instanceType is required"},
		{"count 0", eksEnv(func(e *v1alpha1.Environment) { e.Spec.EKS.NodeGroups[0].Count = 0 }),
			"spec.eks.nodeGroups[0].count must be at least 1"},
		{"disk -1", eksEnv(func(e *v1alpha1.Environment) { e.Spec.EKS.NodeGroups[0].DiskSizeGB = -1 }),
			"spec.eks.nodeGroups[0].diskSizeGB must be positive"},
		{"ami", eksEnv(func(e *v1alpha1.Environment) { e.Spec.EKS.NodeGroups[0].AMIType = "BOTTLEROCKET_x86_64" }),
			`spec.eks.nodeGroups[0].amiType "BOTTLEROCKET_x86_64" is not supported; use one of ` +
				`AL2023_x86_64_STANDARD, AL2023_ARM_64_STANDARD, AL2023_x86_64_NVIDIA, AL2023_ARM_64_NVIDIA`},
		{"ami AL2023_ARM_64_NVIDIA allowed", eksEnv(func(e *v1alpha1.Environment) {
			e.Spec.EKS.NodeGroups[0].AMIType = "AL2023_ARM_64_NVIDIA"
		}), ""},
		{"label key 64 chars", eksEnv(func(e *v1alpha1.Environment) {
			e.Spec.EKS.NodeGroups[0].Labels = map[string]string{strings.Repeat("a", 64): "v"}
		}), `spec.eks.nodeGroups[0].labels key "` + strings.Repeat("a", 64) + `" must be 1-63 characters`},
		{"label key 63 chars allowed", eksEnv(func(e *v1alpha1.Environment) {
			e.Spec.EKS.NodeGroups[0].Labels = map[string]string{strings.Repeat("a", 63): "v"}
		}), ""},
		{"label key empty", eksEnv(func(e *v1alpha1.Environment) {
			e.Spec.EKS.NodeGroups[0].Labels = map[string]string{"": "v"}
		}), `spec.eks.nodeGroups[0].labels key "" must be 1-63 characters`},
		{"label value empty", eksEnv(func(e *v1alpha1.Environment) {
			e.Spec.EKS.NodeGroups[0].Labels = map[string]string{"k": ""}
		}), `spec.eks.nodeGroups[0].labels["k"] value must be 1-63 characters`},
		{"label value 64 chars", eksEnv(func(e *v1alpha1.Environment) {
			e.Spec.EKS.NodeGroups[0].Labels = map[string]string{"k": strings.Repeat("v", 64)}
		}), `spec.eks.nodeGroups[0].labels["k"] value must be 1-63 characters`},
		{"label value 63 chars allowed", eksEnv(func(e *v1alpha1.Environment) {
			e.Spec.EKS.NodeGroups[0].Labels = map[string]string{"k": strings.Repeat("v", 63)}
		}), ""},
		{"bad cidr", eksEnv(func(e *v1alpha1.Environment) { e.Spec.EKS.EndpointAccessCIDRs = []string{"10.0.0.0/33"} }),
			`spec.eks.endpointAccessCidrs[0] "10.0.0.0/33" is not a CIDR`},
		{"explicit 0.0.0.0/0 allowed", eksEnv(func(e *v1alpha1.Environment) {
			e.Spec.EKS.EndpointAccessCIDRs = []string{"0.0.0.0/0"}
		}), ""},
		{"instance.type", eksEnv(func(e *v1alpha1.Environment) { e.Spec.Instance = v1alpha1.Instance{Type: "t3.medium"} }),
			"spec.instance is not supported for provider eks"},
		{"instance with only region", eksEnv(func(e *v1alpha1.Environment) {
			e.Spec.Instance = v1alpha1.Instance{Region: "us-east-1"}
		}), "spec.instance is not supported for provider eks"},
		{"instance with only ingressIpRanges: []", eksEnv(func(e *v1alpha1.Environment) {
			e.Spec.IngressIpRanges = []string{}
		}), ""},
		{"instance.availabilityZone", eksEnv(func(e *v1alpha1.Environment) { e.Spec.AvailabilityZone = "us-west-2a" }),
			"spec.instance is not supported for provider eks"},
		{"instance.os", eksEnv(func(e *v1alpha1.Environment) { e.Spec.OS = "ubuntu-22.04" }),
			"spec.instance is not supported for provider eks"},
		{"instance.image.architecture", eksEnv(func(e *v1alpha1.Environment) { e.Spec.Image.Architecture = "arm64" }),
			"spec.instance is not supported for provider eks"},
		{"instance.image.imageId", eksEnv(func(e *v1alpha1.Environment) {
			id := "ami-0123456789abcdef0"
			e.Spec.Image.ImageId = &id
		}), "spec.instance is not supported for provider eks"},
		{"instance.ingressIpRanges", eksEnv(func(e *v1alpha1.Environment) { e.Spec.IngressIpRanges = []string{"10.0.0.0/8"} }),
			"spec.instance is not supported for provider eks"},
		{"instance.hostUrl", eksEnv(func(e *v1alpha1.Environment) { e.Spec.HostUrl = "10.0.0.1" }),
			"spec.instance is not supported for provider eks"},
		{"instance.rootVolumeSizeGB", eksEnv(func(e *v1alpha1.Environment) {
			size := int32(100)
			e.Spec.RootVolumeSizeGB = &size
		}), "spec.instance is not supported for provider eks"},
		{"cluster", eksEnv(func(e *v1alpha1.Environment) { e.Spec.Cluster = &v1alpha1.ClusterSpec{} }),
			"spec.cluster is not supported for provider eks"},
		{"loadBalancer", eksEnv(func(e *v1alpha1.Environment) { e.Spec.LoadBalancer = &v1alpha1.LoadBalancer{} }),
			"spec.loadBalancer is not supported for provider eks"},
		{"customTemplates", eksEnv(func(e *v1alpha1.Environment) {
			e.Spec.CustomTemplates = []v1alpha1.CustomTemplate{{Name: "t", Inline: "true"}}
		}), "spec.customTemplates is not supported for provider eks"},
		{"kernel.version", eksEnv(func(e *v1alpha1.Environment) { e.Spec.Kernel.Version = "6.8.0" }),
			"spec.kernel is not supported for provider eks"},
		{"auth.privateKey", eksEnv(func(e *v1alpha1.Environment) { e.Spec.PrivateKey = "/path/to/key" }),
			"spec.auth is not supported for provider eks"},
		{"auth.keyName", eksEnv(func(e *v1alpha1.Environment) { e.Spec.KeyName = "k" }),
			"spec.auth is not supported for provider eks"},
		{"auth.sshConfig {}", eksEnv(func(e *v1alpha1.Environment) { e.Spec.SSHConfig = &v1alpha1.SSHConfig{} }),
			"spec.auth is not supported for provider eks"},
		{"auth.username", eksEnv(func(e *v1alpha1.Environment) { e.Spec.Username = "ubuntu" }),
			"spec.auth is not supported for provider eks"},
		{"auth.publicKey", eksEnv(func(e *v1alpha1.Environment) { e.Spec.PublicKey = "/path/to/key.pub" }),
			"spec.auth is not supported for provider eks"},
		{"nvidiaDriver.install", eksEnv(func(e *v1alpha1.Environment) { e.Spec.NVIDIADriver.Install = true }),
			"spec.nvidiaDriver.install is not supported for provider eks"},
		{"containerRuntime.install", eksEnv(func(e *v1alpha1.Environment) { e.Spec.ContainerRuntime.Install = true }),
			"spec.containerRuntime.install is not supported for provider eks"},
		{"nvidiaContainerToolkit.install", eksEnv(func(e *v1alpha1.Environment) {
			e.Spec.NVIDIAContainerToolkit.Install = true
		}), "spec.nvidiaContainerToolkit.install is not supported for provider eks"},
		{"kubernetes.install", eksEnv(func(e *v1alpha1.Environment) { e.Spec.Kubernetes.Install = true }),
			"spec.kubernetes.install is not supported for provider eks"},
		{"order: spec.eks rules before unsupported fields", eksEnv(func(e *v1alpha1.Environment) {
			e.Spec.EKS.Region = ""
			e.Spec.Cluster = &v1alpha1.ClusterSpec{}
		}), "spec.eks.region is required"},
		{"order: spec.instance before spec.cluster", eksEnv(func(e *v1alpha1.Environment) {
			e.Spec.Instance = v1alpha1.Instance{Type: "t3.medium"}
			e.Spec.Cluster = &v1alpha1.ClusterSpec{}
		}), "spec.instance is not supported for provider eks"},
		{"aws env with eks block", func() *v1alpha1.Environment {
			e := testutil.ValidAWSEnvironment()
			e.Spec.EKS = testutil.ValidEKSEnvironment().Spec.EKS
			return e
		}, "spec.eks is only supported for provider eks"},
		{"ValidAWSEnvironment unchanged", testutil.ValidAWSEnvironment, ""},
		{"ValidSSHEnvironment unchanged", testutil.ValidSSHEnvironment, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.env().Validate()
			if tt.want == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tt.want)
		})
	}
}
