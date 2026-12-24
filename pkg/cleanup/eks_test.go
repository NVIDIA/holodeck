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

package cleanup_test

import (
	"context"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	elbtypes "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancing/types"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	elbv2types "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/cleanup"
)

const (
	testRegion  = "us-west-2"
	testCluster = "ci1-abc"
	// otherCluster is a second eks environment in the same region that a
	// teardown of testCluster must not touch.
	otherCluster = "ci2-other"
)

func noSleep(context.Context, time.Duration) error { return nil }

// testLogger returns a logger that discards its output.
func testLogger() *logger.FunLogger {
	log := logger.NewLogger()
	log.Out = io.Discard
	return log
}

// fakeClients returns the options that give a Cleaner every fake client of f.
func fakeClients(f *awsfake.Fake) []cleanup.CleanerOption {
	return []cleanup.CleanerOption{
		cleanup.WithEC2Client(f.EC2),
		cleanup.WithELBv2Client(f.ELBv2),
		cleanup.WithEKSClient(f.EKS),
		cleanup.WithIAMClient(f.IAM),
		cleanup.WithELBClient(f.ELB),
		cleanup.WithSTSClient(f.STS),
	}
}

// newTestCleaner returns a Cleaner over every fake client of f that never
// sleeps and polls the EKS waiters every millisecond.
func newTestCleaner(t *testing.T, f *awsfake.Fake, opts ...cleanup.CleanerOption) *cleanup.Cleaner {
	t.Helper()
	all := append(fakeClients(f), cleanup.WithSleep(noSleep), cleanup.WithEKSWaiterDelay(time.Millisecond))
	c, err := cleanup.New(testLogger(), testRegion, append(all, opts...)...)
	require.NoError(t, err)
	return c
}

// detachInternetGateway detaches s's internet gateway by hand, as if its
// attach never happened.
func detachInternetGateway(t *testing.T, f *awsfake.Fake, s v1alpha1.EKSStatus) {
	t.Helper()
	_, err := f.EC2.DetachInternetGateway(t.Context(), &ec2.DetachInternetGatewayInput{
		InternetGatewayId: aws.String(s.InternetGatewayID), VpcId: aws.String(s.VpcID),
	})
	require.NoError(t, err)
}

// startNodegroupDelete deletes testCluster's node group "ng" through the fake,
// which leaves it DELETING for the delete polls SeedEKSTransitions set.
func startNodegroupDelete(t *testing.T, f *awsfake.Fake) {
	t.Helper()
	_, err := f.EKS.DeleteNodegroup(t.Context(), &eks.DeleteNodegroupInput{
		ClusterName: aws.String(testCluster), NodegroupName: aws.String("ng"),
	})
	require.NoError(t, err)
}

// inputIDs returns, in call order, the ID that id reads from each recorded
// input of method.
func inputIDs[In any](f *awsfake.Fake, method string, id func(In) *string) []string {
	var ids []string
	for _, in := range f.Store.Inputs(method) {
		ids = append(ids, aws.ToString(id(in.(In))))
	}
	return ids
}

// workload is what a cluster's workloads leave in its VPC.
type workload struct {
	nlbARN      string
	classicName string
	volumeID    string
}

// seedWorkload adds to s's VPC an NLB with a listener and a target group and
// a Classic ELB named "<cluster>-classic", as type LoadBalancer Services
// create them, and an available volume tagged
// kubernetes.io/cluster/<cluster>=owned, as a PVC leaves it.
func seedWorkload(t *testing.T, f *awsfake.Fake, s v1alpha1.EKSStatus) workload {
	t.Helper()
	ctx := t.Context()
	// The tags are those the AWS Load Balancer Controller and the
	// Kubernetes cloud provider give what they make for the cluster.
	tg, err := f.ELBv2.CreateTargetGroup(ctx, &elasticloadbalancingv2.CreateTargetGroupInput{
		Name: aws.String(s.ClusterName + "-tg"), VpcId: aws.String(s.VpcID),
		Tags: []elbv2types.Tag{{Key: aws.String("elbv2.k8s.aws/cluster"), Value: aws.String(s.ClusterName)}},
	})
	require.NoError(t, err)
	lb, err := f.ELBv2.CreateLoadBalancer(ctx, &elasticloadbalancingv2.CreateLoadBalancerInput{
		Name: aws.String(s.ClusterName + "-nlb"), Subnets: s.SubnetIDs, Type: elbv2types.LoadBalancerTypeEnumNetwork,
		Tags: []elbv2types.Tag{{Key: aws.String("kubernetes.io/cluster/" + s.ClusterName), Value: aws.String("owned")}},
	})
	require.NoError(t, err)
	arn := aws.ToString(lb.LoadBalancers[0].LoadBalancerArn)
	// The real API derives the VPC from the subnets; the fake leaves it unset.
	f.Store.LoadBalancers[arn].VpcId = aws.String(s.VpcID)
	_, err = f.ELBv2.CreateListener(ctx, &elasticloadbalancingv2.CreateListenerInput{
		LoadBalancerArn: aws.String(arn),
		DefaultActions: []elbv2types.Action{{
			Type: elbv2types.ActionTypeEnumForward, TargetGroupArn: tg.TargetGroups[0].TargetGroupArn,
		}},
	})
	require.NoError(t, err)
	classic := s.ClusterName + "-classic"
	f.Store.SeedClassicLoadBalancer(s.VpcID, classic,
		elbtypes.Tag{Key: aws.String("kubernetes.io/cluster/" + s.ClusterName), Value: aws.String("owned")})
	return workload{nlbARN: arn, classicName: classic, volumeID: seedClusterVolume(f, s.ClusterName, "owned")}
}

// seedClusterVolume adds an available volume tagged
// kubernetes.io/cluster/<cluster>=<value> and returns its ID.
func seedClusterVolume(f *awsfake.Fake, cluster, value string) string {
	return f.Store.SeedVolume(ec2types.Volume{
		State: ec2types.VolumeStateAvailable,
		Tags:  []ec2types.Tag{{Key: aws.String("kubernetes.io/cluster/" + cluster), Value: aws.String(value)}},
	})
}

// counts is the fake's ResourceCounts with every kind zero except nonzero.
func counts(nonzero map[string]int) map[string]int {
	m := map[string]int{
		"vpcs": 0, "subnets": 0, "internetgateways": 0, "routetables": 0, "securitygroups": 0,
		"instances": 0, "natgateways": 0, "addresses": 0, "networkinterfaces": 0,
		"loadbalancers": 0, "targetgroups": 0, "listeners": 0,
		"clusters": 0, "nodegroups": 0, "roles": 0, "volumes": 0, "classicloadbalancers": 0,
	}
	maps.Copy(m, nonzero)
	return m
}

// seededEnvironment is what one SeedEKSEnvironment adds.
var seededEnvironment = map[string]int{
	"vpcs": 1, "subnets": 2, "internetgateways": 1, "routetables": 1, "clusters": 1, "nodegroups": 1, "roles": 2,
}

func accessDenied() error {
	return &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "denied"}
}

// TestTeardownEKSEmptiesStore: with the real API's route-table dependency
// on, a seeded environment plus what its workloads made (an NLB, a Classic
// ELB, an owned volume, a load-balancer security group) and a second
// recorded node group is torn down to an empty store.
// Mutations: delete the DisassociateRouteTable loop -> DependencyViolation ->
// RED; skip Classic ELBs -> the leak check names it -> RED; delete only the
// first recorded node group -> DeleteCluster fails ResourceInUse -> RED.
func TestTeardownEKSEmptiesStore(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := awsfake.New()
	f.Store.StrictDependencies()
	s := f.SeedEKSEnvironment(testRegion, testCluster)
	seedWorkload(t, f, s)
	_, err := f.EC2.CreateSecurityGroup(ctx, &ec2.CreateSecurityGroupInput{
		GroupName: aws.String("k8s-elb-x"), Description: aws.String("load balancer"), VpcId: aws.String(s.VpcID),
	})
	require.NoError(t, err)
	f.Store.SeedEKSTransitions(0, 1) // the second node group is ACTIVE
	_, err = f.EKS.CreateNodegroup(ctx, &eks.CreateNodegroupInput{
		ClusterName: aws.String(testCluster), NodegroupName: aws.String("second"),
		NodeRole: aws.String("arn:aws:iam::123456789012:role/holodeck/" + s.NodeRoleName), Subnets: s.SubnetIDs,
	})
	require.NoError(t, err)
	s.NodeGroups = append(s.NodeGroups, "second")

	require.NoError(t, newTestCleaner(t, f).TeardownEKS(t.Context(), &s, testCluster))
	require.True(t, f.Store.Empty(), "%v", f.Store.ResourceCounts())
}

// TestTeardownEKSDeletesTheTargetGroupsOfALoadBalancer: in the ELBv2 API a
// target group lists a load balancer only while one of its listeners
// forwards to it, which the fake follows with StrictLoadBalancers. The
// teardown deletes the workload's target group, so it lists the load
// balancer's target groups before it deletes the listeners.
// Mutation: list the target groups after the listener deletes -> none
// listed, DeleteTargetGroup never called -> RED.
func TestTeardownEKSDeletesTheTargetGroupsOfALoadBalancer(t *testing.T) {
	t.Parallel()
	f := awsfake.New()
	f.Store.StrictDependencies()
	f.Store.StrictLoadBalancers()
	s := f.SeedEKSEnvironment(testRegion, testCluster)
	seedWorkload(t, f, s)
	tgs := slices.Collect(maps.Keys(f.Store.TargetGroups))
	require.Len(t, tgs, 1)

	require.NoError(t, newTestCleaner(t, f).TeardownEKS(t.Context(), &s, testCluster))

	assert.Equal(t, tgs, inputIDs(f, "DeleteTargetGroup",
		func(in *elasticloadbalancingv2.DeleteTargetGroupInput) *string { return in.TargetGroupArn }))
	assert.True(t, f.Store.Empty(), "%v", f.Store.ResourceCounts())
}

