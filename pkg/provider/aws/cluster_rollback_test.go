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
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	meta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
)

// rollbackEnvName is the environment the rollback tests create. One of the
// control environments has the same name.
const rollbackEnvName = "ha-rollback"

// createdResource is one resource a create call returned. kind is "vpc",
// "subnet", "public-subnet", "igw", "route-table", "cp-sg", "worker-sg",
// "load-balancer", "target-group", "listener", "control-plane" or "worker".
type createdResource struct {
	kind string
	id   string
}

// createWatch observes one create through watchedEC2 and watchedELBv2: it
// notes the resource each create call returned and runs the test's hooks.
type createWatch struct {
	mu      sync.Mutex
	created []createdResource
	// before, when set, runs before each create call and before
	// RegisterTargets. role is the node role a RunInstances call launches,
	// "" for other calls. It can run on several goroutines at once.
	before func(method, role string)
	// after, when set, runs after each successful create call.
	after func(r createdResource)
	// describe, when set, runs before each DescribeInstances call with the
	// instance IDs it asks for. It can run on several goroutines at once.
	describe func(ids []string)
}

func (w *createWatch) call(method, role string) {
	if w.before != nil {
		w.before(method, role)
	}
}

func (w *createWatch) note(kind, id string) {
	r := createdResource{kind: kind, id: id}
	w.mu.Lock()
	w.created = append(w.created, r)
	w.mu.Unlock()
	if w.after != nil {
		w.after(r)
	}
}

// resources returns the noted resources in the order the calls returned.
func (w *createWatch) resources() []createdResource {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.created)
}

// ids returns the sorted IDs of the noted resources of the given kinds.
func (w *createWatch) ids(kinds ...string) []string {
	var ids []string
	for _, r := range w.resources() {
		if slices.Contains(kinds, r.kind) {
			ids = append(ids, r.id)
		}
	}
	sort.Strings(ids)
	return ids
}

// id returns the ID of the noted resource of kind, or "" when there is none.
func (w *createWatch) id(kind string) string {
	if ids := w.ids(kind); len(ids) > 0 {
		return ids[0]
	}
	return ""
}

// specTags flattens tag specifications.
func specTags(specs []types.TagSpecification) []types.Tag {
	var tags []types.Tag
	for _, spec := range specs {
		tags = append(tags, spec.Tags...)
	}
	return tags
}

// watchedEC2 reports the fake's EC2 create calls to a createWatch.
type watchedEC2 struct {
	*awsfake.FakeEC2
	w *createWatch
}

func (c *watchedEC2) CreateVpc(ctx context.Context, in *ec2.CreateVpcInput, opts ...func(*ec2.Options)) (*ec2.CreateVpcOutput, error) {
	c.w.call("CreateVpc", "")
	out, err := c.FakeEC2.CreateVpc(ctx, in, opts...)
	if err == nil {
		c.w.note("vpc", aws.ToString(out.Vpc.VpcId))
	}
	return out, err
}

func (c *watchedEC2) CreateSubnet(ctx context.Context, in *ec2.CreateSubnetInput, opts ...func(*ec2.Options)) (*ec2.CreateSubnetOutput, error) {
	c.w.call("CreateSubnet", "")
	out, err := c.FakeEC2.CreateSubnet(ctx, in, opts...)
	if err == nil {
		kind := "subnet"
		if name, _ := nameTagValue(specTags(in.TagSpecifications)); strings.HasSuffix(name, "-public") {
			kind = "public-subnet"
		}
		c.w.note(kind, aws.ToString(out.Subnet.SubnetId))
	}
	return out, err
}

func (c *watchedEC2) CreateInternetGateway(ctx context.Context, in *ec2.CreateInternetGatewayInput, opts ...func(*ec2.Options)) (*ec2.CreateInternetGatewayOutput, error) {
	c.w.call("CreateInternetGateway", "")
	out, err := c.FakeEC2.CreateInternetGateway(ctx, in, opts...)
	if err == nil {
		c.w.note("igw", aws.ToString(out.InternetGateway.InternetGatewayId))
	}
	return out, err
}

func (c *watchedEC2) CreateRouteTable(ctx context.Context, in *ec2.CreateRouteTableInput, opts ...func(*ec2.Options)) (*ec2.CreateRouteTableOutput, error) {
	c.w.call("CreateRouteTable", "")
	out, err := c.FakeEC2.CreateRouteTable(ctx, in, opts...)
	if err == nil {
		c.w.note("route-table", aws.ToString(out.RouteTable.RouteTableId))
	}
	return out, err
}

func (c *watchedEC2) CreateSecurityGroup(ctx context.Context, in *ec2.CreateSecurityGroupInput, opts ...func(*ec2.Options)) (*ec2.CreateSecurityGroupOutput, error) {
	c.w.call("CreateSecurityGroup", "")
	out, err := c.FakeEC2.CreateSecurityGroup(ctx, in, opts...)
	if err == nil {
		kind := "cp-sg"
		if strings.HasSuffix(aws.ToString(in.GroupName), "-worker") {
			kind = "worker-sg"
		}
		c.w.note(kind, aws.ToString(out.GroupId))
	}
	return out, err
}

func (c *watchedEC2) RunInstances(ctx context.Context, in *ec2.RunInstancesInput, opts ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
	role := ""
	for _, tag := range specTags(in.TagSpecifications) {
		if aws.ToString(tag.Key) == "Role" {
			role = aws.ToString(tag.Value)
		}
	}
	c.w.call("RunInstances", role)
	out, err := c.FakeEC2.RunInstances(ctx, in, opts...)
	if err == nil {
		for _, inst := range out.Instances {
			c.w.note(role, aws.ToString(inst.InstanceId))
		}
	}
	return out, err
}

func (c *watchedEC2) DescribeInstances(ctx context.Context, in *ec2.DescribeInstancesInput, opts ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	if c.w.describe != nil {
		c.w.describe(in.InstanceIds)
	}
	return c.FakeEC2.DescribeInstances(ctx, in, opts...)
}

// watchedELBv2 reports the fake's ELBv2 create calls to a createWatch.
type watchedELBv2 struct {
	*awsfake.FakeELBv2
	w *createWatch
}

func (c *watchedELBv2) CreateLoadBalancer(ctx context.Context, in *elasticloadbalancingv2.CreateLoadBalancerInput, opts ...func(*elasticloadbalancingv2.Options)) (*elasticloadbalancingv2.CreateLoadBalancerOutput, error) {
	c.w.call("CreateLoadBalancer", "")
	out, err := c.FakeELBv2.CreateLoadBalancer(ctx, in, opts...)
	if err == nil {
		c.w.note("load-balancer", aws.ToString(out.LoadBalancers[0].LoadBalancerArn))
	}
	return out, err
}

func (c *watchedELBv2) CreateTargetGroup(ctx context.Context, in *elasticloadbalancingv2.CreateTargetGroupInput, opts ...func(*elasticloadbalancingv2.Options)) (*elasticloadbalancingv2.CreateTargetGroupOutput, error) {
	c.w.call("CreateTargetGroup", "")
	out, err := c.FakeELBv2.CreateTargetGroup(ctx, in, opts...)
	if err == nil {
		c.w.note("target-group", aws.ToString(out.TargetGroups[0].TargetGroupArn))
	}
	return out, err
}

