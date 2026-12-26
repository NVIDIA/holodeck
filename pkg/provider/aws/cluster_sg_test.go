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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	internalaws "github.com/NVIDIA/holodeck/internal/aws"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
)

// newTestProvider returns a provider over client, with an STS fake of its
// own for the account CreateCluster records.
func newTestProvider(client internalaws.EC2Client) *Provider {
	env := v1alpha1.Environment{}
	env.Name = "test-cluster"
	env.Spec.PrivateKey = "test-key"
	env.Spec.Username = "ubuntu"
	env.Spec.KeyName = "test-key"
	return &Provider{
		ec2:         client,
		sts:         awsfake.New().STS,
		Environment: &env,
		log:         mockLogger(),
		sleep:       noopSleep,
		Tags: []types.Tag{
			{Key: aws.String("Name"), Value: aws.String("test-cluster")},
		},
	}
}

// TestCreateControlPlaneSecurityGroup verifies CP SG has correct rules
func TestCreateControlPlaneSecurityGroup(t *testing.T) {
	f := awsfake.New()
	p := newTestProvider(f.EC2)
	cache := &ClusterCache{}
	cache.Vpcid = "vpc-test"

	err := p.createControlPlaneSecurityGroup(cache)
	if err != nil {
		t.Fatalf("createControlPlaneSecurityGroup() error = %v", err)
	}

	// Verify SG ID was set
	if cache.CPSecurityGroupid == "" {
		t.Fatal("CPSecurityGroupid not set")
	}
	if cache.SecurityGroupid != cache.CPSecurityGroupid {
		t.Errorf("SecurityGroupid not set for backward compat: got %q, want %q",
			cache.SecurityGroupid, cache.CPSecurityGroupid)
	}

	// Verify SG was created with correct name
	createCalls := f.Store.Inputs("CreateSecurityGroup")
	if len(createCalls) != 1 {
		t.Fatalf("expected 1 CreateSecurityGroup call, got %d", len(createCalls))
	}
	if got := aws.ToString(createCalls[0].(*ec2.CreateSecurityGroupInput).GroupName); got != "test-cluster-cp" {
		t.Errorf("SG name: got %q, want %q", got, "test-cluster-cp")
	}

	// Verify ingress rules
	authorizeCalls := f.Store.Inputs("AuthorizeSecurityGroupIngress")
	if len(authorizeCalls) != 1 {
		t.Fatalf("expected 1 AuthorizeSecurityGroupIngress call, got %d", len(authorizeCalls))
	}

	perms := authorizeCalls[0].(*ec2.AuthorizeSecurityGroupIngressInput).IpPermissions
	assertHasRule(t, perms, "etcd (2379-2380/tcp, CP self)", func(p types.IpPermission) bool {
		return aws.ToInt32(p.FromPort) == portEtcdClient &&
			aws.ToInt32(p.ToPort) == portEtcdPeer &&
			aws.ToString(p.IpProtocol) == "tcp" &&
			hasSGRef(p.UserIdGroupPairs, cache.CPSecurityGroupid) &&
			len(p.IpRanges) == 0
	})

	assertHasRule(t, perms, "kube-controller-manager (10257/tcp, CP self)", func(p types.IpPermission) bool {
		return aws.ToInt32(p.FromPort) == portKubeController &&
			aws.ToInt32(p.ToPort) == portKubeController &&
			aws.ToString(p.IpProtocol) == "tcp" &&
			hasSGRef(p.UserIdGroupPairs, cache.CPSecurityGroupid) &&
			len(p.IpRanges) == 0
	})

	assertHasRule(t, perms, "kube-scheduler (10259/tcp, CP self)", func(p types.IpPermission) bool {
		return aws.ToInt32(p.FromPort) == portKubeScheduler &&
			aws.ToInt32(p.ToPort) == portKubeScheduler &&
			aws.ToString(p.IpProtocol) == "tcp" &&
			hasSGRef(p.UserIdGroupPairs, cache.CPSecurityGroupid) &&
			len(p.IpRanges) == 0
	})

	assertHasRule(t, perms, "SSH (22/tcp, caller IP)", func(p types.IpPermission) bool {
		return aws.ToInt32(p.FromPort) == portSSH &&
			aws.ToString(p.IpProtocol) == "tcp" &&
			len(p.IpRanges) > 0
	})

	assertHasRule(t, perms, "K8s API (6443/tcp, NLB+caller)", func(p types.IpPermission) bool {
		return aws.ToInt32(p.FromPort) == portK8sAPI &&
			aws.ToString(p.IpProtocol) == "tcp" &&
			hasCIDR(p.IpRanges, nlbSubnetCIDR)
	})

	assertHasRule(t, perms, "ICMP from VPC", func(p types.IpPermission) bool {
		return aws.ToString(p.IpProtocol) == "icmp" &&
			hasCIDR(p.IpRanges, vpcCIDR)
	})

	// Verify NO NodePort rule on CP
	assertNoRule(t, perms, "NodePort on CP", func(p types.IpPermission) bool {
		return aws.ToInt32(p.FromPort) == portNodePortStart
	})
}

