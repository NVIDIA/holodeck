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
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	meta "k8s.io/apimachinery/pkg/api/meta"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
)

// instanceNotFound is what EC2 answers for an instance it does not know, or
// does not know yet.
var instanceNotFound = &smithy.GenericAPIError{
	Code: "InvalidInstanceID.NotFound", Message: "The instance ID does not exist",
}

// staleEC2 is the fake EC2 whose view of new instances lags. It answers the
// DescribeInstances and TerminateInstances requests that name an instance
// with InvalidInstanceID.NotFound for lag after a launch, once it answered
// seen DescribeInstances requests, and for lag after a refused
// ModifyNetworkInterfaceAttribute, the request that fails a create once its
// instances run.
type staleEC2 struct {
	*awsfake.FakeEC2
	seen int
	lag  time.Duration

	mu    sync.Mutex
	since time.Time
}

func (c *staleEC2) stale() bool {
	return c.seen <= 0 && time.Since(c.since) < c.lag
}

func (c *staleEC2) RunInstances(ctx context.Context, in *ec2.RunInstancesInput, opts ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.since = time.Now()
	return c.FakeEC2.RunInstances(ctx, in, opts...)
}

func (c *staleEC2) ModifyNetworkInterfaceAttribute(ctx context.Context, in *ec2.ModifyNetworkInterfaceAttributeInput, opts ...func(*ec2.Options)) (*ec2.ModifyNetworkInterfaceAttributeOutput, error) {
	out, err := c.FakeEC2.ModifyNetworkInterfaceAttribute(ctx, in, opts...)
	if err != nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.seen, c.since = 0, time.Now()
	}
	return out, err
}

// DescribeInstances takes a tenth of a second: the SDK's waiters end only
// when their requests take time.
func (c *staleEC2) DescribeInstances(ctx context.Context, in *ec2.DescribeInstancesInput, opts ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	time.Sleep(100 * time.Millisecond)
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(in.InstanceIds) > 0 && c.stale() {
		return nil, awsfake.EC2Error("DescribeInstances", instanceNotFound)
	}
	c.seen--
	return c.FakeEC2.DescribeInstances(ctx, in, opts...)
}

func (c *staleEC2) TerminateInstances(ctx context.Context, in *ec2.TerminateInstancesInput, opts ...func(*ec2.Options)) (*ec2.TerminateInstancesOutput, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stale() {
		return nil, awsfake.EC2Error("TerminateInstances", instanceNotFound)
	}
	return c.FakeEC2.TerminateInstances(ctx, in, opts...)
}

// always is a staleEC2.seen no create or delete reaches.
const always = 1000

// strictFake returns a fake that applies AWS's delete rules.
func strictFake() *awsfake.Fake {
	f := awsfake.New()
	f.Store.StrictDependencies()
	f.Store.StrictSecurityGroups()
	return f
}

// newClockProvider builds a provider for env over client and f that sleeps
// for as long as it asks to; a nil client knows every instance at once. In a
// synctest bubble that takes no real time, and time.Since tells how long the
// provider took.
func newClockProvider(t *testing.T, f *awsfake.Fake, client *staleEC2, env v1alpha1.Environment, cacheFile string) *Provider {
	t.Helper()
	if client == nil {
		client = &staleEC2{FakeEC2: f.EC2, seen: always}
	}
	p := newDeleteTestProvider(t, f, env, cacheFile)
	p.sleep = time.Sleep
	p.ec2 = client
	return p
}

// twoNodeEnv returns a cluster environment named name with one
// control-plane node and one worker.
func twoNodeEnv(name string) v1alpha1.Environment {
	env := haClusterEnv(name)
	env.Spec.Cluster.ControlPlane.Count = 1
	env.Spec.Cluster.HighAvailability = nil
	return env
}

// launchEnvs are the environments the launch tests create: nodes is how
// many instances each launches.
var launchEnvs = []struct {
	name  string
	env   func(name string) v1alpha1.Environment
	nodes int
}{
	{"single node", singleNodeEnv, 1},
	{"cluster", twoNodeEnv, 2},
}