func (c *watchedELBv2) CreateListener(ctx context.Context, in *elasticloadbalancingv2.CreateListenerInput, opts ...func(*elasticloadbalancingv2.Options)) (*elasticloadbalancingv2.CreateListenerOutput, error) {
	c.w.call("CreateListener", "")
	out, err := c.FakeELBv2.CreateListener(ctx, in, opts...)
	if err == nil {
		c.w.note("listener", aws.ToString(out.Listeners[0].ListenerArn))
	}
	return out, err
}

func (c *watchedELBv2) RegisterTargets(ctx context.Context, in *elasticloadbalancingv2.RegisterTargetsInput, opts ...func(*elasticloadbalancingv2.Options)) (*elasticloadbalancingv2.RegisterTargetsOutput, error) {
	c.w.call("RegisterTargets", "")
	return c.FakeELBv2.RegisterTargets(ctx, in, opts...)
}

// newWatchedProvider builds a provider for env over the fake whose EC2 and
// ELBv2 clients report to a new createWatch.
func newWatchedProvider(t *testing.T, f *awsfake.Fake, env v1alpha1.Environment, cacheFile string) (*Provider, *createWatch) {
	t.Helper()
	w := &createWatch{}
	p := newDeleteTestProvider(t, f, env, cacheFile)
	p.ec2 = &watchedEC2{FakeEC2: f.EC2, w: w}
	p.elbv2 = &watchedELBv2{FakeELBv2: f.ELBv2, w: w}
	return p, w
}

// rollbackControls creates in f the resources a rollback must leave alone:
// a complete HA cluster of another environment, and a complete HA cluster
// named rollbackEnvName, as an earlier create under that name leaves behind.
// It returns the resources they hold.
func rollbackControls(t *testing.T, f *awsfake.Fake) []string {
	t.Helper()
	createEnv(t, f, haClusterEnv("ha-rollback-other"))
	createEnv(t, f, haClusterEnv(rollbackEnvName))
	return liveResources(f)
}

// rollbackStep is the request that removes one part of an HA cluster.
type rollbackStep struct {
	part    string
	request func(w *createWatch) string
}

// haRollbackSteps lists the request that removes each part of an HA
// cluster, in the order a rollback or a delete makes them: the load balancer
// before the instances it forwards to, the instances before their security
// groups and subnets, the VPC last. The Internet Gateway is detached before
// its delete even when its attach failed.
var haRollbackSteps = []rollbackStep{
	{"listener", func(w *createWatch) string { return "DeleteListener " + w.id("listener") }},
	{"targets", func(w *createWatch) string {
		return "DeregisterTargets " + w.id("target-group") + " " + strings.Join(w.ids("control-plane"), ",")
	}},
	{"target-group", func(w *createWatch) string { return "DeleteTargetGroup " + w.id("target-group") }},
	{"load-balancer", func(w *createWatch) string { return "DeleteLoadBalancer " + w.id("load-balancer") }},
	{"instances", func(w *createWatch) string {
		return "TerminateInstances " + strings.Join(w.ids("control-plane", "worker"), ",")
	}},
	{"cp-rules", func(w *createWatch) string { return "RevokeSecurityGroupIngress " + w.id("cp-sg") }},
	{"worker-rules", func(w *createWatch) string { return "RevokeSecurityGroupIngress " + w.id("worker-sg") }},
	{"worker-sg", func(w *createWatch) string { return "DeleteSecurityGroup " + w.id("worker-sg") }},
	{"cp-sg", func(w *createWatch) string { return "DeleteSecurityGroup " + w.id("cp-sg") }},
	{"public-subnet", func(w *createWatch) string { return "DeleteSubnet " + w.id("public-subnet") }},
	{"route-table", func(w *createWatch) string { return "DeleteRouteTable " + w.id("route-table") }},
	{"subnet", func(w *createWatch) string { return "DeleteSubnet " + w.id("subnet") }},
	{"igw-detach", func(w *createWatch) string { return "DetachInternetGateway " + w.id("igw") + " " + w.id("vpc") }},
	{"igw", func(w *createWatch) string { return "DeleteInternetGateway " + w.id("igw") }},
	{"vpc", func(w *createWatch) string { return "DeleteVpc " + w.id("vpc") }},
}

// rollbackRequests returns the requests that remove parts, in rollback order.
func rollbackRequests(t *testing.T, w *createWatch, parts ...string) []string {
	t.Helper()
	var out []string
	for _, step := range haRollbackSteps {
		if slices.Contains(parts, step.part) {
			out = append(out, step.request(w))
		}
	}
	for _, part := range parts {
		if !slices.ContainsFunc(haRollbackSteps, func(s rollbackStep) bool { return s.part == part }) {
			t.Fatalf("unknown cluster part %q", part)
		}
	}
	return out
}

// createdParts names the parts of an HA cluster the create since mark made:
// the resources w noted, and the security group rules and load balancer
// targets the fake recorded calls for. These are the parts a rollback must
// remove.
func createdParts(f *awsfake.Fake, mark int, w *createWatch) []string {
	calls := map[string]int{}
	for _, method := range f.Store.CallLog()[mark:] {
		calls[method]++
	}
	has := func(kind string) bool { return w.id(kind) != "" }
	bothGroups := has("cp-sg") && has("worker-sg")
	var parts []string
	for _, p := range []struct {
		made bool
		part string
	}{
		{has("listener"), "listener"},
		{calls["RegisterTargets"] > 0, "targets"},
		{has("target-group"), "target-group"},
		{has("load-balancer"), "load-balancer"},
		{has("control-plane") || has("worker"), "instances"},
		// The first ingress call adds the control-plane rules, the second the
		// worker rules; the rules are revoked only when both groups exist.
		{bothGroups && calls["AuthorizeSecurityGroupIngress"] >= 1, "cp-rules"},
		{bothGroups && calls["AuthorizeSecurityGroupIngress"] >= 2, "worker-rules"},
		{has("worker-sg"), "worker-sg"},
		{has("cp-sg"), "cp-sg"},
		{has("public-subnet"), "public-subnet"},
		{has("route-table"), "route-table"},
		{has("subnet"), "subnet"},
		{has("igw") && has("vpc"), "igw-detach"},
		{has("igw"), "igw"},
		{has("vpc"), "vpc"},
	} {
		if p.made {
			parts = append(parts, p.part)
		}
	}
	return parts
}

// haNetwork are the network parts of an HA cluster; haGroups adds its
// security groups and their rules.
var (
	haNetwork = []string{"public-subnet", "route-table", "subnet", "igw-detach", "igw", "vpc"}
	haGroups  = append([]string{"cp-rules", "worker-rules", "worker-sg", "cp-sg"}, haNetwork...)
)

// with returns parts followed by more.
func with(more []string, parts ...string) []string {
	return append(parts, more...)
}

