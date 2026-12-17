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
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/pkg/provider/envcache"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// seededCache seeds a created eks environment for cluster ci1-aaaa in the
// fake and returns a cache environment whose status.eks names it, with the
// Available conditions a successful create leaves.
func seededCache(f *awsfake.Fake) (*v1alpha1.Environment, v1alpha1.EKSStatus) {
	st := f.SeedEKSEnvironment("us-west-2", "ci1-aaaa")
	env := testutil.ValidEKSEnvironment()
	env.Name = "ci1-aaaa"
	recorded := st
	env.Status.EKS = &recorded
	env.Status.Conditions = envcache.Conditions(v1alpha1.ConditionAvailable, "", "")
	return env, st
}

// renamedEnv is the environment the Action's post step hands the provider:
// setCfgName draws a new name, so it differs from the cluster's.
func renamedEnv() *v1alpha1.Environment {
	env := testutil.ValidEKSEnvironment()
	env.Name = "ci1-bbbb"
	return env
}

// TestDeleteUsesCachedNames (RF 2): delete finds everything by the names in
// the cache's status.eks, not by the environment name, keeps status.eks and
// marks the cache Terminated. Mutation: tear down by the provider's own
// cluster name -> the roles remain -> RED.
func TestDeleteUsesCachedNames(t *testing.T) {
	f := awsfake.New()
	cached, st := seededCache(f)
	p, cache := newTestProvider(t, renamedEnv(), f)
	writeCache(t, cached, cache)

	require.NoError(t, p.Delete())
	require.True(t, f.Store.Empty(), "left after delete: %v", f.Store.ResourceCounts())
	got := readCache(t, cache)
	require.Equal(t, terminatedStates, conditionStates(got.Status.Conditions))
	require.Equal(t, &st, got.Status.EKS)
	require.Equal(t, "ci1-aaaa", got.Name)
}

// TestDeleteChecksOwnershipByTheCachedName: an environment's resources carry
// its name in their Name tag, and the CLI names the cluster after its
// instance ID instead. Delete checks ownership against the environment name
// the cache records, so it deletes the whole environment; a cache whose
// environment name was changed deletes nothing and keeps its conditions.
// Mutations: check against the cluster name or the provider's own name ->
// the first row refused -> RED; skip the check -> the second row deletes ->
// RED.
func TestDeleteChecksOwnershipByTheCachedName(t *testing.T) {
	tests := []struct {
		name    string
		edit    func(env *v1alpha1.Environment)
		wantErr func(st v1alpha1.EKSStatus) string
	}{
		{name: "the cache as the create wrote it"},
		{
			name: "the cache names another environment",
			edit: func(env *v1alpha1.Environment) { env.Name = "someone-else" },
			wantErr: func(st v1alpha1.EKSStatus) string {
				return "delete eks environment ci7-cluster: eks environment someone-else: deleted nothing: " +
					`vpc ` + st.VpcID + ` is tagged Name="test-eks", not "someone-else"; ` +
					`eks cluster ci7-cluster is tagged Name="test-eks", not "someone-else"; ` +
					`iam role ci7-cluster-eks-cluster is tagged Name="test-eks", not "someone-else"; ` +
					`iam role ci7-cluster-eks-node is tagged Name="test-eks", not "someone-else"`
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			f.Store.StrictDependencies()
			p, cache := newTestProvider(t, testutil.ValidEKSEnvironment(), f, WithClusterName("ci7-cluster"))
			require.NoError(t, p.Create())
			env := readCache(t, cache)
			require.Equal(t, "ci7-cluster", env.Status.EKS.ClusterName)
			if tc.edit != nil {
				tc.edit(env)
				writeCache(t, env, cache)
			}
			before := f.Store.ResourceCounts()
			calls := len(f.Store.CallLog())

			post, err := New(testLogger(), *renamedEnv(), cache, testOptions(f)...)
			require.NoError(t, err)
			err = post.Delete()

			if tc.wantErr == nil {
				require.NoError(t, err)
				require.True(t, f.Store.Empty(), "left after delete: %v", f.Store.ResourceCounts())
				return
			}
			require.EqualError(t, err, tc.wantErr(*env.Status.EKS))
			require.Equal(t, before, f.Store.ResourceCounts())
			for _, m := range f.Store.CallLog()[calls:] {
				require.Regexp(t, `^(Describe|List|Get)`, m)
			}
			require.Equal(t, availableStates, conditionStates(readCache(t, cache).Status.Conditions))
		})
	}
}

