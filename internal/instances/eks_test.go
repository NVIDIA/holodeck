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
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/internal/logger"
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