// TestTeardownEKSDeletesTheTargetGroupsOfALoadBalancerItCannotDelete: when
// the load balancer delete fails after its listener deletes, no listener
// forwards to the target group any more, so no later list finds it through
// the load balancer that stays. The teardown still deletes the group. The
// load balancer keeps its subnets, so the leak check names the three, and a
// rerun deletes them and empties the store.
// Mutation: skip the target group deletes after a failed load balancer
// delete -> the group stays after the rerun -> RED.
func TestTeardownEKSDeletesTheTargetGroupsOfALoadBalancerItCannotDelete(t *testing.T) {
	t.Parallel()
	f := awsfake.New()
	f.Store.StrictDependencies()
	f.Store.StrictLoadBalancers()
	s := f.SeedEKSEnvironment(testRegion, testCluster)
	w := seedWorkload(t, f, s)
	tgs := slices.Collect(maps.Keys(f.Store.TargetGroups))
	require.Len(t, tgs, 1)
	f.Store.FailNext("DeleteLoadBalancer", &smithy.GenericAPIError{Code: "Throttling", Message: "Rate exceeded"})
	c := newTestCleaner(t, f)

	err := c.TeardownEKS(t.Context(), &s, testCluster)

	require.Len(t, s.SubnetIDs, 2)
	require.EqualError(t, err, "leak check failed: load balancer "+w.nlbARN+" still exists; "+
		"leak check failed: subnet "+s.SubnetIDs[0]+" still exists; "+
		"leak check failed: subnet "+s.SubnetIDs[1]+" still exists")
	assert.Equal(t, tgs, inputIDs(f, "DeleteTargetGroup",
		func(in *elasticloadbalancingv2.DeleteTargetGroupInput) *string { return in.TargetGroupArn }))
	assert.Empty(t, f.Store.TargetGroups)
	assert.Contains(t, f.Store.LoadBalancers, w.nlbARN)
	assert.Empty(t, f.Store.Listeners)

	require.NoError(t, c.TeardownEKS(t.Context(), &s, testCluster))
	assert.True(t, f.Store.Empty(), "%v", f.Store.ResourceCounts())
}

// TestTeardownEKSStopsTheTargetGroupRetryWhenItsWaitEnds: when the wait
// before deleting a target group still in use again ends with the
// context's error, the teardown deletes the group no more and fails with
// that error.
// Mutation: ignore the failed wait -> the retry deletes the group and the
// teardown returns nil -> RED.
func TestTeardownEKSStopsTheTargetGroupRetryWhenItsWaitEnds(t *testing.T) {
	t.Parallel()
	f := awsfake.New()
	f.Store.StrictDependencies()
	f.Store.StrictLoadBalancers()
	s := f.SeedEKSEnvironment(testRegion, testCluster)
	seedWorkload(t, f, s)
	tgs := slices.Collect(maps.Keys(f.Store.TargetGroups))
	require.Len(t, tgs, 1)
	f.Store.FailNext("DeleteTargetGroup", &smithy.GenericAPIError{
		Code: "ResourceInUse", Message: "Target group is currently in use by a listener or a rule",
	})
	// Only the 10s retry wait ends early; the 30s decommission wait passes.
	c := newTestCleaner(t, f, cleanup.WithSleep(func(_ context.Context, d time.Duration) error {
		if d == 10*time.Second {
			return context.Canceled
		}
		return nil
	}))

	err := c.TeardownEKS(t.Context(), &s, testCluster)

	require.EqualError(t, err, "teardown eks cluster "+testCluster+": delete load balancers: delete target group "+
		tgs[0]+": wait to retry: context canceled")
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, tgs, inputIDs(f, "DeleteTargetGroup",
		func(in *elasticloadbalancingv2.DeleteTargetGroupInput) *string { return in.TargetGroupArn }))
	assert.Contains(t, f.Store.TargetGroups, tgs[0])
}

// addForward adds to s's VPC a target group named name and a listener on
// port of the load balancer lbARN that forwards to it, as a Service port
// does, and returns the target group's ARN.
func addForward(t *testing.T, f *awsfake.Fake, s v1alpha1.EKSStatus, lbARN, name string, port int32) string {
	t.Helper()
	tg, err := f.ELBv2.CreateTargetGroup(t.Context(), &elasticloadbalancingv2.CreateTargetGroupInput{
		Name: aws.String(name), VpcId: aws.String(s.VpcID), Port: aws.Int32(port),
	})
	require.NoError(t, err)
	arn := tg.TargetGroups[0].TargetGroupArn
	_, err = f.ELBv2.CreateListener(t.Context(), &elasticloadbalancingv2.CreateListenerInput{
		LoadBalancerArn: aws.String(lbARN), Port: aws.Int32(port),
		DefaultActions: []elbv2types.Action{{Type: elbv2types.ActionTypeEnumForward, TargetGroupArn: arn}},
	})
	require.NoError(t, err)
	return aws.ToString(arn)
}

// TestTeardownEKSTriesEveryTargetGroupOfALoadBalancer: a Service with ports
// 80 and 443 gets an NLB with a target group per port. When the delete of
// the first group, or of both, fails, the teardown still tries the other,
// then fails naming each group that stays, one per line. A denied delete
// stops the cleanup at that write (stopsCleanup), so the failure here is a
// throttled one. The fake lists target groups in map order, so the failed
// groups are the first ones deleted.
// Mutations: return at the first failed target group delete -> the second
// group is never deleted -> RED; return the first failed delete alone -> the
// error leaves out the second failed group -> RED.
func TestTeardownEKSTriesEveryTargetGroupOfALoadBalancer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		failed int
	}{
		{"the first delete fails", 1},
		{"both deletes fail", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := awsfake.New()
			f.Store.StrictDependencies()
			f.Store.StrictLoadBalancers()
			s := f.SeedEKSEnvironment(testRegion, testCluster)
			w := seedWorkload(t, f, s)
			addForward(t, f, s, w.nlbARN, s.ClusterName+"-tg-443", 443)
			tgs := slices.Collect(maps.Keys(f.Store.TargetGroups))
			require.Len(t, tgs, 2)
			for range tc.failed {
				f.Store.FailNext("DeleteTargetGroup", &smithy.GenericAPIError{Code: "Throttling", Message: "Rate exceeded"})
			}

			err := newTestCleaner(t, f).TeardownEKS(t.Context(), &s, testCluster)

			deleted := inputIDs(f, "DeleteTargetGroup",
				func(in *elasticloadbalancingv2.DeleteTargetGroupInput) *string { return in.TargetGroupArn })
			require.ElementsMatch(t, tgs, deleted)
			failed := deleted[:tc.failed]
			var lines []string
			for _, arn := range failed {
				lines = append(lines, "delete target group "+arn+": api error Throttling: Rate exceeded")
			}
			require.EqualError(t, err, "teardown eks cluster "+testCluster+": delete load balancers: "+
				strings.Join(lines, "\n"))
			assert.ElementsMatch(t, failed, slices.Collect(maps.Keys(f.Store.TargetGroups)))
			assert.NotContains(t, f.Store.LoadBalancers, w.nlbARN)
			assert.Empty(t, f.Store.Listeners)
		})
	}
}

// TestTeardownEKSTriesEveryLoadBalancer: with two NLBs in the VPC, each
// with a listener and a target group, a failed target group list keeps the
// load balancer it was for. When the first list, or both, fail, the
// teardown still deletes the other load balancer with its target group and
// waits for its network interfaces, then fails naming each one kept, one per
// line. A rerun deletes the rest. The fake lists load balancers in map
// order, so the kept ones are the first ones listed.
// Mutations: return at the first failed target group list -> the other load
// balancer is never listed -> RED; return the first failed list alone -> the
// error leaves out the second load balancer kept -> RED.
func TestTeardownEKSTriesEveryLoadBalancer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		failed int
		slept  []time.Duration
	}{
		{"the first list fails", 1, []time.Duration{30 * time.Second}},
		{"both lists fail", 2, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := awsfake.New()
			f.Store.StrictDependencies()
			f.Store.StrictLoadBalancers()
			s := f.SeedEKSEnvironment(testRegion, testCluster)
			w := seedWorkload(t, f, s)
			tgs := slices.Collect(maps.Keys(f.Store.TargetGroups))
			require.Len(t, tgs, 1)
			lb, err := f.ELBv2.CreateLoadBalancer(t.Context(), &elasticloadbalancingv2.CreateLoadBalancerInput{
				Name: aws.String(s.ClusterName + "-nlb-2"), Subnets: s.SubnetIDs, Type: elbv2types.LoadBalancerTypeEnumNetwork,
			})
			require.NoError(t, err)
			second := aws.ToString(lb.LoadBalancers[0].LoadBalancerArn)
			// The real API derives the VPC from the subnets; the fake leaves it unset.
			f.Store.LoadBalancers[second].VpcId = aws.String(s.VpcID)
			tgOf := map[string]string{
				w.nlbARN: tgs[0],
				second:   addForward(t, f, s, second, s.ClusterName+"-tg-2", 80),
			}
			tgsOf := func(lbs []string) []string {
				var arns []string
				for _, lb := range lbs {
					arns = append(arns, tgOf[lb])
				}
				return arns
			}
			for range tc.failed {
				f.Store.FailNext("DescribeTargetGroups", &smithy.GenericAPIError{Code: "Throttling", Message: "Rate exceeded"})
			}
			var slept []time.Duration
			c := newTestCleaner(t, f, cleanup.WithSleep(func(_ context.Context, d time.Duration) error {
				slept = append(slept, d)
				return nil
			}))

			err = c.TeardownEKS(t.Context(), &s, testCluster)

			listed := inputIDs(f, "DescribeTargetGroups",
				func(in *elasticloadbalancingv2.DescribeTargetGroupsInput) *string { return in.LoadBalancerArn })
			require.ElementsMatch(t, []string{w.nlbARN, second}, listed)
			kept, others := listed[:tc.failed], listed[tc.failed:]
			var lines []string
			for _, arn := range kept {
				lines = append(lines, "describe target groups of load balancer "+arn+": api error Throttling: Rate exceeded")
			}
			require.EqualError(t, err, "teardown eks cluster "+testCluster+": delete load balancers: "+
				strings.Join(lines, "\n"))
			assert.ElementsMatch(t, others, inputIDs(f, "DeleteLoadBalancer",
				func(in *elasticloadbalancingv2.DeleteLoadBalancerInput) *string { return in.LoadBalancerArn }))
			assert.ElementsMatch(t, tgsOf(others), inputIDs(f, "DeleteTargetGroup",
				func(in *elasticloadbalancingv2.DeleteTargetGroupInput) *string { return in.TargetGroupArn }))
			assert.ElementsMatch(t, kept, slices.Collect(maps.Keys(f.Store.LoadBalancers)))
			assert.ElementsMatch(t, tgsOf(kept), slices.Collect(maps.Keys(f.Store.TargetGroups)))
			assert.Len(t, f.Store.Listeners, tc.failed)
			assert.Equal(t, tc.slept, slept)

			require.NoError(t, c.TeardownEKS(t.Context(), &s, testCluster))
			assert.True(t, f.Store.Empty(), "%v", f.Store.ResourceCounts())
		})
	}
}