// TestCreateCluster_RollsBackAfterAFailedCall injects an error into each
// call an HA create makes after it created something. The create must
// return the error, remove exactly what it created, in reverse dependency
// order, record in a Degraded condition that it did, and leave another
// environment and an earlier environment with the same name untouched. The target group row is the reported case: the create
// left the VPC, both subnets, the Internet Gateway, the route table, both
// security groups and the load balancer. HA creates no NAT Gateway or
// Elastic IP.
func TestCreateCluster_RollsBackAfterAFailedCall(t *testing.T) {
	loadBalancer := with(haGroups, "listener", "target-group", "load-balancer")
	tests := []struct {
		name string
		// method is the call that fails after pass calls to it succeeded.
		method string
		pass   int
		// parts are what the create made before the failure.
		parts []string
	}{
		{"VPC", "CreateVpc", 0, nil},
		{"VPC attribute", "ModifyVpcAttribute", 0, []string{"vpc"}},
		{"private subnet", "CreateSubnet", 0, []string{"vpc"}},
		{"Internet Gateway", "CreateInternetGateway", 0, []string{"subnet", "vpc"}},
		{"Internet Gateway attachment", "AttachInternetGateway", 0, []string{"subnet", "igw-detach", "igw", "vpc"}},
		{"public subnet", "CreateSubnet", 1, []string{"subnet", "igw-detach", "igw", "vpc"}},
		{"public route table", "CreateRouteTable", 0, []string{"public-subnet", "subnet", "igw-detach", "igw", "vpc"}},
		{"route table association", "AssociateRouteTable", 0, haNetwork},
		{"route to the Internet Gateway", "CreateRoute", 0, haNetwork},
		{"control-plane security group", "CreateSecurityGroup", 0, haNetwork},
		{"control-plane rules", "AuthorizeSecurityGroupIngress", 0, with(haNetwork, "cp-sg")},
		{"worker security group", "CreateSecurityGroup", 1, with(haNetwork, "cp-sg")},
		{"worker rules", "AuthorizeSecurityGroupIngress", 1, with(haNetwork, "cp-rules", "worker-sg", "cp-sg")},
		{"control-plane rules for workers", "AuthorizeSecurityGroupIngress", 2, haGroups},
		{"load balancer", "CreateLoadBalancer", 0, haGroups},
		{"target group", "CreateTargetGroup", 0, with(haGroups, "load-balancer")},
		{"listener", "CreateListener", 0, with(haGroups, "target-group", "load-balancer")},
		{"one of three control-plane instances", "RunInstances", 0, with(loadBalancer, "instances")},
		{"wait for a control-plane instance", "DescribeInstances", 0, with(loadBalancer, "instances")},
		{"target registration", "RegisterTargets", 0, with(loadBalancer, "instances")},
		{"worker instance", "RunInstances", 3, with(loadBalancer, "targets", "instances")},
		{"source/destination check", "ModifyNetworkInterfaceAttribute", 0, with(loadBalancer, "targets", "instances")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := awsfake.New()
			f.Store.StrictDependencies()
			f.Store.StrictLoadBalancers()
			controls := rollbackControls(t, f)
			for range tt.pass {
				f.Store.FailNext(tt.method, nil)
			}
			injected := fmt.Errorf("injected: %s refused", tt.method)
			f.Store.FailNext(tt.method, injected)

			cacheFile := filepath.Join(t.TempDir(), "cache.yaml")
			p, w := newWatchedProvider(t, f, haClusterEnv(rollbackEnvName), cacheFile)
			mark := f.Store.CallCount()
			err := p.Create()
			if !errors.Is(err, injected) {
				t.Fatalf("Create error = %v, want it to wrap %q", err, injected)
			}

			assertRequests(t, requestsSince(f, mark), rollbackRequests(t, w, tt.parts...))
			assertLive(t, f, controls, "after the rollback")
			degraded := meta.FindStatusCondition(readCache(t, cacheFile).Status.Conditions, v1alpha1.ConditionDegraded)
			want := err.Error() + "; the resources the create made are deleted"
			if degraded == nil || degraded.Status != metav1.ConditionTrue || degraded.Message != want {
				t.Errorf("Degraded condition = %+v, want True with %q", degraded, want)
			}
		})
	}
}

// TestCreateCluster_RollsBackAfterAFailedCacheWrite fails each cache file
// write of an HA create in turn, the last one included. The create must
// return the write error and remove everything it created.
func TestCreateCluster_RollsBackAfterAFailedCacheWrite(t *testing.T) {
	var writes atomic.Int32
	{
		f := awsfake.New()
		p := newDeleteTestProvider(t, f, haClusterEnv(rollbackEnvName), filepath.Join(t.TempDir(), "cache.yaml"))
		p.writeCache = func(env *v1alpha1.Environment, path string) error {
			writes.Add(1)
			return update(env, path)
		}
		if err := p.Create(); err != nil {
			t.Fatalf("Create: %v", err)
		}
	}
	total := int(writes.Load())
	if total < 2 {
		t.Fatalf("a successful create wrote the cache file %d times, want at least 2", total)
	}

	for k := 1; k <= total; k++ {
		t.Run(fmt.Sprintf("write %d of %d", k, total), func(t *testing.T) {
			f := awsfake.New()
			f.Store.StrictDependencies()
			f.Store.StrictLoadBalancers()
			controls := rollbackControls(t, f)

			p, w := newWatchedProvider(t, f, haClusterEnv(rollbackEnvName), filepath.Join(t.TempDir(), "cache.yaml"))
			injected := errors.New("injected: cache file write refused")
			var n atomic.Int32
			p.writeCache = func(env *v1alpha1.Environment, path string) error {
				if int(n.Add(1)) == k {
					return injected
				}
				return update(env, path)
			}
			mark := f.Store.CallCount()
			err := p.Create()
			if !errors.Is(err, injected) {
				t.Fatalf("Create error = %v, want it to wrap %q", err, injected)
			}

			assertRequests(t, requestsSince(f, mark), rollbackRequests(t, w, createdParts(f, mark, w)...))
			assertLive(t, f, controls, "after the rollback")
		})
	}
}

// recordedIDs returns the IDs a cache file records: its property values,
// the instance IDs of its nodes, and the ARN of the load balancer whose DNS
// name it records. It reports a cache file it cannot read with t.Errorf, so
// it can run on any goroutine.
func recordedIDs(t *testing.T, f *awsfake.Fake, cacheFile string) []string {
	env, err := jyaml.UnmarshalFromFile[v1alpha1.Environment](cacheFile)
	if err != nil {
		t.Errorf("read cache %s: %v", cacheFile, err)
		return nil
	}
	var ids []string
	for _, prop := range env.Status.Properties {
		if prop.Value != "" {
			ids = append(ids, prop.Value)
		}
	}
	cluster := env.Status.Cluster
	if cluster == nil {
		return ids
	}
	for _, node := range cluster.Nodes {
		ids = append(ids, node.InstanceID)
	}
	if cluster.LoadBalancerDNS != "" {
		out, err := f.ELBv2.DescribeLoadBalancers(context.Background(), &elasticloadbalancingv2.DescribeLoadBalancersInput{})
		if err != nil {
			t.Errorf("describe load balancers: %v", err)
			return ids
		}
		for _, lb := range out.LoadBalancers {
			if aws.ToString(lb.DNSName) == cluster.LoadBalancerDNS {
				ids = append(ids, aws.ToString(lb.LoadBalancerArn))
			}
		}
	}
	return ids
}

