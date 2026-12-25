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

package aws

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/logger"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"golang.org/x/sync/errgroup"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ClusterCache extends AWS cache with multinode-specific resources
type ClusterCache struct {
	AWS

	// ControlPlaneInstances holds instance IDs for control-plane nodes
	ControlPlaneInstances []InstanceInfo
	// WorkerInstances holds instance IDs for worker nodes
	WorkerInstances []InstanceInfo

	// LoadBalancerArn is the ARN of the NLB for HA control plane
	LoadBalancerArn string
	// LoadBalancerDNS is the DNS name of the load balancer
	LoadBalancerDNS string
	// TargetGroupArn is the ARN of the target group for the load balancer
	TargetGroupArn string
}

// InstanceInfo holds information about a single instance
type InstanceInfo struct {
	InstanceID       string
	PublicIP         string
	PrivateIP        string
	PublicDNS        string
	NetworkInterface string
	Role             string // "control-plane" or "worker"
	Name             string
	SSHUsername      string // SSH username for this node's OS (e.g., "ubuntu", "ec2-user")
}

// NodeRole represents the role of a node in the cluster
type NodeRole string

const (
	NodeRoleControlPlane NodeRole = "control-plane"
	NodeRoleWorker       NodeRole = "worker"
)

// Port constants for Kubernetes cluster communication
const (
	portSSH            int32 = 22
	portHTTPS          int32 = 443
	portK8sAPI         int32 = 6443
	portKubelet        int32 = 10250
	portKubeScheduler  int32 = 10259
	portKubeController int32 = 10257
	portEtcdClient     int32 = 2379
	portEtcdPeer       int32 = 2380
	portCalicoVXLAN    int32 = 4789
	portCalicoBGP      int32 = 179
	portCalicoTypha    int32 = 5473
	portNodePortStart  int32 = 30000
	portNodePortEnd    int32 = 32767
)

// VPC and subnet CIDRs used in security group rules
const (
	vpcCIDR       = "10.0.0.0/16"
	nlbSubnetCIDR = "10.0.1.0/24"
)

// ec2APITimeout is the timeout for EC2 API calls
const ec2APITimeout = 2 * time.Minute

// IsMultinode returns true if the environment is configured for multinode cluster
func (p *Provider) IsMultinode() bool {
	return p.Spec.Cluster != nil
}

// CreateCluster creates a multinode cluster with the specified configuration.
// It refuses an environment without metadata.name before any request
// (requireName), as Create does: it is exported and can be called on its
// own.
//
// Each step records the resources it made in the cache file before the next
// step starts. When a step or a cache file write fails, rollbackCluster
// deletes what the create made.
func (p *Provider) CreateCluster() (err error) {
	if err := p.requireName(); err != nil {
		return err
	}
	if !p.IsMultinode() {
		return fmt.Errorf("cluster spec not defined, use Create() for single-node")
	}
	// Refuse an invalid nodePortAllowedCidrs list before any request, for
	// callers that did not run Environment.Validate.
	if _, err := p.workerNodePortSources(); err != nil {
		return err
	}

	// Validate instance type before creating any resources (same rationale as Create())
	if err := p.checkInstanceTypes(); err != nil {
		return fmt.Errorf("pre-flight check failed: %w", err)
	}

	cache := &ClusterCache{AWS: AWS{AvailabilityZone: p.selectedAvailabilityZone}}
	// No resource exists yet, so a failed record needs no rollback.
	if err := p.recordTarget(&cache.AWS, "Creating multinode cluster resources"); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = p.rollbackCluster(cache, err)
		}
	}()

	if err := p.recordCluster(cache, "Creating multinode cluster resources"); err != nil {
		return err
	}

	// Cluster instances are placed in the public subnet with AssociatePublicIpAddress=true,
	// so they have direct internet access via the IGW. NAT Gateway and private route table
	// are NOT needed: skipping them avoids consuming scarce EIP quota (AWS limit: 5 per
	// region), which caused CI failures when multiple jobs ran concurrently.
	// The private subnet is retained for future SSM endpoint use.
	steps := []clusterStep{
		{"error creating VPC", "VPC created", func() error { return p.createVPC(&cache.AWS) }},
		{"error creating subnet", "Subnet created", func() error { return p.createSubnet(&cache.AWS) }},
		{"error creating Internet Gateway", "Internet Gateway created", func() error { return p.createInternetGateway(&cache.AWS) }},
		{"error creating public subnet", "Public subnet created", func() error { return p.createPublicSubnet(&cache.AWS) }},
		{"error creating public route table", "Public route table created", func() error { return p.createPublicRouteTable(&cache.AWS) }},
		{"error creating control-plane security group", "Control-plane Security Group created", func() error { return p.createControlPlaneSecurityGroup(cache) }},
		{"error creating worker security group", "Worker Security Group created", func() error { return p.createWorkerSecurityGroup(cache) }},
	}
	if p.isHAEnabled() {
		steps = append(steps,
			clusterStep{"error creating load balancer", "Load Balancer created", func() error { return p.createNLB(cache) }},
			clusterStep{"error creating target group", "Target group created", func() error { return p.createTargetGroup(cache) }},
			clusterStep{"error creating listener", "Listener created", func() error { return p.createListener(cache) }},
		)
	}
	steps = append(steps, clusterStep{"error creating control-plane instances", "Control-plane instances created", func() error { return p.createControlPlaneInstances(cache) }})
	if p.isHAEnabled() {
		steps = append(steps, clusterStep{"error registering load balancer targets", "Load balancer targets registered", func() error { return p.registerTargets(cache) }})
	}
	if p.Spec.Cluster.Workers != nil && p.Spec.Cluster.Workers.Count > 0 {
		steps = append(steps, clusterStep{"error creating worker instances", "Worker instances created", func() error { return p.createWorkerInstances(cache) }})
	}
	// Calico networking requires the Source/Destination Check off on every instance.
	steps = append(steps, clusterStep{"error disabling source/destination check", "Source/Destination Check disabled", func() error { return p.disableSourceDestCheck(cache) }})

	for _, step := range steps {
		if err := step.run(); err != nil {
			return fmt.Errorf("%s: %w", step.fail, err)
		}
		if err := p.recordCluster(cache, step.done); err != nil {
			return err
		}
	}

	if err := p.updateClusterStatus(cache); err != nil {
		return fmt.Errorf("error updating cluster status: %w", err)
	}

	return nil
}