// TestTeardownEKSNamesEveryDeniedTargetGroupThenStops: with two NLBs in
// the VPC, each with target groups on ports 80 and 443, a denied target
// group delete ends the load balancer step (stopsCleanup), but only after
// every target group of that load balancer was tried. The load balancer is
// gone by then, so no later run finds a group the step did not try or
// name. The error names each denied group, one per line; the other load
// balancer is not listed or deleted, and there is no decommission wait.
// The fake lists load balancers and target groups in map order, so the
// first load balancer and groups come from the recorded calls.
// Mutation: stop at the first denied delete -> the other group of that load
// balancer is never tried -> RED.
func TestTeardownEKSNamesEveryDeniedTargetGroupThenStops(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		denied int
	}{
		{"the first delete is denied", 1},
		{"both deletes are denied", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := awsfake.New()
			f.Store.StrictDependencies()
			f.Store.StrictLoadBalancers()
			s := f.SeedEKSEnvironment(testRegion, testCluster)
			w := seedWorkload(t, f, s)
			first := slices.Collect(maps.Keys(f.Store.TargetGroups))
			require.Len(t, first, 1)
			lb, err := f.ELBv2.CreateLoadBalancer(t.Context(), &elasticloadbalancingv2.CreateLoadBalancerInput{
				Name: aws.String(s.ClusterName + "-nlb-2"), Subnets: s.SubnetIDs, Type: elbv2types.LoadBalancerTypeEnumNetwork,
			})
			require.NoError(t, err)
			second := aws.ToString(lb.LoadBalancers[0].LoadBalancerArn)
			// The real API derives the VPC from the subnets; the fake leaves it unset.
			f.Store.LoadBalancers[second].VpcId = aws.String(s.VpcID)
			tgsOf := map[string][]string{
				w.nlbARN: append(first, addForward(t, f, s, w.nlbARN, s.ClusterName+"-tg-443", 443)),
				second: {
					addForward(t, f, s, second, s.ClusterName+"-tg-2-80", 80),
					addForward(t, f, s, second, s.ClusterName+"-tg-2-443", 443),
				},
			}
			for range tc.denied {
				f.Store.FailNext("DeleteTargetGroup", accessDenied())
			}
			var slept []time.Duration
			c := newTestCleaner(t, f, cleanup.WithSleep(func(_ context.Context, d time.Duration) error {
				slept = append(slept, d)
				return nil
			}))

			err = c.TeardownEKS(t.Context(), &s, testCluster)

			listed := inputIDs(f, "DescribeTargetGroups",
				func(in *elasticloadbalancingv2.DescribeTargetGroupsInput) *string { return in.LoadBalancerArn })
			require.Len(t, listed, 1)
			tried, other := listed[0], w.nlbARN
			if tried == w.nlbARN {
				other = second
			}
			deleted := inputIDs(f, "DeleteTargetGroup",
				func(in *elasticloadbalancingv2.DeleteTargetGroupInput) *string { return in.TargetGroupArn })
			require.ElementsMatch(t, tgsOf[tried], deleted)
			denied := deleted[:tc.denied]
			var lines []string
			for _, arn := range denied {
				lines = append(lines, "delete target group "+arn+": api error AccessDeniedException: denied")
			}
			require.EqualError(t, err, "teardown eks cluster "+testCluster+": delete load balancers: "+
				strings.Join(lines, "\n"))
			assert.Equal(t, []string{tried}, inputIDs(f, "DeleteLoadBalancer",
				func(in *elasticloadbalancingv2.DeleteLoadBalancerInput) *string { return in.LoadBalancerArn }))
			assert.Equal(t, []string{other}, slices.Collect(maps.Keys(f.Store.LoadBalancers)))
			assert.ElementsMatch(t, append(slices.Clone(denied), tgsOf[other]...), slices.Collect(maps.Keys(f.Store.TargetGroups)))
			assert.Len(t, f.Store.Listeners, 2)
			assert.Empty(t, slept)
		})
	}
}

// TestTeardownEKSStopsTheLoadBalancerStepAtADeniedWrite: with two NLBs in
// the VPC, each with a listener and a target group, a denied target group
// list, listener delete or load balancer delete ends the load balancer step
// at the first load balancer (stopsCleanup): the other one is not listed,
// and there is no decommission wait. A denied load balancer delete comes
// after its listener deletes, which free its target group, so the step
// deletes that group before it stops: no later list would find it. The
// fake lists load balancers in map order, so the first one comes from the
// recorded calls.
// Mutations: go on past a denied list -> the other load balancer is listed
// -> RED; stop at a denied load balancer delete without its target groups
// -> the freed group stays -> RED.
func TestTeardownEKSStopsTheLoadBalancerStepAtADeniedWrite(t *testing.T) {
	t.Parallel()
	const prefix = "teardown eks cluster " + testCluster + ": delete load balancers: "
	for _, tc := range []struct {
		name   string
		method string
		// wantErr is the error for the first load balancer lb, whose
		// listener the teardown deleted, if any.
		wantErr func(lb, listener string) string
		// deleted is what the step deleted of the first load balancer.
		deleted []string
	}{
		{
			name: "denied target group list", method: "DescribeTargetGroups",
			wantErr: func(lb, _ string) string {
				return prefix + "describe target groups of load balancer " + lb + ": api error AccessDeniedException: denied"
			},
		},
		{
			name: "denied listener delete", method: "DeleteListener",
			wantErr: func(_, listener string) string {
				return prefix + "delete listener " + listener + ": api error AccessDeniedException: denied"
			},
		},
		{
			name: "denied load balancer delete", method: "DeleteLoadBalancer",
			wantErr: func(lb, _ string) string {
				return prefix + "delete load balancer " + lb + ": api error AccessDeniedException: denied"
			},
			deleted: []string{"listener", "target group"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := awsfake.New()
			f.Store.StrictDependencies()
			f.Store.StrictLoadBalancers()
			s := f.SeedEKSEnvironment(testRegion, testCluster)
			w := seedWorkload(t, f, s)
			tgs := slices.Collect(maps.Keys(f.Store.TargetGroups))
			require.Len(t, tgs, 1)
			lb, err := f.ELBv2.CreateLoadBalancer(t.Context(), &elasticloadbalancingv2.CreateLoadBalancerInput{
				Name: aws.String(s.ClusterName + "-nlb-2"), Subnets: s.SubnetIDs, Type: elbv2types.LoadBalancerTypeEnumNetwork,
			})
			require.NoError(t, err)
			second := aws.ToString(lb.LoadBalancers[0].LoadBalancerArn)
			// The real API derives the VPC from the subnets; the fake leaves it unset.
			f.Store.LoadBalancers[second].VpcId = aws.String(s.VpcID)
			tgOf := map[string]string{
				w.nlbARN: tgs[0],
				second:   addForward(t, f, s, second, s.ClusterName+"-tg-2", 80),
			}
			listeners := len(f.Store.Listeners)
			require.Equal(t, 2, listeners)
			f.Store.FailNext(tc.method, accessDenied())
			var slept []time.Duration
			c := newTestCleaner(t, f, cleanup.WithSleep(func(_ context.Context, d time.Duration) error {
				slept = append(slept, d)
				return nil
			}))

			err = c.TeardownEKS(t.Context(), &s, testCluster)

			listed := inputIDs(f, "DescribeTargetGroups",
				func(in *elasticloadbalancingv2.DescribeTargetGroupsInput) *string { return in.LoadBalancerArn })
			require.Len(t, listed, 1)
			first := listed[0]
			deletedListeners := inputIDs(f, "DeleteListener",
				func(in *elasticloadbalancingv2.DeleteListenerInput) *string { return in.ListenerArn })
			listener := ""
			if len(deletedListeners) > 0 {
				listener = deletedListeners[0]
			}
			require.EqualError(t, err, tc.wantErr(first, listener))
			var wantTGDeletes []string
			wantTGs := []string{tgOf[w.nlbARN], tgOf[second]}
			wantListeners := listeners
			if slices.Contains(tc.deleted, "target group") {
				wantTGDeletes = []string{tgOf[first]}
				wantTGs = slices.DeleteFunc(wantTGs, func(tg string) bool { return tg == tgOf[first] })
			}
			if slices.Contains(tc.deleted, "listener") {
				wantListeners--
			}
			assert.Equal(t, wantTGDeletes, inputIDs(f, "DeleteTargetGroup",
				func(in *elasticloadbalancingv2.DeleteTargetGroupInput) *string { return in.TargetGroupArn }))
			assert.ElementsMatch(t, wantTGs, slices.Collect(maps.Keys(f.Store.TargetGroups)))
			assert.ElementsMatch(t, []string{w.nlbARN, second}, slices.Collect(maps.Keys(f.Store.LoadBalancers)))
			assert.Len(t, f.Store.Listeners, wantListeners)
			assert.Empty(t, slept)
		})
	}
}