// TestCreateCluster_RecordsEachResourceBeforeTheNextCall: before each create
// call, and before the targets are registered, the cache file must already
// record every resource the create made, so a create that stops at any point
// leaves a cache file that delete can finish from. Instances of one role
// start together, so a launch need not see the others of its role. The
// listener goes with its load balancer.
func TestCreateCluster_RecordsEachResourceBeforeTheNextCall(t *testing.T) {
	f := awsfake.New()
	f.Store.StrictDependencies()
	f.Store.StrictLoadBalancers()
	rollbackControls(t, f)
	cacheFile := filepath.Join(t.TempDir(), "cache.yaml")
	p, w := newWatchedProvider(t, f, haClusterEnv(rollbackEnvName), cacheFile)

	var checks atomic.Int32
	w.before = func(method, role string) {
		checks.Add(1)
		recorded := recordedIDs(t, f, cacheFile)
		for _, r := range w.resources() {
			if r.kind == role || r.kind == "listener" {
				continue
			}
			if !slices.Contains(recorded, r.id) {
				t.Errorf("before %s, the cache file does not record %s %s", method, r.kind, r.id)
			}
		}
	}

	mark := f.Store.CallCount()
	if err := p.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if n := checks.Load(); n < 10 {
		t.Fatalf("checked the cache file before %d calls, want one before each create call", n)
	}

	// A create that succeeds changes nothing, and its cache file records
	// every resource it made.
	assertRequests(t, requestsSince(f, mark), nil)
	recorded := recordedIDs(t, f, cacheFile)
	for _, r := range w.resources() {
		if r.kind != "listener" && !slices.Contains(recorded, r.id) {
			t.Errorf("the cache file does not record %s %s", r.kind, r.id)
		}
	}
	env := readCache(t, cacheFile)
	if !meta.IsStatusConditionTrue(env.Status.Conditions, v1alpha1.ConditionAvailable) {
		t.Errorf("conditions = %+v, want Available", env.Status.Conditions)
	}
	if env.Status.Cluster == nil || env.Status.Cluster.Phase != "Ready" || len(env.Status.Cluster.Nodes) != 4 {
		t.Fatalf("cluster status = %+v, want 4 nodes Ready", env.Status.Cluster)
	}
	// Each node carries the addresses its running instance reports, and the
	// Source/Destination Check is off on the interface of each of them.
	for _, node := range env.Status.Cluster.Nodes {
		inst, ok := f.Store.Instances[node.InstanceID]
		if !ok {
			t.Errorf("node %s records instance %q, which the create did not launch", node.Name, node.InstanceID)
			continue
		}
		public, private := aws.ToString(inst.PublicIpAddress), aws.ToString(inst.PrivateIpAddress)
		if public == "" || private == "" || node.PublicIP != public || node.PrivateIP != private {
			t.Errorf("node %s records addresses %q and %q, want %q and %q", node.Name, node.PublicIP, node.PrivateIP, public, private)
		}
	}
	modified := 0
	for _, method := range f.Store.CallLog()[mark:] {
		if method == "ModifyNetworkInterfaceAttribute" {
			modified++
		}
	}
	if modified != 4 {
		t.Errorf("the create disabled the Source/Destination Check on %d interfaces, want 4", modified)
	}
}

// TestCreateCluster_RecordsEachInstanceBeforeItsWait: an instance can take
// minutes to reach the running state. The cache file must record it before
// the create waits for it, so a create stopped during the wait leaves a
// record that delete can finish from.
func TestCreateCluster_RecordsEachInstanceBeforeItsWait(t *testing.T) {
	f := awsfake.New()
	cacheFile := filepath.Join(t.TempDir(), "cache.yaml")
	p, w := newWatchedProvider(t, f, haClusterEnv(rollbackEnvName), cacheFile)

	var checked sync.Map
	w.describe = func(ids []string) {
		recorded := recordedIDs(t, f, cacheFile)
		for _, id := range ids {
			checked.Store(id, true)
			if !slices.Contains(recorded, id) {
				t.Errorf("before DescribeInstances %s, the cache file does not record it", id)
			}
		}
	}

	if err := p.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}
	for _, id := range w.ids("control-plane", "worker") {
		if _, ok := checked.Load(id); !ok {
			t.Errorf("the create never described instance %s", id)
		}
	}
	if n := len(w.ids("control-plane", "worker")); n != 4 {
		t.Errorf("the create launched %d instances, want 4", n)
	}
}

// TestCreateCluster_KeepsTheRecordWhenTheRollbackFails: when a permission
// error, a dependency or a failed ownership check stops the rollback, the
// create returns both errors, the cache file keeps every resource that may
// remain and a Degraded condition with the error, and a delete from that
// cache file removes the rest. A failed load balancer step does not stop the
// rollback: it goes on to the instances and the network.
func TestCreateCluster_KeepsTheRecordWhenTheRollbackFails(t *testing.T) {
	everything := with(haGroups, "listener", "targets", "target-group", "load-balancer", "instances")
	tests := []struct {
		name string
		// fault is the create call that fails.
		fault string
		// deny is the call the rollback makes that fails denials times with
		// denyErr.
		deny    string
		denials int
		denyErr string
		// failed are the parts the failed rollback tries to remove, extra
		// the repeated requests it makes; retry are the parts the delete
		// removes.
		failed []string
		extra  func(w *createWatch) []string
		retry  []string
	}{
		{
			// The rollback goes on past the load balancer; its subnet stays
			// while the load balancer uses it.
			name:  "load balancer delete denied",
			fault: "CreateTargetGroup", deny: "DeleteLoadBalancer", denials: 1,
			denyErr: "AccessDenied: elasticloadbalancing:DeleteLoadBalancer is not allowed",
			failed:  []string{"load-balancer", "cp-rules", "worker-rules", "worker-sg", "cp-sg", "public-subnet"},
			extra: func(w *createWatch) []string {
				return slices.Repeat([]string{"DeleteSubnet " + w.id("public-subnet")}, maxRetries-1)
			},
			retry: with(haNetwork, "load-balancer"),
		},
		{
			name:  "delete of a target group no listener attached is denied",
			fault: "CreateListener", deny: "DeleteTargetGroup", denials: 1,
			denyErr: "AccessDenied: elasticloadbalancing:DeleteTargetGroup is not allowed",
			failed:  with(haGroups, "target-group", "load-balancer"),
			retry:   []string{"target-group"},
		},
		{
			name:  "a dependency keeps the VPC",
			fault: "ModifyNetworkInterfaceAttribute", deny: "DeleteVpc", denials: maxRetries,
			denyErr: "DependencyViolation: the vpc has dependencies and cannot be deleted",
			failed:  everything,
			extra: func(w *createWatch) []string {
				return slices.Repeat([]string{"DeleteVpc " + w.id("vpc")}, maxRetries-1)
			},
			retry: []string{"vpc"},
		},
		{
			// A denied terminate stops the rollback before the security
			// groups and the network the instances use; the delete
			// terminates the instances from the cache file.
			name:  "instance terminate denied",
			fault: "ModifyNetworkInterfaceAttribute", deny: "TerminateInstances", denials: maxRetries,
			denyErr: "UnauthorizedOperation: ec2:TerminateInstances is not allowed",
			failed:  []string{"listener", "targets", "target-group", "load-balancer", "instances"},
			extra: func(w *createWatch) []string {
				return slices.Repeat([]string{"TerminateInstances " + strings.Join(w.ids("control-plane", "worker"), ",")}, maxRetries-1)
			},
			retry: with(haGroups, "instances"),
		},
		{
			name:  "describe denied during the ownership check",
			fault: "CreateTargetGroup", deny: "DescribeVpcs", denials: 1,
			denyErr: "UnauthorizedOperation: ec2:DescribeVpcs is not allowed",
			failed:  nil,
			retry:   with(haGroups, "load-balancer"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := awsfake.New()
			f.Store.StrictDependencies()
			f.Store.StrictLoadBalancers()
			controls := rollbackControls(t, f)
			injected := fmt.Errorf("injected: %s refused", tt.fault)
			f.Store.FailNext(tt.fault, injected)
			for range tt.denials {
				f.Store.FailNext(tt.deny, errors.New(tt.denyErr))
			}

			cacheFile := filepath.Join(t.TempDir(), "cache.yaml")
			p, w := newWatchedProvider(t, f, haClusterEnv(rollbackEnvName), cacheFile)
			mark := f.Store.CallCount()
			err := p.Create()
			if !errors.Is(err, injected) || !strings.Contains(fmt.Sprint(err), tt.denyErr) {
				t.Fatalf("Create error = %v, want it to wrap %q and report %q", err, injected, tt.denyErr)
			}
			want := rollbackRequests(t, w, tt.failed...)
			if tt.extra != nil {
				want = append(want, tt.extra(w)...)
			}
			assertRequests(t, requestsSince(f, mark), want)

			env := readCache(t, cacheFile)
			degraded := meta.FindStatusCondition(env.Status.Conditions, v1alpha1.ConditionDegraded)
			if degraded == nil || degraded.Status != "True" || !strings.Contains(degraded.Message, tt.denyErr) {
				t.Errorf("Degraded condition = %+v, want True with %q", degraded, tt.denyErr)
			}

			// holodeck delete builds its provider from the cache file.
			retryMark := f.Store.CallCount()
			if err := newDeleteTestProvider(t, f, env, cacheFile).Delete(); err != nil {
				t.Fatalf("Delete after the failed rollback: %v", err)
			}
			assertRequests(t, requestsSince(f, retryMark), rollbackRequests(t, w, tt.retry...))
			assertLive(t, f, controls, "after the delete")
			if env := readCache(t, cacheFile); !meta.IsStatusConditionTrue(env.Status.Conditions, v1alpha1.ConditionTerminated) {
				t.Errorf("conditions after the delete = %+v, want Terminated", env.Status.Conditions)
			}
		})
	}
}