// clusterStep is one step of CreateCluster.
type clusterStep struct {
	// fail prefixes the error of run.
	fail string
	// done is the Progressing message recorded once run succeeded.
	done string
	run  func() error
}

// recordCluster records in the cache file the resources the create made so
// far, with a Progressing condition that carries message.
func (p *Provider) recordCluster(cache *ClusterCache, message string) error {
	p.setClusterRecord(cache, "Creating", "Pending")
	return p.writeClusterRecord(getProgressingConditions("v1alpha1.Creating", message))
}

// setClusterRecord sets the environment status to record the resources in
// cache: their IDs and the target group in the status properties, the nodes
// and the load balancer in status.cluster. phase is the cluster phase,
// nodePhase the phase of every node.
func (p *Provider) setClusterRecord(cache *ClusterCache, phase, nodePhase string) {
	p.Environment.Status.Properties = append(awsProperties(&cache.AWS),
		v1alpha1.Properties{Name: TargetGroupArn, Value: cache.TargetGroupArn})

	var nodes []v1alpha1.NodeStatus
	for _, inst := range slices.Concat(cache.ControlPlaneInstances, cache.WorkerInstances) {
		nodes = append(nodes, v1alpha1.NodeStatus{
			Name:        inst.Name,
			Role:        inst.Role,
			InstanceID:  inst.InstanceID,
			PublicIP:    inst.PublicIP,
			PrivateIP:   inst.PrivateIP,
			SSHUsername: inst.SSHUsername,
			Phase:       nodePhase,
		})
	}
	// #nosec G115 -- node count is bounded by cluster spec, will never overflow int32
	nodeCount := int32(len(nodes))
	status := &v1alpha1.ClusterStatus{
		Nodes:                nodes,
		TotalNodes:           nodeCount,
		Phase:                phase,
		ControlPlaneEndpoint: cache.PublicDnsName,
		LoadBalancerDNS:      cache.LoadBalancerDNS,
	}
	if nodePhase == "Ready" {
		status.ReadyNodes = nodeCount
	}
	if cache.LoadBalancerDNS != "" {
		status.ControlPlaneEndpoint = cache.LoadBalancerDNS
	}
	p.Environment.Status.Cluster = status
}

// writeClusterRecord writes the environment status to the cache file with
// conditions.
func (p *Provider) writeClusterRecord(conditions []metav1.Condition) error {
	env := p.DeepCopy()
	env.Status.Conditions = conditions
	if err := p.writeCacheFile(env); err != nil {
		return fmt.Errorf("error recording cluster resources in the cache file: %w", err)
	}
	return nil
}

