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

package ci

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/internal/checkpoint"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// The variables that make TestActionPhaseProcess run one phase of the
// Action in its own process: the program name it runs as, the file the fake
// cloud is loaded from and saved back to, the file it writes its write calls
// to, the workspace, and the HOME the runner keeps between phases.
const (
	phaseProgramEnv   = "HOLODECK_TEST_PHASE_PROGRAM"
	phaseFakeEnv      = "HOLODECK_TEST_PHASE_FAKE"
	phaseCallsEnv     = "HOLODECK_TEST_PHASE_CALLS"
	phaseWorkspaceEnv = "HOLODECK_TEST_PHASE_WORKSPACE"
	phaseHomeEnv      = "HOLODECK_TEST_PHASE_HOME"
)

// TestActionPhaseProcess runs one Action phase when the phase variables are
// set, as TestActionPhasesInSeparateProcesses starts it; otherwise it skips.
func TestActionPhaseProcess(t *testing.T) {
	program := os.Getenv(phaseProgramEnv)
	if program == "" {
		t.Skip("runs only in a process TestActionPhasesInSeparateProcesses starts")
	}
	fakeFile := os.Getenv(phaseFakeEnv)
	data, err := os.ReadFile(fakeFile) //nolint:gosec // G304: the parent test's temp file
	require.NoError(t, err)
	f, err := awsfake.Load(bytes.NewReader(data))
	require.NoError(t, err)
	f.Store.SeedNextClusterEndpoint(actionEndpoint, actionCA)

	log := logger.NewLogger()
	log.Out = io.Discard
	log.ExitFunc = func(code int) { t.Fatalf("log.Exit(%d) called", code) }
	r := newRunner(log)
	r.workspace = os.Getenv(phaseWorkspaceEnv)
	r.stateBase = os.Getenv(phaseHomeEnv)
	useFake(r, f)

	runErr := r.main(program)

	var saved bytes.Buffer
	require.NoError(t, f.Save(&saved))
	require.NoError(t, os.WriteFile(fakeFile, saved.Bytes(), 0o600)) //nolint:gosec // G703: a temp file of the parent test
	calls := strings.Join(writeCalls(f, 0), "\n")
	require.NoError(t, os.WriteFile(os.Getenv(phaseCallsEnv), []byte(calls), 0o600)) //nolint:gosec // G703: a temp file of the parent test
	require.NoError(t, runErr)
}

// TestActionPhasesInSeparateProcesses runs the main and the post phase as
// two processes that share only the workspace, HOME and the cloud, as the
// GitHub runner runs the Action's two containers. The runner hands the post
// process what the main process saved to GITHUB_STATE as STATE_ variables.
// The post process sends exactly the requests that tear down what the main
// process created; another environment in the account stays intact.
// Mutation: pass the handle only in process memory -> the post process
// finds no handle and deletes nothing -> RED.
func TestActionPhasesInSeparateProcesses(t *testing.T) {
	if os.Getenv(phaseProgramEnv) != "" {
		t.Skip("this is a phase process")
	}
	ws := t.TempDir()
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	dir := t.TempDir()
	writeConfig(t, ws, "eks.yaml", testutil.ValidEKSEnvironment())
	fakeFile := filepath.Join(dir, "fake.json")
	stateFile := filepath.Join(dir, "save_state")
	require.NoError(t, os.WriteFile(stateFile, nil, 0o600))

	f := awsfake.New()
	foreign := f.SeedEKSEnvironment("us-west-2", "ci9-foreign")
	var saved bytes.Buffer
	require.NoError(t, f.Save(&saved))
	require.NoError(t, os.WriteFile(fakeFile, saved.Bytes(), 0o600)) //nolint:gosec // G703: a temp file of the parent test

	// load reads the fake as the last phase process saved it.
	load := func() *awsfake.Fake {
		data, err := os.ReadFile(fakeFile) //nolint:gosec // G304: a path under t.TempDir()
		require.NoError(t, err)
		loaded, err := awsfake.Load(bytes.NewReader(data))
		require.NoError(t, err)
		return loaded
	}
	// runPhase runs program in a new process with env added to this
	// process's environment, and returns its write calls.
	runPhase := func(program string, env ...string) []string {
		t.Helper()
		calls := filepath.Join(dir, filepath.Base(program)+".calls")
		cmd := exec.Command(os.Args[0], "-test.run=^TestActionPhaseProcess$", "-test.count=1", "-test.v") //nolint:gosec // G204: the test binary
		cmd.Env = append(os.Environ(),
			phaseProgramEnv+"="+program, phaseFakeEnv+"="+fakeFile, phaseCallsEnv+"="+calls,
			phaseWorkspaceEnv+"="+ws, phaseHomeEnv+"="+home,
			"INPUT_HOLODECK_CONFIG=eks.yaml", "INPUT_ACTION=", "GITHUB_SHA=0123456789abcdef",
			"GITHUB_RUN_ATTEMPT=1", "GITHUB_RUN_ID="+testRunID, "GITHUB_REPOSITORY="+testRepository,
			"GITHUB_JOB="+testJob, "GITHUB_STATE="+stateFile, "STATE_"+stateKey+"=", "AWS_REGION=",
		)
		cmd.Env = append(cmd.Env, env...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		require.Contains(t, string(out), "--- PASS: TestActionPhaseProcess")
		data, err := os.ReadFile(calls) //nolint:gosec // G304: a path under t.TempDir()
		require.NoError(t, err)
		if len(data) == 0 {
			return []string{}
		}
		return strings.Split(string(data), "\n")
	}

	created := runPhase("/go/bin/holodeck")

	require.NotEmpty(t, created)
	state, err := os.ReadFile(stateFile) //nolint:gosec // G304: a path under t.TempDir()
	require.NoError(t, err)
	name, handle, ok := strings.Cut(strings.TrimSpace(string(state)), "=")
	require.True(t, ok)
	require.Equal(t, stateKey, name)
	env, err := jyaml.UnmarshalFromFile[v1alpha1.Environment](
		filepath.Join(home, checkpoint.StoreDir, handle, checkpoint.EnvironmentFile))
	require.NoError(t, err)
	st := env.Status.EKS
	want := eksTeardown(st, routeAssociations(t, load(), st.RouteTableID))

	deleted := runPhase("/go/bin/"+PostProgram, "STATE_"+stateKey+"="+handle)

	requireCalls(t, want, deleted)
	after := load()
	require.NotContains(t, after.Store.Clusters, st.ClusterName)
	require.NotContains(t, after.Store.Vpcs, st.VpcID)
	requireEKSIntact(t, after, &foreign)
	require.NoDirExists(t, filepath.Join(home, checkpoint.StoreDir, handle))
}