// TestCreateCluster_KeepsTheRegionAndAccountThroughTheRollback: every cache
// file write of a failed HA create, of its rollback and of the delete that
// follows records the region and account the create recorded first, whether
// the rollback deletes everything or a denied delete stops it. Without them
// a delete would take the cache file for one an earlier holodeck wrote.
// Mutation: drop the region from the record the rollback writes -> RED.
func TestCreateCluster_KeepsTheRegionAndAccountThroughTheRollback(t *testing.T) {
	tests := []struct {
		name string
		// deny fails once in the rollback, "" for none.
		deny, denyErr string
	}{
		{name: "the rollback deletes everything"},
		{
			name: "a denied load balancer delete stops the rollback",
			deny: "DeleteLoadBalancer", denyErr: "AccessDenied: elasticloadbalancing:DeleteLoadBalancer is not allowed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AWS_REGION", "")
			f := awsfake.New()
			f.Store.SetAccount(testAccount)
			f.Store.StrictDependencies()
			f.Store.StrictLoadBalancers()
			controls := rollbackControls(t, f)
			injected := errors.New("injected: CreateTargetGroup refused")
			f.Store.FailNext("CreateTargetGroup", injected)
			if tt.deny != "" {
				f.Store.FailNext(tt.deny, errors.New(tt.denyErr))
			}
			// watch makes p record the region and account of each cache
			// file write in writes.
			var writes []string
			watch := func(p *Provider) {
				write := p.writeCache
				if write == nil {
					write = update
				}
				p.writeCache = func(env *v1alpha1.Environment, path string) error {
					writes = append(writes, propertyValue(&env.Status, RegionName)+"/"+propertyValue(&env.Status, AccountID))
					return write(env, path)
				}
			}
			want := "us-west-2/" + testAccount

			cacheFile := filepath.Join(t.TempDir(), "cache.yaml")
			p, _ := newWatchedProvider(t, f, haClusterEnv(rollbackEnvName), cacheFile)
			watch(p)
			if err := p.Create(); !errors.Is(err, injected) {
				t.Fatalf("Create error = %v, want it to wrap %q", err, injected)
			}
			if len(writes) < 2 {
				t.Fatalf("the failed create wrote the cache file %d times, want its records and the rollback's", len(writes))
			}
			for i, got := range writes {
				if got != want {
					t.Errorf("create write %d of %d records region/account %q, want %q", i+1, len(writes), got, want)
				}
			}

			writes = nil
			d := newDeleteTestProvider(t, f, readCache(t, cacheFile), cacheFile)
			watch(d)
			if err := d.Delete(); err != nil {
				t.Fatalf("Delete after the failed create: %v", err)
			}
			if len(writes) == 0 {
				t.Fatalf("the delete never wrote the cache file")
			}
			for i, got := range writes {
				if got != want {
					t.Errorf("delete write %d of %d records region/account %q, want %q", i+1, len(writes), got, want)
				}
			}
			assertLive(t, f, controls, "after the delete")
			env := readCache(t, cacheFile)
			if !meta.IsStatusConditionTrue(env.Status.Conditions, v1alpha1.ConditionTerminated) {
				t.Errorf("conditions after the delete = %+v, want Terminated", env.Status.Conditions)
			}
		})
	}
}

// TestCreateCluster_RollbackLeavesWhatItDidNotCreate: resources another
// party adds to the environment's VPC while the create runs, a security
// group with the environment's Name tag and a target group with its target
// group name, are not the create's, so the rollback leaves them.
func TestCreateCluster_RollbackLeavesWhatItDidNotCreate(t *testing.T) {
	f := awsfake.New()
	f.Store.StrictDependencies()
	f.Store.StrictLoadBalancers()
	controls := rollbackControls(t, f)
	injected := errors.New("injected: CreateListener refused")
	f.Store.FailNext("CreateListener", injected)

	p, w := newWatchedProvider(t, f, haClusterEnv(rollbackEnvName), filepath.Join(t.TempDir(), "cache.yaml"))
	var unknown []string
	w.after = func(r createdResource) {
		if r.kind != "public-subnet" {
			return
		}
		ctx := context.Background()
		vpcID := w.id("vpc")
		sg, err := f.EC2.CreateSecurityGroup(ctx, &ec2.CreateSecurityGroupInput{
			GroupName:         aws.String("added-by-another-party"),
			VpcId:             aws.String(vpcID),
			TagSpecifications: nameTag(types.ResourceTypeSecurityGroup, rollbackEnvName),
		})
		if err != nil {
			t.Errorf("CreateSecurityGroup: %v", err)
			return
		}
		tg, err := f.ELBv2.CreateTargetGroup(ctx, &elasticloadbalancingv2.CreateTargetGroupInput{
			Name:  aws.String(targetGroupName(rollbackEnvName)),
			VpcId: aws.String(vpcID),
		})
		if err != nil {
			t.Errorf("CreateTargetGroup: %v", err)
			return
		}
		unknown = append(unknown,
			"security-group "+aws.ToString(sg.GroupId),
			"target-group "+aws.ToString(tg.TargetGroups[0].TargetGroupArn))
	}

	mark := f.Store.CallCount()
	if err := p.Create(); !errors.Is(err, injected) {
		t.Fatalf("Create error = %v, want it to wrap %q", err, injected)
	}
	if len(unknown) != 2 {
		t.Fatalf("added %d resources, want 2", len(unknown))
	}

	assertRequests(t, requestsSince(f, mark), rollbackRequests(t, w, with(haGroups, "target-group", "load-balancer")...))
	assertLive(t, f, append(controls, unknown...), "after the rollback")
}