// rollbackCluster deletes the resources a failed create made, in reverse
// dependency order, once they passed the ownership checks Delete makes. It
// acts on the IDs the create's own requests returned, recorded or not. It
// returns createErr when the rollback completes. Otherwise the cache file
// keeps the record of every resource and a Degraded condition with both
// errors, so holodeck delete can finish, and it returns both errors.
//
// A cache file write that fails does not stop the rollback. The error then
// says the cache file could not be written and, when the rollback stopped,
// names the resources the cache file does not record, since no delete can
// find them from there.
func (p *Provider) rollbackCluster(cache *ClusterCache, createErr error) error {
	p.log.Warning("Creation failed, rolling back created resources...")
	p.setClusterRecord(cache, "Failed", "Failed")
	if err := p.writeClusterRecord(getDegradedConditions("v1alpha1.Creating", createErr.Error())); err != nil {
		p.log.Warning("%v; the cache file %s does not record: %s", err, p.cacheFile, strings.Join(p.unrecordedIDs(cache), ", "))
	}

	owned, rollbackErr := p.verifyRecordedResources(p.ObjectMeta.Name, &cache.AWS, p.Environment.Status.Cluster, cache.TargetGroupArn)
	if rollbackErr == nil {
		rollbackErr = p.delete(&owned.cache, owned.instanceIDs, owned.nlb)
	}

	message := fmt.Sprintf("%v; the resources the create made are deleted", createErr)
	if rollbackErr != nil {
		message = fmt.Sprintf("%v; error rolling back the create, the cache file %s records the resources that may remain: %v",
			createErr, p.cacheFile, rollbackErr)
	}
	writeErr := p.writeClusterRecord(getDegradedConditions("v1alpha1.Creating", message))
	switch {
	case rollbackErr == nil && writeErr == nil:
		return createErr
	case rollbackErr == nil:
		return fmt.Errorf("%w; the resources the create made are deleted, but the cache file %s could not be written to say so: %w",
			createErr, p.cacheFile, writeErr)
	case writeErr == nil:
		return fmt.Errorf("%w; error rolling back the create, the cache file %s records the resources that may remain: %w",
			createErr, p.cacheFile, rollbackErr)
	}
	unrecorded := p.unrecordedIDs(cache)
	if len(unrecorded) == 0 {
		return fmt.Errorf("%w; error rolling back the create: %w; the cache file %s could not be written but records every resource the create made: %w",
			createErr, rollbackErr, p.cacheFile, writeErr)
	}
	return fmt.Errorf("%w; error rolling back the create: %w; the cache file %s could not be written and does not record %s: %w",
		createErr, rollbackErr, p.cacheFile, strings.Join(unrecorded, ", "), writeErr)
}

// unrecordedIDs returns the IDs of the resources in cache that the cache
// file does not record, in the order the create makes them: all of them
// when the cache file cannot be read.
func (p *Provider) unrecordedIDs(cache *ClusterCache) []string {
	var recorded []string
	recordedLB := ""
	if env, _, err := p.readCacheFile(); err == nil {
		for _, prop := range env.Status.Properties {
			recorded = append(recorded, prop.Value)
		}
		if env.Status.Cluster != nil {
			for _, node := range env.Status.Cluster.Nodes {
				recorded = append(recorded, node.InstanceID)
			}
			recordedLB = env.Status.Cluster.LoadBalancerDNS
		}
	}

	ids := []string{
		cache.Vpcid, cache.Subnetid, cache.InternetGwid, cache.PublicSubnetid,
		cache.PublicRouteTable, cache.RouteTable, cache.NatGatewayid, cache.EIPAllocationid,
		cache.CPSecurityGroupid, cache.WorkerSecurityGroupid, cache.SecurityGroupid,
	}
	// The cache file records the load balancer by its DNS name.
	if cache.LoadBalancerDNS == "" || cache.LoadBalancerDNS != recordedLB {
		ids = append(ids, cache.LoadBalancerArn)
	}
	ids = append(ids, cache.TargetGroupArn)
	for _, inst := range slices.Concat(cache.ControlPlaneInstances, cache.WorkerInstances) {
		ids = append(ids, inst.InstanceID)
	}

	var unrecorded []string
	for _, id := range ids {
		if id != "" && !slices.Contains(recorded, id) && !slices.Contains(unrecorded, id) {
			unrecorded = append(unrecorded, id)
		}
	}
	return unrecorded
}

// isHAEnabled returns true if HA is enabled for the cluster
func (p *Provider) isHAEnabled() bool {
	return p.Spec.Cluster != nil &&
		p.Spec.Cluster.HighAvailability != nil &&
		p.Spec.Cluster.HighAvailability.Enabled
}

// getCallerIPRanges returns IP ranges for the caller's public IP (for SSH/API access)
func (p *Provider) getCallerIPRanges() ([]types.IpRange, error) {
	ip, err := p.callerIP()
	if err != nil {
		return nil, fmt.Errorf("error getting IP address: %w", err)
	}
	return []types.IpRange{{CidrIp: &ip}}, nil
}