// TestTeardownEKSDeletesTheTargetGroupsPastAFailedStep: with the ELBv2
// delete rules of the API reference on, a failed listener delete, target
// group list or target group delete either still ends with the workload's
// target group gone or fails the teardown: it never reports success while
// the group stays. The load balancer delete also deletes its listeners, so
// the target groups go after it, and a group still in use is deleted again
// every 10s, 12 attempts in all. A failed list keeps the load balancer and
// its listeners, so a rerun finds the group through them. A group already
// gone counts as deleted.
// Mutations: delete the target groups before the load balancer -> the
// throttled listener and in-use rows keep the group -> RED; log a failed
// list -> RED; delete the load balancer after a failed list -> the rerun
// cannot find the group -> RED; drop the retry -> the in-use row RED; retry
// past 12 attempts or retry a denied delete -> RED; log a failed target
// group delete -> the in-use and denied rows RED; return a NotFound -> the
// already-gone row RED.
func TestTeardownEKSDeletesTheTargetGroupsPastAFailedStep(t *testing.T) {
	t.Parallel()
	const (
		retry        = 10 * time.Second
		decommission = 30 * time.Second
	)
	throttled := &smithy.GenericAPIError{Code: "Throttling", Message: "Rate exceeded"}
	inUse := &smithy.GenericAPIError{Code: "ResourceInUse", Message: "Target group is currently in use by a listener or a rule"}
	prefix := "teardown eks cluster " + testCluster + ": delete load balancers: "
	tests := []struct {
		name string
		fail func(f *awsfake.Fake)
		// wantErr is the first teardown's error, "" for none.
		wantErr       func(lb, tg string) string
		wantTGDeletes int
		wantSleeps    []time.Duration
		// left is what a teardown without error leaves, by kind.
		left map[string]int
		// rerun: the first teardown kept the load balancer, its listener
		// and the target group, and a second one empties the store.
		rerun bool
	}{
		{
			name:          "throttled listener delete",
			fail:          func(f *awsfake.Fake) { f.Store.FailNext("DeleteListener", throttled) },
			wantTGDeletes: 1,
			wantSleeps:    []time.Duration{decommission},
		},
		{
			name: "throttled target group list",
			fail: func(f *awsfake.Fake) { f.Store.FailNext("DescribeTargetGroups", throttled) },
			wantErr: func(lb, _ string) string {
				return prefix + "describe target groups of load balancer " + lb + ": api error Throttling: Rate exceeded"
			},
			rerun: true,
		},
		{
			name: "target group in use twice after the load balancer delete",
			fail: func(f *awsfake.Fake) {
				f.Store.FailNext("DeleteTargetGroup", inUse)
				f.Store.FailNext("DeleteTargetGroup", inUse)
			},
			wantTGDeletes: 3,
			wantSleeps:    []time.Duration{retry, retry, decommission},
		},
		{
			name: "target group in use at every attempt",
			fail: func(f *awsfake.Fake) {
				for range 13 {
					f.Store.FailNext("DeleteTargetGroup", inUse)
				}
			},
			wantErr: func(_, tg string) string {
				return prefix + "delete target group " + tg +
					" after 12 attempts: api error ResourceInUse: Target group is currently in use by a listener or a rule"
			},
			wantTGDeletes: 12,
			wantSleeps:    append(slices.Repeat([]time.Duration{retry}, 11), decommission),
		},
		{
			// The injected NotFound keeps the fake's group, as if another
			// client deleted it between the list and the delete.
			name: "target group already gone",
			fail: func(f *awsfake.Fake) {
				f.Store.FailNext("DeleteTargetGroup", &smithy.GenericAPIError{
					Code: "TargetGroupNotFound", Message: "One or more target groups not found",
				})
			},
			wantTGDeletes: 1,
			wantSleeps:    []time.Duration{decommission},
			left:          map[string]int{"targetgroups": 1},
		},
		{
			name: "denied target group delete",
			fail: func(f *awsfake.Fake) { f.Store.FailNext("DeleteTargetGroup", accessDenied()) },
			wantErr: func(_, tg string) string {
				return prefix + "delete target group " + tg + ": api error AccessDeniedException: denied"
			},
			wantTGDeletes: 1,
			// A denied write stops the cleanup at that write (stopsCleanup),
			// before the decommission wait.
			wantSleeps: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := awsfake.New()
			f.Store.StrictDependencies()
			f.Store.StrictLoadBalancers()
			s := f.SeedEKSEnvironment(testRegion, testCluster)
			w := seedWorkload(t, f, s)
			tgs := slices.Collect(maps.Keys(f.Store.TargetGroups))
			require.Len(t, tgs, 1)
			tg := tgs[0]
			tt.fail(f)
			var slept []time.Duration
			c := newTestCleaner(t, f, cleanup.WithSleep(func(_ context.Context, d time.Duration) error {
				slept = append(slept, d)
				return nil
			}))

			err := c.TeardownEKS(t.Context(), &s, testCluster)

			if tt.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tt.wantErr(w.nlbARN, tg))
			}
			var wantDeletes []string
			for range tt.wantTGDeletes {
				wantDeletes = append(wantDeletes, tg)
			}
			assert.Equal(t, wantDeletes, inputIDs(f, "DeleteTargetGroup",
				func(in *elasticloadbalancingv2.DeleteTargetGroupInput) *string { return in.TargetGroupArn }))
			assert.Equal(t, tt.wantSleeps, slept)
			if !tt.rerun {
				if tt.wantErr == nil {
					assert.Equal(t, counts(tt.left), f.Store.ResourceCounts())
				}
				return
			}
			assert.Contains(t, f.Store.LoadBalancers, w.nlbARN)
			assert.Len(t, f.Store.Listeners, 1)
			assert.Contains(t, f.Store.TargetGroups, tg)

			require.NoError(t, c.TeardownEKS(t.Context(), &s, testCluster))
			assert.True(t, f.Store.Empty(), "%v", f.Store.ResourceCounts())
		})
	}
}

// TestTeardownEKSLeavesOthersAlone: next to the environment under test sit
// a second eks environment with its own workload, an owned volume of
// another cluster, an untagged volume, a volume of the same cluster tagged
// "shared" instead of "owned", and an available ENI in the second VPC. The
// teardown removes only its own environment, and asks EKS only about its own
// cluster's node group.
// Mutations: delete every available volume -> RED; delete available ENIs
// region-wide -> RED; fake DescribeVolumes ignoring a tag filter's value ->
// the "shared" volume is deleted -> RED; fake ListNodegroups listing every
// cluster's node groups -> the teardown describes "gpu" in ci1-abc -> RED.
func TestTeardownEKSLeavesOthersAlone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := awsfake.New()
	s := f.SeedEKSEnvironment(testRegion, testCluster)
	seedWorkload(t, f, s)
	other := f.SeedEKSEnvironment(testRegion, otherCluster)
	otherWorkload := seedWorkload(t, f, other)
	// A second node group whose name is not in ci1-abc, so a ListNodegroups
	// that ignored its cluster would hand the teardown a name it must not use.
	_, err := f.EKS.CreateNodegroup(ctx, &eks.CreateNodegroupInput{
		ClusterName: aws.String(otherCluster), NodegroupName: aws.String("gpu"),
		NodeRole: aws.String("arn:aws:iam::123456789012:role/holodeck/" + otherCluster + "-eks-node"), Subnets: other.SubnetIDs,
	})
	require.NoError(t, err)
	otherClusterVolume := seedClusterVolume(f, "other", "owned")
	untaggedVolume := f.Store.SeedVolume(ec2types.Volume{State: ec2types.VolumeStateAvailable})
	sharedVolume := seedClusterVolume(f, testCluster, "shared")
	otherENI := f.Store.SeedNetworkInterface(other.VpcID, ec2types.NetworkInterfaceStatusAvailable)

	require.NoError(t, newTestCleaner(t, f).TeardownEKS(ctx, &s, testCluster))

	require.Equal(t, counts(map[string]int{
		"vpcs": 1, "subnets": 2, "internetgateways": 1, "routetables": 1, "networkinterfaces": 1,
		"loadbalancers": 1, "targetgroups": 1, "listeners": 1, "classicloadbalancers": 1,
		"clusters": 1, "nodegroups": 2, "roles": 2, "volumes": 4,
	}), f.Store.ResourceCounts())
	st := f.Store
	assert.Contains(t, st.Clusters, otherCluster)
	assert.Contains(t, st.Nodegroups, otherCluster+"/ng")
	assert.Contains(t, st.Nodegroups, otherCluster+"/gpu")
	assert.Contains(t, st.Roles, otherCluster+"-eks-cluster")
	assert.Contains(t, st.Roles, otherCluster+"-eks-node")
	assert.Contains(t, st.Vpcs, other.VpcID)
	assert.Contains(t, st.InternetGateways, other.InternetGatewayID)
	assert.Contains(t, st.RouteTables, other.RouteTableID)
	assert.Contains(t, st.Subnets, other.SubnetIDs[0])
	assert.Contains(t, st.Subnets, other.SubnetIDs[1])
	assert.Contains(t, st.LoadBalancers, otherWorkload.nlbARN)
	assert.Contains(t, st.ClassicLoadBalancers, otherWorkload.classicName)
	assert.Contains(t, st.Volumes, otherWorkload.volumeID)
	assert.Contains(t, st.Volumes, otherClusterVolume)
	assert.Contains(t, st.Volumes, untaggedVolume)
	assert.Contains(t, st.Volumes, sharedVolume)
	assert.Contains(t, st.NetworkInterfaces, otherENI)

	// Every node group the teardown described or deleted is ci1-abc/ng.
	var addressed []string
	for _, in := range st.Inputs("DescribeNodegroup") {
		p := in.(*eks.DescribeNodegroupInput)
		addressed = append(addressed, aws.ToString(p.ClusterName)+"/"+aws.ToString(p.NodegroupName))
	}
	for _, in := range st.Inputs("DeleteNodegroup") {
		p := in.(*eks.DeleteNodegroupInput)
		addressed = append(addressed, aws.ToString(p.ClusterName)+"/"+aws.ToString(p.NodegroupName))
	}
	slices.Sort(addressed)
	assert.Equal(t, []string{testCluster + "/ng"}, slices.Compact(addressed))
}