// TestTeardownOfANameIAMTagsRewrite: IAM tag values allow fewer characters
// than EC2 and EKS ones, so create tags the roles of an environment named
// "gpu-test[a100]" with Name="gpu-test_a100_". Delete, and the rollback of
// a failed create, compare each role with the name as IAM stores it and
// delete the whole environment.
// Mutation: compare the role tag with the name unchanged -> deleted
// nothing -> both rows RED.
func TestTeardownOfANameIAMTagsRewrite(t *testing.T) {
	tests := []struct {
		name string
		// run creates and tears down the environment of p, whose cache is
		// cache, and returns the error of the create.
		run     func(t *testing.T, f *awsfake.Fake, p *Provider, cache string) error
		wantErr string
	}{
		{
			name: "delete",
			run: func(t *testing.T, f *awsfake.Fake, p *Provider, cache string) error {
				require.NoError(t, p.Create())
				require.Contains(t, f.Store.Roles["ci7-cluster-eks-node"].Tags,
					iamtypes.Tag{Key: aws.String("Name"), Value: aws.String("gpu-test_a100_")})
				post, err := New(testLogger(), *renamedEnv(), cache, testOptions(f)...)
				require.NoError(t, err)
				require.NoError(t, post.Delete())
				return nil
			},
		},
		{
			name: "rollback",
			run: func(t *testing.T, f *awsfake.Fake, p *Provider, _ string) error {
				f.Store.FailNext("CreateNodegroup", errors.New("injected"))
				return p.Create()
			},
			wantErr: "create eks environment ci7-cluster: create node groups: create node group cpu: injected",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			f.Store.StrictDependencies()
			env := testutil.ValidEKSEnvironment()
			env.Name = "gpu-test[a100]"
			p, cache := newTestProvider(t, env, f, WithClusterName("ci7-cluster"))

			err := tc.run(t, f, p, cache)

			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.wantErr)
			}
			require.True(t, f.Store.Empty(), "left after the teardown: %v", f.Store.ResourceCounts())
			require.Equal(t, terminatedStates, conditionStates(readCache(t, cache).Status.Conditions))
		})
	}
}

// TestDeleteRerunAfterPartialFailure: a delete that fails part way returns
// the teardown error, leaves the cache conditions as they were, and a fresh
// provider's delete finishes the teardown.
// Mutations: mark the cache Terminated before the teardown -> the
// first-run cache check RED; fail on a cluster that is already gone or on a
// role whose policies are already detached (pkg/cleanup) -> the second run
// RED.
func TestDeleteRerunAfterPartialFailure(t *testing.T) {
	f := awsfake.New()
	cached, _ := seededCache(f)
	f.Store.FailNext("DeleteRole", errors.New("injected: throttled"))
	p, cache := newTestProvider(t, renamedEnv(), f)
	writeCache(t, cached, cache)

	require.EqualError(t, p.Delete(),
		"delete eks environment ci1-aaaa: teardown eks cluster ci1-aaaa: delete role ci1-aaaa-eks-cluster: injected: throttled")
	require.Equal(t, availableStates, conditionStates(readCache(t, cache).Status.Conditions))

	again, err := New(testLogger(), *renamedEnv(), cache, testOptions(f)...)
	require.NoError(t, err)
	require.NoError(t, again.Delete())
	require.True(t, f.Store.Empty(), "left after the second delete: %v", f.Store.ResourceCounts())
	require.Equal(t, terminatedStates, conditionStates(readCache(t, cache).Status.Conditions))
}