// createControlPlaneSecurityGroup creates a security group for control-plane nodes
// with least-privilege rules: etcd restricted to CP, scheduler/controller-manager self-only
func (p *Provider) createControlPlaneSecurityGroup(cache *ClusterCache) error {
	cancelLoading := p.log.Loading("Creating control-plane security group")

	sgInput := &ec2.CreateSecurityGroupInput{
		GroupName:   aws.String(fmt.Sprintf("%s-cp", p.ObjectMeta.Name)),
		Description: aws.String("Holodeck managed control-plane security group"),
		VpcId:       aws.String(cache.Vpcid),
		TagSpecifications: []types.TagSpecification{
			{
				ResourceType: types.ResourceTypeSecurityGroup,
				Tags:         p.Tags,
			},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), ec2APITimeout)
	defer cancel()
	sgOutput, err := p.ec2.CreateSecurityGroup(ctx, sgInput)
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error creating control-plane security group: %w", err)
	}
	cache.CPSecurityGroupid = *sgOutput.GroupId
	// Keep SecurityGroupid set for backward compatibility with single-node code paths
	cache.SecurityGroupid = cache.CPSecurityGroupid

	callerRanges, err := p.getCallerIPRanges()
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return err
	}

	cpSGRef := []types.UserIdGroupPair{{GroupId: aws.String(cache.CPSecurityGroupid)}}

	// CP SG rules — worker SG cross-references are added after worker SG is created
	permissions := []types.IpPermission{
		// SSH from caller IP
		{
			FromPort:   aws.Int32(portSSH),
			ToPort:     aws.Int32(portSSH),
			IpProtocol: aws.String("tcp"),
			IpRanges:   callerRanges,
		},
		// K8s API from NLB subnet CIDR + caller IP (worker SG added later)
		{
			FromPort:   aws.Int32(portK8sAPI),
			ToPort:     aws.Int32(portK8sAPI),
			IpProtocol: aws.String("tcp"),
			IpRanges: append(callerRanges,
				types.IpRange{CidrIp: aws.String(nlbSubnetCIDR)},
			),
		},
		// etcd client+peer: CP self only
		{
			FromPort:         aws.Int32(portEtcdClient),
			ToPort:           aws.Int32(portEtcdPeer),
			IpProtocol:       aws.String("tcp"),
			UserIdGroupPairs: cpSGRef,
		},
		// kubelet: CP self (worker SG added later)
		{
			FromPort:         aws.Int32(portKubelet),
			ToPort:           aws.Int32(portKubelet),
			IpProtocol:       aws.String("tcp"),
			UserIdGroupPairs: cpSGRef,
		},
		// kube-controller-manager: CP self only
		{
			FromPort:         aws.Int32(portKubeController),
			ToPort:           aws.Int32(portKubeController),
			IpProtocol:       aws.String("tcp"),
			UserIdGroupPairs: cpSGRef,
		},
		// kube-scheduler: CP self only
		{
			FromPort:         aws.Int32(portKubeScheduler),
			ToPort:           aws.Int32(portKubeScheduler),
			IpProtocol:       aws.String("tcp"),
			UserIdGroupPairs: cpSGRef,
		},
		// Calico VXLAN: CP self (worker SG added later)
		{
			FromPort:         aws.Int32(portCalicoVXLAN),
			ToPort:           aws.Int32(portCalicoVXLAN),
			IpProtocol:       aws.String("udp"),
			UserIdGroupPairs: cpSGRef,
		},
		// Calico BGP: CP self (worker SG added later)
		{
			FromPort:         aws.Int32(portCalicoBGP),
			ToPort:           aws.Int32(portCalicoBGP),
			IpProtocol:       aws.String("tcp"),
			UserIdGroupPairs: cpSGRef,
		},
		// Calico Typha: CP self (worker SG added later)
		{
			FromPort:         aws.Int32(portCalicoTypha),
			ToPort:           aws.Int32(portCalicoTypha),
			IpProtocol:       aws.String("tcp"),
			UserIdGroupPairs: cpSGRef,
		},
		// ICMP from VPC CIDR
		{
			FromPort:   aws.Int32(-1),
			ToPort:     aws.Int32(-1),
			IpProtocol: aws.String("icmp"),
			IpRanges:   []types.IpRange{{CidrIp: aws.String(vpcCIDR)}},
		},
	}

	irInput := &ec2.AuthorizeSecurityGroupIngressInput{
		GroupId:       aws.String(cache.CPSecurityGroupid),
		IpPermissions: permissions,
	}

	ctxIngress, cancelIngress := context.WithTimeout(context.Background(), ec2APITimeout)
	defer cancelIngress()
	if _, err = p.ec2.AuthorizeSecurityGroupIngress(ctxIngress, irInput); err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error authorizing control-plane security group ingress: %w", err)
	}

	cancelLoading(nil)
	return nil
}

