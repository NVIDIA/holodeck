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

package v1alpha1

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// distinctCIDRs returns n different valid IPv4 CIDRs.
func distinctCIDRs(n int) []string {
	cidrs := make([]string, 0, n)
	for i := range n {
		cidrs = append(cidrs, fmt.Sprintf("198.51.100.%d/32", i))
	}
	return cidrs
}

func TestValidateNodePortAllowedCIDRs(t *testing.T) {
	const field = "spec.cluster.workers.nodePortAllowedCidrs"
	tests := []struct {
		name   string
		cidrs  []string
		errMsg string // empty means valid
	}{
		{name: "unset", cidrs: nil},
		{name: "empty list", cidrs: []string{}},
		{name: "IPv4 CIDRs", cidrs: []string{"203.0.113.0/24", "198.51.100.7/32"}},
		{name: "any address", cidrs: []string{"0.0.0.0/0"}},
		{name: "longest list", cidrs: distinctCIDRs(24)},
		{
			name:  "list too long",
			cidrs: distinctCIDRs(25),
			errMsg: field + " lists 25 CIDRs; at most 24 fit in the default AWS quota" +
				" of 60 inbound rules per security group",
		},
		{
			name:   "not a CIDR",
			cidrs:  []string{"office"},
			errMsg: field + `[0] "office" is not a valid CIDR`,
		},
		{
			name:   "address without prefix length",
			cidrs:  []string{"203.0.113.0/24", "198.51.100.7"},
			errMsg: field + `[1] "198.51.100.7" is not a valid CIDR`,
		},
		{
			name:   "empty entry",
			cidrs:  []string{""},
			errMsg: field + `[0] "" is not a valid CIDR`,
		},
		{
			name:   "prefix length out of range",
			cidrs:  []string{"203.0.113.0/33"},
			errMsg: field + `[0] "203.0.113.0/33" is not a valid CIDR`,
		},
		{
			name:   "IPv6 CIDR",
			cidrs:  []string{"2001:db8::/32"},
			errMsg: field + `[0] "2001:db8::/32" is not an IPv4 CIDR`,
		},
		{
			name:   "IPv4-mapped IPv6 CIDR",
			cidrs:  []string{"::ffff:203.0.113.0/120"},
			errMsg: field + `[0] "::ffff:203.0.113.0/120" is not an IPv4 CIDR`,
		},
		{
			name:   "host bits set",
			cidrs:  []string{"203.0.113.9/24"},
			errMsg: field + `[0] "203.0.113.9/24" has host bits set; use "203.0.113.0/24"`,
		},
		{
			name:   "duplicate entry",
			cidrs:  []string{"203.0.113.0/24", "198.51.100.0/24", "203.0.113.0/24"},
			errMsg: field + `[2] "203.0.113.0/24" is listed more than once`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wp := &WorkerPoolSpec{Count: 1, NodePortAllowedCIDRs: tt.cidrs}
			err := wp.ValidateNodePortAllowedCIDRs()
			if tt.errMsg == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tt.errMsg)
		})
	}
}

// TestNodePortAllowedCIDRsValidationCallers checks that the worker pool,
// cluster and environment validators reject an invalid nodePortAllowedCidrs
// entry. The CLI create and dryrun commands and the GitHub Action call
// Environment.Validate.
func TestNodePortAllowedCIDRsValidationCallers(t *testing.T) {
	const wantErr = `spec.cluster.workers.nodePortAllowedCidrs[0] "office" is not a valid CIDR`
	cluster := func(cidrs ...string) *ClusterSpec {
		return &ClusterSpec{
			Region:       "us-west-2",
			ControlPlane: ControlPlaneSpec{Count: 1},
			Workers:      &WorkerPoolSpec{Count: 2, NodePortAllowedCIDRs: cidrs},
		}
	}

	t.Run("worker pool", func(t *testing.T) {
		assert.EqualError(t, cluster("office").Workers.Validate(), wantErr)
	})

	t.Run("cluster", func(t *testing.T) {
		assert.EqualError(t, cluster("office").Validate(), "workers validation failed: "+wantErr)
	})

	t.Run("environment rejects invalid", func(t *testing.T) {
		env := Environment{Spec: EnvironmentSpec{Provider: ProviderAWS, Cluster: cluster("office")}}
		assert.EqualError(t, env.Validate(), wantErr)
	})

	t.Run("environment accepts valid", func(t *testing.T) {
		env := Environment{Spec: EnvironmentSpec{Provider: ProviderAWS, Cluster: cluster("203.0.113.0/24")}}
		assert.NoError(t, env.Validate())
	})

	t.Run("environment accepts cluster without workers", func(t *testing.T) {
		c := cluster()
		c.Workers = nil
		env := Environment{Spec: EnvironmentSpec{Provider: ProviderAWS, Cluster: c}}
		assert.NoError(t, env.Validate())
	})
}

// TestNodePortAllowedCIDRsYAML pins the field name users write in env.yaml.
// sigs.k8s.io/yaml matches keys case-insensitively on decode, so the marshal
// subtest compares the exact key.
func TestNodePortAllowedCIDRsYAML(t *testing.T) {
	const doc = `
spec:
  cluster:
    region: us-west-2
    controlPlane:
      count: 1
    workers:
      count: 2
      nodePortAllowedCidrs:
        - 203.0.113.0/24
        - 198.51.100.7/32
`
	want := []string{"203.0.113.0/24", "198.51.100.7/32"}

	t.Run("unmarshal", func(t *testing.T) {
		var env Environment
		require.NoError(t, yaml.Unmarshal([]byte(doc), &env))
		require.NotNil(t, env.Spec.Cluster)
		require.NotNil(t, env.Spec.Cluster.Workers)
		assert.Equal(t, want, env.Spec.Cluster.Workers.NodePortAllowedCIDRs)
	})

	t.Run("marshal", func(t *testing.T) {
		out, err := yaml.Marshal(WorkerPoolSpec{Count: 1, NodePortAllowedCIDRs: want})
		require.NoError(t, err)
		assert.Contains(t, string(out), "nodePortAllowedCidrs:\n- 203.0.113.0/24\n- 198.51.100.7/32\n")
	})

	t.Run("unset is omitted", func(t *testing.T) {
		out, err := yaml.Marshal(WorkerPoolSpec{Count: 1})
		require.NoError(t, err)
		assert.NotContains(t, string(out), "nodePortAllowedCidrs")
	})
}

// TestNodePortAllowedCIDRsDeepCopy checks that a copy does not share the list.
func TestNodePortAllowedCIDRsDeepCopy(t *testing.T) {
	orig := &WorkerPoolSpec{NodePortAllowedCIDRs: []string{"203.0.113.0/24"}}
	dup := orig.DeepCopy()
	dup.NodePortAllowedCIDRs[0] = "0.0.0.0/0"
	assert.Equal(t, []string{"203.0.113.0/24"}, orig.NodePortAllowedCIDRs)
}
