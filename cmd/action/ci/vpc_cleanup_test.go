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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cleanuppkg "github.com/NVIDIA/holodeck/pkg/cleanup"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

const (
	cleanupToken   = "fake-token"
	taggedWorkflow = ".github/workflows/e2e.yaml"
	cleanupRunNum  = "77"
)

// cleanupRunPath is the API path of run testRunID of testRepository.
const cleanupRunPath = "/repos/" + testRepository + "/actions/runs/" + testRunID

// serveFinishedRun serves over HTTPS, for a client that sends token, run
// testRunID of testRepository as completed by its only attempt, made from
// taggedWorkflow, with one completed job, also under /api/v3 as GitHub
// Enterprise Server does. Without the token it answers 401.
func serveFinishedRun(t *testing.T, token string) *httptest.Server {
	t.Helper()
	runPath := cleanupRunPath
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var body any
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case runPath:
			body = map[string]any{
				"id": 4242, "run_number": 77, "run_attempt": 1, "status": "completed",
				"path": taggedWorkflow, "head_sha": "0123456789abcdef0123456789abcdef01234567",
				"repository": map[string]any{"full_name": testRepository},
			}
		case runPath + "/attempts/1/jobs":
			body = map[string]any{"total_count": 1, "jobs": []any{
				map[string]any{"id": 1, "run_id": 4242, "run_attempt": 1, "status": "completed"},
			}}
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// apiTransport sends a request for the host of srv to srv and fails any
// other without sending it. It records the host and path of each request.
type apiTransport struct {
	srv *httptest.Server

	mu   sync.Mutex
	seen []string
}

func (a *apiTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	a.mu.Lock()
	a.seen = append(a.seen, r.URL.Host+r.URL.Path)
	a.mu.Unlock()
	if "https://"+r.URL.Host != a.srv.URL {
		return nil, fmt.Errorf("request for %s refused by the test", r.URL.Host)
	}
	return a.srv.Client().Transport.RoundTrip(r)
}

func (a *apiTransport) requests() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.seen)
}

// TestRunCleanupProofInputs: the cleanup mode reads the GitHub token from
// the github_token input, else from GITHUB_TOKEN, asks the GitHub API at
// GITHUB_API_URL when it is set, and pins the AWS account to the
// aws_account_id input. Without a token, with a GITHUB_API_URL that is not
// https, or with credentials of another account, the VPC is kept and the
// refusal is logged; the token goes to no other host.
// Mutations: ignore INPUT_GITHUB_TOKEN -> the "input token" row RED; drop
// the GITHUB_TOKEN fallback -> the "env token" row RED; ignore
// GITHUB_API_URL -> the "GITHUB_API_URL" rows RED; ignore
// INPUT_AWS_ACCOUNT_ID -> the "other account" row deletes the VPC -> RED.
func TestRunCleanupProofInputs(t *testing.T) {
	tests := []struct {
		name       string
		inputToken string
		envToken   string
		account    string
		force      string
		// api is GITHUB_API_URL, {srv} standing for the host of the fake
		// GitHub API; when it is set, the cleaner's own default is
		// https://api.github.com, a host the test refuses.
		api string
		// refusal is the error logged for the VPC; "" means it is deleted.
		refusal string
	}{
		{name: "GITHUB_API_URL", inputToken: cleanupToken, api: "https://{srv}/api/v3"},
		{name: "GITHUB_API_URL over http", inputToken: cleanupToken, api: "http://{srv}/api/v3",
			refusal: `no proof that its GitHub Actions run finished: GitHub API URL "http://{srv}/api/v3" is not https://<host>[/<path>]`},
		{name: "input token", inputToken: cleanupToken},
		{name: "env token", envToken: cleanupToken},
		{name: "input token first", inputToken: cleanupToken, envToken: "other-token"},
		{name: "pinned account", inputToken: cleanupToken, account: "123456789012"},
		{name: "no token", refusal: "no proof that its GitHub Actions run finished: no GitHub token"},
		{name: "other account", inputToken: cleanupToken, account: "999999999999",
			refusal: `credentials are for account "123456789012", not "999999999999"`},
		{name: "other account, forced", force: "true", account: "999999999999",
			refusal: `credentials are for account "123456789012", not "999999999999"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newActionRun(t, testutil.ValidEKSEnvironment())
			t.Setenv("GITHUB_RUN_NUMBER", cleanupRunNum)
			t.Setenv("GITHUB_WORKFLOW_REF", testRepository+"/"+taggedWorkflow+"@refs/heads/main")
			s := a.f.SeedEKSEnvironment("us-west-2", "ci1-old")
			srv := serveFinishedRun(t, cleanupToken)
			host := strings.TrimPrefix(srv.URL, "https://")
			api := strings.ReplaceAll(tc.api, "{srv}", host)
			t.Setenv("GITHUB_API_URL", api)
			base := srv.URL
			if api != "" {
				base = "https://api.github.com"
			}
			to := &apiTransport{srv: srv}
			a.r.cleanerOpts = append(a.r.cleanerOpts, cleanuppkg.WithGitHubAPI(base, to))
			t.Setenv("INPUT_VPC_IDS", s.VpcID)
			t.Setenv("INPUT_AWS_REGION", "us-west-2")
			t.Setenv("INPUT_FORCE_CLEANUP", tc.force)
			t.Setenv("INPUT_GITHUB_TOKEN", tc.inputToken)
			t.Setenv("GITHUB_TOKEN", tc.envToken)
			t.Setenv("INPUT_AWS_ACCOUNT_ID", tc.account)

			var err error
			out := captureStdout(t, func() { err = a.r.runCleanup() })

			if tc.refusal == "" {
				require.NoError(t, err, out)
				assert.True(t, a.f.Store.Empty(), "resources left: %v", a.f.Store.ResourceCounts())
				if api != "" {
					run := host + "/api/v3" + cleanupRunPath
					assert.Equal(t, []string{run, run + "/attempts/1/jobs"}, to.requests())
				}
				return
			}
			require.EqualError(t, err, "cleanup completed with errors: 0 succeeded, 1 failed")
			assert.Contains(t, out, fmt.Sprintf("failed to cleanup VPC %s: vpc %s was not deleted: %s\n",
				s.VpcID, s.VpcID, strings.ReplaceAll(tc.refusal, "{srv}", host)))
			if api != "" {
				assert.Empty(t, to.requests(), "requests sent with the token")
			}
			assert.Contains(t, a.f.Store.ResourceCounts(), "vpcs")
			assert.Zero(t, a.f.Store.CallsTo("DeleteVpc"))
		})
	}
}

// captureStdout runs fn with os.Stdout redirected, where the logger writes
// errors, and returns what fn wrote to it.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	orig := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = orig }()

	copied := make(chan string)
	go func() {
		var b bytes.Buffer
		_, _ = io.Copy(&b, r)
		copied <- b.String()
	}()
	fn()
	os.Stdout = orig
	require.NoError(t, w.Close())
	out := <-copied
	require.NoError(t, r.Close())
	return out
}