// TestTeardownEKSPartialStatus: a create that failed early records only
// some IDs. The teardown deletes what is recorded, makes no call scoped by an
// unrecorded VPC ID or cluster name (an empty VPC filter would match every
// resource of the fake, and EKS rejects an empty cluster name), and leaves a
// second environment alone.
// Mutations: drop the VPC-ID guard of the VPC part -> the other environment's
// IGW, route table and subnets go -> RED; drop the VPC-ID guard of the load
// balancer step -> DescribeLoadBalancers is called -> RED; drop the
// cluster-name guard -> DescribeCluster is called -> RED; drop the empty
// role-name skip (teardown or leak check) -> a role call for "" -> RED.
func TestTeardownEKSPartialStatus(t *testing.T) {
	t.Parallel()
	vpcCalls := []string{
		"DescribeLoadBalancers", "DescribeClassicLoadBalancers", "DescribeNetworkInterfaces",
		"DescribeInternetGateways", "DescribeRouteTables", "DescribeSubnets", "DescribeSecurityGroups",
		"DeleteVpc", "DescribeVpcs",
	}
	clusterCalls := []string{"DescribeCluster", "ListNodegroups", "DescribeNodegroup", "DescribeVolumes"}
	tests := []struct {
		name    string
		status  v1alpha1.EKSStatus
		noCalls []string
		// roleCalls is how often ListAttachedRolePolicies is called, once
		// per recorded role and never for an empty name. GetRole is called
		// twice as often: by the ownership check and by the leak check.
		roleCalls int
	}{
		{
			name: "no vpc recorded",
			status: v1alpha1.EKSStatus{Region: testRegion, ClusterName: testCluster,
				ClusterRoleName: testCluster + "-eks-cluster", NodeRoleName: testCluster + "-eks-node"},
			noCalls:   vpcCalls,
			roleCalls: 2,
		},
		{
			name: "no cluster or vpc recorded",
			status: v1alpha1.EKSStatus{Region: testRegion,
				ClusterRoleName: testCluster + "-eks-cluster", NodeRoleName: testCluster + "-eks-node"},
			noCalls:   append(slices.Clone(vpcCalls), clusterCalls...),
			roleCalls: 2,
		},
		{
			name:      "only the cluster role recorded",
			status:    v1alpha1.EKSStatus{Region: testRegion, ClusterRoleName: testCluster + "-eks-cluster"},
			noCalls:   append(slices.Clone(vpcCalls), clusterCalls...),
			roleCalls: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := awsfake.New()
			other := f.SeedEKSEnvironment(testRegion, otherCluster)
			seedWorkload(t, f, other)
			f.Store.SeedNetworkInterface(other.VpcID, ec2types.NetworkInterfaceStatusAvailable)
			for _, role := range []string{tc.status.ClusterRoleName, tc.status.NodeRoleName} {
				if role == "" {
					continue
				}
				_, err := f.IAM.CreateRole(ctx, &iam.CreateRoleInput{
					RoleName: aws.String(role), Path: aws.String("/holodeck/"),
					AssumeRolePolicyDocument: aws.String(`{"Version":"2012-10-17"}`),
					Tags: []iamtypes.Tag{
						{Key: aws.String("Name"), Value: aws.String(testCluster)},
						{Key: aws.String("holodeck.nvidia.com/cluster"), Value: aws.String(testCluster)},
					},
				})
				require.NoError(t, err)
				_, err = f.IAM.AttachRolePolicy(ctx, &iam.AttachRolePolicyInput{
					RoleName: aws.String(role), PolicyArn: aws.String("arn:aws:iam::aws:policy/AmazonEKSClusterPolicy"),
				})
				require.NoError(t, err)
			}

			s := tc.status
			require.NoError(t, newTestCleaner(t, f).TeardownEKS(ctx, &s, testCluster))

			require.Equal(t, counts(map[string]int{
				"vpcs": 1, "subnets": 2, "internetgateways": 1, "routetables": 1, "networkinterfaces": 1,
				"loadbalancers": 1, "targetgroups": 1, "listeners": 1, "classicloadbalancers": 1,
				"clusters": 1, "nodegroups": 1, "roles": 2, "volumes": 1,
			}), f.Store.ResourceCounts())
			assert.NotContains(t, f.Store.Roles, tc.status.ClusterRoleName)
			assert.NotContains(t, f.Store.Roles, tc.status.NodeRoleName)
			for _, method := range tc.noCalls {
				assert.Zero(t, f.Store.CallsTo(method), method)
			}
			assert.Equal(t, tc.roleCalls, f.Store.CallsTo("ListAttachedRolePolicies"), "ListAttachedRolePolicies")
			assert.Equal(t, 2*tc.roleCalls, f.Store.CallsTo("GetRole"), "GetRole")
		})
	}
}

// TestTeardownEKSOrder pins the teardown order: every call to the first
// method of a row precedes every call to the second.
// Mutations: delete volumes after the roles -> RED; detach the IGW before
// the ENI drain -> RED.
func TestTeardownEKSOrder(t *testing.T) {
	t.Parallel()
	f := awsfake.New()
	s := f.SeedEKSEnvironment(testRegion, testCluster)
	seedWorkload(t, f, s)
	require.NoError(t, newTestCleaner(t, f).TeardownEKS(t.Context(), &s, testCluster))
	log := f.Store.CallLog()

	tests := []struct{ before, after string }{
		{"DeleteClassicLoadBalancer", "DeleteNodegroup"},
		{"DeleteLoadBalancer", "DeleteNodegroup"},
		{"DeleteNodegroup", "DeleteCluster"},
		{"DeleteCluster", "DeleteVolume"},
		{"DeleteVolume", "DeleteRole"},
		{"DeleteRole", "DescribeNetworkInterfaces"},
		{"DescribeNetworkInterfaces", "DetachInternetGateway"},
		{"DetachInternetGateway", "DisassociateRouteTable"},
		{"DisassociateRouteTable", "DeleteRouteTable"},
		{"DeleteRouteTable", "DeleteSubnet"},
		{"DeleteSubnet", "DeleteVpc"},
	}
	for _, tc := range tests {
		t.Run(tc.before+" before "+tc.after, func(t *testing.T) {
			last := -1
			for i, m := range log {
				if m == tc.before {
					last = i
				}
			}
			first := slices.Index(log, tc.after)
			require.NotEqual(t, -1, last, "%s never called: %v", tc.before, log)
			require.NotEqual(t, -1, first, "%s never called: %v", tc.after, log)
			assert.Less(t, last, first, "%v", log)
		})
	}
}

// TestTeardownEKSIdempotent: a second teardown after a complete one, and a
// re-run after a failure or while EKS is still deleting, finish the job
// without deleting anything twice. The two "deleting" rows are a first run
// that was cancelled, or hit EKSWaitTimeout, inside a waiter.
// Mutations: drop describe-before-delete for the cluster -> the second run
// calls DeleteCluster -> RED; for the roles -> DeleteRole 4 -> RED; for the
// node groups -> the re-run deletes ng again -> RED; delete a cluster that is
// already DELETING -> DeleteCluster 1 -> RED; delete a node group that is
// already DELETING -> DeleteNodegroup 1 -> RED.
func TestTeardownEKSIdempotent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// prepare runs after the seed and before the first teardown.
		prepare   func(t *testing.T, f *awsfake.Fake)
		wantFirst string
		// The deletes the two teardowns make between them; calls prepare
		// makes are not counted.
		wantDeleteCluster, wantDeleteNodegroup int
	}{
		{name: "twice", wantDeleteCluster: 1, wantDeleteNodegroup: 1},
		{
			name: "re-run after a failed cluster delete",
			prepare: func(_ *testing.T, f *awsfake.Fake) {
				f.Store.FailNext("DeleteCluster", &smithy.GenericAPIError{Code: "Throttling", Message: "slow down"})
			},
			wantFirst:         "teardown eks cluster ci1-abc: delete cluster: api error Throttling: slow down",
			wantDeleteCluster: 2, wantDeleteNodegroup: 1,
		},
		{
			// The node group is gone and the cluster DELETING for three
			// more describes.
			name: "re-run while the cluster is deleting",
			prepare: func(t *testing.T, f *awsfake.Fake) {
				f.Store.SeedEKSTransitions(1, 0)
				startNodegroupDelete(t, f)
				f.Store.SeedEKSTransitions(1, 3)
				_, err := f.EKS.DeleteCluster(t.Context(), &eks.DeleteClusterInput{Name: aws.String(testCluster)})
				require.NoError(t, err)
				require.NotContains(t, f.Store.Nodegroups, testCluster+"/ng")
				require.Equal(t, ekstypes.ClusterStatusDeleting, f.Store.Clusters[testCluster].Status)
			},
			wantDeleteCluster: 0, wantDeleteNodegroup: 0,
		},
		{
			// The node group is DELETING for three more describes and the
			// cluster still ACTIVE.
			name: "re-run while the node group is deleting",
			prepare: func(t *testing.T, f *awsfake.Fake) {
				f.Store.SeedEKSTransitions(1, 3)
				startNodegroupDelete(t, f)
				require.Equal(t, ekstypes.NodegroupStatusDeleting, f.Store.Nodegroups[testCluster+"/ng"].Status)
				require.Equal(t, ekstypes.ClusterStatusActive, f.Store.Clusters[testCluster].Status)
			},
			wantDeleteCluster: 1, wantDeleteNodegroup: 0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := awsfake.New()
			s := f.SeedEKSEnvironment(testRegion, testCluster)
			if tc.prepare != nil {
				tc.prepare(t, f)
			}
			prepCluster, prepNodegroup := f.Store.CallsTo("DeleteCluster"), f.Store.CallsTo("DeleteNodegroup")
			c := newTestCleaner(t, f)

			err := c.TeardownEKS(t.Context(), &s, testCluster)
			if tc.wantFirst == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.wantFirst)
			}
			require.NoError(t, c.TeardownEKS(t.Context(), &s, testCluster))

			require.True(t, f.Store.Empty(), "%v", f.Store.ResourceCounts())
			assert.Equal(t, tc.wantDeleteCluster, f.Store.CallsTo("DeleteCluster")-prepCluster, "DeleteCluster")
			assert.Equal(t, tc.wantDeleteNodegroup, f.Store.CallsTo("DeleteNodegroup")-prepNodegroup, "DeleteNodegroup")
			assert.Equal(t, 2, f.Store.CallsTo("DeleteRole"), "DeleteRole")
		})
	}
}

