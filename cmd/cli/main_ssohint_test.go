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

package main

import (
	"crypto/sha1" //nolint:gosec // the SDK names SSO token cache files by SHA-1
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// runMainEnv makes TestRunMainWithExpiredSSO call main(). Only
// TestMainPrintsSSOHint sets it, for a subprocess.
const runMainEnv = "HOLODECK_TEST_RUN_MAIN"

const mainStartURL = "https://holodeck-sso-test.awsapps.com/start"

// TestRunMainWithExpiredSSO is a helper for TestMainPrintsSSOHint; it skips
// in a normal run. It runs the real main() against a legacy SSO profile
// whose cached token expired, so "holodeck os ami" fails at its first API
// call with the SDK's typed SSO error. The process already passed the
// package's AWS isolation check; the fixture lives in the isolated HOME and
// the token is rejected locally, before any request.
func TestRunMainWithExpiredSSO(t *testing.T) {
	if os.Getenv(runMainEnv) == "" {
		t.Skip("helper: runs only as a subprocess of TestMainPrintsSSOHint")
	}
	home := testutil.IsolatedHome(t)
	t.Setenv("HOME", home)
	for _, k := range []string{"AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE"} {
		t.Setenv(k, "")
		require.NoError(t, os.Unsetenv(k))
	}
	t.Setenv("AWS_PROFILE", "holodeck-sso-test")
	cacheDir := filepath.Join(home, ".aws", "sso", "cache")
	require.NoError(t, os.MkdirAll(cacheDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".aws", "config"), []byte(`[profile holodeck-sso-test]
sso_start_url = `+mainStartURL+`
sso_region = us-east-1
sso_account_id = 123456789012
sso_role_name = HolodeckTest
`), 0o600))
	sum := sha1.Sum([]byte(mainStartURL)) //nolint:gosec // matches the SDK naming scheme
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, hex.EncodeToString(sum[:])+".json"), []byte(
		`{"accessToken":"fake-access-token","expiresAt":"2020-01-01T00:00:00Z","region":"us-east-1","startUrl":"`+
			mainStartURL+`"}`), 0o600))

	os.Args = []string{"holodeck", "os", "ami", "ubuntu-22.04", "--region", "us-west-2"}
	main()
	t.Fatal("main returned instead of exiting 1")
}

// TestMainPrintsSSOHint guards the main() wiring: an error that reaches the
// single CLI exit carries the "aws sso login" hint from internalaws.SSOHint.
// main() exits the process, so it runs in a subprocess of this test binary,
// which inherits this process's AWS isolation.
func TestMainPrintsSSOHint(t *testing.T) {
	//nolint:gosec // re-executes this same test binary with a fixed -test.run
	cmd := exec.Command(os.Args[0], "-test.run=^TestRunMainWithExpiredSSO$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), runMainEnv+"=1")
	out, err := cmd.CombinedOutput()

	var exitErr *exec.ExitError
	require.True(t, errors.As(err, &exitErr), "want exit 1, got err=%v; output:\n%s", err, out)
	assert.Equal(t, 1, exitErr.ExitCode(), "output:\n%s", out)
	assert.Contains(t, string(out),
		`AWS SSO session for profile "holodeck-sso-test" is expired or missing; `+
			`run "aws sso login --profile holodeck-sso-test" and retry: `)
	assert.NotContains(t, string(out), "main returned instead of exiting 1")
}
