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
	"io"
	"maps"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	awseks "github.com/aws/aws-sdk-go-v2/service/eks"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancing"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/servicequotas"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/provider/envcache"
)

// testCallerCIDR is the public IP /32 that newTestProvider reports for the
// caller.
const testCallerCIDR = "203.0.113.7/32"

// testToken is the EKS token that newTestProvider's token source returns.
const testToken = "k8s-aws-v1.fake" //nolint:gosec // G101: a fake token the fake API server accepts

// testTokenSource returns testToken for any cluster.
func testTokenSource(context.Context, string) (string, error) { return testToken, nil }

// The condition states a cache holds, as conditionStates reports them.
var (
	progressingStates = []string{"Available=False", "Progressing=True", "Degraded=False", "Terminated=False"}
	degradedStates    = []string{"Available=False", "Progressing=False", "Degraded=True", "Terminated=False"}
	terminatedStates  = []string{"Available=False", "Progressing=False", "Degraded=False", "Terminated=True"}
	availableStates   = []string{"Available=True", "Progressing=False", "Degraded=False", "Terminated=False"}
)

// testLogger returns a logger that discards its output.
func testLogger() *logger.FunLogger {
	log := logger.NewLogger()
	log.Out = io.Discard
	return log
}

func noSleep(time.Duration) {}

// testOptions returns what newTestProvider gives every provider: every fake
// client of f, testTokenSource, a no-op sleep, a 1ms waiter delay and
// testCallerCIDR as the caller's public IP.
func testOptions(f *awsfake.Fake) []Option {
	return []Option{
		WithEKSClient(f.EKS),
		WithIAMClient(f.IAM),
		WithEC2Client(f.EC2),
		WithELBv2Client(f.ELBv2),
		WithELBClient(f.ELB),
		WithServiceQuotasClient(f.ServiceQuotas),
		WithTokenSource(testTokenSource),
		WithSleep(noSleep),
		WithWaiterDelay(time.Millisecond),
		WithCallerCIDR(func() (string, error) { return testCallerCIDR, nil }),
	}
}

// newTestProvider returns a provider for env over every fake client of f,
// with testOptions and then opts, and a cache file in t.TempDir() that does
// not exist yet. It returns the cache path.
func newTestProvider(t *testing.T, env *v1alpha1.Environment, f *awsfake.Fake, opts ...Option) (*Provider, string) {
	t.Helper()
	cache := filepath.Join(t.TempDir(), "cache.yaml")
	p, err := New(testLogger(), *env, cache, append(testOptions(f), opts...)...)
	require.NoError(t, err)
	return p, cache
}

// writeCache stores env as the cache file at path.
func writeCache(t *testing.T, env *v1alpha1.Environment, path string) {
	t.Helper()
	require.NoError(t, envcache.Write(env, path))
}

// readCache loads the cache file at path.
func readCache(t *testing.T, path string) *v1alpha1.Environment {
	t.Helper()
	env, err := envcache.Read(path)
	require.NoError(t, err)
	return env
}

// conditionStates returns each condition as "<type>=<status>", in order.
func conditionStates(conditions []metav1.Condition) []string {
	states := make([]string, 0, len(conditions))
	for _, c := range conditions {
		states = append(states, c.Type+"="+string(c.Status))
	}
	return states
}

// accessDenied is the error AWS returns to a principal without the
// permission.
func accessDenied() error {
	return &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "denied"}
}

// sortedKeys returns the keys of m, sorted. The fake numbers its IDs in
// creation order, so for IDs of one kind this is also the creation order.
func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

// keyOrEmpty returns the only key of m, or "" when m is empty.
func keyOrEmpty[V any](t *testing.T, m map[string]V) string {
	t.Helper()
	keys := sortedKeys(m)
	if len(keys) == 0 {
		return ""
	}
	require.Len(t, keys, 1)
	return keys[0]
}

// inputs returns the recorded inputs of method, as In.
func inputs[In any](t *testing.T, f *awsfake.Fake, method string) []In {
	t.Helper()
	var out []In
	for _, in := range f.Store.Inputs(method) {
		typed, ok := in.(In)
		require.True(t, ok, "%s input has type %T", method, in)
		out = append(out, typed)
	}
	return out
}

// clientRegions returns the region of each client p holds; every client
// must be a real SDK client.
func clientRegions(p *Provider) map[string]string {
	return map[string]string{
		"eks":           p.eks.(*awseks.Client).Options().Region,
		"iam":           p.iam.(*iam.Client).Options().Region,
		"ec2":           p.ec2.(*ec2.Client).Options().Region,
		"elbv2":         p.elbv2.(*elasticloadbalancingv2.Client).Options().Region,
		"elb":           p.elb.(*elasticloadbalancing.Client).Options().Region,
		"servicequotas": p.quotas.(*servicequotas.Client).Options().Region,
	}
}

// allRegions is what clientRegions returns when every client is in region.
func allRegions(region string) map[string]string {
	return map[string]string{
		"eks": region, "iam": region, "ec2": region, "elbv2": region, "elb": region, "servicequotas": region,
	}
}