// TestTeardownEKSUnattachedIGW: the recorded internet gateway is deleted by
// ID even when it is not attached (an attach that never happened).
// Mutation: find IGWs only by attachment.vpc-id -> the IGW remains -> RED.
func TestTeardownEKSUnattachedIGW(t *testing.T) {
	t.Parallel()
	f := awsfake.New()
	s := f.SeedEKSEnvironment(testRegion, testCluster)
	detachInternetGateway(t, f, s)

	require.NoError(t, newTestCleaner(t, f).TeardownEKS(t.Context(), &s, testCluster))
	require.True(t, f.Store.Empty(), "%v", f.Store.ResourceCounts())
}

// TestTeardownEKSKeepsMainRouteTable: every real VPC has a main route table,
// which the API refuses to disassociate or delete; it goes with the VPC. The
// teardown leaves it alone and disassociates and deletes only the
// environment's own table. The fake's DeleteVpc does not take the main table
// with it, so the test asserts on the calls, not on an empty store.
// Mutation: drop the main-table skip -> DisassociateRouteTable and
// DeleteRouteTable name it -> RED.
func TestTeardownEKSKeepsMainRouteTable(t *testing.T) {
	t.Parallel()
	f := awsfake.New()
	f.Store.StrictDependencies()
	s := f.SeedEKSEnvironment(testRegion, testCluster)
	const mainRT, mainAssoc = "rtb-main", "rtbassoc-main"
	f.Store.RouteTables[mainRT] = &ec2types.RouteTable{
		RouteTableId: aws.String(mainRT), VpcId: aws.String(s.VpcID),
		Associations: []ec2types.RouteTableAssociation{{
			RouteTableAssociationId: aws.String(mainAssoc), RouteTableId: aws.String(mainRT), Main: aws.Bool(true),
		}},
	}
	var ownAssocs []string
	for _, a := range f.Store.RouteTables[s.RouteTableID].Associations {
		ownAssocs = append(ownAssocs, aws.ToString(a.RouteTableAssociationId))
	}
	require.Len(t, ownAssocs, 2)

	require.NoError(t, newTestCleaner(t, f).TeardownEKS(t.Context(), &s, testCluster))

	assert.ElementsMatch(t, ownAssocs, inputIDs(f, "DisassociateRouteTable",
		func(in *ec2.DisassociateRouteTableInput) *string { return in.AssociationId }))
	assert.Equal(t, []string{s.RouteTableID}, inputIDs(f, "DeleteRouteTable",
		func(in *ec2.DeleteRouteTableInput) *string { return in.RouteTableId }))
	assert.Contains(t, f.Store.RouteTables, mainRT)
}

// TestTeardownEKSKeepsInUseVolume: a volume the cluster owns that is still in
// use (attached to something the teardown does not own) is not deleted, and
// the leak check names it; the available one is deleted.
// Mutations: drop the state filter from the volume lookup -> the in-use
// volume is deleted -> RED; leave in-use out of the volume leak check -> nil
// -> RED.
func TestTeardownEKSKeepsInUseVolume(t *testing.T) {
	t.Parallel()
	f := awsfake.New()
	s := f.SeedEKSEnvironment(testRegion, testCluster)
	w := seedWorkload(t, f, s)
	inUse := f.Store.SeedVolume(ec2types.Volume{
		State: ec2types.VolumeStateInUse,
		Tags:  []ec2types.Tag{{Key: aws.String("kubernetes.io/cluster/" + testCluster), Value: aws.String("owned")}},
	})

	require.EqualError(t, newTestCleaner(t, f).TeardownEKS(t.Context(), &s, testCluster),
		"leak check failed: volume "+inUse+" still exists")
	assert.Equal(t, []string{w.volumeID}, inputIDs(f, "DeleteVolume",
		func(in *ec2.DeleteVolumeInput) *string { return in.VolumeId }))
	assert.Contains(t, f.Store.Volumes, inUse)
}

// TestTeardownEKSAccessDeniedIsNotGone: a describe that fails for any reason
// but NotFound stops the teardown with the error, and nothing after it runs.
// Mutation: treat every Describe error as NotFound (EKS rows, the IAM row,
// then each EC2 row) -> RED; an ENI describe error ends the page loop
// instead of the step -> the drain reports success -> RED.
func TestTeardownEKSAccessDeniedIsNotGone(t *testing.T) {
	t.Parallel()
	// vpcLeft is what is left when the VPC part stops before its first
	// delete.
	vpcLeft := map[string]int{"vpcs": 1, "subnets": 2, "internetgateways": 1, "routetables": 1}
	tests := []struct {
		name string
		// prepare, when set, runs after the seed and before the failure is
		// queued.
		prepare func(t *testing.T, f *awsfake.Fake, s v1alpha1.EKSStatus)
		method  string
		want    func(s v1alpha1.EKSStatus) string
		counts  map[string]int
	}{
		{
			name: "describe cluster",
			prepare: func(_ *testing.T, f *awsfake.Fake, _ v1alpha1.EKSStatus) {
				f.Store.FailNext("DescribeCluster", nil) // the ownership check
			},
			method: "DescribeCluster",
			want: func(v1alpha1.EKSStatus) string {
				return "teardown eks cluster ci1-abc: describe cluster: api error AccessDeniedException: denied"
			},
			counts: seededEnvironment,
		},
		{
			name:   "describe node group",
			method: "DescribeNodegroup",
			want: func(v1alpha1.EKSStatus) string {
				return "teardown eks cluster ci1-abc: describe node group ng: api error AccessDeniedException: denied"
			},
			counts: seededEnvironment,
		},
		{
			name:   "list attached role policies",
			method: "ListAttachedRolePolicies",
			want: func(v1alpha1.EKSStatus) string {
				return "teardown eks cluster ci1-abc: list attached policies of ci1-abc-eks-cluster: " +
					"api error AccessDeniedException: denied"
			},
			counts: map[string]int{"vpcs": 1, "subnets": 2, "internetgateways": 1, "routetables": 1, "roles": 2},
		},
		{
			name:   "describe network interfaces",
			method: "DescribeNetworkInterfaces",
			want: func(s v1alpha1.EKSStatus) string {
				return "teardown eks vpc " + s.VpcID + ": describe network interfaces: api error AccessDeniedException: denied"
			},
			counts: vpcLeft,
		},
		{
			// The recorded gateway is not attached, so after the
			// attachment-filtered describe it is described by ID: twice by
			// the ownership check, then by the teardown. The nil entries let
			// the first three through.
			name: "describe the recorded internet gateway",
			prepare: func(t *testing.T, f *awsfake.Fake, s v1alpha1.EKSStatus) {
				detachInternetGateway(t, f, s)
				for range 3 {
					f.Store.FailNext("DescribeInternetGateways", nil)
				}
			},
			method: "DescribeInternetGateways",
			want: func(s v1alpha1.EKSStatus) string {
				return "teardown eks vpc " + s.VpcID + ": describe internet gateway " + s.InternetGatewayID +
					": api error AccessDeniedException: denied"
			},
			counts: vpcLeft,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := awsfake.New()
			s := f.SeedEKSEnvironment(testRegion, testCluster)
			if tc.prepare != nil {
				tc.prepare(t, f, s)
			}
			f.Store.FailNext(tc.method, accessDenied())

			require.EqualError(t, newTestCleaner(t, f).TeardownEKS(t.Context(), &s, testCluster), tc.want(s))
			require.Equal(t, counts(tc.counts), f.Store.ResourceCounts())
		})
	}
}

// TestTeardownEKSStopsOnDeleteError: a delete that fails with anything but
// NotFound stops the teardown with the plan's error shape, naming the
// resource.
// Mutation: ignore the error of any one of these deletes -> the teardown
// goes on and ends nil or with another error -> that row RED.
func TestTeardownEKSStopsOnDeleteError(t *testing.T) {
	t.Parallel()
	const denied = ": api error AccessDeniedException: denied"
	// env is what a row's expected error may name.
	type env struct {
		s     v1alpha1.EKSStatus
		w     workload
		eni   string // an available network interface in the VPC
		assoc string // the first subnet association of the route table
	}
	cluster := func(op string) func(env) string {
		return func(env) string { return "teardown eks cluster ci1-abc: " + op + denied }
	}
	tests := []struct {
		method string
		want   func(e env) string
	}{
		{"DeleteClassicLoadBalancer", cluster("delete classic load balancer ci1-abc-classic")},
		{"DeleteNodegroup", cluster("delete node group ng")},
		{"DeleteCluster", cluster("delete cluster")},
		{"DeleteVolume", func(e env) string { return cluster("delete volume " + e.w.volumeID)(e) }},
		{"DetachRolePolicy", cluster("detach policy arn:aws:iam::aws:policy/AmazonEKSClusterPolicy from ci1-abc-eks-cluster")},
		{"DeleteRole", cluster("delete role ci1-abc-eks-cluster")},
		{"DeleteNetworkInterface", func(e env) string {
			return "teardown eks vpc " + e.s.VpcID + ": delete network interface " + e.eni + denied
		}},
		{"DetachInternetGateway", func(e env) string {
			return "teardown eks vpc " + e.s.VpcID + ": detach internet gateway " + e.s.InternetGatewayID + denied
		}},
		{"DeleteInternetGateway", func(e env) string {
			return "teardown eks vpc " + e.s.VpcID + ": delete internet gateway " + e.s.InternetGatewayID + denied
		}},
		{"DisassociateRouteTable", func(e env) string {
			return "teardown eks vpc " + e.s.VpcID + ": disassociate route table " + e.s.RouteTableID +
				" (" + e.assoc + ")" + denied
		}},
		{"DeleteRouteTable", func(e env) string {
			return "teardown eks vpc " + e.s.VpcID + ": delete route table " + e.s.RouteTableID + denied
		}},
	}
	for _, tc := range tests {
		t.Run(tc.method, func(t *testing.T) {
			t.Parallel()
			f := awsfake.New()
			s := f.SeedEKSEnvironment(testRegion, testCluster)
			e := env{
				s:     s,
				w:     seedWorkload(t, f, s),
				eni:   f.Store.SeedNetworkInterface(s.VpcID, ec2types.NetworkInterfaceStatusAvailable),
				assoc: aws.ToString(f.Store.RouteTables[s.RouteTableID].Associations[0].RouteTableAssociationId),
			}
			f.Store.FailNext(tc.method, accessDenied())

			require.EqualError(t, newTestCleaner(t, f).TeardownEKS(t.Context(), &s, testCluster), tc.want(e))
		})
	}
}

