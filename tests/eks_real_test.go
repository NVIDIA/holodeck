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

package e2e

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestRealEKSEnabled pins the opt-in of the paid real-eks specs: they run
// only with both HOLODECK_REAL_EKS=1 and AWS_ACCESS_KEY_ID set, so a
// developer's AWS credentials alone never start a run. It is a plain Go test,
// not a Ginkgo spec, so it runs under every --label-filter.
// Mutations: run when either variable is set (|| for &&) -> "credentials
// without opt-in" and "opt-in without credentials" RED; accept any non-empty
// HOLODECK_REAL_EKS -> "opt-in other than 1" RED.
func TestRealEKSEnabled(t *testing.T) {
	t.Parallel()
	const key = "test-access-key-id"
	tests := []struct {
		name string
		env  map[string]string
		want bool
	}{
		{name: "neither set", env: map[string]string{}, want: false},
		{name: "credentials without opt-in", env: map[string]string{"AWS_ACCESS_KEY_ID": key}, want: false},
		{name: "opt-in without credentials", env: map[string]string{"HOLODECK_REAL_EKS": "1"}, want: false},
		{name: "opt-in with an empty key", env: map[string]string{"HOLODECK_REAL_EKS": "1", "AWS_ACCESS_KEY_ID": ""}, want: false},
		{name: "opt-in other than 1", env: map[string]string{"HOLODECK_REAL_EKS": "true", "AWS_ACCESS_KEY_ID": key}, want: false},
		{name: "opt-in and credentials", env: map[string]string{"HOLODECK_REAL_EKS": "1", "AWS_ACCESS_KEY_ID": key}, want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			getenv := func(name string) string { return tc.env[name] }
			require.Equal(t, tc.want, realEKSEnabled(getenv))
		})
	}
}
