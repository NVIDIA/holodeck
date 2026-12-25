//go:build linux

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

package provisioner

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeAWS puts an executable named aws at the front of PATH. It records its
// PID, then runs script under /bin/sh. It returns the PID file path.
func fakeAWS(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	body := "#!/bin/sh\necho $$ > " + pidFile + "\n" + script + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "aws"), []byte(body), 0o700)) //nolint:gosec // test executable in a private temp dir
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return pidFile
}

// requireReaped asserts the process recorded in pidFile has exited and been
// waited for: a running or zombie process keeps its /proc entry.
func requireReaped(t *testing.T, pidFile string) {
	t.Helper()
	raw, err := os.ReadFile(pidFile) //nolint:gosec // path from fakeAWS's temp dir
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	require.NoError(t, err)
	_, err = os.Stat("/proc/" + strconv.Itoa(pid))
	require.ErrorIs(t, err, os.ErrNotExist, "aws child %d must be reaped", pid)
}

// TestSSMTransport_FailedDialReapsChildAndReportsStderr checks the SSM child
// lifetime when the tunnel never comes up: DialContext must reap the child
// and report everything written to its stderr up to the child's exit.
func TestSSMTransport_FailedDialReapsChildAndReportsStderr(t *testing.T) {
	tests := []struct {
		name       string
		script     string
		wantStderr string
	}{
		{
			name:       "child exits on its own",
			script:     `echo "synthetic ssm failure" >&2; exit 1`,
			wantStderr: "synthetic ssm failure",
		},
		{
			// The subshell inherits stderr and outlives the child, as the
			// session plugin started by the aws CLI does. It writes once the
			// child has been stopped and reaped.
			name:       "descendant writes stderr after the child stops",
			script:     `parent=$$; ( while kill -0 "$parent" 2>/dev/null; do sleep 0.01; done; echo "synthetic session closed" >&2 ) & exec sleep 60`,
			wantStderr: "synthetic session closed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pidFile := fakeAWS(t, tt.script)
			st := &SSMTransport{InstanceID: "i-0123456789abcdef0"}

			conn, err := st.DialContext(t.Context())
			assert.Nil(t, conn)
			require.ErrorContains(t, err, "ssm transport: dial tunnel for i-0123456789abcdef0")
			require.ErrorContains(t, err, tt.wantStderr)
			assert.Nil(t, st.cmd, "failed dial must release the child")
			requireReaped(t, pidFile)

			// Close after the failed dial has nothing left to release.
			require.NoError(t, st.Close())
		})
	}
}

// TestSSMTransport_CloseDoesNotWaitForADescendant has a descendant that keeps
// stderr open for a minute after the child has exited.
func TestSSMTransport_CloseDoesNotWaitForADescendant(t *testing.T) {
	descendant := filepath.Join(t.TempDir(), "descendant")
	pidFile := fakeAWS(t, `sleep 60 & echo $! > `+descendant+`; echo "synthetic ssm failure" >&2; exit 1`)
	t.Cleanup(func() {
		raw, err := os.ReadFile(descendant) //nolint:gosec // file in the test's own directory
		require.NoError(t, err)
		pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		require.NoError(t, err)
		_ = syscall.Kill(pid, syscall.SIGKILL)
	})
	st := &SSMTransport{InstanceID: "i-0123456789abcdef0"}

	start := time.Now()
	_, err := st.DialContext(t.Context()) // closes the transport when the dial fails
	require.ErrorContains(t, err, "synthetic ssm failure")
	assert.Less(t, time.Since(start), 30*time.Second)
	requireReaped(t, pidFile)
}
