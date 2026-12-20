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

package cleanup_test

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

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	cli "github.com/urfave/cli/v3"

	"github.com/NVIDIA/holodeck/cmd/cli/cleanup"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/internal/logger"
	pkgcleanup "github.com/NVIDIA/holodeck/pkg/cleanup"
)

const (
	proofToken    = "fake-token"
	proofRepo     = "NVIDIA/holodeck"
	proofRunID    = "4242"
	proofWorkflow = ".github/workflows/e2e.yaml"
	proofSHA      = "0123456789abcdef0123456789abcdef01234567"
	proofRunPath  = "/repos/" + proofRepo + "/actions/runs/" + proofRunID
)

// seedRunVPC creates, through the fake, a holodeck VPC tagged as made by
// attempt 1 of run proofRunID of proofRepo, and returns its ID.
func seedRunVPC(t *testing.T, f *awsfake.Fake) string {
	t.Helper()
	var tags []ec2types.Tag
	for _, kv := range [][2]string{
		{"Name", "ci-run"}, {"Project", "holodeck"}, {"Environment", "cicd"},
		{"GitHubRepository", proofRepo}, {"GitHubWorkflow", proofWorkflow},
		{"GitHubRunId", proofRunID}, {"GitHubRunNumber", "77"}, {"GitHubRunAttempt", "1"},
		{"GitHubJob", "e2e"}, {"CommitSHA", proofSHA},
	} {
		tags = append(tags, ec2types.Tag{Key: aws.String(kv[0]), Value: aws.String(kv[1])})
	}
	out, err := f.EC2.CreateVpc(t.Context(), &ec2.CreateVpcInput{
		CidrBlock:         aws.String("10.0.0.0/16"),
		TagSpecifications: []ec2types.TagSpecification{{ResourceType: ec2types.ResourceTypeVpc, Tags: tags}},
	})
	require.NoError(t, err)
	return aws.ToString(out.Vpc.VpcId)
}

// serveFinishedRun serves over HTTPS, for a client that sends proofToken,
// run proofRunID as completed by its only attempt with one completed job,
// also under /api/v3 as GitHub Enterprise Server does. Without the token it
// answers 401.
func serveFinishedRun(t *testing.T) *httptest.Server {
	t.Helper()
	runPath := proofRunPath
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+proofToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var body any
		switch strings.TrimPrefix(r.URL.Path, "/api/v3") {
		case runPath:
			body = map[string]any{
				"id": 4242, "run_number": 77, "run_attempt": 1, "status": "completed",
				"path": proofWorkflow, "head_sha": proofSHA,
				"repository": map[string]any{"full_name": proofRepo},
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

// TestCleanupProofInputs: the cleanup command passes GITHUB_TOKEN to the
// cleaner, asks the GitHub API at GITHUB_API_URL when it is set, and pins
// the AWS account to --account. Without a token, with a GITHUB_API_URL that
// is not https, or with credentials of another account, the VPC is kept
// and the refusal is logged; the token goes to no other host.
// Mutations: drop the GITHUB_TOKEN pass-through -> the "env token" row RED;
// ignore GITHUB_API_URL -> the "GITHUB_API_URL" rows RED; ignore --account
// -> the "other account" rows delete the VPC -> RED.
func TestCleanupProofInputs(t *testing.T) {
	tests := []struct {
		name  string
		token string
		flags []string
		// api is GITHUB_API_URL, {srv} standing for the host of the fake
		// GitHub API; when it is set, the cleaner's own default is
		// https://api.github.com, a host the test refuses.
		api string
		// refusal is the error logged for the VPC; "" means it is deleted.
		refusal string
	}{
		{name: "GITHUB_API_URL", token: proofToken, api: "https://{srv}/api/v3"},
		{name: "GITHUB_API_URL over http", token: proofToken, api: "http://{srv}/api/v3",
			refusal: `no proof that its GitHub Actions run finished: GitHub API URL "http://{srv}/api/v3" is not https://<host>[/<path>]`},
		{name: "env token", token: proofToken},
		{name: "pinned account", token: proofToken, flags: []string{"--account", "123456789012"}},
		{name: "no token", refusal: "no proof that its GitHub Actions run finished: no GitHub token"},
		{name: "other account", token: proofToken, flags: []string{"--account", "999999999999"},
			refusal: `credentials are for account "123456789012", not "999999999999"`},
		{name: "other account, forced", flags: []string{"--force", "--account", "999999999999"},
			refusal: `credentials are for account "123456789012", not "999999999999"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GITHUB_TOKEN", tc.token)
			f := awsfake.New()
			vpcID := seedRunVPC(t, f)
			srv := serveFinishedRun(t)
			host := strings.TrimPrefix(srv.URL, "https://")
			api := strings.ReplaceAll(tc.api, "{srv}", host)
			t.Setenv("GITHUB_API_URL", api)
			base := srv.URL
			if api != "" {
				base = "https://api.github.com"
			}
			to := &apiTransport{srv: srv}
			log := logger.NewLogger()
			log.Out = io.Discard
			app := &cli.Command{Commands: []*cli.Command{cleanup.NewCommand(log,
				pkgcleanup.WithEC2Client(f.EC2),
				pkgcleanup.WithELBv2Client(f.ELBv2),
				pkgcleanup.WithEKSClient(f.EKS),
				pkgcleanup.WithIAMClient(f.IAM),
				pkgcleanup.WithELBClient(f.ELB),
				pkgcleanup.WithSTSClient(f.STS),
				pkgcleanup.WithGitHubAPI(base, to),
			)}}
			args := append([]string{"holodeck", "cleanup", "--region", "us-west-2"}, tc.flags...)

			var err error
			out := captureStdout(t, func() { err = app.Run(t.Context(), append(args, vpcID)) })

			if tc.refusal == "" {
				require.NoError(t, err, out)
				assert.NotContains(t, f.Store.Vpcs, vpcID)
				if api != "" {
					run := host + "/api/v3" + proofRunPath
					assert.Equal(t, []string{run, run + "/attempts/1/jobs"}, to.requests())
				}
				return
			}
			require.EqualError(t, err, "cleanup completed with errors: 0 succeeded, 1 failed")
			assert.Contains(t, out, fmt.Sprintf("failed to cleanup VPC %s: vpc %s was not deleted: %s\n",
				vpcID, vpcID, strings.ReplaceAll(tc.refusal, "{srv}", host)))
			if api != "" {
				assert.Empty(t, to.requests(), "requests sent with the token")
			}
			assert.Contains(t, f.Store.Vpcs, vpcID)
			assert.Zero(t, f.Store.CallsTo("DeleteVpc"))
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
