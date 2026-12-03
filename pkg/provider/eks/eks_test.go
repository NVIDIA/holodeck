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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/pkg/provider/envcache"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// TestNewRejectsMissingSpec: an eks environment without spec.eks is refused.
// Mutation: drop the nil check -> New dereferences nil -> panic -> RED.
func TestNewRejectsMissingSpec(t *testing.T) {
	env := testutil.ValidEKSEnvironment()
	env.Spec.EKS = nil
	p, err := New(testLogger(), *env, filepath.Join(t.TempDir(), "cache.yaml"))
	require.EqualError(t, err, "eks provider: spec.eks is required")
	require.Nil(t, p)
}

// TestNewUsesSpecRegionNotAWSRegionEnv (RF 3): the clients act in
// spec.eks.region whatever AWS_REGION says, and only missing clients are
// built. Mutations: honour AWS_REGION -> the first row RED; overwrite an
// injected client -> the second row RED.
func TestNewUsesSpecRegionNotAWSRegionEnv(t *testing.T) {
	t.Setenv("AWS_REGION", "us-west-2")
	env := testutil.ValidEKSEnvironment()
	env.Spec.EKS.Region = "us-east-1"

	t.Run("every client is built in the spec region", func(t *testing.T) {
		p, err := New(testLogger(), *env, filepath.Join(t.TempDir(), "cache.yaml"))
		require.NoError(t, err)
		require.NoError(t, p.ensureClients(t.Context()))
		require.Equal(t, allRegions("us-east-1"), clientRegions(p))
	})

	t.Run("an injected client is kept", func(t *testing.T) {
		f := awsfake.New()
		p, err := New(testLogger(), *env, filepath.Join(t.TempDir(), "cache.yaml"), WithEKSClient(f.EKS))
		require.NoError(t, err)
		require.NoError(t, p.ensureClients(t.Context()))
		require.Same(t, f.EKS, p.eks)
		require.Equal(t, "us-east-1", p.iam.(*iam.Client).Options().Region)
	})
}

// TestEnsureClientsLoadsConfigOnlyWhenSomethingIsMissing (R8): ensureClients
// loads the AWS config only when a client or the token source was not
// injected, and a token source that was not injected is built from that
// config, in the provider's region. A missing AWS profile makes LoadConfig
// fail (see TestNewMakesNoCalls), which shows whether it ran.
// Mutations: drop the all-injected early return -> the first row RED; leave
// the token source out of the all-injected check -> no config loads and no
// token source is built -> the second and third rows RED; build the default
// token source in another region -> the third row RED.
func TestEnsureClientsLoadsConfigOnlyWhenSomethingIsMissing(t *testing.T) {
	sixClients := func(f *awsfake.Fake) []Option {
		return []Option{
			WithEKSClient(f.EKS), WithIAMClient(f.IAM), WithEC2Client(f.EC2),
			WithELBv2Client(f.ELBv2), WithELBClient(f.ELB), WithServiceQuotasClient(f.ServiceQuotas),
		}
	}

	t.Run("six clients and a token source injected: no config loads", func(t *testing.T) {
		t.Setenv("AWS_PROFILE", "holodeck-missing-profile")
		f := awsfake.New()
		p, err := New(testLogger(), *testutil.ValidEKSEnvironment(), filepath.Join(t.TempDir(), "cache.yaml"),
			append(sixClients(f), WithTokenSource(testTokenSource))...)
		require.NoError(t, err)
		require.NoError(t, p.ensureClients(t.Context()))
		require.Same(t, f.EKS, p.eks)
	})

	t.Run("six clients and no token source: the config loads", func(t *testing.T) {
		t.Setenv("AWS_PROFILE", "holodeck-missing-profile")
		f := awsfake.New()
		p, err := New(testLogger(), *testutil.ValidEKSEnvironment(), filepath.Join(t.TempDir(), "cache.yaml"),
			sixClients(f)...)
		require.NoError(t, err)
		require.EqualError(t, p.ensureClients(t.Context()),
			"load aws config for region us-west-2: failed to get shared config profile, holodeck-missing-profile")
	})

	t.Run("six clients and no token source: the token source comes from the loaded config", func(t *testing.T) {
		// Static keys give the presign credentials; presigning is local, so
		// nothing reaches the isolated endpoint.
		t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
		env := testutil.ValidEKSEnvironment()
		env.Spec.EKS.Region = "eu-central-1"
		f := awsfake.New()
		p, err := New(testLogger(), *env, filepath.Join(t.TempDir(), "cache.yaml"), sixClients(f)...)
		require.NoError(t, err)
		require.NoError(t, p.ensureClients(t.Context()))
		require.Same(t, f.EKS, p.eks)
		require.NotNil(t, p.tokenSource)

		token, err := p.tokenSource(t.Context(), "test-eks")
		require.NoError(t, err)
		scope := strings.Split(presignedURL(t, token).Query().Get("X-Amz-Credential"), "/")
		require.Len(t, scope, 5)
		require.Equal(t, []string{"AKIDEXAMPLE", "eu-central-1", "sts", "aws4_request"},
			[]string{scope[0], scope[2], scope[3], scope[4]})
	})
}