// recordTargetGroup sets the target group an HA cluster's cache file
// records.
func recordTargetGroup(t *testing.T, cacheFile, arn string) {
	t.Helper()
	env := readCache(t, cacheFile)
	env.Status.Properties = slices.DeleteFunc(env.Status.Properties, func(prop v1alpha1.Properties) bool {
		return prop.Name == "target-group-arn"
	})
	env.Status.Properties = append(env.Status.Properties, v1alpha1.Properties{Name: "target-group-arn", Value: arn})
	if err := update(&env, cacheFile); err != nil {
		t.Fatalf("write cache %s: %v", cacheFile, err)
	}
}

// TestDelete_RefusesRecordedTargetGroupOfAnotherEnvironment: Delete checks
// the target group the cache file records as it checks the other recorded
// resources. A recorded target group with another name, in another VPC, or
// used by another load balancer stops the delete before any request.
func TestDelete_RefusesRecordedTargetGroupOfAnotherEnvironment(t *testing.T) {
	const own, other = "tg-record-own", "tg-record-other"
	// decoy creates a target group named like the own cluster's in vpcID,
	// used by the load balancer usedBy when it is not "".
	decoy := func(t *testing.T, f *awsfake.Fake, vpcID, usedBy string) string {
		out, err := f.ELBv2.CreateTargetGroup(context.Background(), &elasticloadbalancingv2.CreateTargetGroupInput{
			Name: aws.String(targetGroupName(own)), VpcId: aws.String(vpcID),
		})
		if err != nil {
			t.Fatalf("CreateTargetGroup: %v", err)
		}
		arn := aws.ToString(out.TargetGroups[0].TargetGroupArn)
		if usedBy != "" {
			f.Store.TargetGroups[arn].LoadBalancerArns = []string{usedBy}
		}
		return arn
	}
	tests := []struct {
		name string
		// record returns the target group to record and the reason Delete
		// gives for refusing it.
		record func(t *testing.T, f *awsfake.Fake, ownCache, otherCache string) (arn, reason string)
	}{
		{"target group of another environment", func(t *testing.T, f *awsfake.Fake, ownCache, otherCache string) (string, string) {
			return findClusterNLB(t, f, otherCache).tgArn, fmt.Sprintf("its name is %q", targetGroupName(other))
		}},
		{"target group with this name in another VPC", func(t *testing.T, f *awsfake.Fake, ownCache, otherCache string) (string, string) {
			ownVPC, otherVPC := cacheProps(t, ownCache)[VpcID], cacheProps(t, otherCache)[VpcID]
			return decoy(t, f, otherVPC, ""), fmt.Sprintf("it is in VPC %q, the cache file records VPC %q", otherVPC, ownVPC)
		}},
		{"target group with this name used by another load balancer", func(t *testing.T, f *awsfake.Fake, ownCache, otherCache string) (string, string) {
			otherLB := findClusterNLB(t, f, otherCache).lbArn
			return decoy(t, f, cacheProps(t, ownCache)[VpcID], otherLB), fmt.Sprintf("load balancer %s uses it", otherLB)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := awsfake.New()
			otherCache := createEnv(t, f, haClusterEnv(other))
			ownCache := createEnv(t, f, haClusterEnv(own))
			arn, reason := tt.record(t, f, ownCache, otherCache)
			recordTargetGroup(t, ownCache, arn)
			before := liveResources(f)

			mark := f.Store.CallCount()
			err := newDeleteTestProvider(t, f, readCache(t, ownCache), ownCache).Delete()
			want := fmt.Sprintf("error verifying AWS resources recorded in the cache: target group %s does not belong to environment %q: %s; no resources were deleted",
				arn, own, reason)
			if err == nil || err.Error() != want {
				t.Fatalf("Delete error = %v, want %q", err, want)
			}
			assertRequests(t, requestsSince(f, mark), nil)
			assertLive(t, f, before, "after the refused delete")
		})
	}
}

// TestCreateCluster_SaysWhenTheRollbackCannotWriteTheCacheFile: every cache
// file write fails once the VPC is recorded, so the cache file records the
// VPC and not the subnet the create made next. A rollback that deletes both
// reports that it did and that the cache file could not say so. A rollback
// that stops reports the resource the cache file does not record, since no
// delete can find it from there.
func TestCreateCluster_SaysWhenTheRollbackCannotWriteTheCacheFile(t *testing.T) {
	const denyErr = "AccessDenied: ec2:DeleteSubnet is not allowed"
	tests := []struct {
		name string
		// deny makes the rollback's subnet deletes fail.
		deny bool
		// want returns the error the create must return.
		want func(createErr, cacheFile, subnet string) string
		// requests returns the requests the rollback must make.
		requests func(t *testing.T, w *createWatch) []string
		// left returns what the rollback must leave.
		left func(w *createWatch) []string
	}{
		{
			name: "the rollback deletes everything",
			want: func(createErr, cacheFile, _ string) string {
				return fmt.Sprintf("%[1]s; the resources the create made are deleted, but the cache file %[2]s could not be written to say so: %[1]s",
					createErr, cacheFile)
			},
			requests: func(t *testing.T, w *createWatch) []string { return rollbackRequests(t, w, "subnet", "vpc") },
			left:     func(*createWatch) []string { return nil },
		},
		{
			name: "the rollback stops at a resource the cache file does not record",
			deny: true,
			want: func(createErr, cacheFile, subnet string) string {
				return fmt.Sprintf("%[1]s; error rolling back the create: failed to delete VPC resources: error deleting subnet %[3]s: %[4]s; "+
					"the cache file %[2]s could not be written and does not record %[3]s: %[1]s",
					createErr, cacheFile, subnet, denyErr)
			},
			requests: func(_ *testing.T, w *createWatch) []string {
				return slices.Repeat([]string{"DeleteSubnet " + w.id("subnet")}, maxRetries)
			},
			left: func(w *createWatch) []string { return []string{"subnet " + w.id("subnet"), "vpc " + w.id("vpc")} },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := awsfake.New()
			f.Store.StrictDependencies()
			f.Store.StrictLoadBalancers()
			controls := rollbackControls(t, f)
			if tt.deny {
				for range maxRetries {
					f.Store.FailNext("DeleteSubnet", errors.New(denyErr))
				}
			}

			cacheFile := filepath.Join(t.TempDir(), "cache.yaml")
			p, w := newWatchedProvider(t, f, haClusterEnv(rollbackEnvName), cacheFile)
			injected := errors.New("injected: read-only file system")
			var vpcRecorded atomic.Bool
			p.writeCache = func(env *v1alpha1.Environment, path string) error {
				if vpcRecorded.Load() {
					return injected
				}
				if propertyValue(&env.Status, VpcID) != "" {
					vpcRecorded.Store(true)
				}
				return update(env, path)
			}

			mark := f.Store.CallCount()
			err := p.Create()
			createErr := "error recording cluster resources in the cache file: " + injected.Error()
			if want := tt.want(createErr, cacheFile, w.id("subnet")); err == nil || err.Error() != want {
				t.Fatalf("Create error:\n got: %v\nwant: %s", err, want)
			}
			if !errors.Is(err, injected) {
				t.Errorf("Create error %v does not wrap %q", err, injected)
			}
			assertRequests(t, requestsSince(f, mark), tt.requests(t, w))
			assertLive(t, f, append(controls, tt.left(w)...), "after the rollback")
		})
	}
}