// TestCreate_FindsANewInstanceDespiteNotFound: a create succeeds when EC2
// does not know a launched instance yet, or answers NotFound for it after a
// request already saw it running, and records the DNS names EC2 gave the
// instances. The delete that follows removes everything.
//
// Mutation: describe the instance again after the wait, in create.go or
// cluster.go -> its "after it was seen" rows RED.
func TestCreate_FindsANewInstanceDespiteNotFound(t *testing.T) {
	for _, le := range launchEnvs {
		for _, tc := range []struct {
			name string
			seen int
			lag  time.Duration
		}{
			{"before it was seen", 0, 30 * time.Second},
			{"after it was seen", 1, 10 * time.Second},
			{"after every instance was seen", le.nodes, 10 * time.Second},
		} {
			t.Run(le.name+", "+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					f := strictFake()
					client := &staleEC2{FakeEC2: f.EC2, seen: tc.seen, lag: tc.lag}
					cacheFile := filepath.Join(t.TempDir(), "cache.yaml")

					require.NoError(t, newClockProvider(t, f, client, le.env("launch"), cacheFile).Create())

					first := f.Store.Instances[cacheProps(t, cacheFile)[InstanceID]]
					require.NotNil(t, first)
					assert.Equal(t, aws.ToString(first.PublicDnsName), cacheProps(t, cacheFile)[PublicDnsName])
					if cluster := readCache(t, cacheFile).Status.Cluster; cluster != nil {
						require.Len(t, cluster.Nodes, le.nodes)
						for _, node := range cluster.Nodes {
							assert.Equal(t, aws.ToString(f.Store.Instances[node.InstanceID].PublicIpAddress), node.PublicIP)
						}
					}

					require.NoError(t, newClockProvider(t, f, client, readCache(t, cacheFile), cacheFile).Delete())
					assertLive(t, f, nil, "after the delete")
				})
			})
		}
	}
}

// TestCreate_RollsBackASingleNodeAfterAFailedCall injects an error into
// each call a single-node create makes after it created something, with
// AWS's delete rules on. The create must return the error alone, delete
// exactly what it made, each with one request AWS accepts, within two
// minutes, record a Degraded condition that says so, and leave another
// environment alone. The rows from the route table on are
// NVIDIA/holodeck#952.
//
// Mutations: delete the route table before the subnet -> the rows from the
// association on RED; skip the instances in the rollback -> the rows after
// RunInstances RED.
func TestCreate_RollsBackASingleNodeAfterAFailedCall(t *testing.T) {
	var (
		subnet  = []string{VpcID, SubnetID}
		gateway = append([]string{InternetGwID}, subnet...)
		network = append([]string{RouteTable}, gateway...)
		group   = append([]string{SecurityGroupID}, network...)
		all     = append([]string{InstanceID}, group...)
	)
	for _, tc := range []struct {
		method string
		// made are the properties that record what the create made.
		made []string
	}{
		{"CreateVpc", nil},
		{"ModifyVpcAttribute", []string{VpcID}},
		{"CreateSubnet", []string{VpcID}},
		{"CreateInternetGateway", subnet},
		{"AttachInternetGateway", gateway},
		{"CreateRouteTable", gateway},
		{"AssociateRouteTable", network},
		{"CreateRoute", network},
		{"CreateSecurityGroup", network},
		{"AuthorizeSecurityGroupIngress", group},
		{"RunInstances", group},
		{"DescribeInstances", all},
		{"CreateTags", all},
		{"ModifyNetworkInterfaceAttribute", all},
	} {
		t.Run(tc.method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := strictFake()
				createEnv(t, f, singleNodeEnv("foreign-single"))
				foreign := liveResources(f)
				injected := &smithy.GenericAPIError{Code: "UnauthorizedOperation", Message: "injected"}
				f.Store.FailNext(tc.method, injected)
				cacheFile := filepath.Join(t.TempDir(), "cache.yaml")
				mark, start := f.Store.CallCount(), time.Now()

				err := newClockProvider(t, f, nil, singleNodeEnv("failed-create"), cacheFile).Create()

				require.ErrorIs(t, err, injected)
				require.NotContains(t, err.Error(), "rolling back")
				assert.Less(t, time.Since(start), 2*time.Minute)
				props := cacheProps(t, cacheFile)
				made := map[string]bool{}
				for _, name := range tc.made {
					made[props[name]] = true
				}
				var want []string
				for i, id := range []string{InstanceID, SecurityGroupID, SubnetID, RouteTable, InternetGwID, InternetGwID, VpcID} {
					if made[props[id]] {
						want = append(want, singleNodeDeleteRequests(props)[i])
					}
				}
				assertRequests(t, requestsSince(f, mark), want)
				assertLive(t, f, foreign, "after the rollback")
				degraded := meta.FindStatusCondition(readCache(t, cacheFile).Status.Conditions, v1alpha1.ConditionDegraded)
				require.NotNil(t, degraded)
				assert.Equal(t, "True", string(degraded.Status))
				assert.Equal(t, err.Error()+"; the resources the create made are deleted", degraded.Message)
			})
		})
	}
}

