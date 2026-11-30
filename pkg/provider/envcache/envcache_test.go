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

package envcache_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/pkg/provider/envcache"
)

// TestConditions pins the four-condition set: order, which one is True, and
// which ones carry the reason and message. Mutation: set Reason and Message on
// all four conditions -> the "degraded" row is RED (Available and Progressing
// gain Reason "r"). Mutation: drop the Terminated clause of the reason guard
// -> the "degraded" row is RED (Terminated loses Reason "r").
func TestConditions(t *testing.T) {
	type want struct {
		status  metav1.ConditionStatus
		reason  string
		message string
	}
	tests := []struct {
		name     string
		trueType string
		reason   string
		message  string
		want     map[string]want
	}{
		{
			name:     "degraded carries reason on Degraded and Terminated only",
			trueType: v1alpha1.ConditionDegraded,
			reason:   "r",
			message:  "m",
			want: map[string]want{
				v1alpha1.ConditionAvailable:   {status: metav1.ConditionFalse},
				v1alpha1.ConditionProgressing: {status: metav1.ConditionFalse},
				v1alpha1.ConditionDegraded:    {status: metav1.ConditionTrue, reason: "r", message: "m"},
				v1alpha1.ConditionTerminated:  {status: metav1.ConditionFalse, reason: "r", message: "m"},
			},
		},
		{
			name:     "available with no reason leaves every reason empty",
			trueType: v1alpha1.ConditionAvailable,
			want: map[string]want{
				v1alpha1.ConditionAvailable:   {status: metav1.ConditionTrue},
				v1alpha1.ConditionProgressing: {status: metav1.ConditionFalse},
				v1alpha1.ConditionDegraded:    {status: metav1.ConditionFalse},
				v1alpha1.ConditionTerminated:  {status: metav1.ConditionFalse},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := envcache.Conditions(tc.trueType, tc.reason, tc.message)

			gotTypes := make([]string, 0, len(got))
			for _, c := range got {
				gotTypes = append(gotTypes, c.Type)
				require.False(t, c.LastTransitionTime.IsZero(), "%s has no LastTransitionTime", c.Type)
				require.Equal(t, tc.want[c.Type], want{status: c.Status, reason: c.Reason, message: c.Message}, c.Type)
			}
			require.Equal(t, []string{"Available", "Progressing", "Degraded", "Terminated"}, gotTypes)
		})
	}
}

// TestWriteRead pins the cache file round trip and its permissions.
// Mutation: drop the Chmod after WriteFile -> the "pre-existing 0644 file"
// row is RED (os.WriteFile keeps the mode of an existing file).
// Mutation: drop the MkdirAll -> both rows are RED ("sub" does not exist).
func TestWriteRead(t *testing.T) {
	// Second precision in the local zone: the cache stores RFC 3339 and
	// metav1.Time reads it back in time.Local.
	ts := metav1.NewTime(time.Date(2026, 11, 30, 12, 0, 0, 0, time.Local))
	conditions := []metav1.Condition{
		{Type: v1alpha1.ConditionAvailable, Status: metav1.ConditionFalse, LastTransitionTime: ts},
		{Type: v1alpha1.ConditionProgressing, Status: metav1.ConditionTrue, LastTransitionTime: ts, Reason: "Creating", Message: "creating the cluster"},
	}

	tests := []struct {
		name     string
		preexist bool
	}{
		{name: "new file in a missing directory"},
		{name: "pre-existing 0644 file", preexist: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "sub", "env.yaml")
			if tc.preexist {
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
				require.NoError(t, os.WriteFile(path, []byte("stale"), 0o644)) //nolint:gosec // the fixture must start wider than 0600
				require.NoError(t, os.Chmod(path, 0o644))                      //nolint:gosec // WriteFile is subject to the umask
			}

			env := &v1alpha1.Environment{
				ObjectMeta: metav1.ObjectMeta{Name: "env1"},
				Spec:       v1alpha1.EnvironmentSpec{Provider: v1alpha1.ProviderAWS},
				Status:     v1alpha1.EnvironmentStatus{Conditions: conditions},
			}
			require.NoError(t, envcache.Write(env, path))

			info, err := os.Stat(path)
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

			gotConditions, err := envcache.ReadConditions(path)
			require.NoError(t, err)
			require.Equal(t, conditions, gotConditions)

			gotEnv, err := envcache.Read(path)
			require.NoError(t, err)
			require.Equal(t, "env1", gotEnv.Name)
			require.Equal(t, conditions, gotEnv.Status.Conditions)
		})
	}
}

// TestReadConditionsEmpty pins what Status callers rely on: an empty, non-nil
// slice when the file is missing or has no conditions, and the wrapped error.
// Mutation: return nil instead of []metav1.Condition{} -> both rows are RED.
// Mutation: drop the "read env cache" wrap -> the "missing file" row is RED.
func TestReadConditionsEmpty(t *testing.T) {
	dir := t.TempDir()
	noConditions := filepath.Join(dir, "none.yaml")
	require.NoError(t, os.WriteFile(noConditions, []byte("metadata:\n  name: env1\n"), 0o600))
	missing := filepath.Join(dir, "missing.yaml")

	tests := []struct {
		name    string
		path    string
		wantErr string
	}{
		{name: "missing file", path: missing, wantErr: "read env cache: open " + missing + ": no such file or directory"},
		{name: "no conditions", path: noConditions},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := envcache.ReadConditions(tc.path)
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.NotNil(t, got)
			require.Empty(t, got)
		})
	}
}