// TestDelete_ContinuesPastAFailedLoadBalancerStep: when a listener or target
// group step fails, holodeck delete still deletes the load balancer, the
// instances, the security groups and the network, then fails naming what
// is left. The cache file keeps the target group and does not say
// Terminated, so a second delete removes the target group.
func TestDelete_ContinuesPastAFailedLoadBalancerStep(t *testing.T) {
	const own = "delete-lb-step"
	inUse := func(nlb clusterNLB) string {
		return fmt.Sprintf("error deleting target group %[1]s: ResourceInUse: Target group '%[1]s' is currently in use by a listener or a rule", nlb.tgArn)
	}
	tests := []struct {
		name string
		// method fails once with failure.
		method, failure string
		// skipped is the request the failure keeps the delete from making.
		skipped func(nlb clusterNLB) string
		// want returns the error of the load balancer step.
		want func(nlb clusterNLB) string
	}{
		{
			name:   "target group delete denied",
			method: "DeleteTargetGroup", failure: "AccessDenied: elasticloadbalancing:DeleteTargetGroup is not allowed",
			want: func(nlb clusterNLB) string {
				return "error deleting target group " + nlb.tgArn + ": AccessDenied: elasticloadbalancing:DeleteTargetGroup is not allowed"
			},
		},
		{
			name:   "listener describe throttled",
			method: "DescribeListeners", failure: "Throttling: Rate exceeded",
			skipped: func(nlb clusterNLB) string { return "DeleteListener " + nlb.listenerArn },
			want: func(nlb clusterNLB) string {
				return "error describing the listeners of load balancer " + nlb.lbArn + ": Throttling: Rate exceeded\n" + inUse(nlb)
			},
		},
		{
			name:   "listener delete denied",
			method: "DeleteListener", failure: "AccessDenied: elasticloadbalancing:DeleteListener is not allowed",
			want: func(nlb clusterNLB) string {
				return "error deleting listener " + nlb.listenerArn + ": AccessDenied: elasticloadbalancing:DeleteListener is not allowed\n" + inUse(nlb)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := awsfake.New()
			f.Store.StrictDependencies()
			f.Store.StrictLoadBalancers()
			createEnv(t, f, haClusterEnv("delete-lb-step-other"))
			foreign := liveResources(f)
			cacheFile := createEnv(t, f, haClusterEnv(own))
			props := cacheProps(t, cacheFile)
			nlb := findClusterNLB(t, f, cacheFile)
			nodes := clusterInstanceIDs(t, cacheFile)
			f.Store.FailNext(tt.method, errors.New(tt.failure))

			mark := f.Store.CallCount()
			err := newDeleteTestProvider(t, f, readCache(t, cacheFile), cacheFile).Delete()
			want := "error destroying AWS resources: failed to delete load balancer resources: " + tt.want(nlb)
			if err == nil || err.Error() != want {
				t.Fatalf("Delete error:\n got: %v\nwant: %s", err, want)
			}
			requests := []string{
				"DeleteListener " + nlb.listenerArn,
				"DeregisterTargets " + nlb.tgArn + " " + strings.Join(nlb.targets, ","),
				"DeleteTargetGroup " + nlb.tgArn,
				"DeleteLoadBalancer " + nlb.lbArn,
				"TerminateInstances " + strings.Join(nodes, ","),
				"RevokeSecurityGroupIngress " + props[CPSecurityGroupID],
				"RevokeSecurityGroupIngress " + props[WorkerSecurityGroupID],
				"DeleteSecurityGroup " + props[WorkerSecurityGroupID],
				"DeleteSecurityGroup " + props[CPSecurityGroupID],
				"DeleteSubnet " + props[PublicSubnetID],
				"DeleteRouteTable " + props[PublicRouteTable],
				"DeleteSubnet " + props[SubnetID],
				"DetachInternetGateway " + props[InternetGwID] + " " + props[VpcID],
				"DeleteInternetGateway " + props[InternetGwID],
				"DeleteVpc " + props[VpcID],
			}
			if tt.skipped != nil {
				requests = slices.DeleteFunc(requests, func(r string) bool { return r == tt.skipped(nlb) })
			}
			assertRequests(t, requestsSince(f, mark), requests)
			assertLive(t, f, append(slices.Clone(foreign), "target-group "+nlb.tgArn), "after the failed delete")
			env := readCache(t, cacheFile)
			if got := propertyValue(&env.Status, "target-group-arn"); got != nlb.tgArn {
				t.Errorf("after the failed delete, the cache file records target group %q, want %q", got, nlb.tgArn)
			}
			if meta.IsStatusConditionTrue(env.Status.Conditions, v1alpha1.ConditionTerminated) {
				t.Errorf("after the failed delete, the cache file says Terminated: %+v", env.Status.Conditions)
			}

			retryMark := f.Store.CallCount()
			if err := newDeleteTestProvider(t, f, env, cacheFile).Delete(); err != nil {
				t.Fatalf("second Delete: %v", err)
			}
			assertRequests(t, requestsSince(f, retryMark), []string{"DeleteTargetGroup " + nlb.tgArn})
			assertLive(t, f, foreign, "after the second delete")
			if env := readCache(t, cacheFile); !meta.IsStatusConditionTrue(env.Status.Conditions, v1alpha1.ConditionTerminated) {
				t.Errorf("after the second delete, conditions = %+v, want Terminated", env.Status.Conditions)
			}
		})
	}
}

// dropRecord removes the named properties from the status a cache file
// records, as in a file an earlier holodeck wrote.
func dropRecord(t *testing.T, cacheFile string, names ...string) {
	t.Helper()
	env := readCache(t, cacheFile)
	env.Status.Properties = slices.DeleteFunc(env.Status.Properties, func(prop v1alpha1.Properties) bool {
		return slices.Contains(names, prop.Name)
	})
	if err := update(&env, cacheFile); err != nil {
		t.Fatalf("write cache %s: %v", cacheFile, err)
	}
}