// TestTeardownEKSWaitsForENIs (RF 4): in-use ENIs are waited for, polling
// every 15s, available ones are deleted, and an ENI still in use after 10
// minutes fails the teardown with its ID.
// Mutations: skip the drain wait -> RED; time out only once more than 10m
// have passed -> an 11th poll -> RED.
func TestTeardownEKSWaitsForENIs(t *testing.T) {
	t.Parallel()

	t.Run("drained and leaked", func(t *testing.T) {
		t.Parallel()
		f := awsfake.New()
		s := f.SeedEKSEnvironment(testRegion, testCluster)
		f.Store.SeedDrainingENI(s.VpcID, 3)
		leaked := f.Store.SeedNetworkInterface(s.VpcID, ec2types.NetworkInterfaceStatusAvailable)
		var slept []time.Duration
		// Time passes only in the sleeps, so a drain that never ends times
		// out after 40 polls instead of spinning until the test binary's
		// timeout.
		now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		c := newTestCleaner(t, f,
			cleanup.WithSleep(func(_ context.Context, d time.Duration) error {
				slept = append(slept, d)
				now = now.Add(d)
				return nil
			}),
			cleanup.WithClock(func() time.Time { return now }),
		)

		require.NoError(t, c.TeardownEKS(t.Context(), &s, testCluster))
		require.True(t, f.Store.Empty(), "%v", f.Store.ResourceCounts())
		assert.Equal(t, 1, f.Store.CallsTo("DeleteNetworkInterface"))
		deleted := f.Store.Inputs("DeleteNetworkInterface")
		require.Len(t, deleted, 1)
		assert.Equal(t, leaked, aws.ToString(deleted[0].(*ec2.DeleteNetworkInterfaceInput).NetworkInterfaceId))
		require.GreaterOrEqual(t, f.Store.CallsTo("DescribeNetworkInterfaces"), 4)
		assert.Equal(t, []time.Duration{15 * time.Second, 15 * time.Second, 15 * time.Second}, slept)
	})

	t.Run("timeout", func(t *testing.T) {
		t.Parallel()
		f := awsfake.New()
		s := f.SeedEKSEnvironment(testRegion, testCluster)
		eni := f.Store.SeedDrainingENI(s.VpcID, 1000)
		start := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		reads := 0
		c := newTestCleaner(t, f, cleanup.WithClock(func() time.Time {
			reads++
			return start.Add(time.Duration(reads) * time.Minute)
		}))

		require.EqualError(t, c.TeardownEKS(t.Context(), &s, testCluster),
			"teardown eks vpc "+s.VpcID+": network interfaces still in use after 10m0s: "+eni)
		assert.Contains(t, f.Store.InternetGateways, s.InternetGatewayID, "the VPC part stops at the drain")
		// The first read starts the drain and each poll reads the clock once,
		// a minute later: poll n sees n minutes, so the 10th is the last.
		assert.Equal(t, 10, f.Store.CallsTo("DescribeNetworkInterfaces"), "DescribeNetworkInterfaces")
	})
}

// TestTeardownEKSDefaultSleepHonoursContext: without WithSleep, the wait
// between ENI polls ends as soon as the context does, with its error.
// Mutation: drop the ctx.Done case from the default sleep -> the poll waits
// 15s, the ENI drains and the teardown fails later, in the VPC delete -> RED.
func TestTeardownEKSDefaultSleepHonoursContext(t *testing.T) {
	t.Parallel()
	f := awsfake.New()
	s := f.SeedEKSEnvironment(testRegion, testCluster)
	// The cluster is gone and only the network is recorded, so no EKS
	// waiter runs (and sees the cancelled context) before the drain.
	require.NoError(t, newTestCleaner(t, f).TeardownEKSCluster(t.Context(), &s))
	f.Store.SeedDrainingENI(s.VpcID, 1)
	c, err := cleanup.New(testLogger(), testRegion, fakeClients(f)...)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	network := v1alpha1.EKSStatus{
		Region: testRegion, VpcID: s.VpcID, SubnetIDs: s.SubnetIDs,
		InternetGatewayID: s.InternetGatewayID, RouteTableID: s.RouteTableID,
	}

	require.EqualError(t, c.TeardownEKS(ctx, &network, testCluster),
		"teardown eks vpc "+s.VpcID+": wait for network interfaces: context canceled")
}

// TestTeardownEKSWaitsThroughSleep: the load balancer decommission wait and
// the VPC delete retry wait use the cleaner's sleep, 30s each, so tests and
// cancellation control them.
// Mutation: restore time.After in deleteLoadBalancers or in deleteVPC -> that
// wait is missing from the recorded sleeps -> RED.
func TestTeardownEKSWaitsThroughSleep(t *testing.T) {
	t.Parallel()
	f := awsfake.New()
	s := f.SeedEKSEnvironment(testRegion, testCluster)
	seedWorkload(t, f, s)
	f.Store.FailNext("DeleteVpc", &smithy.GenericAPIError{Code: "DependencyViolation", Message: "busy"})
	var slept []time.Duration
	c := newTestCleaner(t, f, cleanup.WithSleep(func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		return nil
	}))

	require.NoError(t, c.TeardownEKS(t.Context(), &s, testCluster))
	assert.Equal(t, []time.Duration{30 * time.Second, 30 * time.Second}, slept)
	assert.Equal(t, 2, f.Store.CallsTo("DeleteVpc"))
}