// TestCreate_RollsBackASingleNodeAfterAFailedCacheWrite: a create that made
// everything and cannot record it as available deletes it again.
// Mutation: skip the instances in the rollback -> RED.
func TestCreate_RollsBackASingleNodeAfterAFailedCacheWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := strictFake()
		p := newClockProvider(t, f, nil, singleNodeEnv("failed-create"), filepath.Join(t.TempDir(), "cache.yaml"))
		injected := errors.New("injected: cache file write refused")
		p.writeCache = func(env *v1alpha1.Environment, path string) error {
			if meta.IsStatusConditionTrue(env.Status.Conditions, v1alpha1.ConditionAvailable) {
				return injected
			}
			return update(env, path)
		}

		err := p.Create()

		require.EqualError(t, err, "error creating cache file: injected: cache file write refused")
		assertLive(t, f, nil, "after the rollback")
	})
}

// TestCreate_NamesTheInstanceTheCacheFileDoesNotRecord: when the cache file
// cannot be written once the instance runs, and the rollback cannot
// terminate it, the error names the instance: no delete finds it from the
// cache file.
// Mutation: leave the instance out of the unrecorded IDs -> RED.
func TestCreate_NamesTheInstanceTheCacheFileDoesNotRecord(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := strictFake()
		cacheFile := filepath.Join(t.TempDir(), "cache.yaml")
		p := newClockProvider(t, f, nil, singleNodeEnv("failed-create"), cacheFile)
		full := errors.New("injected: no space left on device")
		p.writeCache = func(env *v1alpha1.Environment, path string) error {
			if propertyValue(&env.Status, InstanceID) != "" {
				return full
			}
			return update(env, path)
		}
		f.Store.FailNext("CreateTags", errors.New("injected: CreateTags refused"))
		for range maxRetries {
			f.Store.FailNext("TerminateInstances", errors.New("injected: TerminateInstances refused"))
		}

		err := p.Create()

		require.EqualError(t, err, "error creating EC2 instance: fail to tag network to instance: injected: CreateTags refused"+
			"; error rolling back the create: failed to delete EC2 instances: error terminating instances: injected: TerminateInstances refused"+
			"; the cache file "+cacheFile+" could not be written and does not record "+onlyID(t, f.Store.Instances, "instance")+
			": error recording resources in the cache file: injected: no space left on device")
	})
}