// TestDelete_FinishesAnEarlierClusterPastAFailedLoadBalancerStep: a cache
// file an earlier holodeck wrote records no target group, and Delete finds
// it through the load balancer. When the listener or target group step
// fails, the load balancer delete still detaches the target group, so the
// first delete records it before any request that changes a resource. A
// second delete then removes it, and the cache file says Terminated only
// once it is gone.
func TestDelete_FinishesAnEarlierClusterPastAFailedLoadBalancerStep(t *testing.T) {
	const own = "delete-earlier-lb"
	denied := func(method string) string {
		return "AccessDenied: elasticloadbalancing:" + method + " is not allowed"
	}
	tests := []struct {
		name string
		// method fails once with AccessDenied.
		method string
		// drop are the properties the earlier cache file does not record.
		drop []string
		// want returns the error of the load balancer step.
		want func(nlb clusterNLB) string
	}{
		{
			name:   "listener delete denied, no target group recorded",
			method: "DeleteListener", drop: []string{TargetGroupArn},
			want: func(nlb clusterNLB) string {
				return fmt.Sprintf("error deleting listener %s: %s\nerror deleting target group %[3]s: ResourceInUse: Target group '%[3]s' is currently in use by a listener or a rule",
					nlb.listenerArn, denied("DeleteListener"), nlb.tgArn)
			},
		},
		{
			name:   "target group delete denied, no target group recorded",
			method: "DeleteTargetGroup", drop: []string{TargetGroupArn},
			want: func(nlb clusterNLB) string {
				return fmt.Sprintf("error deleting target group %s: %s", nlb.tgArn, denied("DeleteTargetGroup"))
			},
		},
		{
			name:   "listener delete denied, no target group, region or account recorded",
			method: "DeleteListener", drop: []string{TargetGroupArn, RegionName, AccountID},
			want: func(nlb clusterNLB) string {
				return fmt.Sprintf("error deleting listener %s: %s\nerror deleting target group %[3]s: ResourceInUse: Target group '%[3]s' is currently in use by a listener or a rule",
					nlb.listenerArn, denied("DeleteListener"), nlb.tgArn)
			},
		},
		{
			name:   "target group delete denied, no target group, region or account recorded",
			method: "DeleteTargetGroup", drop: []string{TargetGroupArn, RegionName, AccountID},
			want: func(nlb clusterNLB) string {
				return fmt.Sprintf("error deleting target group %s: %s", nlb.tgArn, denied("DeleteTargetGroup"))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := awsfake.New()
			f.Store.StrictDependencies()
			f.Store.StrictLoadBalancers()
			createEnv(t, f, haClusterEnv(own+"-other"))
			foreign := liveResources(f)
			cacheFile := createEnv(t, f, haClusterEnv(own))
			dropRecord(t, cacheFile, tt.drop...)
			nlb := findClusterNLB(t, f, cacheFile)
			f.Store.FailNext(tt.method, errors.New(denied(tt.method)))

			mark := f.Store.CallCount()
			p := newDeleteTestProvider(t, f, readCache(t, cacheFile), cacheFile)
			// before holds the requests that changed a resource before the
			// cache file first recorded the target group.
			var recorded bool
			var before []string
			p.writeCache = func(env *v1alpha1.Environment, path string) error {
				if !recorded && propertyValue(&env.Status, TargetGroupArn) == nlb.tgArn {
					recorded, before = true, requestsSince(f, mark)
				}
				return update(env, path)
			}
			err := p.Delete()
			want := "error destroying AWS resources: failed to delete load balancer resources: " + tt.want(nlb)
			if err == nil || err.Error() != want {
				t.Errorf("first Delete error:\n got: %v\nwant: %s", err, want)
			}
			if !recorded {
				t.Errorf("the first delete never recorded target group %s in the cache file", nlb.tgArn)
			} else if len(before) > 0 {
				t.Errorf("the first delete recorded target group %s after %q, want before any request that changes a resource", nlb.tgArn, before)
			}
			assertLive(t, f, append(slices.Clone(foreign), "target-group "+nlb.tgArn), "after the failed delete")
			env := readCache(t, cacheFile)
			if meta.IsStatusConditionTrue(env.Status.Conditions, v1alpha1.ConditionTerminated) {
				t.Errorf("after the failed delete, the cache file says Terminated: %+v", env.Status.Conditions)
			}

			retryMark := f.Store.CallCount()
			retry := newDeleteTestProvider(t, f, env, cacheFile)
			// liveAtTerminated holds the resources left when the cache file
			// first said Terminated.
			var terminated bool
			var liveAtTerminated []string
			retry.writeCache = func(env *v1alpha1.Environment, path string) error {
				if !terminated && meta.IsStatusConditionTrue(env.Status.Conditions, v1alpha1.ConditionTerminated) {
					terminated, liveAtTerminated = true, liveResources(f)
				}
				return update(env, path)
			}
			if err := retry.Delete(); err != nil {
				t.Errorf("second Delete: %v", err)
			}
			assertRequests(t, requestsSince(f, retryMark), []string{"DeleteTargetGroup " + nlb.tgArn})
			assertLive(t, f, foreign, "after the second delete")
			if !terminated {
				t.Errorf("the second delete never wrote Terminated to the cache file")
			} else if slices.Contains(liveAtTerminated, "target-group "+nlb.tgArn) {
				t.Errorf("the cache file said Terminated while target group %s was live", nlb.tgArn)
			}
		})
	}
}

// TestDelete_StopsWhenItCannotRecordTheRegionAndAccountItFound: Delete
// records the region and account of a cache file an earlier holodeck wrote,
// once it found its HA cluster, through the provider's cache file writer
// like every other write. When that write fails, it stops before any request
// that changes a resource and leaves the cache file as it was.
// Mutation: write the record past the provider's writer -> the record
// succeeds and the delete goes on -> RED.
func TestDelete_StopsWhenItCannotRecordTheRegionAndAccountItFound(t *testing.T) {
	t.Setenv("AWS_REGION", "")
	f := awsfake.New()
	f.Store.SetAccount(testAccount)
	f.Store.StrictDependencies()
	f.Store.StrictLoadBalancers()
	cacheFile := createEnv(t, f, haClusterEnv("delete-unrecorded-target"))
	dropRecord(t, cacheFile, RegionName, AccountID)
	before := liveResources(f)

	p := newDeleteTestProvider(t, f, readCache(t, cacheFile), cacheFile)
	injected := errors.New("injected: read-only file system")
	p.writeCache = func(*v1alpha1.Environment, string) error { return injected }
	mark := f.Store.CallCount()
	err := p.Delete()
	want := "error recording the region and account of the resources found: record region us-west-2 and account " +
		testAccount + " in the cache file: " + injected.Error() + "; no resources were deleted"
	if err == nil || err.Error() != want {
		t.Fatalf("Delete error:\n got: %v\nwant: %s", err, want)
	}
	if !errors.Is(err, injected) {
		t.Errorf("Delete error %v does not wrap %q", err, injected)
	}
	assertRequests(t, requestsSince(f, mark), nil)
	assertLive(t, f, before, "after the refused delete")
	env := readCache(t, cacheFile)
	if region, account := propertyValue(&env.Status, RegionName), propertyValue(&env.Status, AccountID); region != "" || account != "" {
		t.Errorf("the cache file records region %q and account %q, want neither", region, account)
	}
}

// TestDelete_StopsWhenItCannotRecordTheTargetGroupItFound: Delete records the
// target group it found through the load balancer of a cache file an
// earlier holodeck wrote before any request that changes a resource. When
// the cache file cannot be written, it stops there and changes nothing.
func TestDelete_StopsWhenItCannotRecordTheTargetGroupItFound(t *testing.T) {
	f := awsfake.New()
	f.Store.StrictDependencies()
	f.Store.StrictLoadBalancers()
	cacheFile := createEnv(t, f, haClusterEnv("delete-unrecorded-tg"))
	dropRecord(t, cacheFile, TargetGroupArn)
	nlb := findClusterNLB(t, f, cacheFile)
	before := liveResources(f)

	p := newDeleteTestProvider(t, f, readCache(t, cacheFile), cacheFile)
	injected := errors.New("injected: read-only file system")
	p.writeCache = func(*v1alpha1.Environment, string) error { return injected }
	mark := f.Store.CallCount()
	err := p.Delete()
	want := "error recording target group " + nlb.tgArn + " in the cache file: " + injected.Error() + "; no resources were deleted"
	if err == nil || err.Error() != want {
		t.Fatalf("Delete error:\n got: %v\nwant: %s", err, want)
	}
	if !errors.Is(err, injected) {
		t.Errorf("Delete error %v does not wrap %q", err, injected)
	}
	assertRequests(t, requestsSince(f, mark), nil)
	assertLive(t, f, before, "after the refused delete")
	env := readCache(t, cacheFile)
	if got := propertyValue(&env.Status, TargetGroupArn); got != "" {
		t.Errorf("the cache file records target group %q, want none", got)
	}
}