// TestVerifyEKSTeardown: each row tears everything down by hand except one
// resource and expects the leak check to name exactly that one.
// Mutations: skip any one kind's check -> its row RED; report only the first
// leak of a kind -> the two-subnets row RED; treat an EC2 describe error as
// NotFound -> that kind's describe-error row RED.
func TestVerifyEKSTeardown(t *testing.T) {
	t.Parallel()
	// keep lists, per store map, the keys that survive the hand teardown.
	type keep struct {
		clusters, nodegroups, roles, lbs, classic, volumes, igws, rtbs, subnets, vpcs []string
	}
	tests := []struct {
		name string
		keep func(s v1alpha1.EKSStatus, w workload) keep
		fail func(f *awsfake.Fake)
		want func(s v1alpha1.EKSStatus, w workload) string
	}{
		{
			name: "cluster",
			keep: func(s v1alpha1.EKSStatus, _ workload) keep { return keep{clusters: []string{s.ClusterName}} },
			want: func(v1alpha1.EKSStatus, workload) string { return "leak check failed: cluster ci1-abc still exists" },
		},
		{
			// The fake cannot delete a cluster that has a node group, so the
			// cluster stays and its describe reports it gone.
			name: "node group",
			keep: func(s v1alpha1.EKSStatus, _ workload) keep {
				return keep{clusters: []string{s.ClusterName}, nodegroups: []string{s.ClusterName + "/ng"}}
			},
			fail: func(f *awsfake.Fake) {
				f.Store.FailNext("DescribeCluster", &ekstypes.ResourceNotFoundException{Message: aws.String("gone")})
			},
			want: func(v1alpha1.EKSStatus, workload) string { return "leak check failed: node group ng still exists" },
		},
		{
			name: "role",
			keep: func(s v1alpha1.EKSStatus, _ workload) keep { return keep{roles: []string{s.NodeRoleName}} },
			want: func(v1alpha1.EKSStatus, workload) string {
				return "leak check failed: role ci1-abc-eks-node still exists"
			},
		},
		{
			name: "load balancer",
			keep: func(_ v1alpha1.EKSStatus, w workload) keep { return keep{lbs: []string{w.nlbARN}} },
			want: func(_ v1alpha1.EKSStatus, w workload) string {
				return "leak check failed: load balancer " + w.nlbARN + " still exists"
			},
		},
		{
			name: "classic load balancer",
			keep: func(_ v1alpha1.EKSStatus, w workload) keep { return keep{classic: []string{w.classicName}} },
			want: func(v1alpha1.EKSStatus, workload) string {
				return "leak check failed: classic load balancer ci1-abc-classic still exists"
			},
		},
		{
			name: "volume",
			keep: func(_ v1alpha1.EKSStatus, w workload) keep { return keep{volumes: []string{w.volumeID}} },
			want: func(_ v1alpha1.EKSStatus, w workload) string {
				return "leak check failed: volume " + w.volumeID + " still exists"
			},
		},
		{
			name: "internet gateway",
			keep: func(s v1alpha1.EKSStatus, _ workload) keep { return keep{igws: []string{s.InternetGatewayID}} },
			want: func(s v1alpha1.EKSStatus, _ workload) string {
				return "leak check failed: internet gateway " + s.InternetGatewayID + " still exists"
			},
		},
		{
			name: "route table",
			keep: func(s v1alpha1.EKSStatus, _ workload) keep { return keep{rtbs: []string{s.RouteTableID}} },
			want: func(s v1alpha1.EKSStatus, _ workload) string {
				return "leak check failed: route table " + s.RouteTableID + " still exists"
			},
		},
		{
			name: "subnet",
			keep: func(s v1alpha1.EKSStatus, _ workload) keep { return keep{subnets: s.SubnetIDs[:1]} },
			want: func(s v1alpha1.EKSStatus, _ workload) string {
				return "leak check failed: subnet " + s.SubnetIDs[0] + " still exists"
			},
		},
		{
			name: "vpc",
			keep: func(s v1alpha1.EKSStatus, _ workload) keep { return keep{vpcs: []string{s.VpcID}} },
			want: func(s v1alpha1.EKSStatus, _ workload) string {
				return "leak check failed: vpc " + s.VpcID + " still exists"
			},
		},
		{
			name: "two kinds, in kind order",
			keep: func(s v1alpha1.EKSStatus, _ workload) keep {
				return keep{vpcs: []string{s.VpcID}, clusters: []string{s.ClusterName}}
			},
			want: func(s v1alpha1.EKSStatus, _ workload) string {
				return "leak check failed: cluster ci1-abc still exists; leak check failed: vpc " + s.VpcID + " still exists"
			},
		},
		{
			name: "two of one kind",
			keep: func(s v1alpha1.EKSStatus, _ workload) keep { return keep{subnets: s.SubnetIDs} },
			want: func(s v1alpha1.EKSStatus, _ workload) string {
				return "leak check failed: subnet " + s.SubnetIDs[0] + " still exists; " +
					"leak check failed: subnet " + s.SubnetIDs[1] + " still exists"
			},
		},
		{
			name: "all gone",
			keep: func(v1alpha1.EKSStatus, workload) keep { return keep{} },
			want: func(v1alpha1.EKSStatus, workload) string { return "" },
		},
		{
			name: "a role describe error is not gone",
			keep: func(v1alpha1.EKSStatus, workload) keep { return keep{} },
			fail: func(f *awsfake.Fake) { f.Store.FailNext("GetRole", accessDenied()) },
			want: func(v1alpha1.EKSStatus, workload) string {
				return "leak check: get role ci1-abc-eks-cluster: api error AccessDeniedException: denied"
			},
		},
		{
			name: "an internet gateway describe error is not gone",
			keep: func(v1alpha1.EKSStatus, workload) keep { return keep{} },
			fail: func(f *awsfake.Fake) { f.Store.FailNext("DescribeInternetGateways", accessDenied()) },
			want: func(s v1alpha1.EKSStatus, _ workload) string {
				return "leak check: describe internet gateway " + s.InternetGatewayID + ": api error AccessDeniedException: denied"
			},
		},
		{
			name: "a route table describe error is not gone",
			keep: func(v1alpha1.EKSStatus, workload) keep { return keep{} },
			fail: func(f *awsfake.Fake) { f.Store.FailNext("DescribeRouteTables", accessDenied()) },
			want: func(s v1alpha1.EKSStatus, _ workload) string {
				return "leak check: describe route table " + s.RouteTableID + ": api error AccessDeniedException: denied"
			},
		},
		{
			name: "a subnet describe error is not gone",
			keep: func(v1alpha1.EKSStatus, workload) keep { return keep{} },
			fail: func(f *awsfake.Fake) { f.Store.FailNext("DescribeSubnets", accessDenied()) },
			want: func(s v1alpha1.EKSStatus, _ workload) string {
				return "leak check: describe subnet " + s.SubnetIDs[0] + ": api error AccessDeniedException: denied"
			},
		},
		{
			name: "a vpc describe error is not gone",
			keep: func(v1alpha1.EKSStatus, workload) keep { return keep{} },
			fail: func(f *awsfake.Fake) { f.Store.FailNext("DescribeVpcs", accessDenied()) },
			want: func(s v1alpha1.EKSStatus, _ workload) string {
				return "leak check: describe vpc " + s.VpcID + ": api error AccessDeniedException: denied"
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := awsfake.New()
			s := f.SeedEKSEnvironment(testRegion, testCluster)
			w := seedWorkload(t, f, s)
			k := tc.keep(s, w)
			st := f.Store
			prune(st.Clusters, k.clusters)
			prune(st.Nodegroups, k.nodegroups)
			prune(st.Roles, k.roles)
			prune(st.AttachedPolicies, k.roles)
			prune(st.LoadBalancers, k.lbs)
			prune(st.TargetGroups, nil)
			prune(st.Listeners, nil)
			prune(st.ClassicLoadBalancers, k.classic)
			prune(st.Volumes, k.volumes)
			prune(st.InternetGateways, k.igws)
			prune(st.RouteTables, k.rtbs)
			prune(st.Subnets, k.subnets)
			prune(st.Vpcs, k.vpcs)
			if tc.fail != nil {
				tc.fail(f)
			}

			err := newTestCleaner(t, f).VerifyEKSTeardown(t.Context(), &s)
			if want := tc.want(s, w); want == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, want)
			}
		})
	}
}

// TestTeardownEKSDescribeErrorsStopTeardown pins that an AccessDenied from a
// list or describe call the teardown makes stops it with the step's error,
// instead of being read as "nothing there" and skipped. Mutations that turn
// it RED: treat any ListNodegroups error as the end of the list (row
// ListNodegroups); return nil on a DescribeLoadBalancers (Classic) error (row
// DescribeClassicLoadBalancers); return nil on a DescribeVolumes error (row
// DescribeVolumes); break out of the attachment-filtered DescribeInternetGateways
// on an error (row DescribeInternetGateways); break out of DescribeRouteTables
// on an error (row DescribeRouteTables).
func TestTeardownEKSDescribeErrorsStopTeardown(t *testing.T) {
	t.Parallel()
	tests := []struct {
		method string
		// checked is how often the ownership check calls method before the
		// teardown does; those calls are let through.
		checked int
		want    func(s v1alpha1.EKSStatus) string
	}{
		{"ListNodegroups", 1, func(v1alpha1.EKSStatus) string {
			return "teardown eks cluster ci1-abc: list node groups: api error AccessDeniedException: denied"
		}},
		{"DescribeClassicLoadBalancers", 0, func(v1alpha1.EKSStatus) string {
			return "teardown eks cluster ci1-abc: describe classic load balancers: api error AccessDeniedException: denied"
		}},
		{"DescribeVolumes", 0, func(v1alpha1.EKSStatus) string {
			return "teardown eks cluster ci1-abc: describe volumes: api error AccessDeniedException: denied"
		}},
		{"DescribeInternetGateways", 1, func(s v1alpha1.EKSStatus) string {
			return "teardown eks vpc " + s.VpcID + ": describe internet gateways: api error AccessDeniedException: denied"
		}},
		{"DescribeRouteTables", 1, func(s v1alpha1.EKSStatus) string {
			return "teardown eks vpc " + s.VpcID + ": describe route tables: api error AccessDeniedException: denied"
		}},
	}
	for _, tc := range tests {
		t.Run(tc.method, func(t *testing.T) {
			t.Parallel()
			f := awsfake.New()
			s := f.SeedEKSEnvironment(testRegion, testCluster)
			seedWorkload(t, f, s)
			for range tc.checked {
				f.Store.FailNext(tc.method, nil)
			}
			f.Store.FailNext(tc.method, accessDenied())
			require.EqualError(t, newTestCleaner(t, f).TeardownEKS(t.Context(), &s, testCluster), tc.want(s))
		})
	}
}

// TestVerifyEKSTeardownDescribeErrors pins that the leak check reports an
// AccessDenied as an error, never as "gone". Mutations that turn it RED: read
// any DescribeCluster error as NotFound (row DescribeCluster); read any
// DescribeNodegroup error as NotFound (row DescribeNodegroup); return no leak on
// a DescribeLoadBalancers error (row DescribeLoadBalancers); the same for the
// Classic ELB describe (row DescribeClassicLoadBalancers) and for
// DescribeVolumes (row DescribeVolumes).
func TestVerifyEKSTeardownDescribeErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		method string
		want   string
	}{
		{"DescribeCluster", "leak check: describe cluster ci1-abc: api error AccessDeniedException: denied"},
		{"DescribeNodegroup", "leak check: describe node group ng: api error AccessDeniedException: denied"},
		{"DescribeLoadBalancers", "leak check: describe load balancers: api error AccessDeniedException: denied"},
		{"DescribeClassicLoadBalancers", "leak check: describe classic load balancers: api error AccessDeniedException: denied"},
		{"DescribeVolumes", "leak check: describe volumes: api error AccessDeniedException: denied"},
	}
	for _, tc := range tests {
		t.Run(tc.method, func(t *testing.T) {
			t.Parallel()
			f := awsfake.New()
			s := f.SeedEKSEnvironment(testRegion, testCluster)
			c := newTestCleaner(t, f)
			require.NoError(t, c.TeardownEKS(t.Context(), &s, testCluster))
			f.Store.FailNext(tc.method, accessDenied())
			require.EqualError(t, c.VerifyEKSTeardown(t.Context(), &s), tc.want)
		})
	}
}

// TestVerifyEKSTeardownChecksRecordedNodegroups pins that a node group recorded
// in status.eks is checked by name even when ListNodegroups does not return it
// (eventual consistency). Mutation that turns it RED: check only the listed
// node groups, not the recorded ones.
func TestVerifyEKSTeardownChecksRecordedNodegroups(t *testing.T) {
	t.Parallel()
	f := awsfake.New()
	s := f.SeedEKSEnvironment(testRegion, testCluster)
	c := newTestCleaner(t, f)
	f.Store.FailNext("ListNodegroups", &ekstypes.ResourceNotFoundException{Message: nil})
	require.EqualError(t, c.VerifyEKSTeardown(t.Context(), &s),
		"leak check failed: cluster ci1-abc still exists; "+
			"leak check failed: node group ng still exists; "+
			"leak check failed: role ci1-abc-eks-cluster still exists; "+
			"leak check failed: role ci1-abc-eks-node still exists; "+
			"leak check failed: internet gateway "+s.InternetGatewayID+" still exists; "+
			"leak check failed: route table "+s.RouteTableID+" still exists; "+
			"leak check failed: subnet "+s.SubnetIDs[0]+" still exists; "+
			"leak check failed: subnet "+s.SubnetIDs[1]+" still exists; "+
			"leak check failed: vpc "+s.VpcID+" still exists")
}

// prune deletes every key of m that is not in keep.
func prune[V any](m map[string]V, keep []string) {
	maps.DeleteFunc(m, func(k string, _ V) bool { return !slices.Contains(keep, k) })
}
