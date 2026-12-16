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

package instances

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	"github.com/NVIDIA/holodeck/pkg/provider/envcache"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// TestEKSListAndStatusNeedNoCredentials reads an eks environment through a
// Manager built with no options, as list and status build it, while
// AWS_PROFILE names a profile no config file has: the status comes from the
// conditions in the cache, so an AWS config load, which fails here, would
// turn it into "unknown". Each row names the mutation that turns it RED.
func TestEKSListAndStatusNeedNoCredentials(t *testing.T) {
	const id = "1a2b3c4d"
	tests := []struct {
		name string
		// edit, when set, changes the cache testutil.WriteEKSCache wrote.
		edit func(env *v1alpha1.Environment)
		want string
	}{
		{
			// Mutations: drop getProviderStatus's eks branch -> "unknown";
			// call DescribeCluster in it (through the provider) or call
			// LoadConfig while building the provider -> the missing
			// profile fails the config load -> "unknown".
			name: "created",
			want: "running",
		},
		{
			// create names the cluster after the instance ID, so it
			// accepts a metadata.name too long to name the IAM roles.
			// Mutation: drop WithClusterName from getProviderStatus ->
			// eks.New rejects the 65-character role name -> "unknown".
			name: "metadata.name of 53 characters",
			edit: func(env *v1alpha1.Environment) { env.Name = strings.Repeat("a", 53) },
			want: "running",
		},
		// The other states create records go through the mapping the aws
		// provider uses. Mutation: map eks to "running" whatever the
		// conditions say -> these rows are RED.
		{
			name: "create in progress",
			edit: func(env *v1alpha1.Environment) {
				env.Status.Conditions = envcache.Conditions(v1alpha1.ConditionProgressing,
					"v1alpha1.Creating", "network created")
			},
			want: "progressing",
		},
		{
			name: "create failed and rolled back",
			edit: func(env *v1alpha1.Environment) {
				env.Status.Conditions = envcache.Conditions(v1alpha1.ConditionTerminated,
					"v1alpha1.CreateFailed", "create eks environment 1a2b3c4d: injected")
			},
			want: "terminated",
		},
		{
			name: "rollback failed",
			edit: func(env *v1alpha1.Environment) {
				env.Status.Conditions = envcache.Conditions(v1alpha1.ConditionDegraded,
					"v1alpha1.RollbackFailed", "rollback: injected")
			},
			want: "degraded (v1alpha1.RollbackFailed)",
		},
		{
			name: "no conditions",
			edit: func(env *v1alpha1.Environment) { env.Status.Conditions = nil },
			want: "unknown",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AWS_PROFILE", "holodeck-missing-profile")
			dir := t.TempDir()
			testutil.WriteEKSCache(t, dir, id, awsfake.New().SeedEKSEnvironment("us-west-2", id))
			if tt.edit != nil {
				path := filepath.Join(dir, id+".yaml")
				env, err := envcache.Read(path)
				require.NoError(t, err)
				tt.edit(env)
				require.NoError(t, envcache.Write(env, path))
			}

			m := NewManager(logger.NewLogger(), dir)
			list, err := m.ListInstances()
			require.NoError(t, err)
			require.Len(t, list, 1)
			require.Equal(t, id, list[0].ID)
			require.Equal(t, v1alpha1.ProviderEKS, list[0].Provider)
			require.Equal(t, tt.want, list[0].Status)

			inst, err := m.GetInstance(id)
			require.NoError(t, err)
			require.Equal(t, tt.want, inst.Status)
		})
	}
}

// writeEditedEKSCache writes the cache testutil.WriteEKSCache writes for id
// in dir, changed by edit when edit is not nil.
func writeEditedEKSCache(t *testing.T, dir, id string, edit func(env *v1alpha1.Environment)) {
	t.Helper()
	testutil.WriteEKSCache(t, dir, id, awsfake.New().SeedEKSEnvironment("us-west-2", id))
	if edit == nil {
		return
	}
	path := filepath.Join(dir, id+".yaml")
	env, err := envcache.Read(path)
	require.NoError(t, err)
	edit(env)
	require.NoError(t, envcache.Write(env, path))
}

