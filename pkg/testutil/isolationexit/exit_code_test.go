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

// Package isolationexit_test checks the parent side of
// testutil.RunAWSIsolated from OUTSIDE it. A parent that swallowed its
// child's exit code would swallow the failures of tests run through it
// too, so these tests cannot live in a package whose TestMain calls it.
package isolationexit_test

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// helperEnv selects what TestHelperChild does: "fail" or "pass". Only
// TestRunAWSIsolatedPropagatesChildExitCode sets it, for a subprocess.
const helperEnv = "HOLODECK_TEST_ISOLATION_EXIT_HELPER"

// TestMain runs this package's tests in this process. Only the subprocess
// started by TestRunAWSIsolatedPropagatesChildExitCode (helperEnv set) goes
// through testutil.RunAWSIsolated. No test here loads AWS config.
func TestMain(m *testing.M) {
	if os.Getenv(helperEnv) != "" {
		os.Exit(testutil.RunAWSIsolated(m))
	}
	os.Exit(m.Run())
}

// TestHelperChild runs inside the isolated child of the subprocess. It
// skips in a normal run.
func TestHelperChild(t *testing.T) {
	switch os.Getenv(helperEnv) {
	case "":
		t.Skip("helper: runs only as a subprocess of TestRunAWSIsolatedPropagatesChildExitCode")
	case "fail":
		t.Fatal("failing on purpose")
	}
}

// TestRunAWSIsolatedPropagatesChildExitCode: RunAWSIsolated's parent must
// exit with its isolated child's exit code. If it returned 0, a failing test
// in any isolated package would pass silently. The subprocess has no
// isolation marker, so it takes the parent path and re-executes its own
// isolated child, which runs TestHelperChild.
func TestRunAWSIsolatedPropagatesChildExitCode(t *testing.T) {
	tests := []struct {
		helper   string
		wantCode int
		wantOut  string
	}{
		{helper: "fail", wantCode: 1, wantOut: "--- FAIL: TestHelperChild"},
		{helper: "pass", wantCode: 0, wantOut: "--- PASS: TestHelperChild"},
	}
	for _, tc := range tests {
		t.Run(tc.helper, func(t *testing.T) {
			var env []string
			for _, kv := range os.Environ() {
				k, _, _ := strings.Cut(kv, "=")
				if k != testutil.IsolatedHomeEnv && k != helperEnv {
					env = append(env, kv)
				}
			}
			env = append(env, helperEnv+"="+tc.helper)
			//nolint:gosec // re-executes this same test binary with a fixed -test.run
			cmd := exec.Command(os.Args[0], "-test.run=^TestHelperChild$", "-test.count=1", "-test.v")
			cmd.Env = env
			out, err := cmd.CombinedOutput()

			code := 0
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				code = exitErr.ExitCode()
			} else {
				require.NoError(t, err, "output:\n%s", out)
			}
			assert.Equal(t, tc.wantCode, code, "output:\n%s", out)
			assert.Contains(t, string(out), tc.wantOut)
		})
	}
}