// createWorkerSecurityGroup creates a security group for worker nodes
// with least-privilege rules: kubelet from CP only, NodePort from the VPC
// plus any sources the spec opts in to (see workerNodePortSources)
func (p *Provider) createWorkerSecurityGroup(cache *ClusterCache) error {
	cancelLoading := p.log.Loading("Creating worker security group")

	if cache.CPSecurityGroupid == "" {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("control-plane security group must be created before worker security group")
	}

	nodePortSources, err := p.workerNodePortSources()
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return err
	}

	sgInput := &ec2.CreateSecurityGroupInput{
		GroupName:   aws.String(fmt.Sprintf("%s-worker", p.ObjectMeta.Name)),
		Description: aws.String("Holodeck managed worker security group"),
		VpcId:       aws.String(cache.Vpcid),
		TagSpecifications: []types.TagSpecification{
			{
				ResourceType: types.ResourceTypeSecurityGroup,
				Tags:         p.Tags,
			},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), ec2APITimeout)
	defer cancel()
	sgOutput, err := p.ec2.CreateSecurityGroup(ctx, sgInput)
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error creating worker security group: %w", err)
	}
	cache.WorkerSecurityGroupid = *sgOutput.GroupId

	callerRanges, err := p.getCallerIPRanges()
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return err
	}

	cpSGRef := []types.UserIdGroupPair{{GroupId: aws.String(cache.CPSecurityGroupid)}}
	workerSGRef := []types.UserIdGroupPair{{GroupId: aws.String(cache.WorkerSecurityGroupid)}}
	bothSGRefs := []types.UserIdGroupPair{
		{GroupId: aws.String(cache.CPSecurityGroupid)},
		{GroupId: aws.String(cache.WorkerSecurityGroupid)},
	}

	// Worker SG rules
	workerPermissions := []types.IpPermission{
		// SSH from caller IP
		{
			FromPort:   aws.Int32(portSSH),
			ToPort:     aws.Int32(portSSH),
			IpProtocol: aws.String("tcp"),
			IpRanges:   callerRanges,
		},
		// kubelet: from CP only
		{
			FromPort:         aws.Int32(portKubelet),
			ToPort:           aws.Int32(portKubelet),
			IpProtocol:       aws.String("tcp"),
			UserIdGroupPairs: cpSGRef,
		},
		// NodePort TCP: VPC plus nodePortAllowedCidrs
		{
			FromPort:   aws.Int32(portNodePortStart),
			ToPort:     aws.Int32(portNodePortEnd),
			IpProtocol: aws.String("tcp"),
			IpRanges:   nodePortSources,
		},
		// NodePort UDP: VPC plus nodePortAllowedCidrs
		{
			FromPort:   aws.Int32(portNodePortStart),
			ToPort:     aws.Int32(portNodePortEnd),
			IpProtocol: aws.String("udp"),
			IpRanges:   nodePortSources,
		},
		// Calico VXLAN: from CP + Worker
		{
			FromPort:         aws.Int32(portCalicoVXLAN),
			ToPort:           aws.Int32(portCalicoVXLAN),
			IpProtocol:       aws.String("udp"),
			UserIdGroupPairs: bothSGRefs,
		},
		// Calico BGP: from CP + Worker
		{
			FromPort:         aws.Int32(portCalicoBGP),
			ToPort:           aws.Int32(portCalicoBGP),
			IpProtocol:       aws.String("tcp"),
			UserIdGroupPairs: bothSGRefs,
		},
		// Calico Typha: from CP + Worker
		{
			FromPort:         aws.Int32(portCalicoTypha),
			ToPort:           aws.Int32(portCalicoTypha),
			IpProtocol:       aws.String("tcp"),
			UserIdGroupPairs: bothSGRefs,
		},
		// ICMP from VPC CIDR
		{
			FromPort:   aws.Int32(-1),
			ToPort:     aws.Int32(-1),
			IpProtocol: aws.String("icmp"),
			IpRanges:   []types.IpRange{{CidrIp: aws.String(vpcCIDR)}},
		},
	}

	// Authorize worker SG ingress
	irInput := &ec2.AuthorizeSecurityGroupIngressInput{
		GroupId:       aws.String(cache.WorkerSecurityGroupid),
		IpPermissions: workerPermissions,
	}

	ctxIngress, cancelIngress := context.WithTimeout(context.Background(), ec2APITimeout)
	defer cancelIngress()
	if _, err = p.ec2.AuthorizeSecurityGroupIngress(ctxIngress, irInput); err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error authorizing worker security group ingress: %w", err)
	}

	// Now add cross-references from Worker SG back to CP SG for shared ports:
	// K8s API, kubelet, and Calico overlay ports
	cpCrossRefs := []types.IpPermission{
		// K8s API from Worker SG
		{
			FromPort:         aws.Int32(portK8sAPI),
			ToPort:           aws.Int32(portK8sAPI),
			IpProtocol:       aws.String("tcp"),
			UserIdGroupPairs: workerSGRef,
		},
		// kubelet from Worker SG
		{
			FromPort:         aws.Int32(portKubelet),
			ToPort:           aws.Int32(portKubelet),
			IpProtocol:       aws.String("tcp"),
			UserIdGroupPairs: workerSGRef,
		},
		// Calico VXLAN from Worker SG
		{
			FromPort:         aws.Int32(portCalicoVXLAN),
			ToPort:           aws.Int32(portCalicoVXLAN),
			IpProtocol:       aws.String("udp"),
			UserIdGroupPairs: workerSGRef,
		},
		// Calico BGP from Worker SG
		{
			FromPort:         aws.Int32(portCalicoBGP),
			ToPort:           aws.Int32(portCalicoBGP),
			IpProtocol:       aws.String("tcp"),
			UserIdGroupPairs: workerSGRef,
		},
		// Calico Typha from Worker SG
		{
			FromPort:         aws.Int32(portCalicoTypha),
			ToPort:           aws.Int32(portCalicoTypha),
			IpProtocol:       aws.String("tcp"),
			UserIdGroupPairs: workerSGRef,
		},
	}

	cpCrossInput := &ec2.AuthorizeSecurityGroupIngressInput{
		GroupId:       aws.String(cache.CPSecurityGroupid),
		IpPermissions: cpCrossRefs,
	}

	ctxCross, cancelCross := context.WithTimeout(context.Background(), ec2APITimeout)
	defer cancelCross()
	if _, err = p.ec2.AuthorizeSecurityGroupIngress(ctxCross, cpCrossInput); err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error adding worker cross-references to control-plane security group: %w", err)
	}

	cancelLoading(nil)
	return nil
}