// TestCreateWorkerSecurityGroup verifies Worker SG has correct rules
func TestCreateWorkerSecurityGroup(t *testing.T) {
	f := awsfake.New()
	p := newTestProvider(f.EC2)
	cache := &ClusterCache{}
	cache.Vpcid = "vpc-test"
	cache.CPSecurityGroupid = "sg-cp-existing"
	cache.SecurityGroupid = "sg-cp-existing"

	err := p.createWorkerSecurityGroup(cache)
	if err != nil {
		t.Fatalf("createWorkerSecurityGroup() error = %v", err)
	}

	if cache.WorkerSecurityGroupid == "" {
		t.Fatal("WorkerSecurityGroupid not set")
	}

	// SG name should be test-cluster-worker
	createCalls := f.Store.Inputs("CreateSecurityGroup")
	if len(createCalls) != 1 {
		t.Fatalf("expected 1 CreateSecurityGroup call, got %d", len(createCalls))
	}
	if got := aws.ToString(createCalls[0].(*ec2.CreateSecurityGroupInput).GroupName); got != "test-cluster-worker" {
		t.Errorf("SG name: got %q, want %q", got, "test-cluster-worker")
	}

	// Should have 2 AuthorizeSecurityGroupIngress calls:
	// 1) Worker SG rules, 2) CP cross-references
	authorizeCalls := f.Store.Inputs("AuthorizeSecurityGroupIngress")
	if len(authorizeCalls) != 2 {
		t.Fatalf("expected 2 AuthorizeSecurityGroupIngress calls, got %d", len(authorizeCalls))
	}
	firstAuth := authorizeCalls[0].(*ec2.AuthorizeSecurityGroupIngressInput)
	secondAuth := authorizeCalls[1].(*ec2.AuthorizeSecurityGroupIngressInput)

	// First call: worker SG ingress rules
	workerPerms := firstAuth.IpPermissions
	workerSGID := aws.ToString(firstAuth.GroupId)
	if workerSGID != cache.WorkerSecurityGroupid {
		t.Errorf("first authorize call target: got %q, want %q", workerSGID, cache.WorkerSecurityGroupid)
	}

	assertHasRule(t, workerPerms, "kubelet from CP only (10250/tcp)", func(p types.IpPermission) bool {
		return aws.ToInt32(p.FromPort) == portKubelet &&
			aws.ToString(p.IpProtocol) == "tcp" &&
			hasSGRef(p.UserIdGroupPairs, cache.CPSecurityGroupid) &&
			!hasSGRef(p.UserIdGroupPairs, cache.WorkerSecurityGroupid)
	})

	assertHasRule(t, workerPerms, "NodePort TCP (30000-32767) from VPC", func(p types.IpPermission) bool {
		return aws.ToInt32(p.FromPort) == portNodePortStart &&
			aws.ToInt32(p.ToPort) == portNodePortEnd &&
			aws.ToString(p.IpProtocol) == "tcp" &&
			hasCIDR(p.IpRanges, vpcCIDR)
	})

	assertHasRule(t, workerPerms, "NodePort UDP (30000-32767) from VPC", func(p types.IpPermission) bool {
		return aws.ToInt32(p.FromPort) == portNodePortStart &&
			aws.ToInt32(p.ToPort) == portNodePortEnd &&
			aws.ToString(p.IpProtocol) == "udp" &&
			hasCIDR(p.IpRanges, vpcCIDR)
	})

	assertNoRule(t, workerPerms, "any worker rule open to 0.0.0.0/0", func(p types.IpPermission) bool {
		return hasCIDR(p.IpRanges, "0.0.0.0/0")
	})

	assertHasRule(t, workerPerms, "Calico VXLAN from both SGs", func(p types.IpPermission) bool {
		return aws.ToInt32(p.FromPort) == portCalicoVXLAN &&
			aws.ToString(p.IpProtocol) == "udp" &&
			hasSGRef(p.UserIdGroupPairs, cache.CPSecurityGroupid) &&
			hasSGRef(p.UserIdGroupPairs, cache.WorkerSecurityGroupid)
	})

	assertHasRule(t, workerPerms, "Calico BGP from both SGs", func(p types.IpPermission) bool {
		return aws.ToInt32(p.FromPort) == portCalicoBGP &&
			aws.ToString(p.IpProtocol) == "tcp" &&
			hasSGRef(p.UserIdGroupPairs, cache.CPSecurityGroupid) &&
			hasSGRef(p.UserIdGroupPairs, cache.WorkerSecurityGroupid)
	})

	assertHasRule(t, workerPerms, "Calico Typha from both SGs", func(p types.IpPermission) bool {
		return aws.ToInt32(p.FromPort) == portCalicoTypha &&
			aws.ToString(p.IpProtocol) == "tcp" &&
			hasSGRef(p.UserIdGroupPairs, cache.CPSecurityGroupid) &&
			hasSGRef(p.UserIdGroupPairs, cache.WorkerSecurityGroupid)
	})

	// Worker SG should NOT have etcd
	assertNoRule(t, workerPerms, "etcd on Worker", func(p types.IpPermission) bool {
		return aws.ToInt32(p.FromPort) == portEtcdClient
	})

	// Second call: CP cross-references targeting CP SG
	cpCrossPerms := secondAuth.IpPermissions
	cpCrossSGID := aws.ToString(secondAuth.GroupId)
	if cpCrossSGID != cache.CPSecurityGroupid {
		t.Errorf("second authorize call target: got %q, want %q", cpCrossSGID, cache.CPSecurityGroupid)
	}

	assertHasRule(t, cpCrossPerms, "K8s API from Worker SG", func(p types.IpPermission) bool {
		return aws.ToInt32(p.FromPort) == portK8sAPI &&
			aws.ToString(p.IpProtocol) == "tcp" &&
			hasSGRef(p.UserIdGroupPairs, cache.WorkerSecurityGroupid)
	})

	assertHasRule(t, cpCrossPerms, "kubelet from Worker SG", func(p types.IpPermission) bool {
		return aws.ToInt32(p.FromPort) == portKubelet &&
			aws.ToString(p.IpProtocol) == "tcp" &&
			hasSGRef(p.UserIdGroupPairs, cache.WorkerSecurityGroupid)
	})
}

