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
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
)

// DevicePluginLabel is the node label, "true" on every node group whose AMI
// type is an NVIDIA one, that the NVIDIA device plugin DaemonSet selects.
const DevicePluginLabel = "holodeck.nvidia.com/nvidia-device-plugin"

const (
	// nvidiaManufacturer is the GPU manufacturer DescribeInstanceTypes
	// reports for NVIDIA GPUs (every g* and p* GPU type in us-east-1, and
	// g4dn.xlarge and g5g.xlarge in us-west-2, on 2026-12-01). It is matched
	// case-insensitively.
	nvidiaManufacturer = "NVIDIA"

	// The two architectures an AL2023 AMI type is built for.
	archX8664 = "x86_64"
	archARM64 = "arm64"
)

// isNVIDIAAMI reports whether t is one of the AL2023 NVIDIA AMI types, which
// carry the NVIDIA driver and container toolkit.
func isNVIDIAAMI(t ekstypes.AMITypes) bool {
	return t == ekstypes.AMITypesAl2023X8664Nvidia || t == ekstypes.AMITypesAl2023Arm64Nvidia
}

// describeTypes describes every requested instance type with one
// DescribeInstanceTypes call and returns them by name. A type the region
// does not describe is an error.
func (p *Provider) describeTypes(ctx context.Context) (map[string]ec2types.InstanceTypeInfo, error) {
	types := p.instanceTypes()
	names := make([]ec2types.InstanceType, 0, len(types))
	for _, t := range types {
		names = append(names, ec2types.InstanceType(t))
	}
	out, err := p.ec2.DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{InstanceTypes: names})
	if err != nil {
		return nil, fmt.Errorf("describe instance types: %w", err)
	}
	infos := make(map[string]ec2types.InstanceTypeInfo, len(out.InstanceTypes))
	for _, info := range out.InstanceTypes {
		infos[string(info.InstanceType)] = info
	}
	for _, t := range types {
		if _, ok := infos[t]; !ok {
			return nil, fmt.Errorf("instance type %s is not offered in %s", t, p.region)
		}
	}
	return infos, nil
}

// resolveAMITypes returns the AMI type of each node group, by name: its
// amiType when set, which must match the instance type's architecture
// (STANDARD on an NVIDIA type is allowed), or else amiTypeFor its instance
// type. A type with GPUs from another vendor than NVIDIA is refused whatever
// the amiType. It makes one read-only call, so a rejection comes before
// anything is created.
func (p *Provider) resolveAMITypes(ctx context.Context) (map[string]ekstypes.AMITypes, error) {
	infos, err := p.describeTypes(ctx)
	if err != nil {
		return nil, err
	}
	resolved := make(map[string]ekstypes.AMITypes, len(p.env.Spec.EKS.NodeGroups))
	for _, ng := range p.env.Spec.EKS.NodeGroups {
		info := infos[ng.InstanceType]
		// amiTypeFor refuses the other GPU vendors, so this check runs for
		// an explicit amiType too: no AMI in this release supports them.
		def, err := amiTypeFor(info)
		if err != nil {
			return nil, err
		}
		if ng.AMIType == "" {
			resolved[ng.Name] = def
			continue
		}
		t := ekstypes.AMITypes(ng.AMIType)
		if arch := architecture(info); amiArchitecture(t) != arch {
			return nil, fmt.Errorf("node group %s: amiType %s does not match instance type %s (%s)",
				ng.Name, t, ng.InstanceType, arch)
		}
		resolved[ng.Name] = t
	}
	return resolved, nil
}

// amiTypeFor returns the default AL2023 AMI type of an instance type, from
// what DescribeInstanceTypes reports and never from the type name: NVIDIA
// when any of its GPUs is an NVIDIA one, STANDARD when it has none, for its
// architecture. A type with GPUs from another vendor is refused, naming the
// vendor as AWS reports it.
func amiTypeFor(info ec2types.InstanceTypeInfo) (ekstypes.AMITypes, error) {
	arm := architecture(info) == archARM64
	if info.GpuInfo == nil || len(info.GpuInfo.Gpus) == 0 {
		if arm {
			return ekstypes.AMITypesAl2023Arm64Standard, nil
		}
		return ekstypes.AMITypesAl2023X8664Standard, nil
	}
	gpus := info.GpuInfo.Gpus
	if !slices.ContainsFunc(gpus, func(g ec2types.GpuDeviceInfo) bool {
		return strings.EqualFold(aws.ToString(g.Manufacturer), nvidiaManufacturer)
	}) {
		return "", fmt.Errorf("instance type %s has %s GPUs; no EKS AMI in this release supports them",
			info.InstanceType, aws.ToString(gpus[0].Manufacturer))
	}
	if arm {
		return ekstypes.AMITypesAl2023Arm64Nvidia, nil
	}
	return ekstypes.AMITypesAl2023X8664Nvidia, nil
}

// architecture returns arm64 when it is the only architecture the instance
// type supports, and x86_64 otherwise.
func architecture(info ec2types.InstanceTypeInfo) string {
	if pi := info.ProcessorInfo; pi != nil && len(pi.SupportedArchitectures) == 1 &&
		pi.SupportedArchitectures[0] == ec2types.ArchitectureTypeArm64 {
		return archARM64
	}
	return archX8664
}

// amiArchitecture returns the architecture an AL2023 AMI type is built for.
func amiArchitecture(t ekstypes.AMITypes) string {
	if t == ekstypes.AMITypesAl2023Arm64Standard || t == ekstypes.AMITypesAl2023Arm64Nvidia {
		return archARM64
	}
	return archX8664
}