// workerNodePortSources returns the IPv4 sources for the worker NodePort
// rules: the VPC CIDR, which in-cluster traffic needs, followed by the CIDRs in
// spec.cluster.workers.nodePortAllowedCidrs.
func (p *Provider) workerNodePortSources() ([]types.IpRange, error) {
	sources := []types.IpRange{{CidrIp: aws.String(vpcCIDR)}}
	if p.Spec.Cluster == nil || p.Spec.Cluster.Workers == nil {
		return sources, nil
	}
	workers := p.Spec.Cluster.Workers
	if err := workers.ValidateNodePortAllowedCIDRs(); err != nil {
		return nil, err
	}
	for _, cidr := range workers.NodePortAllowedCIDRs {
		// Validation requires canonical prefixes, so string equality is exact.
		if cidr == vpcCIDR {
			continue
		}
		sources = append(sources, types.IpRange{CidrIp: aws.String(cidr)})
	}
	return sources, nil
}

// createControlPlaneInstances creates control-plane instances
func (p *Provider) createControlPlaneInstances(cache *ClusterCache) error {
	cpSpec := p.Spec.Cluster.ControlPlane
	count := int(cpSpec.Count)

	cancel := p.log.Loading("Creating %d control-plane instance(s)", count)

	instances, err := p.launchInstances(
		cache, count, NodeRoleControlPlane,
		cpSpec.InstanceType, cpSpec.RootVolumeSizeGB,
		cpSpec.OS, cpSpec.Image,
		func(info InstanceInfo) error {
			cache.ControlPlaneInstances = append(cache.ControlPlaneInstances, info)
			return p.recordCluster(cache, fmt.Sprintf("Instance %s launched", info.Name))
		},
	)
	// Keep every instance that launched, failed or not, so a rollback
	// terminates it.
	cache.ControlPlaneInstances = instances
	if err != nil {
		cancel(logger.ErrLoadingFailed)
		return err
	}

	// Set the first control-plane as the primary instance for backward compatibility
	if len(instances) > 0 {
		cache.Instanceid = instances[0].InstanceID
		cache.PublicDnsName = instances[0].PublicDNS
	}

	cancel(nil)
	return nil
}

// createWorkerInstances creates worker instances
func (p *Provider) createWorkerInstances(cache *ClusterCache) error {
	wSpec := p.Spec.Cluster.Workers
	if wSpec == nil || wSpec.Count == 0 {
		return nil
	}

	count := int(wSpec.Count)
	cancel := p.log.Loading("Creating %d worker instance(s)", count)

	instances, err := p.launchInstances(
		cache, count, NodeRoleWorker,
		wSpec.InstanceType, wSpec.RootVolumeSizeGB,
		wSpec.OS, wSpec.Image,
		func(info InstanceInfo) error {
			cache.WorkerInstances = append(cache.WorkerInstances, info)
			return p.recordCluster(cache, fmt.Sprintf("Instance %s launched", info.Name))
		},
	)
	// Keep every instance that launched, failed or not, so a rollback
	// terminates it.
	cache.WorkerInstances = instances
	if err != nil {
		cancel(logger.ErrLoadingFailed)
		return err
	}

	cancel(nil)
	return nil
}

// instanceEvent reports on one instance launchInstances starts: once
// RunInstances returned its ID (done false), then once it is running and
// described, or failed (done true).
type instanceEvent struct {
	index int
	info  InstanceInfo
	done  bool
	err   error
	// recorded, on a launch event, is closed once the instance is recorded.
	recorded chan struct{}
}