// TestNewRoleNameTooLong: IAM limits role names to 64 characters, and the
// cluster role name is the longer one. Mutations: drop the length check ->
// the 55-character row RED; reject at 64 instead of above it -> the
// 52-character row RED.
func TestNewRoleNameTooLong(t *testing.T) {
	cases := []struct {
		name    string
		cluster string
		wantErr string
	}{
		{
			name:    "55 characters make a 67-character cluster role name",
			cluster: strings.Repeat("a", 55),
			wantErr: `eks provider: IAM role name "` + strings.Repeat("a", 55) +
				`-eks-cluster" is 67 characters; the limit is 64`,
		},
		{
			name:    "52 characters make a 64-character cluster role name",
			cluster: strings.Repeat("a", 52),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := New(testLogger(), *testutil.ValidEKSEnvironment(), filepath.Join(t.TempDir(), "cache.yaml"),
				append(testOptions(awsfake.New()), WithClusterName(tc.cluster))...)
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				require.Nil(t, p)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.cluster+"-eks-cluster", ClusterRoleName(tc.cluster))
			require.Len(t, ClusterRoleName(tc.cluster), 64)
		})
	}
}

// TestNewMakesNoCalls: New makes no AWS call, resolves no IP and loads no
// AWS config, so list, status and describe need no credentials.
// Mutations: resolve the caller IP in New -> the first row RED; call
// LoadConfig in New -> the second row RED.
func TestNewMakesNoCalls(t *testing.T) {
	t.Run("with fakes", func(t *testing.T) {
		f := awsfake.New()
		resolved := false
		p, _ := newTestProvider(t, testutil.ValidEKSEnvironment(), f, WithCallerCIDR(func() (string, error) {
			resolved = true
			return "", errors.New("the caller IP must not be resolved in New")
		}))
		require.Equal(t, "eks", p.Name())
		require.Zero(t, f.Store.CallCount())
		require.False(t, resolved)
	})

	t.Run("without clients and with a missing AWS profile", func(t *testing.T) {
		t.Setenv("AWS_PROFILE", "holodeck-missing-profile")
		env := testutil.ValidEKSEnvironment()
		env.Status.Conditions = envcache.Conditions(v1alpha1.ConditionAvailable, "", "")
		cache := filepath.Join(t.TempDir(), "cache.yaml")
		writeCache(t, env, cache)

		p, err := New(testLogger(), *testutil.ValidEKSEnvironment(), cache)
		require.NoError(t, err)
		conditions, err := p.Status()
		require.NoError(t, err)
		require.Equal(t, availableStates, conditionStates(conditions))

		// The profile does make LoadConfig fail, so neither call above made
		// it.
		require.EqualError(t, p.ensureClients(t.Context()),
			"load aws config for region us-west-2: failed to get shared config profile, holodeck-missing-profile")
	})
}

// TestStatusReadsCacheOnly: Status returns the cached conditions without a
// client. Mutation: Status calls DescribeCluster -> the isolated endpoint
// refuses -> RED.
func TestStatusReadsCacheOnly(t *testing.T) {
	env := testutil.ValidEKSEnvironment()
	env.Status.Conditions = envcache.Conditions(v1alpha1.ConditionAvailable, "", "")
	cache := filepath.Join(t.TempDir(), "cache.yaml")
	writeCache(t, env, cache)

	p, err := New(testLogger(), *testutil.ValidEKSEnvironment(), cache)
	require.NoError(t, err)
	conditions, err := p.Status()
	require.NoError(t, err)
	require.Equal(t, availableStates, conditionStates(conditions))
}

// TestUpdateResourcesTagsUnsupported: tag updates are refused, not ignored.
// Mutation: return nil -> RED.
func TestUpdateResourcesTagsUnsupported(t *testing.T) {
	p, _ := newTestProvider(t, testutil.ValidEKSEnvironment(), awsfake.New())
	require.EqualError(t, p.UpdateResourcesTags(map[string]string{"k": "v"}, "vpc-1"),
		"UpdateResourcesTags is not supported for provider eks")
}