// TestCreate_RollsBackOnlyWhatASingleNodeCreateMade: a status in the
// environment Create gets, which names another environment's resources, its
// instance also as a cluster node, does not reach the rollback or its
// record.
// Mutation: keep the submitted cluster status in the rollback -> it stops
// at the other environment's instance -> RED.
func TestCreate_RollsBackOnlyWhatASingleNodeCreateMade(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := strictFake()
		foreignCache := createEnv(t, f, singleNodeEnv("foreign-single"))
		foreign := liveResources(f)
		env := singleNodeEnv("failed-create")
		env.Status = readCache(t, foreignCache).Status
		env.Status.Cluster = &v1alpha1.ClusterStatus{Nodes: []v1alpha1.NodeStatus{{
			Name: "node-0", InstanceID: cacheProps(t, foreignCache)[InstanceID],
		}}}
		injected := errors.New("injected: CreateTags refused")
		f.Store.FailNext("CreateTags", injected)
		cacheFile := filepath.Join(t.TempDir(), "cache.yaml")

		err := newClockProvider(t, f, nil, env, cacheFile).Create()

		require.EqualError(t, err, "error creating EC2 instance: fail to tag network to instance: injected: CreateTags refused")
		assertLive(t, f, foreign, "after the rollback")
		require.Nil(t, readCache(t, cacheFile).Status.Cluster)
		for name, value := range cacheProps(t, foreignCache) {
			if value != "" && name != AvailabilityZone && name != regionProp && name != accountProp {
				assert.NotEqual(t, value, cacheProps(t, cacheFile)[name], name)
			}
		}
	})
}

// TestCreate_RollsBackAnInstanceEC2DoesNotFind: when a create fails after a
// launch, and EC2 does not know the new instances yet when the rollback asks
// for them, the rollback asks again until it does and leaves nothing. The
// first row is the control; in the last, the wait for the instance itself
// runs out.
//
// Mutations: take the first NotFound for a deleted instance -> every row
// but the first RED.
func TestCreate_RollsBackAnInstanceEC2DoesNotFind(t *testing.T) {
	for _, le := range launchEnvs {
		for _, tc := range []struct {
			name string
			seen int
			lag  time.Duration
			// waitFails is set when the create fails at the wait instead of
			// at the injected fault.
			waitFails bool
		}{
			{name: "EC2 knows it", seen: always},
			{name: "one NotFound", seen: always, lag: time.Second},
			{name: "NotFound for a minute", seen: always, lag: time.Minute},
			{name: "NotFound since the launch", lag: 5*time.Minute + 30*time.Second, waitFails: true},
		} {
			t.Run(le.name+", "+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					f := strictFake()
					client := &staleEC2{FakeEC2: f.EC2, seen: tc.seen, lag: tc.lag}
					injected := errors.New("injected: ModifyNetworkInterfaceAttribute refused")
					if !tc.waitFails {
						f.Store.FailNext("ModifyNetworkInterfaceAttribute", injected)
					}
					start := time.Now()

					err := newClockProvider(t, f, client, le.env("launch"), filepath.Join(t.TempDir(), "cache.yaml")).Create()

					if tc.waitFails {
						require.ErrorContains(t, err, "exceeded max wait time for InstanceRunning waiter")
					} else {
						require.ErrorIs(t, err, injected)
					}
					require.NotContains(t, err.Error(), "rolling back")
					assertLive(t, f, nil, "after the rollback")
					assert.Less(t, time.Since(start), 10*time.Minute)
				})
			})
		}
	}
}

