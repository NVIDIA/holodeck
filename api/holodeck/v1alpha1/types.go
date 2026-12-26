/*
 * Copyright (c) 2024, NVIDIA CORPORATION.  All rights reserved.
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

import (
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

var (
	scheme = runtime.NewScheme()
)

// EnvironmentSpec defines the desired state of infra provider
type EnvironmentSpec struct {
	// +kubebuilder:validation:Enum=aws;ssh;eks
	Provider Provider `json:"provider"`

	Auth `json:"auth"`
	// Instance is required for AWS provider (single-node mode)
	// +optional
	// +optional

	Instance `json:"instance"`

	// Cluster defines multi-node cluster configuration.
	// When specified, Instance is ignored and nodes are created based on
	// the cluster specification.
	// +optional
	// +optional

	Cluster *ClusterSpec `json:"cluster,omitempty"`

	// +optional
	// +optional

	Kernel Kernel `json:"kernel"`
	// +optional
	// +optional

	NVIDIADriver NVIDIADriver `json:"nvidiaDriver"`
	// +optional
	// +optional

	ContainerRuntime ContainerRuntime `json:"containerRuntime"`
	// +optional
	// +optional

	NVIDIAContainerToolkit NVIDIAContainerToolkit `json:"nvidiaContainerToolkit"`
	// +optional
	// +optional

	Kubernetes Kubernetes `json:"kubernetes"`

	// +optional
	LoadBalancer *LoadBalancer `json:"loadBalancer,omitempty"`

	// CustomTemplates defines user-provided scripts to execute during provisioning.
	// +optional
	CustomTemplates []CustomTemplate `json:"customTemplates,omitempty"`

	// EKS defines an EKS cluster. Required for provider eks, rejected for
	// every other provider.
	// +optional
	EKS *EKSSpec `json:"eks,omitempty"`
}

type Provider string

const (
	// ProviderAWS means the infra provider is AWS
	ProviderAWS Provider = "aws"
	// ProviderSSH means the user already has a running instance
	// and wants to use it as the infra provider via SSH
	ProviderSSH Provider = "ssh"
	// ProviderEKS means the infra provider is an EKS cluster with managed
	// node groups
	ProviderEKS Provider = "eks"

	// Possible values for the Conditions field
	ConditionProgressing string = "Progressing"
	ConditionDegraded    string = "Degraded"
	ConditionAvailable   string = "Available"
	ConditionTerminated  string = "Terminated"
)

// Instance defines an AWS instance
type Instance struct {
	Type   string `json:"type"`
	Region string `json:"region"`

	// AvailabilityZone places the instance in a specific zone of Region
	// (e.g., "us-west-2a"). When unset, Holodeck picks a zone that offers
	// the instance type.
	// +optional
	AvailabilityZone string `json:"availabilityZone,omitempty"`

	// OS specifies the operating system by ID (e.g., "ubuntu-22.04").
	// When set, the AMI is automatically resolved for the region and
	// architecture. Takes precedence over Image.ImageId if both are specified.
	// Run 'holodeck os list' for available options.
	// +optional
	// +optional

	OS string `json:"os,omitempty"`

	// Image allows explicit AMI specification. If OS is set, ImageId is
	// automatically resolved and other Image fields are ignored.
	// +optional
	// +optional

	Image Image `json:"image"`

	// +optional
	// +optional

	IngressIpRanges []string `json:"ingressIpRanges"`
	// +optional
	// +optional

	HostUrl string `json:"hostUrl"`
	// +optional
	// +optional

	// if not set, the default size is 64GB
	RootVolumeSizeGB *int32 `json:"rootVolumeSizeGB"`
}

// Describes an image or vm template.
type Image struct {
	// The architecture of the image.
	Architecture string `json:"architecture"`

	// The date and time the image was created.
	CreationDate *string `json:"creationDate"`

	// The description of the AMI that was provided during image creation.
	Description *string `json:"description"`

	// The ID of the AMI.
	ImageId *string `json:"imageId"`

	// The location of the AMI.
	ImageLocation *string `json:"imageLocation"`

	// The name of the AMI that was provided during image creation.
	Name *string `json:"name"`

	// The ID of the Amazon Web Services account that owns the image.
	OwnerId *string `json:"ownerId"`
}

// EtcdTopology defines where etcd runs in a HA cluster.
// +kubebuilder:validation:Enum=stacked;external
type EtcdTopology string

const (
	// EtcdTopologyStacked runs etcd on control-plane nodes (simpler, default)
	EtcdTopologyStacked EtcdTopology = "stacked"
	// EtcdTopologyExternal runs etcd on separate dedicated nodes
	EtcdTopologyExternal EtcdTopology = "external"
)

// ClusterSpec defines multi-node cluster configuration.
type ClusterSpec struct {
	// Region specifies the AWS region for all cluster nodes.
	// +required
	Region string `json:"region"`

	// AvailabilityZone places all cluster nodes in a specific zone of Region
	// (e.g., "us-west-2a"). When unset, Holodeck picks a zone that offers
	// both the control-plane and worker instance types.
	// +optional
	AvailabilityZone string `json:"availabilityZone,omitempty"`

	// ControlPlane defines the control-plane node configuration.
	// +required
	ControlPlane ControlPlaneSpec `json:"controlPlane"`

	// Workers defines the worker node pool configuration.
	// +optional
	// +optional

	Workers *WorkerPoolSpec `json:"workers,omitempty"`

	// HighAvailability configures HA settings for the control plane.
	// +optional
	// +optional

	HighAvailability *HAConfig `json:"highAvailability,omitempty"`
}

// ControlPlaneSpec defines control-plane node configuration.
type ControlPlaneSpec struct {
	// Count is the number of control-plane nodes.
	// For HA, use an odd number (1, 3, 5) to maintain etcd quorum.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=7
	// +kubebuilder:default=1
	Count int32 `json:"count"`

	// InstanceType specifies the EC2 instance type for control-plane nodes.
	// Default is "m5.xlarge" (x86_64). For arm64, use Graviton types
	// (e.g., "m7g.xlarge", "c7g.xlarge").
	// +kubebuilder:default="m5.xlarge"
	// +optional
	InstanceType string `json:"instanceType,omitempty"`

	// OS specifies the operating system by ID (e.g., "ubuntu-22.04").
	// When set, the AMI is automatically resolved for the region and
	// architecture.
	// +optional
	// +optional

	OS string `json:"os,omitempty"`

	// Image allows explicit AMI specification. If OS is set, this is ignored.
	// +optional
	// +optional

	Image *Image `json:"image,omitempty"`

	// Dedicated indicates whether control-plane nodes should be tainted
	// to prevent workload scheduling (NoSchedule taint).
	// +kubebuilder:default=false
	// +optional
	// +optional

	Dedicated bool `json:"dedicated,omitempty"`

	// RootVolumeSizeGB specifies the root volume size in GB.
	// +kubebuilder:default=64
	// +optional
	// +optional

	RootVolumeSizeGB *int32 `json:"rootVolumeSizeGB,omitempty"`

	// Labels are additional Kubernetes labels to apply to control-plane nodes.
	// +optional
	// +optional

	Labels map[string]string `json:"labels,omitempty"`
}

// WorkerPoolSpec defines worker node pool configuration.
type WorkerPoolSpec struct {
	// Count is the number of worker nodes.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=1
	Count int32 `json:"count"`

	// InstanceType specifies the EC2 instance type for worker nodes.
	// For GPU workloads, use GPU instance types (g4dn, p4d, etc.).
	// Default is "g4dn.xlarge" (x86_64). For arm64 GPU workloads,
	// use "g5g.xlarge" or similar Graviton GPU instances.
	// +kubebuilder:default="g4dn.xlarge"
	// +optional
	InstanceType string `json:"instanceType,omitempty"`

	// OS specifies the operating system by ID (e.g., "ubuntu-22.04").
	// When set, the AMI is automatically resolved for the region and
	// architecture.
	// +optional
	// +optional

	OS string `json:"os,omitempty"`

	// Image allows explicit AMI specification. If OS is set, this is ignored.
	// +optional
	// +optional

	Image *Image `json:"image,omitempty"`

	// RootVolumeSizeGB specifies the root volume size in GB.
	// +kubebuilder:default=64
	// +optional
	// +optional

	RootVolumeSizeGB *int32 `json:"rootVolumeSizeGB,omitempty"`

	// Labels are additional Kubernetes labels to apply to worker nodes.
	// +optional
	// +optional

	Labels map[string]string `json:"labels,omitempty"`

	// NodePortAllowedCIDRs lists the IPv4 source ranges, in CIDR notation, that
	// may reach the Kubernetes NodePort range (30000-32767, TCP and UDP) on
	// worker nodes from outside the cluster VPC. The VPC CIDR is always allowed;
	// when the list is empty, it is the only source. Use 0.0.0.0/0 only when
	// the services must be reachable from any address.
	// +kubebuilder:validation:MaxItems=24
	// +optional
	NodePortAllowedCIDRs []string `json:"nodePortAllowedCidrs,omitempty"`
}

// HAConfig defines high availability configuration for the control plane.
type HAConfig struct {
	// Enabled activates high availability mode.
	// When true, multiple control-plane nodes are configured with leader
	// election and an API server load balancer is created.
	// +kubebuilder:default=false
	Enabled bool `json:"enabled"`

	// EtcdTopology specifies where etcd runs.
	// - stacked: etcd runs on control-plane nodes (default, simpler)
	// - external: etcd runs on separate dedicated nodes (for large clusters)
	// +kubebuilder:default=stacked
	// +optional
	// +optional

	EtcdTopology EtcdTopology `json:"etcdTopology,omitempty"`

	// LoadBalancerType specifies the type of load balancer for the API server.
	// +kubebuilder:validation:Enum=nlb;alb
	// +kubebuilder:default=nlb
	// +optional
	// +optional

	LoadBalancerType string `json:"loadBalancerType,omitempty"`
}

// NodeStatus represents the status of a single node in the cluster.
type NodeStatus struct {
	// Name is the node's hostname or identifier.
	Name string `json:"name"`

	// Role indicates whether this is a control-plane or worker node.
	// +kubebuilder:validation:Enum=control-plane;worker
	Role string `json:"role"`

	// InstanceID is the cloud provider's instance identifier.
	InstanceID string `json:"instanceId,omitempty"`

	// PublicIP is the node's public IP address.
	PublicIP string `json:"publicIp,omitempty"`

	// PrivateIP is the node's private IP address within the VPC.
	PrivateIP string `json:"privateIp,omitempty"`

	// SSHUsername is the SSH username for connecting to this node.
	// This is auto-detected from the OS but can vary per node in heterogeneous
	// clusters (e.g., "ubuntu" for Ubuntu, "ec2-user" for Amazon Linux).
	// +optional
	// +optional

	SSHUsername string `json:"sshUsername,omitempty"`

	// Phase indicates the current lifecycle phase of the node.
	// +kubebuilder:validation:Enum=Pending;Provisioning;Running;Ready;Failed;Terminating
	Phase string `json:"phase"`

	// Message provides additional details about the current phase.
	// +optional
	// +optional

	Message string `json:"message,omitempty"`
}

// ClusterStatus represents the status of a multi-node cluster.
type ClusterStatus struct {
	// Nodes contains the status of each node in the cluster.
	// +optional
	// +optional

	Nodes []NodeStatus `json:"nodes,omitempty"`

	// ControlPlaneEndpoint is the API server endpoint (load balancer DNS for HA).
	// +optional
	// +optional

	ControlPlaneEndpoint string `json:"controlPlaneEndpoint,omitempty"`

	// LoadBalancerDNS is the DNS name of the HA load balancer (if HA enabled).
	// +optional
	// +optional

	LoadBalancerDNS string `json:"loadBalancerDns,omitempty"`

	// TotalNodes is the total number of nodes in the cluster.
	TotalNodes int32 `json:"totalNodes,omitempty"`

	// ReadyNodes is the number of nodes in Ready state.
	ReadyNodes int32 `json:"readyNodes,omitempty"`

	// Phase indicates the overall cluster lifecycle phase.
	// +kubebuilder:validation:Enum=Pending;Creating;Provisioning;Ready;Degraded;Deleting;Failed
	// +optional
	// +optional

	Phase string `json:"phase,omitempty"`
}

// ComponentProvenance tracks how a component was installed.
type ComponentProvenance struct {
	// Source is the installation method used (e.g., "package", "runfile", "git", "latest", "release").
	Source string `json:"source"`

	// Version is the installed version (if known).
	// +optional
	// +optional

	Version string `json:"version,omitempty"`

	// Branch is the package branch or tracked branch.
	// +optional
	// +optional

	Branch string `json:"branch,omitempty"`

	// Repo is the git repository URL (for git/latest sources).
	// +optional
	// +optional

	Repo string `json:"repo,omitempty"`

	// Ref is the git reference requested (for git sources).
	// +optional
	// +optional

	Ref string `json:"ref,omitempty"`

	// Commit is the resolved git commit SHA (for git/latest sources).
	// +optional
	// +optional

	Commit string `json:"commit,omitempty"`
}

// ComponentsStatus tracks provisioned component information.
type ComponentsStatus struct {
	// Driver tracks the NVIDIA driver installation provenance.
	// +optional
	// +optional

	Driver *ComponentProvenance `json:"driver,omitempty"`

	// Runtime tracks the container runtime installation provenance.
	// +optional
	// +optional

	Runtime *ComponentProvenance `json:"runtime,omitempty"`

	// Toolkit tracks the NVIDIA Container Toolkit installation provenance.
	// +optional
	// +optional

	Toolkit *ComponentProvenance `json:"toolkit,omitempty"`

	// Kubernetes tracks the Kubernetes installation provenance.
	// +optional
	// +optional

	Kubernetes *ComponentProvenance `json:"kubernetes,omitempty"`
}

// EnvironmentStatus defines the observed state of the infra provider
type EnvironmentStatus struct {
	// +listType=map
	// +listMapKey=name
	Properties []Properties `json:"properties"`
	// Conditions represents the latest available observations of current state.
	// +optional
	// +optional

	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// Cluster contains status information for multi-node clusters.
	// Only populated when spec.cluster is defined.
	// +optional
	// +optional

	Cluster *ClusterStatus `json:"cluster,omitempty"`

	// Components tracks provenance information for installed components.
	// Populated after provisioning with source, version, and commit details.
	// +optional
	// +optional

	Components *ComponentsStatus `json:"components,omitempty"`

	// EKS records the resources created for provider eks.
	// +optional
	EKS *EKSStatus `json:"eks,omitempty"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status

// Environment is the Schema for the Holodeck Environment API
type Environment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`

	Spec   EnvironmentSpec   `json:"spec"`
	Status EnvironmentStatus `json:"status"`
}

//+kubebuilder:object:root=true

// EnvironmentList contains a list of Holodeck
type EnvironmentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata"`
	Items           []Environment `json:"items"`
}

func init() {
	scheme.AddKnownTypes(GroupVersion, &Environment{}, &EnvironmentList{})
	metav1.AddToGroupVersion(scheme, GroupVersion)
}

type Properties struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type Auth struct {
	// KeyName for the SSH connection
	KeyName string `json:"keyName"`
	// Username for the SSH connection.
	// Auto-detected from OS if not specified and OS field is set.
	// +optional
	// +optional

	Username string `json:"username,omitempty"`
	// Path to the public key file on the local machine
	PublicKey string `json:"publicKey"`
	// Path to the private key file on the local machine
	PrivateKey string `json:"privateKey"` //nolint:gosec // G117: stores a file path, not key material

	// SSHConfig configures advanced SSH connection behavior (bastion hop,
	// agent auth, host-key policy, timeouts, retries). Omitting it
	// preserves today's direct-dial defaults.
	// +optional
	SSHConfig *SSHConfig `json:"sshConfig,omitempty"`
}

// SSHConfig defines advanced SSH connection settings for the ssh provider.
// All fields are optional. Not yet supported in cluster mode (single-node
// only); see https://github.com/NVIDIA/holodeck/issues/851.
type SSHConfig struct {
	// Bastion configures a jump host to reach the target instance through.
	// +optional
	Bastion *BastionConfig `json:"bastion,omitempty"`

	// UseAgent dials using the local SSH agent instead of a key file.
	// +optional
	UseAgent bool `json:"useAgent,omitempty"`

	// AgentSocket overrides the SSH_AUTH_SOCK path used for agent dialing.
	// +optional
	AgentSocket string `json:"agentSocket,omitempty"`

	// KnownHostsPolicy controls host-key verification behavior:
	// accept-new (default, TOFU), strict (unknown host = error), or
	// off (insecure, logged loudly).
	// +kubebuilder:validation:Enum=accept-new;strict;off
	// +optional
	KnownHostsPolicy string `json:"knownHostsPolicy,omitempty"` // accept-new|strict|off

	// ConnectTimeout bounds the TCP dial phase.
	// +optional
	ConnectTimeout metav1.Duration `json:"connectTimeout,omitempty"`

	// HandshakeTimeout bounds the SSH handshake phase.
	// +optional
	HandshakeTimeout metav1.Duration `json:"handshakeTimeout,omitempty"`

	// KeepaliveInterval sets the SSH keepalive ping interval.
	// +optional
	KeepaliveInterval metav1.Duration `json:"keepaliveInterval,omitempty"`

	// MaxRetries caps the number of dial retry attempts.
	// +optional
	MaxRetries int `json:"maxRetries,omitempty"`
}

// BastionConfig defines a jump host used to reach the target instance.
//
// Credential fallback (hop-1): when Username or PrivateKey is empty, the bastion
// connection reuses the target's SSH username and private key respectively.
// Agent authentication does NOT apply to hop-1 — SSHConfig.UseAgent and
// SSHConfig.AgentSocket configure the target hop only; the bastion always
// authenticates with a key file (its own PrivateKey, or the target's fallback).
type BastionConfig struct {
	// Host is the bastion's address (host or host:port).
	Host string `json:"host"`

	// Username for the bastion SSH connection.
	// +optional
	Username string `json:"username,omitempty"`

	// PrivateKey is the path to the private key file for the bastion hop.
	// +optional
	PrivateKey string `json:"privateKey,omitempty"` //nolint:gosec // G117: stores a file path, not key material
}

// Validate validates the SSHConfig configuration. It is nil-safe: callers pass
// the (possibly-nil) Auth.SSHConfig field directly.
func (c *SSHConfig) Validate() error {
	if c == nil {
		return nil
	}
	switch c.KnownHostsPolicy {
	case "", "accept-new", "strict", "off":
	default:
		return fmt.Errorf("invalid knownHostsPolicy %q (want accept-new|strict|off)", c.KnownHostsPolicy)
	}
	if c.MaxRetries < 0 {
		return fmt.Errorf("maxRetries must be >= 0, got %d", c.MaxRetries)
	}
	if c.Bastion != nil && c.Bastion.Host == "" {
		return fmt.Errorf("bastion.host is required when bastion is set")
	}
	return nil
}

// DriverSource defines where to install the NVIDIA driver from.
// +kubebuilder:validation:Enum=package;runfile;git
type DriverSource string

const (
	// DriverSourcePackage installs from CUDA repository packages (default)
	DriverSourcePackage DriverSource = "package"
	// DriverSourceRunfile installs from an NVIDIA .run file
	DriverSourceRunfile DriverSource = "runfile"
	// DriverSourceGit builds from the open-gpu-kernel-modules repository
	DriverSourceGit DriverSource = "git"
)

// DriverPackageSpec defines configuration for package-based driver installation.
type DriverPackageSpec struct {
	// Branch specifies the driver branch (e.g., "560", "550").
	// +optional
	// +optional

	Branch string `json:"branch,omitempty"`

	// Version pins to a specific package version (e.g., "560.35.03").
	// If set, takes precedence over Branch for version selection.
	// +optional
	// +optional

	Version string `json:"version,omitempty"`
}

// DriverRunfileSpec defines configuration for runfile-based driver installation.
type DriverRunfileSpec struct {
	// URL is the https download URL for the .run file.
	// +required
	URL string `json:"url"`

	// Checksum is the SHA-256 digest of the .run file, written as
	// "sha256:<64 hex digits>". The installer runs the file as root and
	// stops before running it unless the download matches.
	// +required
	Checksum string `json:"checksum,omitempty"`
}

// DriverGitSpec defines configuration for git-based driver installation.
type DriverGitSpec struct {
	// Repo is the git repository URL.
	// +kubebuilder:default="https://github.com/NVIDIA/open-gpu-kernel-modules.git"
	// +optional
	// +optional

	Repo string `json:"repo,omitempty"`

	// Ref is the git reference (commit SHA, tag, or branch).
	// Examples: "560.35.03", "refs/tags/560.35.03", "refs/heads/main", "abc123"
	// +required
	Ref string `json:"ref"`
}

// NVIDIADriver defines the NVIDIA GPU driver configuration.
type NVIDIADriver struct {
	Install bool `json:"install"`

	// Source determines driver installation method.
	// +kubebuilder:default=package
	// +optional
	// +optional

	Source DriverSource `json:"source,omitempty"`

	// Package source configuration (when source=package).
	// +optional
	// +optional

	Package *DriverPackageSpec `json:"package,omitempty"`

	// Runfile source configuration (when source=runfile).
	// +optional
	// +optional

	Runfile *DriverRunfileSpec `json:"runfile,omitempty"`

	// Git source configuration (when source=git).
	// +optional
	// +optional

	Git *DriverGitSpec `json:"git,omitempty"`

	// Branch is deprecated, use Package.Branch instead.
	// +optional
	// +optional

	Branch string `json:"branch,omitempty"`

	// Version is deprecated, use Package.Version instead.
	// +optional
	// +optional

	Version string `json:"version,omitempty"`
}

// RuntimeSource defines where to install the container runtime from.
// +kubebuilder:validation:Enum=package;git;latest
type RuntimeSource string

const (
	// RuntimeSourcePackage installs from distribution packages (default)
	RuntimeSourcePackage RuntimeSource = "package"
	// RuntimeSourceGit installs from a specific git reference
	RuntimeSourceGit RuntimeSource = "git"
	// RuntimeSourceLatest tracks a moving branch at provision time
	RuntimeSourceLatest RuntimeSource = "latest"
)

// RuntimePackageSpec defines configuration for package-based runtime installation.
type RuntimePackageSpec struct {
	// Version pins to a specific package version.
	// +optional
	// +optional

	Version string `json:"version,omitempty"`
}

// RuntimeGitSpec defines configuration for git-based runtime installation.
type RuntimeGitSpec struct {
	// Repo is the git repository URL.
	// Defaults to the upstream repository for the selected runtime.
	// +optional
	// +optional

	Repo string `json:"repo,omitempty"`

	// Ref is the git reference (commit SHA, tag, branch, or PR ref).
	// Examples: "v1.7.23", "refs/tags/v1.7.23", "refs/heads/main", "abc123"
	// +required
	Ref string `json:"ref"`
}

// RuntimeLatestSpec defines configuration for latest branch tracking.
type RuntimeLatestSpec struct {
	// Track specifies the branch to track at provision time.
	// +kubebuilder:default=main
	// +optional
	// +optional

	Track string `json:"track,omitempty"`

	// Repo is the git repository URL.
	// Defaults to the upstream repository for the selected runtime.
	// +optional
	// +optional

	Repo string `json:"repo,omitempty"`
}

// ContainerRuntime defines the container runtime configuration.
type ContainerRuntime struct {
	Install bool `json:"install"`
	// +kubebuilder:validation:Enum=docker;containerd;crio
	Name ContainerRuntimeName `json:"name"`

	// Source determines installation method.
	// +kubebuilder:default=package
	// +optional
	// +optional

	Source RuntimeSource `json:"source,omitempty"`

	// Package source configuration (when source=package).
	// +optional
	// +optional

	Package *RuntimePackageSpec `json:"package,omitempty"`

	// Git source configuration (when source=git).
	// +optional
	// +optional

	Git *RuntimeGitSpec `json:"git,omitempty"`

	// Latest source configuration (when source=latest).
	// +optional
	// +optional

	Latest *RuntimeLatestSpec `json:"latest,omitempty"`

	// Version is deprecated, use Package.Version instead.
	// +optional
	// +optional

	Version string `json:"version,omitempty"`
}

type ContainerRuntimeName string

const (
	// ContainerRuntimeDocker means the container runtime is Docker
	ContainerRuntimeDocker ContainerRuntimeName = "docker"
	// ContainerRuntimeContainerd means the container runtime is Containerd
	ContainerRuntimeContainerd ContainerRuntimeName = "containerd"
	// ContainerRuntimeCrio means the container runtime is Crio
	ContainerRuntimeCrio ContainerRuntimeName = "crio"
	// ContainerRuntimeNone means the container runtime is not defined
	ContainerRuntimeNone ContainerRuntimeName = ""
)

// K8sSource defines the installation source for Kubernetes.
// +kubebuilder:validation:Enum=release;git;latest
type K8sSource string

const (
	// K8sSourceRelease installs from official releases (default)
	K8sSourceRelease K8sSource = "release"
	// K8sSourceGit installs from a specific git reference
	K8sSourceGit K8sSource = "git"
	// K8sSourceLatest tracks a moving branch at provision time
	K8sSourceLatest K8sSource = "latest"
)

// K8sReleaseSpec defines configuration for release-based installation.
type K8sReleaseSpec struct {
	// Version specifies the Kubernetes version (e.g., "v1.31.0").
	// +required
	Version string `json:"version"`
}

// K8sGitSpec defines configuration for git-based installation.
type K8sGitSpec struct {
	// Repo is the git repository URL.
	// +kubebuilder:default="https://github.com/kubernetes/kubernetes.git"
	// +optional
	// +optional

	Repo string `json:"repo,omitempty"`

	// Ref is the git reference (commit SHA, tag, branch, or PR ref).
	// Examples: "v1.32.0-alpha.1", "refs/tags/v1.31.0", "refs/heads/master",
	//           "abc123", "refs/pull/123456/head"
	// +required
	Ref string `json:"ref"`
}

// K8sLatestSpec defines configuration for latest branch tracking.
type K8sLatestSpec struct {
	// Track specifies the branch to track at provision time.
	// +kubebuilder:default=master
	// +optional
	// +optional

	Track string `json:"track,omitempty"`

	// Repo is the git repository URL.
	// +kubebuilder:default="https://github.com/kubernetes/kubernetes.git"
	// +optional
	// +optional

	Repo string `json:"repo,omitempty"`
}

// Kubernetes defines the Kubernetes cluster configuration.
type Kubernetes struct {
	Install bool `json:"install"`

	// Source determines installation method.
	// +kubebuilder:default=release
	// +optional
	// +optional

	Source K8sSource `json:"source,omitempty"`

	// Release source configuration (when source=release).
	// +optional
	// +optional

	Release *K8sReleaseSpec `json:"release,omitempty"`

	// Git source configuration (when source=git).
	// +optional
	// +optional

	Git *K8sGitSpec `json:"git,omitempty"`

	// Latest source configuration (when source=latest).
	// +optional
	// +optional

	Latest *K8sLatestSpec `json:"latest,omitempty"`

	// KubernetesInstaller specifies the installer to use.
	// +kubebuilder:validation:Enum=kubeadm;kind;microk8s
	// +kubebuilder:default=kubeadm
	// +optional
	// +optional

	KubernetesInstaller string `json:"Installer,omitempty"`

	// RemoteAccess controls whether the kubeconfig is configured for use
	// from outside the VPC. When true, holodeck:
	//   - rewrites the kubeconfig server URL to https://<host>:6443
	//   - chowns the file to the bind-mounted workspace owner so the
	//     GitHub Actions runner user (not just the action container's
	//     root) can read it
	// File mode stays 0600 — the embedded cluster admin cert remains
	// owner-only.
	//
	// Default: false (kubeconfig is for in-VM use; ssh + kubectl pattern).
	// Linux/Darwin only; on Windows the chown step is a no-op.
	// +optional
	RemoteAccess bool `json:"remoteAccess,omitempty"`

	// KubeConfig is the path to the kubeconfig file on the local machine.
	// +optional
	// +optional

	KubeConfig string `json:"kubeConfig,omitempty"`

	// KubernetesVersion is deprecated, use Release.Version instead.
	// Preserved for backward compatibility.
	// +optional
	// +optional

	KubernetesVersion string `json:"Version,omitempty"`

	// KubernetesFeatures is a list of Kubernetes features to enable.
	// +optional
	// +optional

	KubernetesFeatures []string `json:"Features,omitempty"`

	// KubeletReleaseVersion specifies the kubelet release version.
	// +optional
	// +optional

	KubeletReleaseVersion string `json:"KubeletReleaseVersion,omitempty"`

	// Arch specifies the architecture (e.g., "amd64", "arm64").
	// +optional
	// +optional

	Arch string `json:"Arch,omitempty"`

	// CniPluginsVersion specifies the CNI plugins version.
	// +optional
	// +optional

	CniPluginsVersion string `json:"CniPluginsVersion,omitempty"`

	// CalicoVersion specifies the Calico version.
	// +optional
	// +optional

	CalicoVersion string `json:"CalicoVersion,omitempty"`

	// CalicoOperatorSHA256 is the SHA-256 digest of manifests/tigera-operator.yaml
	// for CalicoVersion. Required, together with CalicoCustomResourcesSHA256,
	// when CalicoVersion is not the built-in release.
	// +optional
	CalicoOperatorSHA256 string `json:"CalicoOperatorSHA256,omitempty"`

	// CalicoCustomResourcesSHA256 is the SHA-256 digest of
	// manifests/custom-resources.yaml for CalicoVersion. Required, together
	// with CalicoOperatorSHA256, when CalicoVersion is not the built-in release.
	// +optional
	CalicoCustomResourcesSHA256 string `json:"CalicoCustomResourcesSHA256,omitempty"`

	// CrictlVersion specifies the crictl version.
	// +optional
	// +optional

	CrictlVersion string `json:"CrictlVersion,omitempty"`

	// K8sEndpointHost is the Kubernetes API endpoint host.
	// +optional
	// +optional

	K8sEndpointHost string `json:"K8sEndpointHost,omitempty"`

	// K8sFeatureGates is a set of key=value pairs that describe feature gates
	// for alpha/experimental features.
	// +optional
	// +optional

	K8sFeatureGates []string `json:"K8sFeatureGates,omitempty"`

	// KubeAdmConfig is the path to the kubeadm config file on the local machine.
	// +optional
	// +optional

	KubeAdmConfig string `json:"kubeAdmConfig,omitempty"`

	// KindConfig is the path to the KIND config file (KIND installer only).
	// +optional
	// +optional

	KindConfig string `json:"kindConfig,omitempty"`
}

type ExtraPortMapping struct {
	ContainerPort int `json:"containerPort"`
	HostPort      int `json:"hostPort"`
}

// CTKSource defines where to install the NVIDIA Container Toolkit from.
// +kubebuilder:validation:Enum=package;git;latest
type CTKSource string

const (
	// CTKSourcePackage installs from distribution packages (default)
	CTKSourcePackage CTKSource = "package"
	// CTKSourceGit installs from a specific git reference
	CTKSourceGit CTKSource = "git"
	// CTKSourceLatest tracks a moving branch at provision time
	CTKSourceLatest CTKSource = "latest"
)

// CTKPackageSpec defines configuration for package-based installation.
type CTKPackageSpec struct {
	// Channel selects stable or experimental packages.
	// +kubebuilder:validation:Enum=stable;experimental
	// +kubebuilder:default=stable
	// +optional
	// +optional

	Channel string `json:"channel,omitempty"`

	// Version pins to a specific package version (e.g., "1.17.3-1").
	// +optional
	// +optional

	Version string `json:"version,omitempty"`
}

// CTKGitSpec defines configuration for git-based installation.
type CTKGitSpec struct {
	// Repo is the git repository URL.
	// +kubebuilder:default="https://github.com/NVIDIA/nvidia-container-toolkit.git"
	// +optional
	// +optional

	Repo string `json:"repo,omitempty"`

	// Ref is the git reference (commit SHA, tag, branch, or PR ref).
	// Examples: "v1.17.3", "refs/tags/v1.17.3", "refs/heads/main", "abc123"
	// +required
	Ref string `json:"ref"`

	// ImageDigest is the digest (sha256:<64 lowercase hex digits>) of a
	// ghcr.io/nvidia/container-toolkit packaging image built from Ref.
	// When set, the packages are installed from the image with this
	// digest. The image is pulled with the docker or podman CLI, so a host
	// with neither, such as a containerd or CRI-O host, builds from source.
	// When empty, the toolkit is built from source.
	// +optional
	ImageDigest string `json:"imageDigest,omitempty"`
}

// CTKLatestSpec defines configuration for latest branch tracking.
type CTKLatestSpec struct {
	// Track specifies the branch to track at provision time.
	// +kubebuilder:default=main
	// +optional
	// +optional

	Track string `json:"track,omitempty"`

	// Repo is the git repository URL.
	// +kubebuilder:default="https://github.com/NVIDIA/nvidia-container-toolkit.git"
	// +optional
	// +optional

	Repo string `json:"repo,omitempty"`
}

// NVIDIAContainerToolkit defines the NVIDIA Container Toolkit configuration.
type NVIDIAContainerToolkit struct {
	Install bool `json:"install"`

	// Source determines installation method.
	// +kubebuilder:default=package
	// +optional
	// +optional

	Source CTKSource `json:"source,omitempty"`

	// Package source configuration (when source=package).
	// +optional
	// +optional

	Package *CTKPackageSpec `json:"package,omitempty"`

	// Git source configuration (when source=git).
	// +optional
	// +optional

	Git *CTKGitSpec `json:"git,omitempty"`

	// Latest source configuration (when source=latest).
	// +optional
	// +optional

	Latest *CTKLatestSpec `json:"latest,omitempty"`

	// EnableCDI enables the Container Device Interface (CDI) in the selected
	// container runtime.
	// +optional
	// +optional

	EnableCDI bool `json:"enableCDI,omitempty"`

	// Version is deprecated, use Package.Version instead.
	// +optional
	// +optional

	Version string `json:"version,omitempty"`
}

// LoadBalancer defines load balancer configuration for HA clusters
type LoadBalancer struct {
	// Enabled enables creation of a Network Load Balancer
	Enabled bool `json:"enabled,omitempty"`
	// Type is the load balancer type: "nlb" (default) or "alb"
	Type string `json:"type,omitempty"`
	// HealthCheckPath for ALB health checks
	HealthCheckPath string `json:"healthCheckPath,omitempty"`
}

type Kernel struct {
	// Version specifies the kernel version to install
	// If not set, no kernel changes will be made
	// +optional
	// +optional

	Version string `json:"version,omitempty"`
}

// TemplatePhase determines when a custom template is executed during provisioning.
// +kubebuilder:validation:Enum=pre-install;post-runtime;post-toolkit;post-kubernetes;post-install
type TemplatePhase string

const (
	// TemplatePhasePreInstall runs before any Holodeck components
	TemplatePhasePreInstall TemplatePhase = "pre-install"
	// TemplatePhasePostRuntime runs after container runtime installation
	TemplatePhasePostRuntime TemplatePhase = "post-runtime"
	// TemplatePhasePostToolkit runs after NVIDIA Container Toolkit installation
	TemplatePhasePostToolkit TemplatePhase = "post-toolkit"
	// TemplatePhasePostKubernetes runs after Kubernetes is ready
	TemplatePhasePostKubernetes TemplatePhase = "post-kubernetes"
	// TemplatePhasePostInstall runs after all Holodeck components (default)
	TemplatePhasePostInstall TemplatePhase = "post-install"
)

// CustomTemplate defines a user-provided script to execute during provisioning.
type CustomTemplate struct {
	// Name is a human-readable identifier for the template.
	// +required
	Name string `json:"name"`

	// Phase determines when the template is executed.
	// +kubebuilder:default=post-install
	// +optional
	Phase TemplatePhase `json:"phase,omitempty"`

	// Inline contains the script content directly.
	// +optional
	Inline string `json:"inline,omitempty"`

	// File is a path to a local script file.
	// +optional
	File string `json:"file,omitempty"`

	// URL is a remote HTTPS location to fetch the script from.
	// +optional
	URL string `json:"url,omitempty"`

	// Checksum is an optional SHA256 checksum for verification.
	// Format: "sha256:<hex-digest>"
	// +optional
	Checksum string `json:"checksum,omitempty"`

	// Timeout in seconds for script execution (default: 600).
	// +optional
	Timeout int `json:"timeout,omitempty"`

	// ContinueOnError allows provisioning to continue if this script fails.
	// +optional
	ContinueOnError bool `json:"continueOnError,omitempty"`

	// Env are environment variables to set for the script.
	// +optional
	Env map[string]string `json:"env,omitempty"`
}