// TestRunStepsRollsBack: a failed step tears down everything recorded so far,
// the cache is written after every step, and a rollback that fails leaves a
// cache that delete can finish from.
// Mutations: skip the rollback -> the first row RED; write the cache only at
// the end -> the first row's between-steps read RED; ignore a cache write
// error -> the third row RED; name the environment instead of the cluster in
// the error -> the cluster-name row RED.
func TestRunStepsRollsBack(t *testing.T) {
	zones := []string{"us-west-2a", "us-west-2b"}
	const attachFailed = "create eks environment test-eks: create iam roles: attach policy " +
		"arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy to test-eks-eks-node: injected"
	newStatus := func() *v1alpha1.EKSStatus {
		return &v1alpha1.EKSStatus{Region: "us-west-2", ClusterName: "test-eks"}
	}
	networkStep := func(p *Provider) step {
		return step{name: "network", run: func(ctx context.Context, st *v1alpha1.EKSStatus) error {
			return p.createNetwork(ctx, st, zones)
		}}
	}
	// failNodePolicy lets the cluster role's policy attach and fails the
	// node role's first one.
	failNodePolicy := func(f *awsfake.Fake) {
		f.Store.FailNext("AttachRolePolicy", nil)
		f.Store.FailNext("AttachRolePolicy", errors.New("injected"))
	}

	t.Run("a failed step rolls back and marks the cache Terminated", func(t *testing.T) {
		f := awsfake.New()
		f.Store.StrictDependencies()
		failNodePolicy(f)
		p, cache := newTestProvider(t, testutil.ValidEKSEnvironment(), f)

		var between *v1alpha1.Environment
		err := p.runSteps(t.Context(), newStatus(), networkStep(p),
			step{name: "iam roles", run: func(ctx context.Context, st *v1alpha1.EKSStatus) error {
				between = readCache(t, cache)
				require.NotNil(t, between.Status.EKS)
				require.Equal(t, sortedKeys(f.Store.Vpcs), []string{between.Status.EKS.VpcID})
				return p.createRoles(ctx, st)
			}})
		require.EqualError(t, err, attachFailed)
		require.True(t, f.Store.Empty(), "left after the rollback: %v", f.Store.ResourceCounts())
		require.Equal(t, terminatedStates, conditionStates(readCache(t, cache).Status.Conditions))
		require.Equal(t, progressingStates, conditionStates(between.Status.Conditions))
	})

	// On the CLI the cluster is named after the instance ID, not the
	// environment, so the error must carry the cluster name.
	t.Run("the error names the cluster, not the environment", func(t *testing.T) {
		const cluster = "holodeck-a1b2c3d4"
		f := awsfake.New()
		failNodePolicy(f)
		p, _ := newTestProvider(t, testutil.ValidEKSEnvironment(), f, WithClusterName(cluster))

		err := p.runSteps(t.Context(), &v1alpha1.EKSStatus{Region: "us-west-2", ClusterName: cluster},
			networkStep(p), step{name: "iam roles", run: p.createRoles})
		require.EqualError(t, err, "create eks environment holodeck-a1b2c3d4: create iam roles: attach policy "+
			"arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy to holodeck-a1b2c3d4-eks-node: injected")
		require.True(t, f.Store.Empty(), "left after the rollback: %v", f.Store.ResourceCounts())
	})

	t.Run("a failed rollback marks the cache Degraded and delete finishes it", func(t *testing.T) {
		f := awsfake.New()
		f.Store.StrictDependencies()
		failNodePolicy(f)
		f.Store.FailNext("DeleteRole", errors.New("injected: throttled"))
		p, cache := newTestProvider(t, testutil.ValidEKSEnvironment(), f)

		err := p.runSteps(t.Context(), newStatus(), networkStep(p),
			step{name: "iam roles", run: p.createRoles})
		require.EqualError(t, err, attachFailed+
			"\nrollback: teardown eks cluster test-eks: delete role test-eks-eks-cluster: injected: throttled")
		require.False(t, f.Store.Empty())
		require.Equal(t, degradedStates, conditionStates(readCache(t, cache).Status.Conditions))

		require.NoError(t, p.Delete())
		require.True(t, f.Store.Empty(), "left after delete: %v", f.Store.ResourceCounts())
	})

	// The first write is the one right after CreateVpc returns.
	t.Run("a cache write that fails rolls back", func(t *testing.T) {
		f := awsfake.New()
		blocker := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(blocker, nil, 0o600))
		p, err := New(testLogger(), *testutil.ValidEKSEnvironment(), filepath.Join(blocker, "cache.yaml"), testOptions(f)...)
		require.NoError(t, err)

		err = p.runSteps(t.Context(), newStatus(), networkStep(p))
		mkdirFailed := "create env cache directory: mkdir " + blocker + ": not a directory"
		vpc := aws.ToString(inputs[*ec2.DeleteVpcInput](t, f, "DeleteVpc")[0].VpcId)
		require.EqualError(t, err, "create eks environment test-eks: create network: write cache after creating vpc "+
			vpc+": "+mkdirFailed+"\nrecord rollback in cache: "+mkdirFailed)
		require.Zero(t, f.Store.CallsTo("ModifyVpcAttribute"))
		require.True(t, f.Store.Empty(), "left after the rollback: %v", f.Store.ResourceCounts())
	})
}