// TestWorkerSecurityGroupDefaultNodePortSources pins the NodePort sources a
// cluster gets when the spec lists none: TCP and UDP 30000-32767 accept the VPC
// CIDR and nothing else.
func TestWorkerSecurityGroupDefaultNodePortSources(t *testing.T) {
	f := awsfake.New()
	p := newTestProvider(f.EC2)
	workerPerms, _ := createWorkerSGRequests(t, f, p)

	for _, proto := range []string{"tcp", "udp"} {
		perms := nodePortPermissions(workerPerms, proto)
		if len(perms) != 1 {
			t.Fatalf("%s NodePort permissions: got %d, want 1", proto, len(perms))
		}
		if got, want := ipRangeCIDRs(perms[0].IpRanges), []string{"10.0.0.0/16"}; !slices.Equal(got, want) {
			t.Errorf("%s NodePort sources: got %v, want %v", proto, got, want)
		}
	}
}

// TestWorkerSecurityGroupNodePortAllowedCIDRs covers
// spec.cluster.workers.nodePortAllowedCidrs: the NodePort rules accept the VPC
// CIDR plus exactly the listed sources, and no list changes the worker's other
// rules or the control-plane cross-references.
func TestWorkerSecurityGroupNodePortAllowedCIDRs(t *testing.T) {
	baseFake := awsfake.New()
	baseWorker, baseCPCross := createWorkerSGRequests(t, baseFake, newTestProvider(baseFake.EC2))
	baseOther := nonNodePortPermissions(baseWorker)
	// SSH, kubelet, Calico VXLAN, BGP and Typha, and ICMP.
	if len(baseOther) != 6 {
		t.Fatalf("default worker rules other than NodePort: got %d, want 6", len(baseOther))
	}

	tests := []struct {
		name  string
		cidrs []string
		want  []string
	}{
		{
			name:  "unset keeps NodePorts inside the VPC",
			cidrs: nil,
			want:  []string{"10.0.0.0/16"},
		},
		{
			name:  "empty list keeps NodePorts inside the VPC",
			cidrs: []string{},
			want:  []string{"10.0.0.0/16"},
		},
		{
			name:  "listed CIDRs are added to the VPC CIDR",
			cidrs: []string{"203.0.113.0/24", "198.51.100.7/32"},
			want:  []string{"10.0.0.0/16", "198.51.100.7/32", "203.0.113.0/24"},
		},
		{
			name:  "0.0.0.0/0 opens NodePorts to any address",
			cidrs: []string{"0.0.0.0/0"},
			want:  []string{"0.0.0.0/0", "10.0.0.0/16"},
		},
		{
			name:  "a listed VPC CIDR is not repeated",
			cidrs: []string{"10.0.0.0/16", "198.51.100.0/24"},
			want:  []string{"10.0.0.0/16", "198.51.100.0/24"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := awsfake.New()
			p := newTestProvider(f.EC2)
			p.Spec.Cluster = &v1alpha1.ClusterSpec{
				Workers: &v1alpha1.WorkerPoolSpec{Count: 2, NodePortAllowedCIDRs: tt.cidrs},
			}
			worker, cpCross := createWorkerSGRequests(t, f, p)

			for _, proto := range []string{"tcp", "udp"} {
				perms := nodePortPermissions(worker, proto)
				if len(perms) != 1 {
					t.Fatalf("%s NodePort permissions: got %d, want 1", proto, len(perms))
				}
				if got := ipRangeCIDRs(perms[0].IpRanges); !slices.Equal(got, tt.want) {
					t.Errorf("%s NodePort sources: got %v, want %v", proto, got, tt.want)
				}
				if len(perms[0].UserIdGroupPairs) != 0 || len(perms[0].Ipv6Ranges) != 0 {
					t.Errorf("%s NodePort rule has extra sources: groups %v, IPv6 %v",
						proto, perms[0].UserIdGroupPairs, perms[0].Ipv6Ranges)
				}
			}
			if got := nonNodePortPermissions(worker); !reflect.DeepEqual(got, baseOther) {
				t.Errorf("worker rules other than NodePort changed:\n got %+v\nwant %+v", got, baseOther)
			}
			if !reflect.DeepEqual(cpCross, baseCPCross) {
				t.Errorf("control-plane cross-references changed:\n got %+v\nwant %+v", cpCross, baseCPCross)
			}
		})
	}
}