// TestCreate_KeepsTheRecordOfAnInstanceEC2DoesNotFind: when EC2 does not
// know the new instances for longer than the rollback asks, the create
// returns both errors and the cache file records every resource that is
// left, so a delete that finds the instances removes everything.
// Mutation: leave the instance out of what the rollback records -> the
// single-node row RED.
func TestCreate_KeepsTheRecordOfAnInstanceEC2DoesNotFind(t *testing.T) {
	for _, le := range launchEnvs {
		t.Run(le.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := strictFake()
				client := &staleEC2{FakeEC2: f.EC2, seen: always, lag: time.Hour}
				injected := errors.New("injected: ModifyNetworkInterfaceAttribute refused")
				f.Store.FailNext("ModifyNetworkInterfaceAttribute", injected)
				cacheFile := filepath.Join(t.TempDir(), "cache.yaml")

				err := newClockProvider(t, f, client, le.env("launch"), cacheFile).Create()

				require.ErrorIs(t, err, injected)
				require.ErrorContains(t, err, "error rolling back the create, the cache file "+cacheFile+" records the resources that may remain: ")
				require.ErrorContains(t, err, "DependencyViolation")
				require.Equal(t, le.nodes, f.Store.ResourceCounts()["instances"])
				env := readCache(t, cacheFile)
				if env.Status.Cluster == nil {
					require.Empty(t, unrecordedResources(f, cacheProps(t, cacheFile)))
				}

				time.Sleep(time.Hour)
				require.NoError(t, newClockProvider(t, f, client, env, cacheFile).Delete())
				assertLive(t, f, nil, "after the delete")
			})
		})
	}
}

// TestDelete_RetriesATerminateThatDoesNotFindTheInstances: EC2 terminates
// none of the instances a request names when it does not know one of them,
// so Delete, which found all of them, sends the request again.
// Mutation: take NotFound for terminated instances -> RED.
func TestDelete_RetriesATerminateThatDoesNotFindTheInstances(t *testing.T) {
	for _, le := range launchEnvs {
		t.Run(le.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := strictFake()
				cacheFile := createEnv(t, f, le.env("launch"))
				f.Store.FailNext("TerminateInstances", awsfake.EC2Error("TerminateInstances", instanceNotFound))
				start := time.Now()

				require.NoError(t, newClockProvider(t, f, nil, readCache(t, cacheFile), cacheFile).Delete())

				assert.Equal(t, 2, f.Store.CallsTo("TerminateInstances"))
				assertLive(t, f, nil, "after the delete")
				assert.Less(t, time.Since(start), 2*time.Minute)
			})
		})
	}
}

// TestDelete_AcceptsLongGoneInstances: EC2 forgets a terminated instance
// after about an hour. A delete whose VPC is gone too asks for each instance
// once and does not wait: a VPC cannot be deleted while it holds an
// instance. A delete whose VPC still exists asks again for two minutes in
// all, not for each instance, and then deletes the rest.
//
// Mutations: ask again although the VPC is gone -> the first rows RED;
// count the two minutes for each instance -> the last row RED.
func TestDelete_AcceptsLongGoneInstances(t *testing.T) {
	// forget removes the instances from the fake, as EC2 does.
	forget := func(f *awsfake.Fake) {
		clear(f.Store.Instances)
		clear(f.Store.NetworkInterfaces)
	}
	for _, le := range launchEnvs {
		t.Run(le.name+", everything is gone", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := strictFake()
				cacheFile := createEnv(t, f, le.env("launch"))
				require.NoError(t, newClockProvider(t, f, nil, readCache(t, cacheFile), cacheFile).Delete())
				forget(f)
				calls, mark, start := f.Store.CallsTo("DescribeInstances"), f.Store.CallCount(), time.Now()

				require.NoError(t, newClockProvider(t, f, nil, readCache(t, cacheFile), cacheFile).Delete())

				assert.Equal(t, le.nodes, f.Store.CallsTo("DescribeInstances")-calls)
				assertRequests(t, requestsSince(f, mark), nil)
				assert.Less(t, time.Since(start), time.Second)
			})
		})
		t.Run(le.name+", the VPC exists", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := strictFake()
				cacheFile := createEnv(t, f, le.env("launch"))
				forget(f)
				start := time.Now()

				require.NoError(t, newClockProvider(t, f, nil, readCache(t, cacheFile), cacheFile).Delete())

				assert.Zero(t, f.Store.CallsTo("TerminateInstances"))
				assertLive(t, f, nil, "after the delete")
				assert.Greater(t, time.Since(start), 2*time.Minute)
				assert.Less(t, time.Since(start), 3*time.Minute)
			})
		})
	}
}
