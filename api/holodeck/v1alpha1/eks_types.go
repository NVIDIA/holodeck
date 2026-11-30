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

package v1alpha1

// EKSAMIType is the AMI type of an EKS managed node group. Holodeck supports
// only the Amazon Linux 2023 types.
// +kubebuilder:validation:Enum=AL2023_x86_64_STANDARD;AL2023_ARM_64_STANDARD;AL2023_x86_64_NVIDIA;AL2023_ARM_64_NVIDIA
type EKSAMIType string

const (
	// EKSAMIAL2023X8664Standard is the AL2023 x86_64 image without GPU drivers.
	EKSAMIAL2023X8664Standard EKSAMIType = "AL2023_x86_64_STANDARD"
	// EKSAMIAL2023ARM64Standard is the AL2023 arm64 image without GPU drivers.
	EKSAMIAL2023ARM64Standard EKSAMIType = "AL2023_ARM_64_STANDARD"
	// EKSAMIAL2023X8664NVIDIA is the AL2023 x86_64 image with the NVIDIA
	// driver and container toolkit.
	EKSAMIAL2023X8664NVIDIA EKSAMIType = "AL2023_x86_64_NVIDIA"
	// EKSAMIAL2023ARM64NVIDIA is the AL2023 arm64 image with the NVIDIA
	// driver and container toolkit.
	EKSAMIAL2023ARM64NVIDIA EKSAMIType = "AL2023_ARM_64_NVIDIA"
)

// EKSSpec describes an EKS cluster: its control plane and managed node
// groups. Required when the provider is eks, rejected otherwise.
type EKSSpec struct {
	// Region is the AWS region of the cluster. AWS_REGION is ignored.
	Region string `json:"region"`

	// KubernetesVersion is the EKS Kubernetes version (e.g., "1.33"). Unset
	// means the EKS default; the resolved version is recorded in status.eks.
	// +optional
	KubernetesVersion string `json:"kubernetesVersion,omitempty"`

	// EndpointAccessCIDRs are extra CIDRs allowed to reach the public API
	// endpoint. The caller's public IP (/32) is always allowed.
	// +optional
	EndpointAccessCIDRs []string `json:"endpointAccessCidrs,omitempty"`

	// NodeGroups are the managed node groups; at least one is required.
	NodeGroups []EKSNodeGroupSpec `json:"nodeGroups"`

	// DevicePlugin controls the NVIDIA device plugin on node groups that use
	// an NVIDIA AMI. Unset means install.
	// +optional
	DevicePlugin *EKSDevicePluginSpec `json:"devicePlugin,omitempty"`
}

// EKSDevicePluginSpec controls the NVIDIA device plugin DaemonSet.
type EKSDevicePluginSpec struct {
	// Install is nil or true to install the device plugin, false to never
	// install it.
	// +optional
	Install *bool `json:"install,omitempty"`
}

// DevicePluginEnabled reports whether Holodeck installs the NVIDIA device
// plugin: it does unless spec.eks.devicePlugin.install is false.
func (s *EKSSpec) DevicePluginEnabled() bool {
	return s.DevicePlugin == nil || s.DevicePlugin.Install == nil || *s.DevicePlugin.Install
}

// EKSNodeGroupSpec describes one EKS managed node group.
type EKSNodeGroupSpec struct {
	// Name is the node group name, unique within the environment.
	Name string `json:"name"`

	// InstanceType is the EC2 instance type of the nodes.
	InstanceType string `json:"instanceType"`

	// Count is the number of nodes (min = max = desired).
	Count int32 `json:"count"`

	// AMIType is the node AMI type. Unset means one chosen from the instance
	// type's architecture and GPU vendor.
	// +optional
	AMIType EKSAMIType `json:"amiType,omitempty"`

	// DiskSizeGB is the node root volume size in GiB. Unset means the EKS
	// default.
	// +optional
	DiskSizeGB int32 `json:"diskSizeGB,omitempty"`

	// Labels are Kubernetes labels applied to the nodes.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`
}

// EKSStatus records what Holodeck created for an eks environment. Delete and
// get kubeconfig read these names back; they never derive them from the
// environment name.
type EKSStatus struct {
	// +optional
	Region string `json:"region,omitempty"`
	// +optional
	ClusterName string `json:"clusterName,omitempty"`
	// +optional
	ClusterARN string `json:"clusterArn,omitempty"`
	// +optional
	Endpoint string `json:"endpoint,omitempty"`
	// +optional
	KubernetesVersion string `json:"kubernetesVersion,omitempty"`
	// +optional
	NodeGroups []string `json:"nodeGroups,omitempty"`
	// +optional
	ClusterRoleName string `json:"clusterRoleName,omitempty"`
	// +optional
	NodeRoleName string `json:"nodeRoleName,omitempty"`
	// +optional
	VpcID string `json:"vpcId,omitempty"`
	// +optional
	SubnetIDs []string `json:"subnetIds,omitempty"`
	// +optional
	InternetGatewayID string `json:"internetGatewayId,omitempty"`
	// +optional
	RouteTableID string `json:"routeTableId,omitempty"`
}
