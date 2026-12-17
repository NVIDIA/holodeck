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
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awseks "github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// newDefaultSleepProvider returns a provider for env over every fake client
// of f, then opts, like newTestProvider but with the provider's own sleep:
// its waits are real.
func newDefaultSleepProvider(t *testing.T, env *v1alpha1.Environment, f *awsfake.Fake, opts ...Option) *Provider {
	t.Helper()
	p, err := New(testLogger(), *env, filepath.Join(t.TempDir(), "cache.yaml"), append([]Option{
		WithEKSClient(f.EKS),
		WithIAMClient(f.IAM),
		WithEC2Client(f.EC2),
		WithELBv2Client(f.ELBv2),
		WithELBClient(f.ELB),
		WithServiceQuotasClient(f.ServiceQuotas),
		WithTokenSource(testTokenSource),
		WithWaiterDelay(time.Millisecond),
		WithCallerCIDR(func() (string, error) { return testCallerCIDR, nil }),
	}, opts...)...)
	require.NoError(t, err)
	return p
}

// siblingFailsEKS is the fake EKS client, except that the first
// CreateNodegroup of "cpu" is refused because the node role is not
// assumable yet, and CreateNodegroup of "gpu" waits for that refusal and
// then fails with "injected".
type siblingFailsEKS struct {
	*awsfake.FakeEKS
	cpuRefused chan struct{}

	mu       sync.Mutex
	cpuCalls int
}

func (e *siblingFailsEKS) CreateNodegroup(ctx context.Context, in *awseks.CreateNodegroupInput, optFns ...func(*awseks.Options)) (*awseks.CreateNodegroupOutput, error) {
	switch aws.ToString(in.NodegroupName) {
	case "cpu":
		if e.countCPUCall() == 1 {
			defer close(e.cpuRefused)
			return nil, &ekstypes.InvalidParameterException{
				Message: aws.String("Role with arn: " + testNodeRoleARN + " could not be assumed"),
			}
		}
	case "gpu":
		<-e.cpuRefused
		return nil, errors.New("injected")
	}
	return e.FakeEKS.CreateNodegroup(ctx, in, optFns...)
}

// countCPUCall counts a CreateNodegroup of "cpu" and returns the count.
func (e *siblingFailsEKS) countCPUCall() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cpuCalls++
	return e.cpuCalls
}

func (e *siblingFailsEKS) calls() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cpuCalls
}

// TestNodegroupIAMRetryStopsWhenASiblingFails (RF 18): a node group whose
// CreateNodegroup waits out an IAM propagation delay stops waiting when
// another node group fails and the group's context ends: it does not sleep
// the 10s interval out, and it does not call CreateNodegroup again with the
// ended context.
// Mutations: sleep without the context (time.Sleep, then ctx.Err()) ->
// the create returns after 10s -> RED; ignore the sleep's error -> a second
// cpu call -> RED.
func TestNodegroupIAMRetryStopsWhenASiblingFails(t *testing.T) {
	f := awsfake.New()
	e := &siblingFailsEKS{FakeEKS: f.EKS, cpuRefused: make(chan struct{})}
	p := newDefaultSleepProvider(t, twoGroupEnv(), f, WithEKSClient(e))

	start := time.Now()
	err := p.Create()
	elapsed := time.Since(start)
	require.EqualError(t, err, "create eks environment test-eks: create node groups: create node group gpu: injected")
	require.Equal(t, 1, e.calls())
	require.Less(t, elapsed, 5*time.Second)
	require.True(t, f.Store.Empty(), "left after the rollback: %v", f.Store.ResourceCounts())
}

// TestTeardownStopsWaitingWhenTheContextEnds (RF 18): the teardown's waits
// (here the 15s poll for network interfaces in use) return the context's
// error as soon as the context ends, instead of sleeping the interval out
// first.
// Mutation: wrap the provider's sleep as `sleep(d); return ctx.Err()` ->
// the teardown returns after 15s -> RED.
func TestTeardownStopsWaitingWhenTheContextEnds(t *testing.T) {
	f := awsfake.New()
	st := f.SeedEKSEnvironment("us-west-2", "ci1-aaaa")
	// The cluster is gone, so the teardown of the network below goes
	// straight to the drain.
	delete(f.Store.Nodegroups, "ci1-aaaa/ng")
	delete(f.Store.Clusters, "ci1-aaaa")
	f.Store.SeedDrainingENI(st.VpcID, 1000)
	p := newDefaultSleepProvider(t, testutil.ValidEKSEnvironment(), f)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	start := time.Now()
	err := p.teardown(ctx, &v1alpha1.EKSStatus{
		Region: "us-west-2", VpcID: st.VpcID, SubnetIDs: st.SubnetIDs,
		InternetGatewayID: st.InternetGatewayID, RouteTableID: st.RouteTableID,
	}, "ci1-aaaa")
	elapsed := time.Since(start)
	require.EqualError(t, err, "teardown eks vpc "+st.VpcID+": wait for network interfaces: context canceled")
	require.Less(t, elapsed, 5*time.Second)
}

// TestDevicePluginWaitStopsWhenTheContextEnds (RF 18): the wait between the
// DaemonSet's readiness polls returns the context's error when the context
// ends, instead of sending another GET with the ended context.
// Mutation: ignore the sleep's error -> the next GET fails with the ended
// context -> another message -> RED.
func TestDevicePluginWaitStopsWhenTheContextEnds(t *testing.T) {
	api := newFakeKubeAPI(t, func(a *fakeKubeAPI) { a.counts = []dsCounts{{1, 0}} })
	f := awsfake.New()
	api.seed(f)
	f.SeedEKSEnvironment("us-west-2", "test-eks")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p, _ := newTestProvider(t, gpuEnv(), f, WithSleep(func(time.Duration) { cancel() }))

	err := p.installDevicePlugin(ctx, &v1alpha1.EKSStatus{Region: "us-west-2", ClusterName: "test-eks"})
	require.EqualError(t, err, "install nvidia device plugin on cluster test-eks: "+
		"wait for daemonset kube-system/nvidia-device-plugin-daemonset: context canceled")
	_, _, getAuths := api.recorded()
	require.Len(t, getAuths, 1)
}
