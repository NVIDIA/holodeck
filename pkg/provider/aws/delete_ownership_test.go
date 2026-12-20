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
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// testCallerCIDR is the synthetic caller address these providers put in
// security group ingress rules instead of looking it up over the network.
const testCallerCIDR = "198.51.100.7/32"

// maxTestSleeps bounds how often one provider may sleep. The fake never makes
// a provider wait, so a provider that keeps sleeping polls for something that
// does not change, such as network interfaces of an instance it did not
// terminate; the test stops it instead of letting it poll until its deadline.
const maxTestSleeps = 200

// newDeleteTestProvider builds a provider for env over the fake, keeping its
// cache in cacheFile.
func newDeleteTestProvider(t *testing.T, f *awsfake.Fake, env v1alpha1.Environment, cacheFile string) *Provider {
	t.Helper()
	var sleeps atomic.Int32
	p, err := New(mockLogger(), env, cacheFile,
		WithEC2Client(f.EC2),
		WithSSMClient(f.SSM),
		WithELBv2Client(f.ELBv2),
		WithSTSClient(f.STS),
		WithSleep(func(time.Duration) {
			if sleeps.Add(1) > maxTestSleeps {
				t.Fatalf("provider for %s slept more than %d times: it is polling for a change that does not come", env.Name, maxTestSleeps)
			}
		}),
		WithCallerCIDR(func() (string, error) { return testCallerCIDR, nil }))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

// singleNodeEnv returns a valid single-node environment named name. The fake
// seeds Availability Zones for us-west-2 only.
func singleNodeEnv(name string) v1alpha1.Environment {
	env := testutil.ValidAWSEnvironment()
	env.Name = name
	env.Spec.Region = "us-west-2"
	return *env
}

// haClusterEnv returns an HA cluster environment named name: three
// control-plane nodes behind a network load balancer and one worker.
func haClusterEnv(name string) v1alpha1.Environment {
	env := testutil.ValidAWSEnvironment()
	env.Name = name
	env.Spec.Cluster = &v1alpha1.ClusterSpec{
		Region:           "us-west-2",
		ControlPlane:     v1alpha1.ControlPlaneSpec{Count: 3, InstanceType: "m5.xlarge"},
		Workers:          &v1alpha1.WorkerPoolSpec{Count: 1, InstanceType: "m5.xlarge"},
		HighAvailability: &v1alpha1.HAConfig{Enabled: true},
	}
	return *env
}

// createEnv runs Create for env against the fake and returns its cache file.
func createEnv(t *testing.T, f *awsfake.Fake, env v1alpha1.Environment) string {
	t.Helper()
	cacheFile := filepath.Join(t.TempDir(), "cache.yaml")
	if err := newDeleteTestProvider(t, f, env, cacheFile).Create(); err != nil {
		t.Fatalf("Create %s: %v", env.Name, err)
	}
	return cacheFile
}

// readCache returns the environment a cache file records.
func readCache(t *testing.T, cacheFile string) v1alpha1.Environment {
	t.Helper()
	env, err := jyaml.UnmarshalFromFile[v1alpha1.Environment](cacheFile)
	if err != nil {
		t.Fatalf("read cache %s: %v", cacheFile, err)
	}
	return env
}

// cacheProps returns the status properties a cache file records, by name.
func cacheProps(t *testing.T, cacheFile string) map[string]string {
	t.Helper()
	props := map[string]string{}
	for _, prop := range readCache(t, cacheFile).Status.Properties {
		props[prop.Name] = prop.Value
	}
	return props
}

// setCacheProp rewrites one status property in a cache file.
func setCacheProp(t *testing.T, cacheFile, name, value string) {
	t.Helper()
	env := readCache(t, cacheFile)
	found := false
	for i := range env.Status.Properties {
		if env.Status.Properties[i].Name == name {
			env.Status.Properties[i].Value = value
			found = true
		}
	}
	if !found {
		t.Fatalf("cache %s records no property %s", cacheFile, name)
	}
	if err := update(&env, cacheFile); err != nil {
		t.Fatalf("write cache %s: %v", cacheFile, err)
	}
}

// liveResources lists every resource in the fake that a teardown can change,
// as sorted "kind id" strings. Terminated instances are left out; internet
// gateway attachments and load balancer targets are listed on their own.
func liveResources(f *awsfake.Fake) []string {
	var out []string
	add := func(kind, id string) { out = append(out, kind+" "+id) }
	for id := range f.Store.Vpcs {
		add("vpc", id)
	}
	for id := range f.Store.Subnets {
		add("subnet", id)
	}
	for id, igw := range f.Store.InternetGateways {
		add("igw", id)
		for _, a := range igw.Attachments {
			add("igw-attachment", id+" "+aws.ToString(a.VpcId))
		}
	}
	for id := range f.Store.RouteTables {
		add("route-table", id)
	}
	for id, sg := range f.Store.SecurityGroups {
		add("security-group", id)
		if len(sg.IpPermissions) > 0 {
			add("security-group-rules", id)
		}
	}
	for id, inst := range f.Store.Instances {
		if inst.State == nil || inst.State.Name != types.InstanceStateNameTerminated {
			add("instance", id)
		}
	}
	for id := range f.Store.NetworkInterfaces {
		add("eni", id)
	}
	for id := range f.Store.NatGateways {
		add("nat-gateway", id)
	}
	for id := range f.Store.Addresses {
		add("address", id)
	}
	for arn := range f.Store.LoadBalancers {
		add("load-balancer", arn)
	}
	for arn := range f.Store.TargetGroups {
		add("target-group", arn)
	}
	for arn := range f.Store.Listeners {
		add("listener", arn)
	}
	for arn, targets := range f.Store.RegisteredTargets {
		for _, target := range targets {
			add("target", arn+" "+aws.ToString(target.Id))
		}
	}
	sort.Strings(out)
	return out
}

// isStateChanging reports whether a fake API method deletes, terminates,
// detaches, disassociates, revokes, releases or deregisters something.
func isStateChanging(method string) bool {
	for _, prefix := range []string{"Delete", "Terminate", "Detach", "Disassociate", "Revoke", "Release", "Deregister"} {
		if strings.HasPrefix(method, prefix) {
			return true
		}
	}
	return false
}

// requestTarget names the resources one recorded request acts on.
func requestTarget(input any) string {
	sorted := func(ids []string) string {
		ids = slices.Clone(ids)
		sort.Strings(ids)
		return strings.Join(ids, ",")
	}
	switch in := input.(type) {
	case *ec2.TerminateInstancesInput:
		return sorted(in.InstanceIds)
	case *ec2.DeleteSecurityGroupInput:
		return aws.ToString(in.GroupId)
	case *ec2.RevokeSecurityGroupIngressInput:
		return aws.ToString(in.GroupId)
	case *ec2.RevokeSecurityGroupEgressInput:
		return aws.ToString(in.GroupId)
	case *ec2.DeleteSubnetInput:
		return aws.ToString(in.SubnetId)
	case *ec2.DeleteRouteTableInput:
		return aws.ToString(in.RouteTableId)
	case *ec2.DisassociateRouteTableInput:
		return aws.ToString(in.AssociationId)
	case *ec2.DetachInternetGatewayInput:
		return aws.ToString(in.InternetGatewayId) + " " + aws.ToString(in.VpcId)
	case *ec2.DeleteInternetGatewayInput:
		return aws.ToString(in.InternetGatewayId)
	case *ec2.DeleteVpcInput:
		return aws.ToString(in.VpcId)
	case *ec2.DeleteNatGatewayInput:
		return aws.ToString(in.NatGatewayId)
	case *ec2.ReleaseAddressInput:
		return aws.ToString(in.AllocationId)
	case *ec2.DeleteNetworkInterfaceInput:
		return aws.ToString(in.NetworkInterfaceId)
	case *elasticloadbalancingv2.DeleteListenerInput:
		return aws.ToString(in.ListenerArn)
	case *elasticloadbalancingv2.DeregisterTargetsInput:
		var ids []string
		for _, target := range in.Targets {
			ids = append(ids, aws.ToString(target.Id))
		}
		return aws.ToString(in.TargetGroupArn) + " " + sorted(ids)
	case *elasticloadbalancingv2.DeleteTargetGroupInput:
		return aws.ToString(in.TargetGroupArn)
	case *elasticloadbalancingv2.DeleteLoadBalancerInput:
		return aws.ToString(in.LoadBalancerArn)
	default:
		return fmt.Sprintf("%T", input)
	}
}

// requestsSince returns the state-changing requests the fake recorded after
// its first mark calls, as "Method target" strings in call order.
func requestsSince(f *awsfake.Fake, mark int) []string {
	callLog := f.Store.CallLog()
	seen := map[string]int{}
	for _, method := range callLog[:mark] {
		seen[method]++
	}
	inputs := map[string][]any{}
	var out []string
	for _, method := range callLog[mark:] {
		i := seen[method]
		seen[method]++
		if !isStateChanging(method) {
			continue
		}
		if inputs[method] == nil {
			inputs[method] = f.Store.Inputs(method)
		}
		out = append(out, method+" "+requestTarget(inputs[method][i]))
	}
	return out
}

// sortRuns sorts each run of consecutive requests to the same method, so a
// comparison does not depend on the order the fake lists map entries in.
func sortRuns(reqs []string) []string {
	out := slices.Clone(reqs)
	method := func(req string) string { return strings.SplitN(req, " ", 2)[0] }
	for start := 0; start < len(out); {
		end := start + 1
		for end < len(out) && method(out[end]) == method(out[start]) {
			end++
		}
		sort.Strings(out[start:end])
		start = end
	}
	return out
}

// assertRequests compares the recorded state-changing requests with want.
func assertRequests(t *testing.T, got, want []string) {
	t.Helper()
	got, want = sortRuns(got), sortRuns(want)
	if !slices.Equal(got, want) {
		t.Errorf("state-changing requests:\n got: %q\nwant: %q", got, want)
	}
}

// assertLive compares the resources left in the fake with want.
func assertLive(t *testing.T, f *awsfake.Fake, want []string, what string) {
	t.Helper()
	got := liveResources(f)
	var missing, extra []string
	for _, r := range want {
		if !slices.Contains(got, r) {
			missing = append(missing, r)
		}
	}
	for _, r := range got {
		if !slices.Contains(want, r) {
			extra = append(extra, r)
		}
	}
	if len(missing) > 0 || len(extra) > 0 {
		t.Errorf("%s: missing %q, unexpected %q", what, missing, extra)
	}
}

// singleNodeDeleteRequests is the request list a full single-node delete
// makes for the resources a cache file records.
func singleNodeDeleteRequests(props map[string]string) []string {
	return []string{
		"TerminateInstances " + props[InstanceID],
		"DeleteSecurityGroup " + props[SecurityGroupID],
		"DeleteSubnet " + props[SubnetID],
		"DeleteRouteTable " + props[RouteTable],
		"DetachInternetGateway " + props[InternetGwID] + " " + props[VpcID],
		"DeleteInternetGateway " + props[InternetGwID],
		"DeleteVpc " + props[VpcID],
	}
}

// clusterNLB is the load balancer an HA cluster's cache file records, with the
// listener and target group create attached to it.
type clusterNLB struct {
	lbArn       string
	tgArn       string
	listenerArn string
	targets     []string
}

// findClusterNLB looks up, in the fake, the load balancer whose DNS name the
// cache file records and the listener and target group attached to it.
func findClusterNLB(t *testing.T, f *awsfake.Fake, cacheFile string) clusterNLB {
	t.Helper()
	cluster := readCache(t, cacheFile).Status.Cluster
	if cluster == nil || cluster.LoadBalancerDNS == "" {
		t.Fatalf("cache %s records no load balancer", cacheFile)
	}
	var nlb clusterNLB
	for arn, lb := range f.Store.LoadBalancers {
		if aws.ToString(lb.DNSName) == cluster.LoadBalancerDNS {
			nlb.lbArn = arn
		}
	}
	for arn, tg := range f.Store.TargetGroups {
		if slices.Contains(tg.LoadBalancerArns, nlb.lbArn) {
			nlb.tgArn = arn
		}
	}
	for arn, l := range f.Store.Listeners {
		if aws.ToString(l.LoadBalancerArn) == nlb.lbArn {
			nlb.listenerArn = arn
		}
	}
	for _, target := range f.Store.RegisteredTargets[nlb.tgArn] {
		nlb.targets = append(nlb.targets, aws.ToString(target.Id))
	}
	sort.Strings(nlb.targets)
	if nlb.lbArn == "" || nlb.tgArn == "" || nlb.listenerArn == "" || len(nlb.targets) == 0 {
		t.Fatalf("incomplete load balancer for %s: %+v", cacheFile, nlb)
	}
	return nlb
}

// clusterInstanceIDs returns the node instance IDs a cache file records.
func clusterInstanceIDs(t *testing.T, cacheFile string) []string {
	t.Helper()
	var ids []string
	for _, node := range readCache(t, cacheFile).Status.Cluster.Nodes {
		ids = append(ids, node.InstanceID)
	}
	sort.Strings(ids)
	return ids
}

// TestDelete_SingleNodeRequests pins the requests a single-node delete makes
// and checks it leaves a second environment in the same account untouched.
func TestDelete_SingleNodeRequests(t *testing.T) {
	f := awsfake.New()
	createEnv(t, f, singleNodeEnv("foreign-single"))
	foreign := liveResources(f)

	own := singleNodeEnv("own-single")
	ownCache := createEnv(t, f, own)
	props := cacheProps(t, ownCache)

	mark := f.Store.CallCount()
	if err := newDeleteTestProvider(t, f, own, ownCache).Delete(); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	assertRequests(t, requestsSince(f, mark), singleNodeDeleteRequests(props))
	assertLive(t, f, foreign, "after delete")
}

// TestDelete_HAClusterRequests pins the requests an HA cluster delete makes,
// load balancer and target group included, whether the provider is built from
// the cache file's environment (holodeck delete) or from the configuration
// under a new name and without a status (the GitHub action draws a new name
// for every invocation). The environment name is longer than a load balancer
// name allows, so create truncates it; delete must find the load balancer
// under the same truncated name, derived from the name the cache records.
func TestDelete_HAClusterRequests(t *testing.T) {
	tests := []struct {
		name string
		// providerEnv returns the environment the delete provider is built from.
		providerEnv func(t *testing.T, config v1alpha1.Environment, cacheFile string) v1alpha1.Environment
	}{
		{
			name: "provider built from the cache file",
			providerEnv: func(t *testing.T, _ v1alpha1.Environment, cacheFile string) v1alpha1.Environment {
				return readCache(t, cacheFile)
			},
		},
		{
			name: "provider built from the configuration under a new name",
			providerEnv: func(_ *testing.T, config v1alpha1.Environment, _ string) v1alpha1.Environment {
				config.Name = "ci1-01234567-postphase"
				return config
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := awsfake.New()
			createEnv(t, f, haClusterEnv("foreign-ha-cluster"))
			foreign := liveResources(f)

			own := haClusterEnv("holodeck-ownership-ha-cluster-own")
			ownCache := createEnv(t, f, own)
			props := cacheProps(t, ownCache)
			nlb := findClusterNLB(t, f, ownCache)
			nodes := clusterInstanceIDs(t, ownCache)

			mark := f.Store.CallCount()
			if err := newDeleteTestProvider(t, f, tt.providerEnv(t, own, ownCache), ownCache).Delete(); err != nil {
				t.Fatalf("Delete: %v", err)
			}

			assertRequests(t, requestsSince(f, mark), []string{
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
			})
			assertLive(t, f, foreign, "after delete")
		})
	}
}

// TestDelete_RetryUnderAnotherName: the GitHub action builds each delete
// provider under a new name. A delete that fails part way has written status
// updates to the cache file, which must keep the environment's own name, so a
// retry under yet another name deletes the rest.
// Mutation: adopt only the cached status -> the first delete writes its
// provider's name to the cache file and the retry is refused -> RED.
func TestDelete_RetryUnderAnotherName(t *testing.T) {
	f := awsfake.New()
	createEnv(t, f, singleNodeEnv("foreign-single"))
	foreign := liveResources(f)
	own := singleNodeEnv("own-single")
	ownCache := createEnv(t, f, own)
	props := cacheProps(t, ownCache)
	for range maxRetries {
		f.Store.FailNext("DeleteSecurityGroup", errors.New("DependencyViolation: resource has a dependent object"))
	}

	first := own
	first.Name = "ci1-01234567-firstrun"
	err := newDeleteTestProvider(t, f, first, ownCache).Delete()
	want := "error destroying AWS resources: failed to delete security groups: error deleting security group " +
		props[SecurityGroupID] + ": DependencyViolation: resource has a dependent object"
	if err == nil || err.Error() != want {
		t.Fatalf("first Delete error = %v, want %q", err, want)
	}
	if got := readCache(t, ownCache).Name; got != "own-single" {
		t.Errorf("cache file name after the failed delete = %q, want %q", got, "own-single")
	}

	second := own
	second.Name = "ci1-01234567-secondrun"
	if err := newDeleteTestProvider(t, f, second, ownCache).Delete(); err != nil {
		t.Fatalf("retried Delete: %v", err)
	}
	assertLive(t, f, foreign, "after the retried delete")
}

// TestDelete_IgnoresStatusOfProviderEnvironment builds the provider from an
// environment whose status names another environment's instance and
// resources. Delete must act on the cache file alone, and must not copy that
// status into the cache file.
func TestDelete_IgnoresStatusOfProviderEnvironment(t *testing.T) {
	f := awsfake.New()
	foreignCache := createEnv(t, f, singleNodeEnv("foreign-single"))
	foreign := liveResources(f)
	foreignProps := readCache(t, foreignCache).Status.Properties
	foreignInstance := cacheProps(t, foreignCache)[InstanceID]

	own := singleNodeEnv("own-single")
	ownCache := createEnv(t, f, own)
	props := cacheProps(t, ownCache)

	input := own
	input.Status.Properties = foreignProps
	input.Status.Cluster = &v1alpha1.ClusterStatus{
		Nodes: []v1alpha1.NodeStatus{{Name: "own-single-worker-0", Role: "worker", InstanceID: foreignInstance}},
	}

	mark := f.Store.CallCount()
	if err := newDeleteTestProvider(t, f, input, ownCache).Delete(); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	assertRequests(t, requestsSince(f, mark), singleNodeDeleteRequests(props))
	assertLive(t, f, foreign, "after delete")
	if got := cacheProps(t, ownCache); !maps.Equal(got, props) {
		t.Errorf("cache properties after delete = %v, want the recorded %v", got, props)
	}
}

// resourceIDError is the behavior of the error Delete returns for a recorded
// resource that is not this environment's: it names the resource.
type resourceIDError interface {
	error
	ResourceID() string
}

// TestDelete_RefusesResourceOfAnotherEnvironment replaces one recorded ID in
// the cache file with a resource that is not this environment's. Delete must
// name that resource in a typed error and change nothing.
func TestDelete_RefusesResourceOfAnotherEnvironment(t *testing.T) {
	tests := []struct {
		name string
		prop string
		// replacement returns the ID to record in place of the own one.
		replacement func(t *testing.T, f *awsfake.Fake, own, foreign map[string]string) string
	}{
		{name: "instance of another environment", prop: InstanceID, replacement: foreignProp(InstanceID)},
		{name: "security group of another environment", prop: SecurityGroupID, replacement: foreignProp(SecurityGroupID)},
		{name: "subnet of another environment", prop: SubnetID, replacement: foreignProp(SubnetID)},
		{name: "route table of another environment", prop: RouteTable, replacement: foreignProp(RouteTable)},
		{name: "internet gateway of another environment", prop: InternetGwID, replacement: foreignProp(InternetGwID)},
		{name: "vpc of another environment", prop: VpcID, replacement: foreignProp(VpcID)},
		{
			name: "instance with this name in another vpc",
			prop: InstanceID,
			replacement: func(t *testing.T, f *awsfake.Fake, own, foreign map[string]string) string {
				out, err := f.EC2.RunInstances(context.Background(), &ec2.RunInstancesInput{
					MinCount: aws.Int32(1), MaxCount: aws.Int32(1),
					SubnetId:          aws.String(foreign[SubnetID]),
					TagSpecifications: nameTag(types.ResourceTypeInstance, "own-single"),
				})
				if err != nil {
					t.Fatalf("RunInstances: %v", err)
				}
				return aws.ToString(out.Instances[0].InstanceId)
			},
		},
		{
			name: "security group with this name in another vpc",
			prop: SecurityGroupID,
			replacement: func(t *testing.T, f *awsfake.Fake, own, foreign map[string]string) string {
				out, err := f.EC2.CreateSecurityGroup(context.Background(), &ec2.CreateSecurityGroupInput{
					GroupName:         aws.String("own-single"),
					VpcId:             aws.String(foreign[VpcID]),
					TagSpecifications: nameTag(types.ResourceTypeSecurityGroup, "own-single"),
				})
				if err != nil {
					t.Fatalf("CreateSecurityGroup: %v", err)
				}
				return aws.ToString(out.GroupId)
			},
		},
		{
			name: "internet gateway with this name attached to another vpc",
			prop: InternetGwID,
			replacement: func(t *testing.T, f *awsfake.Fake, own, foreign map[string]string) string {
				out, err := f.EC2.CreateInternetGateway(context.Background(), &ec2.CreateInternetGatewayInput{
					TagSpecifications: nameTag(types.ResourceTypeInternetGateway, "own-single"),
				})
				if err != nil {
					t.Fatalf("CreateInternetGateway: %v", err)
				}
				id := aws.ToString(out.InternetGateway.InternetGatewayId)
				if _, err := f.EC2.AttachInternetGateway(context.Background(), &ec2.AttachInternetGatewayInput{
					InternetGatewayId: aws.String(id),
					VpcId:             aws.String(foreign[VpcID]),
				}); err != nil {
					t.Fatalf("AttachInternetGateway: %v", err)
				}
				return id
			},
		},
		{
			name: "detached internet gateway of another environment",
			prop: InternetGwID,
			replacement: func(t *testing.T, f *awsfake.Fake, own, foreign map[string]string) string {
				out, err := f.EC2.CreateInternetGateway(context.Background(), &ec2.CreateInternetGatewayInput{
					TagSpecifications: nameTag(types.ResourceTypeInternetGateway, "foreign-single"),
				})
				if err != nil {
					t.Fatalf("CreateInternetGateway: %v", err)
				}
				return aws.ToString(out.InternetGateway.InternetGatewayId)
			},
		},
		{
			name: "instance of another environment in this vpc",
			prop: InstanceID,
			replacement: func(t *testing.T, f *awsfake.Fake, own, foreign map[string]string) string {
				out, err := f.EC2.RunInstances(context.Background(), &ec2.RunInstancesInput{
					MinCount: aws.Int32(1), MaxCount: aws.Int32(1),
					SubnetId:          aws.String(own[SubnetID]),
					TagSpecifications: nameTag(types.ResourceTypeInstance, "foreign-single"),
				})
				if err != nil {
					t.Fatalf("RunInstances: %v", err)
				}
				return aws.ToString(out.Instances[0].InstanceId)
			},
		},
		{
			name: "subnet with this name in another vpc",
			prop: SubnetID,
			replacement: func(t *testing.T, f *awsfake.Fake, own, foreign map[string]string) string {
				out, err := f.EC2.CreateSubnet(context.Background(), &ec2.CreateSubnetInput{
					VpcId:             aws.String(foreign[VpcID]),
					CidrBlock:         aws.String("10.0.200.0/24"),
					TagSpecifications: nameTag(types.ResourceTypeSubnet, "own-single"),
				})
				if err != nil {
					t.Fatalf("CreateSubnet: %v", err)
				}
				return aws.ToString(out.Subnet.SubnetId)
			},
		},
		{
			name: "route table with this name in another vpc",
			prop: RouteTable,
			replacement: func(t *testing.T, f *awsfake.Fake, own, foreign map[string]string) string {
				out, err := f.EC2.CreateRouteTable(context.Background(), &ec2.CreateRouteTableInput{
					VpcId:             aws.String(foreign[VpcID]),
					TagSpecifications: nameTag(types.ResourceTypeRouteTable, "own-single"),
				})
				if err != nil {
					t.Fatalf("CreateRouteTable: %v", err)
				}
				return aws.ToString(out.RouteTable.RouteTableId)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := awsfake.New()
			foreignCache := createEnv(t, f, singleNodeEnv("foreign-single"))
			own := singleNodeEnv("own-single")
			ownCache := createEnv(t, f, own)

			replacement := tt.replacement(t, f, cacheProps(t, ownCache), cacheProps(t, foreignCache))
			setCacheProp(t, ownCache, tt.prop, replacement)
			before := liveResources(f)

			mark := f.Store.CallCount()
			err := newDeleteTestProvider(t, f, own, ownCache).Delete()
			if err == nil {
				t.Fatal("Delete succeeded, want an error naming " + replacement)
			}
			var named resourceIDError
			if !errors.As(err, &named) {
				t.Fatalf("Delete error %q (%T) does not name a resource", err, err)
			}
			if named.ResourceID() != replacement {
				t.Errorf("error names %q, want %q: %v", named.ResourceID(), replacement, err)
			}
			assertRequests(t, requestsSince(f, mark), nil)
			assertLive(t, f, before, "after refused delete")
		})
	}
}

// TestDelete_RefusesClusterResourceOfAnotherEnvironment replaces one
// recorded ID that only an HA cluster records with the matching resource of
// another HA cluster. Delete must name that resource in a typed error and
// change nothing.
func TestDelete_RefusesClusterResourceOfAnotherEnvironment(t *testing.T) {
	for _, prop := range []string{PublicSubnetID, PublicRouteTable, CPSecurityGroupID, WorkerSecurityGroupID} {
		t.Run(prop+" of another environment", func(t *testing.T) {
			f := awsfake.New()
			foreignCache := createEnv(t, f, haClusterEnv("foreign-ha"))
			own := haClusterEnv("own-ha")
			ownCache := createEnv(t, f, own)

			replacement := cacheProps(t, foreignCache)[prop]
			if replacement == "" || replacement == cacheProps(t, ownCache)[prop] {
				t.Fatalf("the clusters do not record distinct %s IDs: %q", prop, replacement)
			}
			setCacheProp(t, ownCache, prop, replacement)
			before := liveResources(f)

			mark := f.Store.CallCount()
			err := newDeleteTestProvider(t, f, own, ownCache).Delete()
			var named resourceIDError
			if !errors.As(err, &named) || named.ResourceID() != replacement {
				t.Fatalf("Delete error = %v, want an error naming %s", err, replacement)
			}
			assertRequests(t, requestsSince(f, mark), nil)
			assertLive(t, f, before, "after refused delete")
		})
	}
}

// foreignProp returns the other environment's ID for prop.
func foreignProp(prop string) func(*testing.T, *awsfake.Fake, map[string]string, map[string]string) string {
	return func(_ *testing.T, _ *awsfake.Fake, _, foreign map[string]string) string {
		return foreign[prop]
	}
}

// nameTag returns a tag specification with only a Name tag.
func nameTag(resourceType types.ResourceType, name string) []types.TagSpecification {
	return []types.TagSpecification{{
		ResourceType: resourceType,
		Tags:         []types.Tag{{Key: aws.String("Name"), Value: aws.String(name)}},
	}}
}

// TestDelete_DescribeErrorStopsBeforeAnyRequest: when Delete cannot describe
// a recorded resource it cannot tell whose it is, so it must fail without
// changing anything.
func TestDelete_DescribeErrorStopsBeforeAnyRequest(t *testing.T) {
	tests := []struct {
		method   string
		resource string
		prop     string
	}{
		{method: "DescribeVpcs", resource: "VPC", prop: VpcID},
		{method: "DescribeSubnets", resource: "subnet", prop: SubnetID},
		{method: "DescribeInternetGateways", resource: "Internet Gateway", prop: InternetGwID},
		{method: "DescribeRouteTables", resource: "route table", prop: RouteTable},
		{method: "DescribeSecurityGroups", resource: "security group", prop: SecurityGroupID},
		{method: "DescribeInstances", resource: "instance", prop: InstanceID},
	}
	for _, tt := range tests {
		t.Run(tt.method, func(t *testing.T) {
			f := awsfake.New()
			createEnv(t, f, singleNodeEnv("foreign-single"))
			own := singleNodeEnv("own-single")
			ownCache := createEnv(t, f, own)
			before := liveResources(f)

			f.Store.FailNext(tt.method, errors.New("Throttling: Rate exceeded"))
			mark := f.Store.CallCount()
			err := newDeleteTestProvider(t, f, own, ownCache).Delete()
			want := fmt.Sprintf("error verifying AWS resources recorded in the cache: error describing %s %s: Throttling: Rate exceeded",
				tt.resource, cacheProps(t, ownCache)[tt.prop])
			if err == nil || err.Error() != want {
				t.Fatalf("Delete error = %v, want %q", err, want)
			}
			assertRequests(t, requestsSince(f, mark), nil)
			assertLive(t, f, before, "after failed delete")
		})
	}
}

// TestDelete_RefusesCacheWithoutEnvironmentName: a cache file that records no
// environment name gives no name to check resources against, so Delete must
// change nothing.
func TestDelete_RefusesCacheWithoutEnvironmentName(t *testing.T) {
	f := awsfake.New()
	own := singleNodeEnv("own-single")
	ownCache := createEnv(t, f, own)
	recorded := readCache(t, ownCache)
	recorded.Name = ""
	if err := update(&recorded, ownCache); err != nil {
		t.Fatalf("write cache %s: %v", ownCache, err)
	}
	before := liveResources(f)

	mark := f.Store.CallCount()
	err := newDeleteTestProvider(t, f, own, ownCache).Delete()
	want := fmt.Sprintf(`error verifying AWS resources recorded in the cache: VPC %s does not belong to environment "": the cache file records no environment name; no resources were deleted`,
		cacheProps(t, ownCache)[VpcID])
	if err == nil || err.Error() != want {
		t.Fatalf("Delete error = %v, want %q", err, want)
	}
	assertRequests(t, requestsSince(f, mark), nil)
	assertLive(t, f, before, "after refused delete")
}

// TestDelete_TargetGroupSelection checks which target group an HA cluster
// delete removes when other target groups resemble the cluster's own.
func TestDelete_TargetGroupSelection(t *testing.T) {
	const ownName = "tg-own"
	ownTGName := ownName + "-k8s-tg"

	// setup creates a foreign and an own HA cluster and returns the own
	// cluster's cache file, the environment it records, and its load balancer.
	setup := func(t *testing.T) (*awsfake.Fake, v1alpha1.Environment, string, clusterNLB) {
		f := awsfake.New()
		createEnv(t, f, haClusterEnv("tg-foreign"))
		ownCache := createEnv(t, f, haClusterEnv(ownName))
		return f, readCache(t, ownCache), ownCache, findClusterNLB(t, f, ownCache)
	}
	// decoy creates a target group and, when attach is set, lists it as
	// attached to the own load balancer.
	decoy := func(t *testing.T, f *awsfake.Fake, name, vpcID string, attachTo string) string {
		out, err := f.ELBv2.CreateTargetGroup(context.Background(), &elasticloadbalancingv2.CreateTargetGroupInput{
			Name: aws.String(name), VpcId: aws.String(vpcID),
		})
		if err != nil {
			t.Fatalf("CreateTargetGroup: %v", err)
		}
		arn := aws.ToString(out.TargetGroups[0].TargetGroupArn)
		if attachTo != "" {
			f.Store.TargetGroups[arn].LoadBalancerArns = []string{attachTo}
		}
		return arn
	}
	// dropOwnTargetGroup removes the cluster's own target group, as if an
	// earlier delete had removed it.
	dropOwnTargetGroup := func(t *testing.T, f *awsfake.Fake, nlb clusterNLB) {
		if _, err := f.ELBv2.DeleteTargetGroup(context.Background(), &elasticloadbalancingv2.DeleteTargetGroupInput{
			TargetGroupArn: aws.String(nlb.tgArn),
		}); err != nil {
			t.Fatalf("DeleteTargetGroup: %v", err)
		}
	}

	t.Run("same-name target group in another vpc attached to the load balancer is left", func(t *testing.T) {
		f, own, ownCache, nlb := setup(t)
		foreignVPC := ""
		for id := range f.Store.Vpcs {
			if id != cacheProps(t, ownCache)[VpcID] {
				foreignVPC = id
			}
		}
		dropOwnTargetGroup(t, f, nlb)
		decoyArn := decoy(t, f, ownTGName, foreignVPC, nlb.lbArn)

		if err := newDeleteTestProvider(t, f, own, ownCache).Delete(); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if _, ok := f.Store.TargetGroups[decoyArn]; !ok {
			t.Errorf("target group %s in another vpc was deleted", decoyArn)
		}
		if _, ok := f.Store.LoadBalancers[nlb.lbArn]; ok {
			t.Errorf("own load balancer %s was not deleted", nlb.lbArn)
		}
	})

	t.Run("target group with another name attached to the load balancer is left", func(t *testing.T) {
		f, own, ownCache, nlb := setup(t)
		dropOwnTargetGroup(t, f, nlb)
		decoyArn := decoy(t, f, "unrelated-k8s-tg", cacheProps(t, ownCache)[VpcID], nlb.lbArn)

		if err := newDeleteTestProvider(t, f, own, ownCache).Delete(); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if _, ok := f.Store.TargetGroups[decoyArn]; !ok {
			t.Errorf("target group %s with another name was deleted", decoyArn)
		}
	})

	t.Run("same-name target group not attached to the load balancer is left", func(t *testing.T) {
		f, own, ownCache, nlb := setup(t)
		decoyArn := decoy(t, f, ownTGName, cacheProps(t, ownCache)[VpcID], "")

		if err := newDeleteTestProvider(t, f, own, ownCache).Delete(); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if _, ok := f.Store.TargetGroups[decoyArn]; !ok {
			t.Errorf("unattached target group %s was deleted", decoyArn)
		}
		if _, ok := f.Store.TargetGroups[nlb.tgArn]; ok {
			t.Errorf("own target group %s was not deleted", nlb.tgArn)
		}
	})

	t.Run("describe target groups error is returned before any request", func(t *testing.T) {
		f, own, ownCache, _ := setup(t)
		before := liveResources(f)
		f.Store.FailNext("DescribeTargetGroups", errors.New("Throttling: Rate exceeded"))

		mark := f.Store.CallCount()
		err := newDeleteTestProvider(t, f, own, ownCache).Delete()
		if err == nil || !strings.Contains(err.Error(), "Throttling: Rate exceeded") {
			t.Fatalf("Delete error = %v, want the DescribeTargetGroups error", err)
		}
		assertRequests(t, requestsSince(f, mark), nil)
		assertLive(t, f, before, "after failed delete")
	})

	t.Run("describe load balancers error is returned before any request", func(t *testing.T) {
		f, own, ownCache, _ := setup(t)
		before := liveResources(f)
		f.Store.FailNext("DescribeLoadBalancers", errors.New("Throttling: Rate exceeded"))

		mark := f.Store.CallCount()
		err := newDeleteTestProvider(t, f, own, ownCache).Delete()
		const want = "error verifying AWS resources recorded in the cache: error describing load balancers: Throttling: Rate exceeded"
		if err == nil || err.Error() != want {
			t.Fatalf("Delete error = %v, want %q", err, want)
		}
		assertRequests(t, requestsSince(f, mark), nil)
		assertLive(t, f, before, "after failed delete")
	})

	t.Run("load balancer with this name in another vpc stops the delete", func(t *testing.T) {
		f, own, ownCache, nlb := setup(t)
		ownVPC := cacheProps(t, ownCache)[VpcID]
		foreignSubnet, foreignVPC := "", ""
		for id, sn := range f.Store.Subnets {
			if vpc := aws.ToString(sn.VpcId); vpc != ownVPC {
				foreignSubnet, foreignVPC = id, vpc
			}
		}
		if _, err := f.ELBv2.DeleteLoadBalancer(context.Background(), &elasticloadbalancingv2.DeleteLoadBalancerInput{
			LoadBalancerArn: aws.String(nlb.lbArn),
		}); err != nil {
			t.Fatalf("DeleteLoadBalancer: %v", err)
		}
		out, err := f.ELBv2.CreateLoadBalancer(context.Background(), &elasticloadbalancingv2.CreateLoadBalancerInput{
			Name: aws.String(ownName + "-nlb"), Subnets: []string{foreignSubnet},
		})
		if err != nil {
			t.Fatalf("CreateLoadBalancer: %v", err)
		}
		decoy := out.LoadBalancers[0]
		recorded := readCache(t, ownCache)
		recorded.Status.Cluster.LoadBalancerDNS = aws.ToString(decoy.DNSName)
		if err := update(&recorded, ownCache); err != nil {
			t.Fatalf("write cache %s: %v", ownCache, err)
		}
		before := liveResources(f)

		mark := f.Store.CallCount()
		err = newDeleteTestProvider(t, f, own, ownCache).Delete()
		want := fmt.Sprintf(`error verifying AWS resources recorded in the cache: load balancer %s does not belong to environment %q: it is in VPC %q, the cache file records VPC %q; no resources were deleted`,
			aws.ToString(decoy.LoadBalancerArn), ownName, foreignVPC, ownVPC)
		if err == nil || err.Error() != want {
			t.Fatalf("Delete error = %v, want %q", err, want)
		}
		assertRequests(t, requestsSince(f, mark), nil)
		assertLive(t, f, before, "after refused delete")
	})
}

// TestDelete_GoneResourcesCountAsDeleted: resources already removed are not
// requested again, so a second Delete changes nothing.
func TestDelete_GoneResourcesCountAsDeleted(t *testing.T) {
	t.Run("second delete makes no requests", func(t *testing.T) {
		f := awsfake.New()
		createEnv(t, f, singleNodeEnv("foreign-single"))
		foreign := liveResources(f)
		own := singleNodeEnv("own-single")
		ownCache := createEnv(t, f, own)

		if err := newDeleteTestProvider(t, f, own, ownCache).Delete(); err != nil {
			t.Fatalf("first Delete: %v", err)
		}
		mark := f.Store.CallCount()
		if err := newDeleteTestProvider(t, f, own, ownCache).Delete(); err != nil {
			t.Fatalf("second Delete: %v", err)
		}
		assertRequests(t, requestsSince(f, mark), nil)
		assertLive(t, f, foreign, "after second delete")
	})

	t.Run("delete skips resources removed out of band", func(t *testing.T) {
		f := awsfake.New()
		createEnv(t, f, singleNodeEnv("foreign-single"))
		foreign := liveResources(f)
		own := singleNodeEnv("own-single")
		ownCache := createEnv(t, f, own)
		props := cacheProps(t, ownCache)

		if _, err := f.EC2.TerminateInstances(context.Background(), &ec2.TerminateInstancesInput{
			InstanceIds: []string{props[InstanceID]},
		}); err != nil {
			t.Fatalf("TerminateInstances: %v", err)
		}
		if _, err := f.EC2.DeleteSubnet(context.Background(), &ec2.DeleteSubnetInput{
			SubnetId: aws.String(props[SubnetID]),
		}); err != nil {
			t.Fatalf("DeleteSubnet: %v", err)
		}

		mark := f.Store.CallCount()
		if err := newDeleteTestProvider(t, f, own, ownCache).Delete(); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		assertRequests(t, requestsSince(f, mark), []string{
			"DeleteSecurityGroup " + props[SecurityGroupID],
			"DeleteRouteTable " + props[RouteTable],
			"DetachInternetGateway " + props[InternetGwID] + " " + props[VpcID],
			"DeleteInternetGateway " + props[InternetGwID],
			"DeleteVpc " + props[VpcID],
		})
		assertLive(t, f, foreign, "after delete")
	})
}

// TestDelete_NATGatewayAndElasticIP covers the NAT Gateway and the Elastic IP
// createNATGateway allocates for it.
func TestDelete_NATGatewayAndElasticIP(t *testing.T) {
	type envs struct {
		f            *awsfake.Fake
		own          v1alpha1.Environment
		ownCache     string
		props        map[string]string
		foreign      v1alpha1.Environment
		foreignCache string
	}
	// setup creates a foreign and an own single-node environment, gives the
	// own one a NAT Gateway with an Elastic IP, and records both in its cache.
	setup := func(t *testing.T) envs {
		e := envs{f: awsfake.New(), foreign: singleNodeEnv("foreign-single"), own: singleNodeEnv("own-single")}
		e.foreignCache = createEnv(t, e.f, e.foreign)
		e.ownCache = createEnv(t, e.f, e.own)
		nat := &AWS{PublicSubnetid: cacheProps(t, e.ownCache)[SubnetID]}
		if err := newDeleteTestProvider(t, e.f, e.own, e.ownCache).createNATGateway(nat); err != nil {
			t.Fatalf("createNATGateway: %v", err)
		}
		setCacheProp(t, e.ownCache, NatGatewayID, nat.NatGatewayid)
		setCacheProp(t, e.ownCache, EIPAllocationID, nat.EIPAllocationid)
		e.props = cacheProps(t, e.ownCache)
		return e
	}
	// withNAT is the single-node request list with the NAT Gateway and
	// Elastic IP requests in the place deleteVPCResources makes them.
	withNAT := func(props map[string]string, release bool) []string {
		reqs := singleNodeDeleteRequests(props)
		natReqs := []string{"DeleteNatGateway " + props[NatGatewayID]}
		if release {
			natReqs = append(natReqs, "ReleaseAddress "+props[EIPAllocationID])
		}
		// After TerminateInstances and DeleteSecurityGroup.
		return slices.Concat(reqs[:2], natReqs, reqs[2:])
	}

	t.Run("own NAT Gateway and Elastic IP are deleted", func(t *testing.T) {
		e := setup(t)
		mark := e.f.Store.CallCount()
		if err := newDeleteTestProvider(t, e.f, e.own, e.ownCache).Delete(); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		assertRequests(t, requestsSince(e.f, mark), withNAT(e.props, true))
	})

	t.Run("Elastic IP the NAT Gateway does not use is not released", func(t *testing.T) {
		e := setup(t)
		other, err := e.f.EC2.AllocateAddress(context.Background(), &ec2.AllocateAddressInput{})
		if err != nil {
			t.Fatalf("AllocateAddress: %v", err)
		}
		otherID := aws.ToString(other.AllocationId)
		setCacheProp(t, e.ownCache, EIPAllocationID, otherID)

		mark := e.f.Store.CallCount()
		if err := newDeleteTestProvider(t, e.f, e.own, e.ownCache).Delete(); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		assertRequests(t, requestsSince(e.f, mark), withNAT(e.props, false))
		if _, ok := e.f.Store.Addresses[otherID]; !ok {
			t.Errorf("Elastic IP %s the NAT Gateway does not use was released", otherID)
		}
	})

	t.Run("retry releases the Elastic IP of the deleted NAT Gateway", func(t *testing.T) {
		e := setup(t)
		e.f.Store.RetainDeletedNatGateways()
		eip := e.props[EIPAllocationID]
		e.f.Store.FailNext("ReleaseAddress", errors.New("Throttling: Rate exceeded"))

		err := newDeleteTestProvider(t, e.f, e.own, e.ownCache).Delete()
		want := "error destroying AWS resources: failed to delete VPC resources: error releasing Elastic IP " +
			eip + ": Throttling: Rate exceeded"
		if err == nil || err.Error() != want {
			t.Fatalf("first Delete error = %v, want %q", err, want)
		}
		if state := e.f.Store.NatGateways[e.props[NatGatewayID]].State; state != types.NatGatewayStateDeleted {
			t.Fatalf("NAT Gateway state after the first Delete = %q, want %q", state, types.NatGatewayStateDeleted)
		}

		mark := e.f.Store.CallCount()
		if err := newDeleteTestProvider(t, e.f, e.own, e.ownCache).Delete(); err != nil {
			t.Fatalf("retried Delete: %v", err)
		}
		reqs := singleNodeDeleteRequests(e.props)
		// The instance and the security group went in the first Delete.
		assertRequests(t, requestsSince(e.f, mark), slices.Concat([]string{"ReleaseAddress " + eip}, reqs[2:]))
		if _, ok := e.f.Store.Addresses[eip]; ok {
			t.Errorf("Elastic IP %s of the deleted NAT Gateway was not released", eip)
		}
	})

	t.Run("Elastic IP of another environment's deleted NAT Gateway is not released", func(t *testing.T) {
		e := setup(t)
		e.f.Store.RetainDeletedNatGateways()
		foreignNAT := &AWS{PublicSubnetid: cacheProps(t, e.foreignCache)[SubnetID]}
		if err := newDeleteTestProvider(t, e.f, e.foreign, e.foreignCache).createNATGateway(foreignNAT); err != nil {
			t.Fatalf("createNATGateway: %v", err)
		}
		if _, err := e.f.EC2.DeleteNatGateway(context.Background(), &ec2.DeleteNatGatewayInput{NatGatewayId: aws.String(foreignNAT.NatGatewayid)}); err != nil {
			t.Fatalf("DeleteNatGateway: %v", err)
		}
		setCacheProp(t, e.ownCache, NatGatewayID, foreignNAT.NatGatewayid)
		setCacheProp(t, e.ownCache, EIPAllocationID, foreignNAT.EIPAllocationid)

		mark := e.f.Store.CallCount()
		if err := newDeleteTestProvider(t, e.f, e.own, e.ownCache).Delete(); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		assertRequests(t, requestsSince(e.f, mark), singleNodeDeleteRequests(e.props))
		if _, ok := e.f.Store.Addresses[foreignNAT.EIPAllocationid]; !ok {
			t.Errorf("Elastic IP %s of another environment's NAT Gateway was released", foreignNAT.EIPAllocationid)
		}
	})

	t.Run("NAT Gateway of another environment stops the delete", func(t *testing.T) {
		e := setup(t)
		foreignNAT := &AWS{PublicSubnetid: cacheProps(t, e.foreignCache)[SubnetID]}
		if err := newDeleteTestProvider(t, e.f, e.foreign, e.foreignCache).createNATGateway(foreignNAT); err != nil {
			t.Fatalf("createNATGateway: %v", err)
		}
		setCacheProp(t, e.ownCache, NatGatewayID, foreignNAT.NatGatewayid)
		setCacheProp(t, e.ownCache, EIPAllocationID, foreignNAT.EIPAllocationid)
		before := liveResources(e.f)

		mark := e.f.Store.CallCount()
		err := newDeleteTestProvider(t, e.f, e.own, e.ownCache).Delete()
		var named resourceIDError
		if !errors.As(err, &named) || named.ResourceID() != foreignNAT.NatGatewayid {
			t.Fatalf("Delete error = %v, want an error naming %s", err, foreignNAT.NatGatewayid)
		}
		assertRequests(t, requestsSince(e.f, mark), nil)
		assertLive(t, e.f, before, "after refused delete")
	})

	t.Run("NAT Gateway with this name in another vpc stops the delete", func(t *testing.T) {
		e := setup(t)
		foreignProps := cacheProps(t, e.foreignCache)
		misplaced := &AWS{PublicSubnetid: foreignProps[SubnetID]}
		if err := newDeleteTestProvider(t, e.f, e.own, e.ownCache).createNATGateway(misplaced); err != nil {
			t.Fatalf("createNATGateway: %v", err)
		}
		setCacheProp(t, e.ownCache, NatGatewayID, misplaced.NatGatewayid)
		before := liveResources(e.f)

		mark := e.f.Store.CallCount()
		err := newDeleteTestProvider(t, e.f, e.own, e.ownCache).Delete()
		want := fmt.Sprintf(`error verifying AWS resources recorded in the cache: NAT Gateway %s does not belong to environment "own-single": it is in VPC %q, the cache file records VPC %q; no resources were deleted`,
			misplaced.NatGatewayid, foreignProps[VpcID], e.props[VpcID])
		if err == nil || err.Error() != want {
			t.Fatalf("Delete error = %v, want %q", err, want)
		}
		assertRequests(t, requestsSince(e.f, mark), nil)
		assertLive(t, e.f, before, "after refused delete")
	})

	t.Run("describe NAT Gateway error stops the delete", func(t *testing.T) {
		e := setup(t)
		before := liveResources(e.f)
		e.f.Store.FailNext("DescribeNatGateways", errors.New("Throttling: Rate exceeded"))

		mark := e.f.Store.CallCount()
		err := newDeleteTestProvider(t, e.f, e.own, e.ownCache).Delete()
		want := "error verifying AWS resources recorded in the cache: error describing NAT Gateway " +
			e.props[NatGatewayID] + ": Throttling: Rate exceeded"
		if err == nil || err.Error() != want {
			t.Fatalf("Delete error = %v, want %q", err, want)
		}
		assertRequests(t, requestsSince(e.f, mark), nil)
		assertLive(t, e.f, before, "after failed delete")
	})
}