// launchInstances creates count EC2 instances with the specified role in
// parallel. It calls launched, when not nil, on the calling goroutine for
// each instance as soon as RunInstances returns its ID; the wait for the
// instance to run starts once launched returned. It returns every instance
// that launched, in index order, even when it also returns an error; the
// instances whose wait or describe failed carry only their ID, role, name
// and SSH username.
func (p *Provider) launchInstances(
	cache *ClusterCache,
	count int,
	role NodeRole,
	instanceType string,
	rootVolumeSizeGB *int32,
	os string,
	image *v1alpha1.Image,
	launched func(InstanceInfo) error,
) ([]InstanceInfo, error) {
	// Resolve AMI for this node pool
	// Determine architecture: prefer explicit spec, then infer from instance type
	var arch string
	if image != nil && image.Architecture != "" {
		arch = image.Architecture
	} else {
		// Infer architecture from instance type (e.g., arm64 for g5g/m7g/c7g)
		inferred, err := p.inferArchFromInstanceType(instanceType)
		if err != nil {
			return nil, fmt.Errorf(
				"failed to infer architecture from instance type %s: %w; set spec.image.architecture explicitly to override",
				instanceType,
				err,
			)
		}
		arch = inferred
	}
	resolved, err := p.resolveImageForNode(os, image, arch)
	if err != nil {
		return nil, fmt.Errorf("error resolving AMI: %w", err)
	}
	imageID := resolved.ImageID

	// Auto-set SSH username if not already set and we got one from resolution
	//nolint:staticcheck // Auth is embedded but explicit access is clearer
	if p.Spec.Auth.Username == "" && resolved.SSHUsername != "" {
		p.Spec.Auth.Username = resolved.SSHUsername //nolint:staticcheck
	}

	// Determine volume size
	volumeSize := storageSizeGB
	if rootVolumeSizeGB != nil {
		volumeSize = *rootVolumeSizeGB
	}

	// Query the AMI's root device name — different AMIs use different names
	// (e.g., /dev/sda1 for Ubuntu/Rocky, /dev/xvda for Amazon Linux 2023)
	rootDevice, err := p.describeImageRootDevice(imageID)
	if err != nil {
		return nil, fmt.Errorf("error getting root device name: %w", err)
	}

	// Create instances in parallel. Each goroutine sends one event once
	// RunInstances returned, and one final event.
	events := make(chan instanceEvent, 2*count)

	// Copy tags to avoid data race if p.Tags is modified during creation
	tagsCopy := make([]types.Tag, len(p.Tags))
	copy(tagsCopy, p.Tags)

	for i := 0; i < count; i++ {
		go func(index int) {
			instanceName := fmt.Sprintf("%s-%s-%d", p.ObjectMeta.Name, role, index)
			// Filter out the Name tag from p.Tags to avoid duplicates
			var tags []types.Tag
			for _, tag := range tagsCopy {
				if aws.ToString(tag.Key) != "Name" {
					tags = append(tags, tag)
				}
			}
			tags = append(tags,
				types.Tag{Key: aws.String("Role"), Value: aws.String(string(role))},
				types.Tag{Key: aws.String("NodeIndex"), Value: aws.String(fmt.Sprintf("%d", index))},
				types.Tag{Key: aws.String("Name"), Value: aws.String(instanceName)},
			)

			// Select security group based on node role
			sgID := cache.SecurityGroupid // fallback for single-node
			if role == NodeRoleControlPlane && cache.CPSecurityGroupid != "" {
				sgID = cache.CPSecurityGroupid
			} else if role == NodeRoleWorker && cache.WorkerSecurityGroupid != "" {
				sgID = cache.WorkerSecurityGroupid
			}

			instanceIn := &ec2.RunInstancesInput{
				ImageId:                           aws.String(imageID),
				InstanceType:                      types.InstanceType(instanceType),
				MaxCount:                          aws.Int32(1),
				MinCount:                          aws.Int32(1),
				InstanceInitiatedShutdownBehavior: types.ShutdownBehaviorTerminate,
				BlockDeviceMappings: []types.BlockDeviceMapping{
					{
						DeviceName: aws.String(rootDevice),
						Ebs: &types.EbsBlockDevice{
							VolumeSize: aws.Int32(volumeSize),
							VolumeType: types.VolumeTypeGp2,
						},
					},
				},
				NetworkInterfaces: []types.InstanceNetworkInterfaceSpecification{
					{
						AssociatePublicIpAddress: aws.Bool(true),
						DeleteOnTermination:      aws.Bool(true),
						DeviceIndex:              aws.Int32(0),
						Groups:                   []string{sgID},
						SubnetId:                 aws.String(cache.PublicSubnetid),
					},
				},
				KeyName: aws.String(p.Spec.KeyName),
				TagSpecifications: []types.TagSpecification{
					{
						ResourceType: types.ResourceTypeInstance,
						Tags:         tags,
					},
				},
			}

			ctxRun, cancelRun := context.WithTimeout(context.Background(), ec2APITimeout)
			instanceOut, err := p.ec2.RunInstances(ctxRun, instanceIn)
			cancelRun()
			if err != nil {
				events <- instanceEvent{index: index, done: true, err: fmt.Errorf("error creating instance %s: %w", instanceName, err)}
				return
			}

			instanceID := *instanceOut.Instances[0].InstanceId
			info := InstanceInfo{
				InstanceID:  instanceID,
				Role:        string(role),
				Name:        instanceName,
				SSHUsername: resolved.SSHUsername,
			}
			recorded := make(chan struct{})
			events <- instanceEvent{index: index, info: info, recorded: recorded}
			<-recorded
			fail := func(err error) {
				events <- instanceEvent{index: index, info: info, done: true, err: err}
			}

			// Wait for instance to be running
			waiterOptions := []func(*ec2.InstanceRunningWaiterOptions){
				func(o *ec2.InstanceRunningWaiterOptions) {
					o.MaxDelay = 1 * time.Minute
					o.MinDelay = 5 * time.Second
				},
			}
			waiter := ec2.NewInstanceRunningWaiter(p.ec2, waiterOptions...)

			ctxWait, cancelWait := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancelWait()
			if err = waiter.Wait(ctxWait, &ec2.DescribeInstancesInput{
				InstanceIds: []string{instanceID},
			}, 5*time.Minute, waiterOptions...); err != nil {
				fail(fmt.Errorf("error waiting for instance %s: %w", instanceName, err))
				return
			}

			// Get instance details
			instanceRunning, err := p.ec2.DescribeInstances(context.Background(), &ec2.DescribeInstancesInput{
				InstanceIds: []string{instanceID},
			})
			if err != nil {
				fail(fmt.Errorf("error describing instance %s: %w", instanceName, err))
				return
			}

			inst := instanceRunning.Reservations[0].Instances[0]
			info.PublicDNS = aws.ToString(inst.PublicDnsName)
			info.PublicIP = aws.ToString(inst.PublicIpAddress)
			info.PrivateIP = aws.ToString(inst.PrivateIpAddress)

			if len(inst.NetworkInterfaces) > 0 {
				info.NetworkInterface = aws.ToString(inst.NetworkInterfaces[0].NetworkInterfaceId)
			}

			// Tag network interface
			if info.NetworkInterface != "" {
				ctxTags, cancelTags := context.WithTimeout(context.Background(), ec2APITimeout)
				_, err = p.ec2.CreateTags(ctxTags, &ec2.CreateTagsInput{
					Resources: []string{info.NetworkInterface},
					Tags:      tags,
				})
				cancelTags()
				if err != nil {
					p.log.Warning("Failed to tag network interface for %s: %v", instanceName, err)
				}
			}

			events <- instanceEvent{index: index, info: info, done: true}
		}(i)
	}

	// Collect events until every goroutine sent its final one.
	infos := make([]InstanceInfo, count)
	var errs []error
	for pending := count; pending > 0; {
		ev := <-events
		if !ev.done {
			if launched != nil {
				if err := launched(ev.info); err != nil {
					errs = append(errs, err)
				}
			}
			close(ev.recorded)
			continue
		}
		pending--
		if ev.err != nil {
			errs = append(errs, ev.err)
		}
		infos[ev.index] = ev.info
	}

	var instances []InstanceInfo
	for _, info := range infos {
		if info.InstanceID != "" {
			instances = append(instances, info)
		}
	}
	if len(errs) > 0 {
		return instances, fmt.Errorf("errors creating instances: %w", errors.Join(errs...))
	}
	return instances, nil
}