// TestDeleteUsesStatusRegion (RF 3): delete loads its clients in
// status.eks.region, not the spec region and not AWS_REGION. Mutations: use
// the spec region -> both rows RED; honour AWS_REGION -> both rows RED.
func TestDeleteUsesStatusRegion(t *testing.T) {
	t.Setenv("AWS_REGION", "eu-west-1")
	env := testutil.ValidEKSEnvironment()
	env.Spec.EKS.Region = "us-east-1"

	t.Run("the clients are built in the status region", func(t *testing.T) {
		cached := testutil.ValidEKSEnvironment()
		// Nothing but the region is recorded, so the teardown makes no call.
		cached.Status.EKS = &v1alpha1.EKSStatus{Region: "us-west-2"}
		cache := filepath.Join(t.TempDir(), "cache.yaml")
		writeCache(t, cached, cache)

		p, err := New(testLogger(), *env, cache)
		require.NoError(t, err)
		require.NoError(t, p.Delete())
		require.Equal(t, allRegions("us-west-2"), clientRegions(p))
	})

	t.Run("a config load failure names the status region", func(t *testing.T) {
		t.Setenv("AWS_PROFILE", "holodeck-missing-profile")
		cached := testutil.ValidEKSEnvironment()
		cached.Status.EKS = &v1alpha1.EKSStatus{Region: "us-west-2", ClusterName: "ci1-aaaa"}
		cache := filepath.Join(t.TempDir(), "cache.yaml")
		writeCache(t, cached, cache)

		p, err := New(testLogger(), *env, cache)
		require.NoError(t, err)
		require.EqualError(t, p.Delete(), "delete eks environment ci1-aaaa: load aws config for region us-west-2: "+
			"failed to get shared config profile, holodeck-missing-profile")
	})
}

// TestDeleteRequiresRecordedRegion: without a readable cache that records
// status.eks.region, delete refuses before any AWS call rather than guess
// names or a region. Mutation: fall back to the spec -> the status rows RED.
func TestDeleteRequiresRecordedRegion(t *testing.T) {
	cases := []struct {
		name    string
		cached  *v1alpha1.Environment
		wantErr func(cache string) string
	}{
		{
			name: "no cache file",
			wantErr: func(cache string) string {
				return "delete eks environment: read env cache: open " + cache + ": no such file or directory"
			},
		},
		{
			name:   "no status.eks",
			cached: testutil.ValidEKSEnvironment(),
			wantErr: func(cache string) string {
				return "delete eks environment: " + cache + " records no status.eks.region"
			},
		},
		{
			name: "status.eks without a region",
			cached: func() *v1alpha1.Environment {
				env := testutil.ValidEKSEnvironment()
				env.Status.EKS = &v1alpha1.EKSStatus{ClusterName: "ci1-aaaa", VpcID: "vpc-1"}
				return env
			}(),
			wantErr: func(cache string) string {
				return "delete eks environment: " + cache + " records no status.eks.region"
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			p, cache := newTestProvider(t, testutil.ValidEKSEnvironment(), f)
			if tc.cached != nil {
				writeCache(t, tc.cached, cache)
			}
			require.EqualError(t, p.Delete(), tc.wantErr(cache))
			require.Zero(t, f.Store.CallCount())
		})
	}
}

// TestDeletePassesSleepAndClockToTeardown: the teardown waits through the
// provider's sleep and bounds the ENI drain with the provider's clock.
// Mutations: drop cleanup.WithSleep -> the sleep row RED (and 30s of real
// sleep); drop cleanup.WithClock -> the drain outlasts its scripted 1000
// polls and succeeds -> the clock row RED.
func TestDeletePassesSleepAndClockToTeardown(t *testing.T) {
	t.Run("sleep", func(t *testing.T) {
		f := awsfake.New()
		cached, st := seededCache(f)
		f.Store.SeedDrainingENI(st.VpcID, 2)
		var sleeps []time.Duration
		p, cache := newTestProvider(t, renamedEnv(), f, WithSleep(func(d time.Duration) { sleeps = append(sleeps, d) }))
		writeCache(t, cached, cache)

		require.NoError(t, p.Delete())
		require.Equal(t, []time.Duration{15 * time.Second, 15 * time.Second}, sleeps)
		require.True(t, f.Store.Empty(), "left after delete: %v", f.Store.ResourceCounts())
	})

	t.Run("clock", func(t *testing.T) {
		f := awsfake.New()
		cached, st := seededCache(f)
		eni := f.Store.SeedDrainingENI(st.VpcID, 1000)
		start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		reads := 0
		clock := func() time.Time {
			reads++
			return start.Add(time.Duration(reads) * 5 * time.Minute)
		}
		p, cache := newTestProvider(t, renamedEnv(), f, WithClock(clock))
		writeCache(t, cached, cache)

		require.EqualError(t, p.Delete(), "delete eks environment ci1-aaaa: teardown eks vpc "+st.VpcID+
			": network interfaces still in use after 10m0s: "+eni)
	})
}