// captureWarnings runs fn and returns the messages of the warnings it logs,
// in order. The logger prints a warning to os.Stdout as one line: a colored
// sign, a tab, then the message.
func captureWarnings(t *testing.T, fn func()) []string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	stdout := os.Stdout
	os.Stdout = w
	restore := func() { os.Stdout = stdout }
	defer restore()
	read := make(chan []byte)
	go func() {
		out, _ := io.ReadAll(r)
		read <- out
	}()

	fn()

	restore()
	require.NoError(t, w.Close())
	out := <-read
	require.NoError(t, r.Close())

	var messages []string
	for line := range strings.SplitSeq(strings.TrimSuffix(string(out), "\n"), "\n") {
		if line == "" {
			continue
		}
		_, message, ok := strings.Cut(line, "\t")
		require.True(t, ok, "stdout line %q is not a warning", line)
		messages = append(messages, message)
	}
	return messages
}

// TestEKSListUsesOneCacheSnapshot counts the opens of each eks cache file
// while list and status read it: the status comes from the environment
// already decoded for the row, so each file is opened, read and decoded
// once. Mutation: take the status from the provider's Status, which reads
// and decodes the cache file again -> 2 opens per file. Each record holds
// other conditions, so a status taken from another record's snapshot is
// RED too.
func TestEKSListUsesOneCacheSnapshot(t *testing.T) {
	dir := t.TempDir()
	writeEditedEKSCache(t, dir, "1a2b3c4d", nil)
	writeEditedEKSCache(t, dir, "2b3c4d5e", func(env *v1alpha1.Environment) {
		env.Status.Conditions = envcache.Conditions(v1alpha1.ConditionProgressing,
			"v1alpha1.Creating", "network created")
	})
	writeEditedEKSCache(t, dir, "3c4d5e6f", func(env *v1alpha1.Environment) {
		env.Status.Conditions = envcache.Conditions(v1alpha1.ConditionDegraded,
			"v1alpha1.RollbackFailed", "rollback: injected")
	})
	m := NewManager(logger.NewLogger(), dir)

	t.Run("list", func(t *testing.T) {
		var list []Instance
		var warnings []string
		opens := countOpens(t, dir, func() {
			warnings = captureWarnings(t, func() {
				var err error
				list, err = m.ListInstances()
				require.NoError(t, err)
			})
		})
		require.Equal(t, map[string]int{
			"1a2b3c4d.yaml": 1,
			"2b3c4d5e.yaml": 1,
			"3c4d5e6f.yaml": 1,
		}, opens)
		require.Empty(t, warnings)

		status := map[string]string{}
		for _, inst := range list {
			status[inst.ID] = inst.Status
		}
		require.Equal(t, map[string]string{
			"1a2b3c4d": "running",
			"2b3c4d5e": "progressing",
			"3c4d5e6f": "degraded (v1alpha1.RollbackFailed)",
		}, status)
	})

	t.Run("status", func(t *testing.T) {
		var inst *Instance
		opens := countOpens(t, dir, func() {
			var err error
			inst, err = m.GetInstance("2b3c4d5e")
			require.NoError(t, err)
		})
		require.Equal(t, map[string]int{"2b3c4d5e.yaml": 1}, opens)
		require.Equal(t, "progressing", inst.Status)
	})
}

