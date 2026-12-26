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
	"strconv"
	"strings"
	"sync/atomic"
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

// TestWriteRead pins the cache file round trip, its permissions, and that a
// write leaves no temp file behind.
// Mutation: drop the MkdirAll -> both rows are RED ("sub" does not exist).
// Mutation: write the temp file and copy it over the cache instead of
// renaming it -> the temp file is left -> both rows are RED.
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
			require.Equal(t, []string{"env.yaml"}, dirNames(t, filepath.Dir(path)))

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

// dirNames returns the names in dir, sorted.
func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// TestWriteFailureKeepsPreviousCache (blind review of #961, finding 4): a
// write that fails leaves the previous cache byte for byte and no temp file.
// In a directory that cannot take a new file, the cache itself is still
// writable, so only a write that never opens the cache in place fails there.
// Mutation: write in place (os.WriteFile on the cache, as before) -> the
// read-only row's Write returns nil and the cache holds the new content ->
// RED. Mutation: do not remove the temp file when the rename fails -> the
// "cache is a directory" row lists it -> RED.
func TestWriteFailureKeepsPreviousCache(t *testing.T) {
	env := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "env2"}}
	tests := []struct {
		name string
		// setup prepares dir and returns the cache path.
		setup   func(t *testing.T, dir string) string
		wantErr func(path string) string
		// want is what the path holds after the failed write: the previous
		// content, or "" for a directory.
		want string
	}{
		{
			name: "read-only directory",
			setup: func(t *testing.T, dir string) string {
				if os.Geteuid() == 0 {
					t.Skip("root writes into a directory of mode 0500")
				}
				path := filepath.Join(dir, "env.yaml")
				require.NoError(t, os.WriteFile(path, []byte("metadata:\n  name: env1\n"), 0o600))
				require.NoError(t, os.Chmod(dir, 0o500))       //nolint:gosec // G302: a test dir that takes no new file
				t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // G302: restores a test dir for t.TempDir removal
				return path
			},
			wantErr: func(path string) string {
				return "write env cache " + path + ": create temp file: permission denied"
			},
			want: "metadata:\n  name: env1\n",
		},
		{
			name: "cache is a directory",
			setup: func(t *testing.T, dir string) string {
				path := filepath.Join(dir, "env.yaml")
				require.NoError(t, os.MkdirAll(filepath.Join(path, "inside"), 0o750))
				return path
			},
			// os.Rename refuses a directory as the new name with EEXIST
			// on every Unix, before the rename(2) call.
			wantErr: func(path string) string {
				return "write env cache " + path + ": rename temp file: file exists"
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := tc.setup(t, dir)

			require.EqualError(t, envcache.Write(env, path), tc.wantErr(path))

			require.Equal(t, []string{"env.yaml"}, dirNames(t, dir))
			if tc.want != "" {
				got, err := os.ReadFile(path) //nolint:gosec // G304: a path under t.TempDir()
				require.NoError(t, err)
				require.Equal(t, tc.want, string(got))
			}
		})
	}
}

// TestWriteNeverExposesAPartialCache (blind review of #961, finding 4): a
// reader that reads the cache while a writer rewrites it in a loop only ever
// sees one of the two complete versions, byte for byte, never an empty or
// cut-off file (which can still parse). The two versions' bytes are what
// Write stores for each in a file of its own.
// The reader stops once it has done minReads reads and the writer has
// finished minWrites writes since the reads began, not after a fixed number
// of reads: each Write syncs a temp file, and on ext4 under concurrent disk
// writes one sync can outlast thousands of reads. maxWait bounds the reads
// and then the wait for the writer to stop, so a stalled Write fails the
// test instead of hanging it.
// Mutation: write in place (os.WriteFile on the cache, as before) -> reads
// see empty files -> RED.
// Mutation: sleep 5s in each Write over an existing file -> RED after
// maxWait with fewer than minWrites writes; block forever there instead ->
// RED after twice maxWait, not a hang.
func TestWriteNeverExposesAPartialCache(t *testing.T) {
	const (
		minReads  = 2000
		minWrites = 10
		maxWait   = 30 * time.Second
	)
	dir := t.TempDir()
	var versions []*v1alpha1.Environment
	complete := map[string]bool{}
	for _, name := range []string{"env-a", "env-b"} {
		env := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: map[string]string{"payload": strings.Repeat(name, 16<<10)},
		}}
		versions = append(versions, env)
		alone := filepath.Join(dir, name+".yaml")
		require.NoError(t, envcache.Write(env, alone))
		data, err := os.ReadFile(alone) //nolint:gosec // G304: a path under t.TempDir()
		require.NoError(t, err)
		complete[string(data)] = true
	}
	path := filepath.Join(dir, "env.yaml")
	require.NoError(t, envcache.Write(versions[0], path))

	stop := make(chan struct{})
	done := make(chan struct{})
	var writes atomic.Int64
	var writeErr error
	go func() {
		defer close(done)
		for i := 1; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if err := envcache.Write(versions[i%2], path); err != nil {
				writeErr = err
				return
			}
			writes.Add(1)
		}
	}()
	writerRunning := func() bool {
		select {
		case <-done:
			return false
		default:
			return true
		}
	}

	var partial []string
	reads := 0
	start := time.Now()
	before := writes.Load()
	for (reads < minReads || writes.Load()-before < minWrites) &&
		writerRunning() && time.Since(start) < maxWait {
		data, err := os.ReadFile(path) //nolint:gosec // G304: a path under t.TempDir()
		reads++
		switch {
		case err != nil:
			partial = append(partial, err.Error())
		case !complete[string(data)]:
			partial = append(partial, "a read of "+strconv.Itoa(len(data))+" bytes")
		}
	}
	during := writes.Load() - before
	elapsed := time.Since(start)
	close(stop)
	select {
	case <-done:
	case <-time.After(maxWait):
		t.Fatalf("the writer finished %d writes during %d reads in %v and did not return within %v after",
			during, reads, elapsed, maxWait)
	}

	require.NoError(t, writeErr)
	require.GreaterOrEqual(t, during, int64(minWrites),
		"the writer finished %d writes during %d reads in %v, want %d within %v",
		during, reads, elapsed, minWrites, maxWait)
	require.Empty(t, partial, "%d of %d reads saw a partial cache", len(partial), reads)
}