// TestWorkerSecurityGroupLongestNodePortListFitsQuota ties the limit on
// nodePortAllowedCidrs to the rules the worker group really gets: the longest
// list that validation accepts must stay within the default AWS quota of 60
// inbound rules per security group. AWS counts every CIDR and every group
// reference of a permission as one rule.
func TestWorkerSecurityGroupLongestNodePortListFitsQuota(t *testing.T) {
	const defaultRuleQuota = 60

	workers := &v1alpha1.WorkerPoolSpec{Count: 1}
	for i := range defaultRuleQuota {
		longer := &v1alpha1.WorkerPoolSpec{
			Count:                1,
			NodePortAllowedCIDRs: append(slices.Clone(workers.NodePortAllowedCIDRs), fmt.Sprintf("198.51.100.%d/32", i)),
		}
		if longer.ValidateNodePortAllowedCIDRs() != nil {
			break
		}
		workers = longer
	}
	if len(workers.NodePortAllowedCIDRs) == 0 {
		t.Fatal("validation accepts no CIDR at all")
	}

	f := awsfake.New()
	p := newTestProvider(f.EC2)
	p.Spec.Cluster = &v1alpha1.ClusterSpec{Workers: workers}
	perms, _ := createWorkerSGRequests(t, f, p)

	rules := 0
	for _, perm := range perms {
		rules += len(perm.IpRanges) + len(perm.UserIdGroupPairs)
	}
	if rules > defaultRuleQuota {
		t.Errorf("%d CIDRs give the worker group %d inbound rules, want at most %d",
			len(workers.NodePortAllowedCIDRs), rules, defaultRuleQuota)
	}
}