// TestEKSStatusOfCacheTheProviderRejects reads eks caches that the eks
// provider refuses to build from: list keeps the row with the status
// "unknown" and logs why, and status does the same. Each row names the
// mutation that turns it RED.
func TestEKSStatusOfCacheTheProviderRejects(t *testing.T) {
	const id = "1a2b3c4d"
	tests := []struct {
		name string
		edit func(env *v1alpha1.Environment)
		want string
		// warning is the message list and status each log, or empty.
		warning string
	}{
		{
			// Mutation: take the status from the conditions without
			// building the provider -> "running" and no warning.
			name:    "spec.eks missing",
			edit:    func(env *v1alpha1.Environment) { env.Spec.EKS = nil },
			want:    "unknown",
			warning: "Failed to create EKS provider for status check: eks provider: spec.eks is required",
		},
		{
			// status.eks.clusterName names the roles; 53 characters give
			// a cluster role name of 65. Mutations: build the provider
			// without WithClusterName -> roles named after metadata.name
			// "test-eks" -> "running"; skip the provider -> "running".
			name: "derived role name over the IAM limit",
			edit: func(env *v1alpha1.Environment) {
				env.Status.EKS.ClusterName = strings.Repeat("c", 53)
			},
			want: "unknown",
			warning: "Failed to create EKS provider for status check: eks provider: IAM role name \"" +
				strings.Repeat("c", 53) + "-eks-cluster\" is 65 characters; the limit is 64",
		},
		{
			// 52 characters give a cluster role name of 64, the limit.
			// Mutation: reject a name at the limit -> "unknown".
			name: "derived role name at the IAM limit",
			edit: func(env *v1alpha1.Environment) {
				env.Status.EKS.ClusterName = strings.Repeat("c", 52)
			},
			want: "running",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AWS_PROFILE", "holodeck-missing-profile")
			dir := t.TempDir()
			writeEditedEKSCache(t, dir, id, tt.edit)
			var want []string
			if tt.warning != "" {
				want = []string{tt.warning}
			}
			m := NewManager(logger.NewLogger(), dir)

			var list []Instance
			warnings := captureWarnings(t, func() {
				var err error
				list, err = m.ListInstances()
				require.NoError(t, err)
			})
			require.Equal(t, want, warnings)
			require.Len(t, list, 1)
			require.Equal(t, id, list[0].ID)
			require.Equal(t, "test-eks", list[0].Name)
			require.Equal(t, v1alpha1.ProviderEKS, list[0].Provider)
			require.Equal(t, tt.want, list[0].Status)

			var inst *Instance
			warnings = captureWarnings(t, func() {
				var err error
				inst, err = m.GetInstance(id)
				require.NoError(t, err)
			})
			require.Equal(t, want, warnings)
			require.Equal(t, tt.want, inst.Status)
		})
	}
}

// writeBenchCaches writes n cache files for env into dir, each with its own
// instance ID label, as create leaves them.
func writeBenchCaches(b *testing.B, dir string, n int, env *v1alpha1.Environment) {
	b.Helper()
	for i := range n {
		id := fmt.Sprintf("%08x", i)
		env.Labels = map[string]string{InstanceLabelKey: id, InstanceProvisionedLabelKey: "true"}
		data, err := jyaml.MarshalYAML(env)
		require.NoError(b, err)
		require.NoError(b, os.WriteFile(filepath.Join(dir, id+".yaml"), data, 0o600))
	}
}

// BenchmarkListInstances lists cache directories of eks environments, with
// an empty directory, one eks environment and 100 aws environments as
// controls.
func BenchmarkListInstances(b *testing.B) {
	eksEnv := testutil.ValidEKSEnvironment()
	eksEnv.Status.EKS = &v1alpha1.EKSStatus{Region: "us-west-2", ClusterName: "bench"}
	eksEnv.Status.Conditions = envcache.Conditions(v1alpha1.ConditionAvailable,
		"v1alpha1.Created", "EKS cluster bench is active")
	awsEnv := testutil.ValidAWSEnvironment()
	awsEnv.Status.Conditions = envcache.Conditions(v1alpha1.ConditionAvailable,
		"v1alpha1.Created", "instance is running")

	for _, bc := range []struct {
		name string
		env  *v1alpha1.Environment
		n    int
	}{
		{name: "empty", env: eksEnv, n: 0},
		{name: "eks=1", env: eksEnv, n: 1},
		{name: "eks=1000", env: eksEnv, n: 1000},
		{name: "aws=100", env: awsEnv, n: 100},
	} {
		b.Run(bc.name, func(b *testing.B) {
			dir := b.TempDir()
			writeBenchCaches(b, dir, bc.n, bc.env.DeepCopy())
			m := NewManager(logger.NewLogger(), dir)
			b.ReportAllocs()
			for b.Loop() {
				list, err := m.ListInstances()
				if err != nil || len(list) != bc.n {
					b.Fatalf("ListInstances = %d instances, %v; want %d", len(list), err, bc.n)
				}
			}
		})
	}
}
