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

package templates

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// shellStubs replaces the privileged and logging helpers that rendered
// fragments call, so a fragment can run unprivileged in a test. sudo runs
// its command as the test user; every other command is the real one.
const shellStubs = `
sudo() { "$@"; }
holodeck_log() { printf '[%s] [%s] %s\n' "$1" "$2" "$3" >&2; }
holodeck_error() { holodeck_log "ERROR" "$2" "$3"; exit "$1"; }
holodeck_progress() { :; }
`

// shellResult is the outcome of one bash run.
type shellResult struct {
	Output string
	Code   int
}

// runShell runs script with "bash -e", the same error mode the provisioner
// uses, after shellStubs. env is appended to the test process environment.
func runShell(t *testing.T, dir string, env []string, script string) shellResult {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	cmd := exec.Command(bash, "-e", "-c", shellStubs+script) //nolint:gosec // test runs its own fixture script
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err = cmd.Run()
	res := shellResult{Output: out.String()}
	var exitErr *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exitErr):
		res.Code = exitErr.ExitCode()
	default:
		t.Fatalf("running bash: %v", err)
	}
	return res
}

// extractShellFunc returns the definition of the bash function name from a
// rendered script: the line "name() {" through the first line that is "}".
func extractShellFunc(t *testing.T, script, name string) string {
	t.Helper()
	lines := strings.Split(script, "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) != name+"() {" {
			continue
		}
		for j := i + 1; j < len(lines); j++ {
			if lines[j] == "}" {
				return strings.Join(lines[i:j+1], "\n") + "\n"
			}
		}
		t.Fatalf("function %s has no closing brace", name)
	}
	t.Fatalf("rendered script defines no function %s", name)
	return ""
}