// TestWorkerSecurityGroupRejectsInvalidNodePortCIDRs checks that an invalid
// nodePortAllowedCidrs list stops createWorkerSecurityGroup before it sends any
// EC2 request, so no group is created and no rule is authorized.
func TestWorkerSecurityGroupRejectsInvalidNodePortCIDRs(t *testing.T) {
	f := awsfake.New()
	p := newTestProvider(f.EC2)
	p.Spec.Cluster = &v1alpha1.ClusterSpec{
		Workers: &v1alpha1.WorkerPoolSpec{Count: 1, NodePortAllowedCIDRs: []string{"203.0.113.0/33"}},
	}
	cache := &ClusterCache{}
	cache.Vpcid = "vpc-test"
	cache.CPSecurityGroupid = "sg-cp-existing"

	err := p.createWorkerSecurityGroup(cache)

	want := `spec.cluster.workers.nodePortAllowedCidrs[0] "203.0.113.0/33" is not a valid CIDR`
	if err == nil || err.Error() != want {
		t.Fatalf("createWorkerSecurityGroup() error = %v, want %q", err, want)
	}
	if n := f.Store.CallCount(); n != 0 {
		t.Errorf("createWorkerSecurityGroup made %d requests, want none", n)
	}
	if cache.WorkerSecurityGroupid != "" {
		t.Errorf("WorkerSecurityGroupid = %q, want empty", cache.WorkerSecurityGroupid)
	}
}

// TestCreate_RefusesInvalidNodePortCIDRs covers callers that skip
// Environment.Validate: Create, and CreateCluster, which is exported, must
// refuse an invalid nodePortAllowedCidrs list before any request and before
// they write the cache file, so the refusal leaves nothing to roll back.
func TestCreate_RefusesInvalidNodePortCIDRs(t *testing.T) {
	tooLong := make([]string, 0, 25)
	for i := range 25 {
		tooLong = append(tooLong, fmt.Sprintf("198.51.100.%d/32", i))
	}
	lists := []struct {
		name    string
		cidrs   []string
		wantErr string
	}{
		{
			name:    "malformed CIDR",
			cidrs:   []string{"203.0.113.0/24", "office"},
			wantErr: `spec.cluster.workers.nodePortAllowedCidrs[1] "office" is not a valid CIDR`,
		},
		{
			name:  "list too long",
			cidrs: tooLong,
			wantErr: "spec.cluster.workers.nodePortAllowedCidrs lists 25 CIDRs; at most 24 fit in the" +
				" default AWS quota of 60 inbound rules per security group",
		},
	}
	creates := []struct {
		name   string
		create func(*Provider) error
	}{
		{"Create", (*Provider).Create},
		{"CreateCluster", (*Provider).CreateCluster},
	}

	for _, c := range creates {
		for _, l := range lists {
			t.Run(c.name+"/"+l.name, func(t *testing.T) {
				f := awsfake.New()
				cacheFile := filepath.Join(t.TempDir(), "cache.yaml")
				env := haClusterEnv("nodeport-refused")
				env.Spec.Cluster.Workers.NodePortAllowedCIDRs = l.cidrs

				err := c.create(newDeleteTestProvider(t, f, env, cacheFile))

				if err == nil || err.Error() != l.wantErr {
					t.Errorf("create error = %v, want %q", err, l.wantErr)
				}
				if n := f.Store.CallCount(); n != 0 {
					t.Errorf("create made %d requests, want none", n)
				}
				if _, err := os.Stat(cacheFile); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("cache file stat error = %v, want it absent", err)
				}
			})
		}
	}
}

// nonNodePortPermissions returns the permissions that do not cover the
// Kubernetes NodePort range.
func nonNodePortPermissions(perms []types.IpPermission) []types.IpPermission {
	var out []types.IpPermission
	for _, p := range perms {
		if aws.ToInt32(p.FromPort) != 30000 || aws.ToInt32(p.ToPort) != 32767 {
			out = append(out, p)
		}
	}
	return out
}

// createWorkerSGRequests runs createWorkerSecurityGroup against f and returns
// the IpPermissions of its two ingress requests: the worker group's own rules
// and the cross-references added to the control-plane group.
func createWorkerSGRequests(t *testing.T, f *awsfake.Fake, p *Provider) (worker, cpCross []types.IpPermission) {
	t.Helper()
	p.callerCIDR = func() (string, error) { return testCallerCIDR, nil }
	cache := &ClusterCache{}
	cache.Vpcid = "vpc-test"
	cache.CPSecurityGroupid = "sg-cp-existing"
	cache.SecurityGroupid = "sg-cp-existing"
	if err := p.createWorkerSecurityGroup(cache); err != nil {
		t.Fatalf("createWorkerSecurityGroup() error = %v", err)
	}
	calls := f.Store.Inputs("AuthorizeSecurityGroupIngress")
	if len(calls) != 2 {
		t.Fatalf("expected 2 AuthorizeSecurityGroupIngress calls, got %d", len(calls))
	}
	return calls[0].(*ec2.AuthorizeSecurityGroupIngressInput).IpPermissions,
		calls[1].(*ec2.AuthorizeSecurityGroupIngressInput).IpPermissions
}