// disableSourceDestCheck disables Source/Destination Check on all cluster instances
// in parallel. This is required for Calico networking to work correctly.
// See: https://github.com/NVIDIA/holodeck/issues/586
func (p *Provider) disableSourceDestCheck(cache *ClusterCache) error {
	cancel := p.log.Loading("Disabling Source/Destination Check for Calico networking")

	// Use explicit allocation to avoid potential slice backing array mutation
	allInstances := make([]InstanceInfo, 0, len(cache.ControlPlaneInstances)+len(cache.WorkerInstances))
	allInstances = append(allInstances, cache.ControlPlaneInstances...)
	allInstances = append(allInstances, cache.WorkerInstances...)

	g, _ := errgroup.WithContext(context.Background())
	for _, inst := range allInstances {
		inst := inst // capture loop variable
		if inst.NetworkInterface == "" {
			continue
		}
		g.Go(func() error {
			ctxMod, cancelMod := context.WithTimeout(context.Background(), ec2APITimeout)
			defer cancelMod()
			_, err := p.ec2.ModifyNetworkInterfaceAttribute(ctxMod,
				&ec2.ModifyNetworkInterfaceAttributeInput{
					NetworkInterfaceId: aws.String(inst.NetworkInterface),
					SourceDestCheck: &types.AttributeBooleanValue{
						Value: aws.Bool(false),
					},
				})
			if err != nil {
				return fmt.Errorf("error disabling source/dest check on %s: %w", inst.Name, err)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		cancel(logger.ErrLoadingFailed)
		return err
	}

	cancel(nil)
	return nil
}

// updateClusterStatus records the cluster as Ready and the environment as
// Available in the cache file.
func (p *Provider) updateClusterStatus(cache *ClusterCache) error {
	p.setClusterRecord(cache, "Ready", "Ready")
	return p.writeClusterRecord(getAvailableConditions())
}

// TODO: Add ELBv2 support for HA load balancer
// This requires adding github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2 to go.mod
// and implementing full NLB lifecycle management
