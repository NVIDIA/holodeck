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
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// amdRefused is the rejection of the g4ad.xlarge fixture: the fake seeds it
// with one AMD GPU.
const amdRefused = "instance type g4ad.xlarge has AMD GPUs; no EKS AMI in this release supports them"

// describedType returns what the fake's DescribeInstanceTypes reports for
// instanceType.
func describedType(t *testing.T, f *awsfake.Fake, instanceType string) ec2types.InstanceTypeInfo {
	t.Helper()
	out, err := f.EC2.DescribeInstanceTypes(t.Context(), &ec2.DescribeInstanceTypesInput{
		InstanceTypes: []ec2types.InstanceType{ec2types.InstanceType(instanceType)},
	})
	require.NoError(t, err)
	require.Len(t, out.InstanceTypes, 1)
	return out.InstanceTypes[0]
}

// TestAMITypeFor: the default AMI type follows the GPU manufacturer and the
// supported architectures DescribeInstanceTypes reports, never the type
// name. The manufacturer strings are AWS's (checked against real
// describe-instance-types on 2026-12-01: g4dn.xlarge and g5g.xlarge report
// "NVIDIA").
// Mutations: decide by strings.HasPrefix(type, "g") -> the g4ad and p5 rows
// RED; compare the manufacturer case-sensitively -> the lowercase row RED;
// read only the first GPU -> the mixed row RED; treat any arm64 in the list
// as ARM -> the x86_64-and-arm64 row RED; name a fixed vendor in the
// rejection -> the Habana row RED.
func TestAMITypeFor(t *testing.T) {
	cases := []struct {
		name         string
		instanceType string
		seed         func(s *awsfake.Store)
		// info, when set, is used instead of describing instanceType.
		info    *ec2types.InstanceTypeInfo
		want    ekstypes.AMITypes
		wantErr string
	}{
		{name: "g4dn.xlarge has an NVIDIA GPU and is x86_64", instanceType: "g4dn.xlarge",
			want: ekstypes.AMITypesAl2023X8664Nvidia},
		{name: "g5g.xlarge has an NVIDIA GPU and is arm64", instanceType: "g5g.xlarge",
			want: ekstypes.AMITypesAl2023Arm64Nvidia},
		{name: "t3.medium has no GPU and is x86_64", instanceType: "t3.medium",
			want: ekstypes.AMITypesAl2023X8664Standard},
		{name: "m7g.large has no GPU and is arm64", instanceType: "m7g.large",
			seed: func(s *awsfake.Store) { s.SeedInstanceTypeArchs("m7g.large", ec2types.ArchitectureTypeArm64) },
			want: ekstypes.AMITypesAl2023Arm64Standard},
		// g4ad is retired: no g4ad.* type exists in us-east-1 or us-west-2
		// any more (describe-instance-types, 2026-12-01). The fake still
		// seeds g4ad.xlarge with an AMD GPU, and this fixture row is the only
		// way to exercise the non-NVIDIA branch.
		{name: "g4ad.xlarge fixture: AMD GPUs are refused", instanceType: "g4ad.xlarge", wantErr: amdRefused},
		{name: "another vendor is named as AWS reports it", instanceType: "dl1.24xlarge",
			seed:    func(s *awsfake.Store) { s.SeedInstanceTypeGPU("dl1.24xlarge", "Habana", 8, 96) },
			wantErr: "instance type dl1.24xlarge has Habana GPUs; no EKS AMI in this release supports them"},
		{name: "the manufacturer matches case-insensitively", instanceType: "p5.48xlarge",
			seed: func(s *awsfake.Store) { s.SeedInstanceTypeGPU("p5.48xlarge", "nvidia", 8, 192) },
			want: ekstypes.AMITypesAl2023X8664Nvidia},
		{name: "i386 and x86_64 is x86_64", instanceType: "t2.micro",
			seed: func(s *awsfake.Store) {
				s.SeedInstanceTypeArchs("t2.micro", ec2types.ArchitectureTypeI386, ec2types.ArchitectureTypeX8664)
			},
			want: ekstypes.AMITypesAl2023X8664Standard},
		{name: "x86_64 and arm64 is not arm64 only", instanceType: "m5.large",
			seed: func(s *awsfake.Store) {
				s.SeedInstanceTypeArchs("m5.large", ec2types.ArchitectureTypeX8664, ec2types.ArchitectureTypeArm64)
			},
			want: ekstypes.AMITypesAl2023X8664Standard},
		{name: "any NVIDIA GPU makes it an NVIDIA type",
			info: &ec2types.InstanceTypeInfo{
				InstanceType:  "fixture.mixed",
				ProcessorInfo: &ec2types.ProcessorInfo{SupportedArchitectures: []ec2types.ArchitectureType{ec2types.ArchitectureTypeX8664}},
				GpuInfo: &ec2types.GpuInfo{Gpus: []ec2types.GpuDeviceInfo{
					{Manufacturer: aws.String("AMD"), Count: aws.Int32(1)},
					{Manufacturer: aws.String("NVIDIA"), Count: aws.Int32(1)},
				}},
			},
			want: ekstypes.AMITypesAl2023X8664Nvidia},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			if tc.seed != nil {
				tc.seed(f.Store)
			}
			var info ec2types.InstanceTypeInfo
			if tc.info != nil {
				info = *tc.info
			} else {
				info = describedType(t, f, tc.instanceType)
			}

			got, err := amiTypeFor(info)
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				require.Empty(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// TestIsNVIDIAAMI: the two AL2023 NVIDIA AMI types are the NVIDIA ones.
// Mutation: recognise only the x86_64 NVIDIA type -> the arm64 row RED.
func TestIsNVIDIAAMI(t *testing.T) {
	cases := []struct {
		ami  ekstypes.AMITypes
		want bool
	}{
		{ekstypes.AMITypesAl2023X8664Nvidia, true},
		{ekstypes.AMITypesAl2023Arm64Nvidia, true},
		{ekstypes.AMITypesAl2023X8664Standard, false},
		{ekstypes.AMITypesAl2023Arm64Standard, false},
	}
	for _, tc := range cases {
		t.Run(string(tc.ami), func(t *testing.T) {
			require.Equal(t, tc.want, isNVIDIAAMI(tc.ami))
		})
	}
}

// TestResolveAMITypes: each node group gets the default AMI type of its
// instance type, or its explicit amiType when that matches the architecture.
// A type with GPUs from a vendor other than NVIDIA is refused whatever the
// amiType.
// Mutations: ignore an explicit amiType -> the explicit rows RED; skip the
// architecture check -> the two mismatch rows RED; check the GPU vendor only
// when amiType is unset -> the two explicit g4ad.xlarge rows RED; skip the
// check that every type was described -> the not-offered row RED; drop the
// describe error -> the access-denied row RED.
func TestResolveAMITypes(t *testing.T) {
	cases := []struct {
		name    string
		groups  []v1alpha1.EKSNodeGroupSpec
		seed    func(f *awsfake.Fake)
		want    map[string]ekstypes.AMITypes
		wantErr string
	}{
		{
			name: "defaults from each instance type",
			groups: []v1alpha1.EKSNodeGroupSpec{
				{Name: "cpu", InstanceType: "t3.medium", Count: 1},
				{Name: "gpu", InstanceType: "g4dn.xlarge", Count: 1},
				{Name: "arm", InstanceType: "g5g.xlarge", Count: 1},
			},
			want: map[string]ekstypes.AMITypes{
				"cpu": ekstypes.AMITypesAl2023X8664Standard,
				"gpu": ekstypes.AMITypesAl2023X8664Nvidia,
				"arm": ekstypes.AMITypesAl2023Arm64Nvidia,
			},
		},
		{
			name:   "STANDARD on an NVIDIA type is allowed",
			groups: []v1alpha1.EKSNodeGroupSpec{{Name: "gpu", InstanceType: "g4dn.xlarge", Count: 1, AMIType: v1alpha1.EKSAMIAL2023X8664Standard}},
			want:   map[string]ekstypes.AMITypes{"gpu": ekstypes.AMITypesAl2023X8664Standard},
		},
		{
			name:   "arm64 STANDARD on an arm64 NVIDIA type is allowed",
			groups: []v1alpha1.EKSNodeGroupSpec{{Name: "arm", InstanceType: "g5g.xlarge", Count: 1, AMIType: v1alpha1.EKSAMIAL2023ARM64Standard}},
			want:   map[string]ekstypes.AMITypes{"arm": ekstypes.AMITypesAl2023Arm64Standard},
		},
		{
			// A GPU vendor without an EKS AMI is refused whatever the
			// amiType: STANDARD on an NVIDIA type exists so gpu-operator can
			// install its own driver, which has no AMD or Habana analogue.
			name:    "STANDARD on the g4ad.xlarge fixture is refused",
			groups:  []v1alpha1.EKSNodeGroupSpec{{Name: "amd", InstanceType: "g4ad.xlarge", Count: 1, AMIType: v1alpha1.EKSAMIAL2023X8664Standard}},
			wantErr: amdRefused,
		},
		{
			name:    "an NVIDIA amiType on the g4ad.xlarge fixture is refused",
			groups:  []v1alpha1.EKSNodeGroupSpec{{Name: "amd", InstanceType: "g4ad.xlarge", Count: 1, AMIType: v1alpha1.EKSAMIAL2023X8664NVIDIA}},
			wantErr: amdRefused,
		},
		{
			name:    "an x86_64 amiType on an arm64 type is refused",
			groups:  []v1alpha1.EKSNodeGroupSpec{{Name: "gpu", InstanceType: "g5g.xlarge", Count: 1, AMIType: v1alpha1.EKSAMIAL2023X8664NVIDIA}},
			wantErr: "node group gpu: amiType AL2023_x86_64_NVIDIA does not match instance type g5g.xlarge (arm64)",
		},
		{
			name:    "an arm64 amiType on an x86_64 type is refused",
			groups:  []v1alpha1.EKSNodeGroupSpec{{Name: "cpu", InstanceType: "t3.medium", Count: 1, AMIType: v1alpha1.EKSAMIAL2023ARM64NVIDIA}},
			wantErr: "node group cpu: amiType AL2023_ARM_64_NVIDIA does not match instance type t3.medium (x86_64)",
		},
		{
			name:    "a default on the g4ad.xlarge fixture is refused",
			groups:  []v1alpha1.EKSNodeGroupSpec{{Name: "amd", InstanceType: "g4ad.xlarge", Count: 1}},
			wantErr: amdRefused,
		},
		{
			name:    "a type the region does not describe is refused",
			groups:  []v1alpha1.EKSNodeGroupSpec{{Name: "gpu", InstanceType: "g4dn.xlarge", Count: 1}},
			seed:    func(f *awsfake.Fake) { f.Store.SeedInstanceTypeAbsent("g4dn.xlarge") },
			wantErr: "instance type g4dn.xlarge is not offered in us-west-2",
		},
		{
			name:    "access denied on the instance types",
			groups:  []v1alpha1.EKSNodeGroupSpec{{Name: "cpu", InstanceType: "t3.medium", Count: 1}},
			seed:    func(f *awsfake.Fake) { f.Store.FailNext("DescribeInstanceTypes", accessDenied()) },
			wantErr: "describe instance types: api error AccessDeniedException: denied",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testutil.ValidEKSEnvironment()
			env.Spec.EKS.NodeGroups = tc.groups
			f := awsfake.New()
			if tc.seed != nil {
				tc.seed(f)
			}
			p, _ := newTestProvider(t, env, f)

			got, err := p.resolveAMITypes(t.Context())
			require.Equal(t, 1, f.Store.CallsTo("DescribeInstanceTypes"))
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// TestDescribeTypesOneCall: one DescribeInstanceTypes names every requested
// type once, in node group order. Mutation: one call per node group ->
// RED.
func TestDescribeTypesOneCall(t *testing.T) {
	env := testutil.ValidEKSEnvironment()
	env.Spec.EKS.NodeGroups = []v1alpha1.EKSNodeGroupSpec{
		{Name: "cpu", InstanceType: "t3.medium", Count: 1},
		{Name: "gpu", InstanceType: "g4dn.xlarge", Count: 1},
		{Name: "cpu2", InstanceType: "t3.medium", Count: 1},
	}
	f := awsfake.New()
	p, _ := newTestProvider(t, env, f)

	infos, err := p.describeTypes(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{"g4dn.xlarge", "t3.medium"}, sortedKeys(infos))
	calls := inputs[*ec2.DescribeInstanceTypesInput](t, f, "DescribeInstanceTypes")
	require.Len(t, calls, 1)
	require.Equal(t, []ec2types.InstanceType{"t3.medium", "g4dn.xlarge"}, calls[0].InstanceTypes)
}