// nodePortPermissions returns the permissions for proto that cover exactly the
// Kubernetes NodePort range.
func nodePortPermissions(perms []types.IpPermission, proto string) []types.IpPermission {
	var out []types.IpPermission
	for _, p := range perms {
		if aws.ToString(p.IpProtocol) == proto &&
			aws.ToInt32(p.FromPort) == 30000 && aws.ToInt32(p.ToPort) == 32767 {
			out = append(out, p)
		}
	}
	return out
}

// ipRangeCIDRs returns the CIDRs of ranges, sorted.
func ipRangeCIDRs(ranges []types.IpRange) []string {
	out := make([]string, 0, len(ranges))
	for _, r := range ranges {
		out = append(out, aws.ToString(r.CidrIp))
	}
	slices.Sort(out)
	return out
}

// TestWorkerSGRequiresCPSG verifies that creating worker SG fails without CP SG
func TestWorkerSGRequiresCPSG(t *testing.T) {
	f := awsfake.New()
	p := newTestProvider(f.EC2)
	cache := &ClusterCache{}
	cache.Vpcid = "vpc-test"
	// CPSecurityGroupid is intentionally empty

	err := p.createWorkerSecurityGroup(cache)
	if err == nil {
		t.Fatal("expected error when CP SG not set, got nil")
	}
}

// TestInstancesUseRoleSpecificSGs verifies that launchInstances picks the right SG per role
func TestInstancesUseRoleSpecificSGs(t *testing.T) {
	// Test the SG selection logic that launchInstances uses:
	// CP nodes get CPSecurityGroupid, Worker nodes get WorkerSecurityGroupid,
	// and if neither is set, SecurityGroupid is the fallback.
	cache := &ClusterCache{}
	cache.SecurityGroupid = "sg-fallback"
	cache.CPSecurityGroupid = "sg-cp-123"
	cache.WorkerSecurityGroupid = "sg-worker-456"

	selectSG := func(cache *ClusterCache, role NodeRole) string {
		sgID := cache.SecurityGroupid
		if role == NodeRoleControlPlane && cache.CPSecurityGroupid != "" {
			sgID = cache.CPSecurityGroupid
		} else if role == NodeRoleWorker && cache.WorkerSecurityGroupid != "" {
			sgID = cache.WorkerSecurityGroupid
		}
		return sgID
	}

	if got := selectSG(cache, NodeRoleControlPlane); got != "sg-cp-123" {
		t.Errorf("CP SG: got %q, want %q", got, "sg-cp-123")
	}
	if got := selectSG(cache, NodeRoleWorker); got != "sg-worker-456" {
		t.Errorf("Worker SG: got %q, want %q", got, "sg-worker-456")
	}

	// Fallback: empty role-specific SGs use the shared SG
	cacheNoRoles := &ClusterCache{}
	cacheNoRoles.SecurityGroupid = "sg-shared"
	if got := selectSG(cacheNoRoles, NodeRoleControlPlane); got != "sg-shared" {
		t.Errorf("CP fallback SG: got %q, want %q", got, "sg-shared")
	}
	if got := selectSG(cacheNoRoles, NodeRoleWorker); got != "sg-shared" {
		t.Errorf("Worker fallback SG: got %q, want %q", got, "sg-shared")
	}
}

// Helper: check if a list of permissions contains a rule matching the predicate
func assertHasRule(t *testing.T, perms []types.IpPermission, desc string, match func(types.IpPermission) bool) {
	t.Helper()
	for _, p := range perms {
		if match(p) {
			return
		}
	}
	t.Errorf("missing expected rule: %s", desc)
}

// Helper: check that no rule matches the predicate
func assertNoRule(t *testing.T, perms []types.IpPermission, desc string, match func(types.IpPermission) bool) {
	t.Helper()
	for _, p := range perms {
		if match(p) {
			t.Errorf("unexpected rule found: %s", desc)
			return
		}
	}
}

// Helper: check if UserIdGroupPairs contains a specific SG ID
func hasSGRef(pairs []types.UserIdGroupPair, sgID string) bool {
	for _, p := range pairs {
		if aws.ToString(p.GroupId) == sgID {
			return true
		}
	}
	return false
}

// Helper: check if IpRanges contains a specific CIDR
func hasCIDR(ranges []types.IpRange, cidr string) bool {
	for _, r := range ranges {
		if aws.ToString(r.CidrIp) == cidr {
			return true
		}
	}
	return false
}
