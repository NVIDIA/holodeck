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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	elbtypes "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancing/types"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	elbv2types "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	internalaws "github.com/NVIDIA/holodeck/internal/aws"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/pkg/cleanup"
)

const (
	runPath     = "/repos/" + sweepRepo + "/actions/runs/" + sweepRunID
	noProof     = "no proof that its GitHub Actions run finished: "
	mainEnvName = "ci-main"
)

// jobsPath is the path and query of page of attempt's jobs.
func jobsPath(attempt, page int) string {
	return fmt.Sprintf("%s/attempts/%d/jobs?per_page=100&page=%d", runPath, attempt, page)
}

// answer returns an Override that answers every request with status and
// body.
func answer(status int, contentType, body string) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
		return true
	}
}

// answerWith returns an Override that answers every request with status,
// a JSON body and the response headers in header.
func answerWith(status int, header map[string]string, body string) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, _ *http.Request) bool {
		w.Header().Set("Content-Type", "application/json")
		for k, v := range header {
			w.Header().Set(k, v)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
		return true
	}
}

// secondaryLimitBody returns the body of a GitHub secondary rate limit
// answer, padded to size bytes.
func secondaryLimitBody(size int) string {
	head := `{"message":"You have exceeded a secondary rate limit.","pad":"`
	tail := `"}`
	return head + strings.Repeat("x", size-len(head)-len(tail)) + tail
}

// onPage returns an Override that answers the jobs page page of attempt 1
// with answer and leaves every other request to the server.
func onPage(page int, answer func(http.ResponseWriter, *http.Request) bool) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == runPath+"/attempts/1/jobs" && r.URL.Query().Get("page") == fmt.Sprint(page) {
			return answer(w, r)
		}
		return false
	}
}

// seedSweep seeds the environment under test, made by attempt 1 of the run
// with tags edited by edit, and a foreign one made by another run in the
// same account, VPC and subnet layout aside.
func seedSweep(t *testing.T, f *awsfake.Fake, edit func([]ec2types.Tag) []ec2types.Tag) (env, foreign sweepEnv) {
	t.Helper()
	tags := sweepTags(mainEnvName, "1")
	if edit != nil {
		tags = edit(tags)
	}
	env = seedSweepEnv(t, f, tags)
	foreign = seedSweepEnv(t, f, withTag(sweepTags("ci-other", "1"), "GitHubRunId", "5151"))
	return env, foreign
}

// TestCleanupVPCRefusesWithoutRunProof: a VPC whose GitHub Actions run is
// not proven finished, whatever the reason, is refused with the reason and
// gets no write at all; the environment of another run stays intact.
func TestCleanupVPCRefusesWithoutRunProof(t *testing.T) {
	tests := []struct {
		name string
		tags func([]ec2types.Tag) []ec2types.Tag
		run  func(*ghRun)
		opts []cleanup.CleanerOption
		// api, when set, is the GitHub API URL the cleaner gets, with a
		// transport that sends nothing.
		api    string
		reason string
	}{
		{
			name:   "HTTP 403",
			run:    func(r *ghRun) { r.Override = answer(http.StatusForbidden, "application/json", `{"message":"denied"}`) },
			reason: "GET " + runPath + ": HTTP 403: the GitHub token needs actions: read on " + sweepRepo,
		},
		{
			name: "HTTP 403 with requests left",
			run: func(r *ghRun) {
				r.Override = answerWith(http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "4999"},
					`{"message":"Resource not accessible by integration",`+
						`"documentation_url":"https://docs.github.com/rest/actions/workflow-runs#get-a-workflow-run"}`)
			},
			reason: "GET " + runPath + ": HTTP 403: the GitHub token needs actions: read on " + sweepRepo,
		},
		{
			name: "HTTP 404",
			run: func(r *ghRun) {
				r.Override = answer(http.StatusNotFound, "application/json", `{"message":"Not Found"}`)
			},
			reason: "GET " + runPath + ": HTTP 404: the run was deleted, or the GitHub token needs actions: read on " + sweepRepo,
		},
		{
			name: "rate limit",
			run: func(r *ghRun) {
				r.Override = answerWith(http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "0"},
					`{"message":"API rate limit exceeded for installation ID 1."}`)
			},
			reason: "GET " + runPath + ": HTTP 403: GitHub API rate limit exceeded",
		},
		{
			name: "secondary rate limit",
			run: func(r *ghRun) {
				r.Override = answerWith(http.StatusForbidden, map[string]string{"Retry-After": "60"},
					`{"message":"You have exceeded a secondary rate limit."}`)
			},
			reason: "GET " + runPath + ": HTTP 403: GitHub API rate limit exceeded",
		},
		{
			name: "HTTP 429",
			run: func(r *ghRun) {
				r.Override = answerWith(http.StatusTooManyRequests, nil, `{"message":"Too Many Requests"}`)
			},
			reason: "GET " + runPath + ": HTTP 429: GitHub API rate limit exceeded",
		},
		{
			name: "rate limit on a later page",
			run: func(r *ghRun) {
				r.Override = onPage(2, answerWith(http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "0"},
					`{"message":"API rate limit exceeded for installation ID 1."}`))
			},
			reason: "GET " + jobsPath(1, 2) + ": HTTP 403: GitHub API rate limit exceeded",
		},
		{
			name: "secondary rate limit without rate limit headers",
			run: func(r *ghRun) {
				r.Override = answerWith(http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "4990"},
					`{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again.",`+
						`"documentation_url":"https://docs.github.com/rest/overview/rate-limits-for-the-rest-api#about-secondary-rate-limits"}`)
			},
			reason: "GET " + runPath + ": HTTP 403: GitHub API rate limit exceeded",
		},
		{
			name: "secondary rate limit named by documentation_url alone",
			run: func(r *ghRun) {
				r.Override = answerWith(http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "4990"},
					`{"message":"Please wait a few minutes before you try again.",`+
						`"documentation_url":"https://docs.github.com/rest/overview/rate-limits-for-the-rest-api#about-secondary-rate-limits"}`)
			},
			reason: "GET " + runPath + ": HTTP 403: GitHub API rate limit exceeded",
		},
		{
			name: "rate limit named by the message alone",
			run: func(r *ghRun) {
				r.Override = answerWith(http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "4990"},
					`{"message":"API rate limit exceeded for installation ID 1.",`+
						`"documentation_url":"https://docs.github.com/rest/actions/workflow-runs#get-a-workflow-run"}`)
			},
			reason: "GET " + runPath + ": HTTP 403: GitHub API rate limit exceeded",
		},
		{
			name: "X-RateLimit-Remaining 0 alone",
			run: func(r *ghRun) {
				r.Override = answerWith(http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "0"},
					`{"message":"Forbidden"}`)
			},
			reason: "GET " + runPath + ": HTTP 403: GitHub API rate limit exceeded",
		},
		{
			name: "Retry-After alone",
			run: func(r *ghRun) {
				r.Override = answerWith(http.StatusForbidden, map[string]string{"Retry-After": "60"},
					`{"message":"Forbidden"}`)
			},
			reason: "GET " + runPath + ": HTTP 403: GitHub API rate limit exceeded",
		},
		{
			name: "rate limit named in a 64 KiB body",
			run: func(r *ghRun) {
				r.Override = answerWith(http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "4990"},
					secondaryLimitBody(64<<10))
			},
			reason: "GET " + runPath + ": HTTP 403: GitHub API rate limit exceeded",
		},
		{
			// Only the first 64 KiB of an error body is read, so a longer
			// body is not JSON and names nothing.
			name: "rate limit named in a body over 64 KiB",
			run: func(r *ghRun) {
				r.Override = answerWith(http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "4990"},
					secondaryLimitBody(64<<10+1))
			},
			reason: "GET " + runPath + ": HTTP 403: the GitHub token needs actions: read on " + sweepRepo,
		},
		{
			name:   "no GitHub token",
			opts:   []cleanup.CleanerOption{cleanup.WithGitHubToken("")},
			reason: "no GitHub token",
		},
		{
			name:   "running job on the second page",
			run:    func(r *ghRun) { r.Jobs[1][2].Status = "in_progress" },
			reason: `attempt 1 of run 4242: job 103 is "in_progress"`,
		},
		{
			name:   "token the API refuses",
			opts:   []cleanup.CleanerOption{cleanup.WithGitHubToken("other-token")},
			reason: "GET " + runPath + ": HTTP 401",
		},
		{
			name: "server error on a later page",
			run: func(r *ghRun) {
				r.Override = func(w http.ResponseWriter, req *http.Request) bool {
					if req.URL.Query().Get("page") == "2" {
						w.WriteHeader(http.StatusInternalServerError)
						return true
					}
					return false
				}
			},
			reason: "GET " + jobsPath(1, 2) + ": HTTP 500",
		},
		{
			name: "redirect",
			run: func(r *ghRun) {
				r.Override = func(w http.ResponseWriter, req *http.Request) bool {
					if req.URL.Path == runPath {
						http.Redirect(w, req, "/repos/someone/else/actions/runs/1", http.StatusFound)
						return true
					}
					return false
				}
			},
			reason: "GET " + runPath + ": HTTP 302",
		},
		{
			name:   "malformed run",
			run:    func(r *ghRun) { r.Override = answer(http.StatusOK, "application/json", `{"id":`) },
			reason: "GET " + runPath + ": malformed response",
		},
		{
			name: "data after the run",
			run: func(r *ghRun) {
				r.Override = answer(http.StatusOK, "application/json",
					`{"id":4242,"run_number":77,"run_attempt":1,"status":"completed"}{"status":"in_progress"}`)
			},
			reason: "GET " + runPath + ": malformed response",
		},
		{
			name:   "run that is not JSON",
			run:    func(r *ghRun) { r.Override = answer(http.StatusOK, "text/html", `<html></html>`) },
			reason: "GET " + runPath + `: content type "text/html", not JSON`,
		},
		{
			name:   "run in progress",
			run:    func(r *ghRun) { r.Status = "in_progress" },
			reason: `run 4242 is "in_progress"`,
		},
		{
			name: "rerun queued",
			run: func(r *ghRun) {
				r.Attempt, r.Status = 2, "queued"
				r.Jobs[2] = []ghJob{{ID: 201, RunID: 4242, Attempt: 2, Status: "queued"}}
			},
			reason: `run 4242 is "queued"`,
		},
		{
			name: "rerun with a job still running",
			run: func(r *ghRun) {
				r.Attempt = 2
				r.Jobs[2] = append(completedJobs(2, 201, 1), ghJob{ID: 202, RunID: 4242, Attempt: 2, Status: "in_progress"})
			},
			reason: `attempt 2 of run 4242: job 202 is "in_progress"`,
		},
		{
			name: "tagged attempt still lists a running job",
			run: func(r *ghRun) {
				r.Attempt = 2
				r.Jobs[1][0].Status = "in_progress"
				r.Jobs[2] = completedJobs(2, 201, 1)
			},
			reason: `attempt 1 of run 4242: job 101 is "in_progress"`,
		},
		{
			name:   "run of another workflow",
			run:    func(r *ghRun) { r.Path = ".github/workflows/other.yaml" },
			reason: `run 4242 is of workflow ".github/workflows/other.yaml", not ".github/workflows/e2e.yaml"`,
		},
		{
			name:   "run of another repository",
			run:    func(r *ghRun) { r.Repo = "someone/holodeck" },
			reason: `run 4242 is of repository "someone/holodeck", not "NVIDIA/holodeck"`,
		},
		{
			name:   "run that reports another id",
			run:    func(r *ghRun) { r.ID = 4243 },
			reason: "run 4242 reports id 4243",
		},
		{
			name:   "run of another number",
			run:    func(r *ghRun) { r.Number = 78 },
			reason: "run 4242 has number 78, not 77",
		},
		{
			name:   "run older than the tagged attempt",
			tags:   func(tags []ec2types.Tag) []ec2types.Tag { return withTag(tags, "GitHubRunAttempt", "2") },
			reason: "run 4242 reports attempt 1, older than attempt 2",
		},
		{
			name:   "job listed twice",
			run:    func(r *ghRun) { r.Jobs[1][2].ID = 101 },
			reason: "attempt 1 of run 4242: job 101 is listed twice",
		},
		{
			name:   "job of another run",
			run:    func(r *ghRun) { r.Jobs[1][0].RunID = 4243 },
			reason: "attempt 1 of run 4242: job 101 belongs to run 4243 attempt 1",
		},
		{
			name:   "job of another attempt",
			run:    func(r *ghRun) { r.Jobs[1][1].Attempt = 2 },
			reason: "attempt 1 of run 4242: job 102 belongs to run 4242 attempt 2",
		},
		{
			name:   "fewer jobs than total_count",
			run:    func(r *ghRun) { r.Totals = map[int][]int{1: {4, 4, 4}} },
			reason: "attempt 1 of run 4242: 3 of 4 jobs listed",
		},
		{
			name:   "total_count that changes between pages",
			run:    func(r *ghRun) { r.Totals = map[int][]int{1: {3, 4}} },
			reason: "attempt 1 of run 4242: total_count changed from 3 to 4",
		},
		{
			name:   "more jobs than total_count",
			run:    func(r *ghRun) { r.Totals = map[int][]int{1: {1}} },
			reason: "attempt 1 of run 4242: 2 jobs listed, total_count is 1",
		},
		{
			name:   "no jobs",
			run:    func(r *ghRun) { r.Jobs[1] = []ghJob{} },
			reason: "attempt 1 of run 4242: no jobs",
		},
		{
			name:   "too many jobs",
			run:    func(r *ghRun) { r.Totals = map[int][]int{1: {1001}} },
			reason: "attempt 1 of run 4242: total_count 1001 is over 1000",
		},
		{
			name:   "no GitHubRepository tag",
			tags:   func(tags []ec2types.Tag) []ec2types.Tag { return withoutTag(tags, "GitHubRepository") },
			reason: "tag GitHubRepository is not set",
		},
		{
			name: "GitHubRepository tag that is not owner/name",
			tags: func(tags []ec2types.Tag) []ec2types.Tag {
				return withTag(tags, "GitHubRepository", "NVIDIA/holodeck/../x")
			},
			reason: `tag GitHubRepository is "NVIDIA/holodeck/../x", not owner/name`,
		},
		{
			name:   "GitHubRepository tag with a dot segment",
			tags:   func(tags []ec2types.Tag) []ec2types.Tag { return withTag(tags, "GitHubRepository", "../holodeck") },
			reason: `tag GitHubRepository is "../holodeck", not owner/name`,
		},
		{
			name:   "no GitHubRunId tag",
			tags:   func(tags []ec2types.Tag) []ec2types.Tag { return withoutTag(tags, "GitHubRunId") },
			reason: "tag GitHubRunId is not set",
		},
		{
			name:   "GitHubRunId tag that is not a number",
			tags:   func(tags []ec2types.Tag) []ec2types.Tag { return withTag(tags, "GitHubRunId", "42a") },
			reason: `tag GitHubRunId is "42a", not a number`,
		},
		{
			name:   "no GitHubRunAttempt tag",
			tags:   func(tags []ec2types.Tag) []ec2types.Tag { return withoutTag(tags, "GitHubRunAttempt") },
			reason: "tag GitHubRunAttempt is not set",
		},
		{
			name:   "no GitHubRunNumber tag",
			tags:   func(tags []ec2types.Tag) []ec2types.Tag { return withoutTag(tags, "GitHubRunNumber") },
			reason: "tag GitHubRunNumber is not set",
		},
		{
			name:   "no GitHubWorkflow tag",
			tags:   func(tags []ec2types.Tag) []ec2types.Tag { return withoutTag(tags, "GitHubWorkflow") },
			reason: "tag GitHubWorkflow is not set",
		},
		{
			name:   "run over 4 MiB",
			run:    func(r *ghRun) { r.Override = paddedRun(r, 4<<20+1) },
			reason: "GET " + runPath + ": response over 4194304 bytes",
		},
		{
			name:   "API URL over http",
			api:    "http://ghes.example.com/api/v3",
			reason: `GitHub API URL "http://ghes.example.com/api/v3" is not https://<host>[/<path>]`,
		},
		{ //nolint:gosec // G101: a made-up URL whose password the refusal must hide, not a credential
			name:   "API URL with user info",
			api:    "https://user:secret@ghes.example.com/api/v3",
			reason: `GitHub API URL "https://user:xxxxx@ghes.example.com/api/v3" is not https://<host>[/<path>]`,
		},
		{
			name:   "API URL with a query",
			api:    "https://ghes.example.com/api/v3?per_page=1",
			reason: `GitHub API URL "https://ghes.example.com/api/v3?per_page=1" is not https://<host>[/<path>]`,
		},
		{
			name:   "API URL without a host",
			api:    "https:///api/v3",
			reason: `GitHub API URL "https:///api/v3" is not https://<host>[/<path>]`,
		},
		{
			name:   "API URL that does not parse",
			api:    "https://ghes.example.com/%zz",
			reason: "GitHub API URL is not a URL",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			env, foreign := seedSweep(t, f, tc.tags)
			run := finishedRun()
			if tc.run != nil {
				tc.run(run)
			}
			opts := slices.Clone(tc.opts)
			refused := &hostTransport{}
			if tc.api != "" {
				opts = append(opts, cleanup.WithGitHubAPI(tc.api, refused))
			}
			c := newSweepCleaner(t, f, serveGitHub(t, run), opts...)
			from := len(f.Store.CallLog())

			err := c.CleanupVPC(t.Context(), env.vpc)

			assert.EqualError(t, err, "vpc "+env.vpc+" was not deleted: "+noProof+tc.reason)
			assert.Equal(t, []string{}, writesSince(f, from))
			assert.Empty(t, refused.requests(), "requests sent with the token")
			requireIntact(t, f, env)
			requireIntact(t, f, foreign)
		})
	}
}

// countingBody is a response body that counts the bytes read from it.
type countingBody struct {
	r    io.Reader
	read int
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.read += n
	return n, err
}

func (b *countingBody) Close() error { return nil }

// forbiddenTransport answers every request with a 403 whose body is body.
type forbiddenTransport struct{ body *countingBody }

func (f forbiddenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusForbidden,
		Header:     http.Header{"Content-Type": {"application/json"}, "X-Ratelimit-Remaining": {"4990"}},
		Body:       f.body,
		Request:    r,
	}, nil
}

// TestCleanupVPCReadsAtMost64KiBOfAnErrorBody: of a 403 with an 8 MiB body,
// the cleanup reads at most 64 KiB and one byte, so a large answer cannot
// make it read without bound. The body names nothing and the VPC is kept.
func TestCleanupVPCReadsAtMost64KiBOfAnErrorBody(t *testing.T) {
	f := awsfake.New()
	env, foreign := seedSweep(t, f, nil)
	body := &countingBody{r: strings.NewReader(secondaryLimitBody(8 << 20))}
	c := newSweepCleaner(t, f, serveGitHub(t, finishedRun()),
		cleanup.WithGitHubAPI("https://api.github.com", forbiddenTransport{body}))
	from := len(f.Store.CallLog())

	err := c.CleanupVPC(t.Context(), env.vpc)

	assert.EqualError(t, err, "vpc "+env.vpc+" was not deleted: "+noProof+
		"GET "+runPath+": HTTP 403: the GitHub token needs actions: read on "+sweepRepo)
	assert.Positive(t, body.read, "bytes of the error body read")
	assert.LessOrEqual(t, body.read, 64<<10+1, "bytes of the error body read")
	assert.Equal(t, []string{}, writesSince(f, from))
	requireIntact(t, f, env)
	requireIntact(t, f, foreign)
}

// TestCleanupVPCDeletesWithRunProof: with the run proven finished, the VPC
// and every resource in it are deleted, and nothing of the other run's
// environment is.
func TestCleanupVPCDeletesWithRunProof(t *testing.T) {
	tests := []struct {
		name string
		tags func([]ec2types.Tag) []ec2types.Tag
		run  func(*ghRun)
		opts []cleanup.CleanerOption
	}{
		{name: "finished run"},
		{name: "jobs on three pages", run: func(r *ghRun) { r.Jobs[1] = completedJobs(1, 101, 5) }},
		{
			name: "finished rerun",
			run: func(r *ghRun) {
				r.Attempt = 2
				r.Jobs[2] = completedJobs(2, 201, 3)
			},
		},
		{
			name: "made by the rerun",
			tags: func(tags []ec2types.Tag) []ec2types.Tag { return withTag(tags, "GitHubRunAttempt", "2") },
			run: func(r *ghRun) {
				r.Attempt = 2
				r.Jobs = map[int][]ghJob{2: completedJobs(2, 201, 3)}
			},
		},
		{name: "repository name in another case", run: func(r *ghRun) { r.Repo = "nvidia/Holodeck" }},
		{name: "pinned account", opts: []cleanup.CleanerOption{cleanup.WithAccount(sweepAccount)}},
		{name: "run of 4 MiB", run: func(r *ghRun) { r.Override = paddedRun(r, 4<<20) }},
		{
			// GITHUB_SHA, which CommitSHA holds, is the test merge commit of
			// a pull_request run; head_sha is the head of the pull request.
			name: "run of a pull request",
			run:  func(r *ghRun) { r.HeadSHA = "360feebf00000000000000000000000000000000" },
		},
		{name: "no CommitSHA tag", tags: func(tags []ec2types.Tag) []ec2types.Tag { return withoutTag(tags, "CommitSHA") }},
		{
			name: "workflow file with characters ELB and IAM refuse",
			tags: func(tags []ec2types.Tag) []ec2types.Tag {
				return withTag(tags, "GitHubWorkflow", ".github/workflows/e2e _gpu_.yaml")
			},
			run: func(r *ghRun) { r.Path = ".github/workflows/e2e (gpu).yaml" },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			env, foreign := seedSweep(t, f, tc.tags)
			run := finishedRun()
			if tc.run != nil {
				tc.run(run)
			}
			c := newSweepCleaner(t, f, serveGitHub(t, run), tc.opts...)
			from := len(f.Store.CallLog())

			require.NoError(t, c.CleanupVPC(t.Context(), env.vpc))

			assert.Equal(t, fullDelete(env), writesSince(f, from))
			assert.NotContains(t, f.Store.Vpcs, env.vpc)
			requireIntact(t, f, foreign)
		})
	}
}

// TestCleanupVPCSendsTokenOnlyToAPIHost: the cleaner asks the GitHub API
// at the URL WithGitHubAPI gave, https://api.github.com when it gave none,
// and sends no request, so no token, to any other host.
// Mutations: lose the default URL -> the "default" row is RED; keep a
// trailing slash -> the "trailing slash" row is RED.
func TestCleanupVPCSendsTokenOnlyToAPIHost(t *testing.T) {
	tests := []struct {
		name, api, host, prefix string
	}{
		{name: "default", host: "api.github.com"},
		{name: "GitHub Enterprise Server", api: "https://ghes.example.com/api/v3", host: "ghes.example.com", prefix: "/api/v3"},
		{name: "trailing slash", api: "https://ghes.example.com/api/v3/", host: "ghes.example.com", prefix: "/api/v3"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			env, foreign := seedSweep(t, f, nil)
			to := &hostTransport{host: tc.host, prefix: tc.prefix, srv: serveGitHub(t, finishedRun())}
			c := newTestCleaner(t, f, cleanup.WithClock(steppingClock()), cleanup.WithSTSClient(f.STS),
				cleanup.WithGitHubToken(sweepToken), cleanup.WithGitHubAPI(tc.api, to))
			from := len(f.Store.CallLog())

			require.NoError(t, c.CleanupVPC(t.Context(), env.vpc))

			assert.Equal(t, fullDelete(env), writesSince(f, from))
			run := tc.host + tc.prefix + runPath
			assert.Equal(t, []string{run, run + "/attempts/1/jobs", run + "/attempts/1/jobs"}, to.requests())
			requireIntact(t, f, foreign)
		})
	}
}

// TestCleanupOfAVPCAlreadyGone: a VPC that no longer exists in the
// cleaner's account and region has nothing left to delete, so a cleanup
// that runs again after a full one succeeds, forced or not, without a
// write or a GitHub request.
// Mutation: refuse a VPC that DescribeVpcs does not find -> RED.
func TestCleanupOfAVPCAlreadyGone(t *testing.T) {
	entries := map[string]func(c *cleanup.Cleaner, ctx context.Context, vpc string) error{
		"CleanupVPC":         (*cleanup.Cleaner).CleanupVPC,
		"DeleteVPCResources": (*cleanup.Cleaner).DeleteVPCResources,
	}
	for entry, clean := range entries {
		t.Run(entry, func(t *testing.T) {
			f := awsfake.New()
			env, foreign := seedSweep(t, f, nil)
			require.NoError(t, newSweepCleaner(t, f, serveGitHub(t, finishedRun())).DeleteVPCResources(t.Context(), env.vpc))
			require.NotContains(t, f.Store.Vpcs, env.vpc)
			refused := &hostTransport{}
			c := newSweepCleaner(t, f, serveGitHub(t, finishedRun()), cleanup.WithGitHubAPI("https://api.github.com", refused))
			from := len(f.Store.CallLog())

			require.NoError(t, clean(c, t.Context(), env.vpc))

			assert.Equal(t, []string{}, writesSince(f, from))
			assert.Empty(t, refused.requests())
			requireIntact(t, f, foreign)
		})
	}
}

// ownershipCase is a fixture that one resource the cleanup would write to,
// or the context it runs in, cannot be proven to belong to the environment
// under test. setup returns the VPC to clean and the expected problem.
type ownershipCase struct {
	name string
	// region is the cleaner's region: "" means testRegion, "none" none.
	region string
	opts   []cleanup.CleanerOption
	setup  func(t *testing.T, f *awsfake.Fake, e sweepEnv) (vpc, problem string)
}

func elbv2Tags(tags []ec2types.Tag) []elbv2types.Tag {
	out := make([]elbv2types.Tag, 0, len(tags))
	for _, t := range tags {
		out = append(out, elbv2types.Tag{Key: t.Key, Value: t.Value})
	}
	return out
}

func tagMap(tags []ec2types.Tag) map[string]string {
	out := make(map[string]string, len(tags))
	for _, t := range tags {
		out[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	return out
}

// createLoadBalancer creates a network load balancer tagged tags in e's
// subnet and returns its ARN.
func createLoadBalancer(t *testing.T, f *awsfake.Fake, e sweepEnv, name string, tags []ec2types.Tag) string {
	t.Helper()
	lb, err := f.ELBv2.CreateLoadBalancer(t.Context(), &elasticloadbalancingv2.CreateLoadBalancerInput{
		Name: aws.String(name), Subnets: []string{e.subnet}, Type: elbv2types.LoadBalancerTypeEnumNetwork,
		Tags: elbv2Tags(tags),
	})
	require.NoError(t, err)
	arn := aws.ToString(lb.LoadBalancers[0].LoadBalancerArn)
	// The real API derives the VPC from the subnets; the fake leaves it unset.
	f.Store.LoadBalancers[arn].VpcId = aws.String(e.vpc)
	return arn
}

// putLoadBalancer stores a network load balancer with ARN arn and tags
// owned by e in e's VPC.
func putLoadBalancer(f *awsfake.Fake, e sweepEnv, arn string) {
	f.Store.LoadBalancers[arn] = &elbv2types.LoadBalancer{
		LoadBalancerArn: aws.String(arn), LoadBalancerName: aws.String("ci-main-nlb"), VpcId: aws.String(e.vpc),
		Type: elbv2types.LoadBalancerTypeEnumNetwork,
	}
	f.Store.ELBv2Tags[arn] = elbv2Tags(sweepTags(mainEnvName, "1"))
}

// putCluster stores an ACTIVE EKS cluster named name in e's VPC with ARN
// arn and tags.
func putCluster(f *awsfake.Fake, e sweepEnv, name, arn string, tags []ec2types.Tag) {
	f.Store.Clusters[name] = &ekstypes.Cluster{
		Name: aws.String(name), Arn: aws.String(arn), Status: ekstypes.ClusterStatusActive,
		ResourcesVpcConfig: &ekstypes.VpcConfigResponse{VpcId: aws.String(e.vpc), SubnetIds: []string{e.subnet}},
		Tags:               tagMap(tags),
	}
}

func ownershipCases() []ownershipCase {
	owned := sweepTags(mainEnvName, "1")
	foreignTags := withTag(owned, "GitHubRunId", "5151")
	return []ownershipCase{
		{
			name:   "no region",
			region: "none",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				return e.vpc, "no region set"
			},
		},
		{
			name: "caller identity denied",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.FailNext("GetCallerIdentity", accessDenied())
				return e.vpc, "get caller identity: api error AccessDeniedException: denied"
			},
		},
		{
			name: "credentials of another account than the pinned one",
			opts: []cleanup.CleanerOption{cleanup.WithAccount("111111111111")},
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				return e.vpc, `credentials are for account "123456789012", not "111111111111"`
			},
		},
		{
			name: "vpc of another account",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.Vpcs[e.vpc].OwnerId = aws.String(foreignAccount)
				return e.vpc, "vpc " + e.vpc + `: owner account is "999999999999", not "123456789012"`
			},
		},
		{
			name: "vpc of another project",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.Vpcs[e.vpc].Tags = withTag(owned, "Project", "other")
				return e.vpc, "vpc " + e.vpc + `: tag Project is "other", not "holodeck"`
			},
		},
		{
			name: "vpc without a name",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.Vpcs[e.vpc].Tags = withoutTag(owned, "Name")
				return e.vpc, "vpc " + e.vpc + ": tag Name is not set"
			},
		},
		{
			name: "vpc with a tag set twice",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.Vpcs[e.vpc].Tags = append(withoutTag(owned, ""), ec2types.Tag{Key: aws.String("GitHubRunId"), Value: aws.String("5151")})
				return e.vpc, "vpc " + e.vpc + ": tag GitHubRunId is set twice"
			},
		},
		{
			name: "subnet of another account",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.Subnets[e.subnet].OwnerId = aws.String(foreignAccount)
				return e.vpc, "subnet " + e.subnet + `: owner account is "999999999999", not "123456789012"`
			},
		},
		{
			name: "subnet of another run",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.Subnets[e.subnet].Tags = foreignTags
				return e.vpc, "subnet " + e.subnet + `: tag GitHubRunId is "5151", not "4242"`
			},
		},
		{
			name: "subnet of another attempt",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.Subnets[e.subnet].Tags = withTag(owned, "GitHubRunAttempt", "2")
				return e.vpc, "subnet " + e.subnet + `: tag GitHubRunAttempt is "2", not "1"`
			},
		},
		{
			name: "subnet of another workflow",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.Subnets[e.subnet].Tags = withTag(owned, "GitHubWorkflow", ".github/workflows/other.yaml")
				return e.vpc, "subnet " + e.subnet + `: tag GitHubWorkflow is ".github/workflows/other.yaml", not ".github/workflows/e2e.yaml"`
			},
		},
		{
			name: "subnet of another repository",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.Subnets[e.subnet].Tags = withTag(owned, "GitHubRepository", "someone/holodeck")
				return e.vpc, "subnet " + e.subnet + `: tag GitHubRepository is "someone/holodeck", not "NVIDIA/holodeck"`
			},
		},
		{
			name: "subnet with a tag set twice",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.Subnets[e.subnet].Tags = append(withoutTag(owned, ""), ec2types.Tag{Key: aws.String("GitHubRunId"), Value: aws.String(sweepRunID)})
				return e.vpc, "subnet " + e.subnet + ": tag GitHubRunId is set twice"
			},
		},
		{
			name: "subnet in another region",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.Subnets[e.subnet].AvailabilityZone = aws.String("us-east-1a")
				return e.vpc, "subnet " + e.subnet + `: availability zone "us-east-1a" is not in region us-west-2`
			},
		},
		{
			name:   "cleaner in another region",
			region: "us-east-1",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				return e.vpc, "subnet " + e.subnet + `: availability zone "us-west-2a" is not in region us-east-1`
			},
		},
		{
			name: "route table of another run",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.RouteTables[e.rtb].Tags = foreignTags
				return e.vpc, "route table " + e.rtb + `: tag GitHubRunId is "5151", not "4242"`
			},
		},
		{
			name: "main route table of another account",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.RouteTables[e.mainRtb].OwnerId = aws.String(foreignAccount)
				return e.vpc, "route table " + e.mainRtb + `: owner account is "999999999999", not "123456789012"`
			},
		},
		{
			name: "internet gateway without tags",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.InternetGateways[e.igw].Tags = nil
				return e.vpc, "internet gateway " + e.igw + `: tag Project is "", not "holodeck"`
			},
		},
		{
			name: "internet gateway of another account",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.InternetGateways[e.igw].OwnerId = aws.String(foreignAccount)
				return e.vpc, "internet gateway " + e.igw + `: owner account is "999999999999", not "123456789012"`
			},
		},
		{
			name: "security group without tags",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.SecurityGroups[e.sg].Tags = nil
				return e.vpc, "security group " + e.sg + `: tag Project is "", not "holodeck"`
			},
		},
		{
			name: "default security group of another account",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.SecurityGroups[e.defaultSG].OwnerId = aws.String(foreignAccount)
				return e.vpc, "security group " + e.defaultSG + `: owner account is "999999999999", not "123456789012"`
			},
		},
		{
			name: "instance of another run",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.Instances[e.instance].Tags = foreignTags
				return e.vpc, "instance " + e.instance + `: tag GitHubRunId is "5151", not "4242"`
			},
		},
		{
			name: "network interface of another account",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.NetworkInterfaces["eni-foreign"] = &ec2types.NetworkInterface{
					NetworkInterfaceId: aws.String("eni-foreign"), VpcId: aws.String(e.vpc), SubnetId: aws.String(e.subnet),
					Status: ec2types.NetworkInterfaceStatusAvailable, OwnerId: aws.String(foreignAccount),
				}
				return e.vpc, `network interface eni-foreign: owner account is "999999999999", not "123456789012"`
			},
		},
		{
			name: "load balancer without tags",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				arn := createLoadBalancer(t, f, e, "ci-main-nlb", nil)
				return e.vpc, "load balancer " + arn + `: tag Project is "", not "holodeck"`
			},
		},
		{
			name: "load balancer of another account",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				arn := "arn:aws:elasticloadbalancing:us-west-2:999999999999:loadbalancer/net/ci-main-nlb/abc"
				putLoadBalancer(f, e, arn)
				return e.vpc, "load balancer " + arn + `: ARN is in account "999999999999", not "123456789012"`
			},
		},
		{
			name: "load balancer of another region",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				arn := "arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/net/ci-main-nlb/abc"
				putLoadBalancer(f, e, arn)
				return e.vpc, "load balancer " + arn + `: ARN is in region "us-east-1", not "us-west-2"`
			},
		},
		{
			name: "target group of another run",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				lb := createLoadBalancer(t, f, e, "ci-main-nlb", owned)
				tg, err := f.ELBv2.CreateTargetGroup(t.Context(), &elasticloadbalancingv2.CreateTargetGroupInput{
					Name: aws.String("ci-other-tg"), VpcId: aws.String(e.vpc), Tags: elbv2Tags(foreignTags),
				})
				require.NoError(t, err)
				tgARN := aws.ToString(tg.TargetGroups[0].TargetGroupArn)
				_, err = f.ELBv2.CreateListener(t.Context(), &elasticloadbalancingv2.CreateListenerInput{
					LoadBalancerArn: aws.String(lb),
					DefaultActions:  []elbv2types.Action{{Type: elbv2types.ActionTypeEnumForward, TargetGroupArn: aws.String(tgARN)}},
				})
				require.NoError(t, err)
				return e.vpc, "target group " + tgARN + `: tag GitHubRunId is "5151", not "4242"`
			},
		},
		{
			name: "classic load balancer without tags",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.SeedClassicLoadBalancer(e.vpc, "ci-main-classic")
				return e.vpc, `classic load balancer ci-main-classic: tag Project is "", not "holodeck"`
			},
		},
		{
			name: "classic load balancer of another cluster",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.SeedClassicLoadBalancer(e.vpc, "ci-main-classic",
					elbtypes.Tag{Key: aws.String("kubernetes.io/cluster/ci-other"), Value: aws.String("owned")})
				return e.vpc, `classic load balancer ci-main-classic: tag Project is "", not "holodeck"`
			},
		},
		{
			name: "iam role of another cluster",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				putClusterWithRole(t, f, e, owned, testRole{name: "ci-main-eks-cluster", path: "/holodeck/", cluster: "ci-other"})
				return e.vpc, `iam role ci-main-eks-cluster: tag holodeck.nvidia.com/cluster is "ci-other", not "ci-main"`
			},
		},
		{
			name: "iam role of another account",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				putClusterWithRole(t, f, e, owned, testRole{name: "ci-main-eks-cluster", path: "/holodeck/", cluster: mainEnvName})
				arn := "arn:aws:iam::999999999999:role/holodeck/ci-main-eks-cluster"
				f.Store.Roles["ci-main-eks-cluster"].Arn = aws.String(arn)
				return e.vpc, `iam role ci-main-eks-cluster: ARN "` + arn + `" is not in account "123456789012"`
			},
		},
		{
			name: "node group of another run",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				putClusterWithRole(t, f, e, owned, testRole{name: "ci-main-eks-cluster", path: "/holodeck/", cluster: mainEnvName})
				f.Store.Nodegroups[mainEnvName+"/ng"] = &ekstypes.Nodegroup{
					ClusterName: aws.String(mainEnvName), NodegroupName: aws.String("ng"),
					NodegroupArn: aws.String("arn:aws:eks:us-west-2:123456789012:nodegroup/ci-main/ng/abc"),
					Status:       ekstypes.NodegroupStatusActive, Subnets: []string{e.subnet}, Tags: tagMap(foreignTags),
				}
				return e.vpc, `node group ci-main/ng: tag GitHubRunId is "5151", not "4242"`
			},
		},
		{
			name: "node group of another account",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				putClusterWithRole(t, f, e, owned, testRole{name: "ci-main-eks-cluster", path: "/holodeck/", cluster: mainEnvName})
				f.Store.Nodegroups[mainEnvName+"/ng"] = &ekstypes.Nodegroup{
					ClusterName: aws.String(mainEnvName), NodegroupName: aws.String("ng"),
					NodegroupArn: aws.String("arn:aws:eks:us-west-2:999999999999:nodegroup/ci-main/ng/abc"),
					Status:       ekstypes.NodegroupStatusActive, Subnets: []string{e.subnet}, Tags: tagMap(owned),
				}
				return e.vpc, `node group ci-main/ng: ARN is in account "999999999999", not "123456789012"`
			},
		},
		{
			name: "security group a cluster shares",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				f.Store.SecurityGroups["sg-shared"] = &ec2types.SecurityGroup{
					GroupId: aws.String("sg-shared"), GroupName: aws.String("k8s-shared"), VpcId: aws.String(e.vpc),
					OwnerId: aws.String(sweepAccount),
					Tags:    []ec2types.Tag{{Key: aws.String("kubernetes.io/cluster/" + mainEnvName), Value: aws.String("shared")}},
				}
				return e.vpc, `security group sg-shared: tag Project is "", not "holodeck"`
			},
		},
		{
			name: "eks cluster of another run",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				putCluster(f, e, "ci-intruder", "arn:aws:eks:us-west-2:123456789012:cluster/ci-intruder", foreignTags)
				return e.vpc, `eks cluster ci-intruder: tag GitHubRunId is "5151", not "4242"`
			},
		},
		{
			name: "eks cluster of another account",
			setup: func(t *testing.T, f *awsfake.Fake, e sweepEnv) (string, string) {
				putCluster(f, e, mainEnvName, "arn:aws:eks:us-west-2:999999999999:cluster/ci-main", owned)
				return e.vpc, `eks cluster ci-main: ARN is in account "999999999999", not "123456789012"`
			},
		},
	}
}

// putClusterWithRole stores an ACTIVE EKS cluster named mainEnvName in e's
// VPC, tagged tags, whose cluster role is role, created in the fake.
func putClusterWithRole(t *testing.T, f *awsfake.Fake, e sweepEnv, tags []ec2types.Tag, role testRole) {
	t.Helper()
	putCluster(f, e, mainEnvName, "arn:aws:eks:us-west-2:123456789012:cluster/"+mainEnvName, tags)
	f.Store.Clusters[mainEnvName].RoleArn = aws.String(seedRole(t, f, time.Now(), role))
}

// paddedRun returns an Override that serves run's run object as JSON
// padded with spaces to size bytes, and leaves the other paths to the
// defaults.
func paddedRun(run *ghRun, size int) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != runPath {
			return false
		}
		body, _ := json.Marshal(map[string]any{
			"id": run.ID, "run_number": run.Number, "run_attempt": run.Attempt, "status": run.Status,
			"path": run.Path, "head_sha": run.HeadSHA, "repository": map[string]any{"full_name": run.Repo},
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(append(body, bytes.Repeat([]byte(" "), size-len(body))...))
		return true
	}
}

// newRegionCleaner returns a sweep cleaner in region ("" testRegion, "none"
// no region).
func newRegionCleaner(t *testing.T, f *awsfake.Fake, region string, opts ...cleanup.CleanerOption) *cleanup.Cleaner {
	t.Helper()
	gh := serveGitHub(t, finishedRun())
	switch region {
	case "":
		return newSweepCleaner(t, f, gh, opts...)
	case "none":
		region = ""
	}
	t.Setenv("GITHUB_TOKEN", "")
	all := append(fakeClients(f), cleanup.WithSleep(noSleep), cleanup.WithEKSWaiterDelay(time.Millisecond),
		cleanup.WithClock(steppingClock()), cleanup.WithSTSClient(f.STS), cleanup.WithGitHubToken(sweepToken), cleanup.WithGitHubAPI(gh.URL, gh.Client().Transport))
	c, err := cleanup.New(testLogger(), region, append(all, opts...)...)
	require.NoError(t, err)
	return c
}

// TestCleanupRefusesUnprovenOwnership: whether forced or not, a cleanup
// whose region, account, VPC or any resource it would write to is not
// proven to belong to the environment refuses with the problem before its
// first write, and the other run's environment stays intact.
func TestCleanupRefusesUnprovenOwnership(t *testing.T) {
	entries := map[string]func(c *cleanup.Cleaner, ctx context.Context, vpc string) error{
		"CleanupVPC":         (*cleanup.Cleaner).CleanupVPC,
		"DeleteVPCResources": (*cleanup.Cleaner).DeleteVPCResources,
	}
	for entry, clean := range entries {
		for _, tc := range ownershipCases() {
			t.Run(entry+"/"+tc.name, func(t *testing.T) {
				f := awsfake.New()
				env, foreign := seedSweep(t, f, nil)
				vpc, problem := tc.setup(t, f, env)
				c := newRegionCleaner(t, f, tc.region, tc.opts...)
				from := len(f.Store.CallLog())

				err := clean(c, t.Context(), vpc)

				assert.EqualError(t, err, "vpc "+vpc+" was not deleted: "+problem)
				assert.Equal(t, []string{}, writesSince(f, from))
				requireIntact(t, f, env)
				requireIntact(t, f, foreign)
			})
		}
	}
}

// TestCleanupStopsAtDeniedWriteAndResumes: a write AWS denies stops the
// cleanup at that write, and a later cleanup, forced or not, deletes only
// what is left of the environment and nothing of the other run's. EC2
// denies with UnauthorizedOperation, Elastic Load Balancing with
// AccessDenied. A denied revoke of security group rules is the exception
// (TestCleanupGoesOnAfterDeniedRevoke).
// Mutations: log a denied load balancer, security group, internet gateway
// or VPC delete instead of stopping -> its row writes past it -> RED; stop only on
// UnauthorizedOperation -> the "load balancer" row writes past it -> RED.
func TestCleanupStopsAtDeniedWriteAndResumes(t *testing.T) {
	ec2Denied := &smithy.GenericAPIError{Code: "UnauthorizedOperation", Message: "You are not authorized to perform this operation."}
	elbDenied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "User is not authorized to perform: elasticloadbalancing:DeleteLoadBalancer"}
	tests := []struct {
		name   string
		method string
		denied error
		// lb adds a load balancer of the environment.
		lb bool
		// want is the error; stopped and resumed are the write lists of the
		// denied cleanup and of the one after it. lb is "" without one.
		want             func(e sweepEnv, lb string) string
		stopped, resumed func(e sweepEnv, lb string) []string
	}{
		{
			name:   "security group",
			method: "DeleteSecurityGroup",
			denied: ec2Denied,
			want: func(e sweepEnv, _ string) string {
				return fmt.Sprintf("failed to delete security groups: delete security group %s: %v", e.sg, ec2Denied)
			},
			stopped: func(e sweepEnv, _ string) []string { return fullDelete(e)[:2] },
			resumed: func(e sweepEnv, _ string) []string { return fullDelete(e)[1:] },
		},
		{
			name:   "load balancer",
			method: "DeleteLoadBalancer",
			denied: elbDenied,
			lb:     true,
			want: func(_ sweepEnv, lb string) string {
				return fmt.Sprintf("failed to delete load balancers: delete load balancer %s: %v", lb, elbDenied)
			},
			stopped: func(_ sweepEnv, lb string) []string { return []string{"DeleteLoadBalancer " + lb} },
			resumed: func(e sweepEnv, lb string) []string {
				return append([]string{"DeleteLoadBalancer " + lb}, fullDelete(e)...)
			},
		},
		{
			name:   "internet gateway detach",
			method: "DetachInternetGateway",
			denied: ec2Denied,
			want: func(e sweepEnv, _ string) string {
				return fmt.Sprintf("failed to delete internet gateways: detach internet gateway %s: %v", e.igw, ec2Denied)
			},
			stopped: func(e sweepEnv, _ string) []string { return fullDelete(e)[:5] },
			resumed: func(e sweepEnv, _ string) []string { return fullDelete(e)[4:] },
		},
		{
			name:   "vpc",
			method: "DeleteVpc",
			denied: ec2Denied,
			want: func(e sweepEnv, _ string) string {
				return fmt.Sprintf("failed to delete VPC: delete vpc %s: %v", e.vpc, ec2Denied)
			},
			stopped: func(e sweepEnv, _ string) []string { return fullDelete(e) },
			resumed: func(e sweepEnv, _ string) []string { return fullDelete(e)[6:] },
		},
	}
	entries := map[string]func(c *cleanup.Cleaner, ctx context.Context, vpc string) error{
		"CleanupVPC":         (*cleanup.Cleaner).CleanupVPC,
		"DeleteVPCResources": (*cleanup.Cleaner).DeleteVPCResources,
	}
	for _, tc := range tests {
		for entry, resume := range entries {
			t.Run(tc.name+"/"+entry, func(t *testing.T) {
				f := awsfake.New()
				env, foreign := seedSweep(t, f, nil)
				var lb string
				if tc.lb {
					lb = createLoadBalancer(t, f, env, "ci-main-nlb", sweepTags(mainEnvName, "1"))
				}
				c := newSweepCleaner(t, f, serveGitHub(t, finishedRun()))
				f.Store.FailNext(tc.method, tc.denied)
				from := len(f.Store.CallLog())

				err := c.CleanupVPC(t.Context(), env.vpc)

				require.EqualError(t, err, tc.want(env, lb))
				assert.Equal(t, tc.stopped(env, lb), writesSince(f, from))
				assert.Contains(t, f.Store.Vpcs, env.vpc)

				from = len(f.Store.CallLog())
				require.NoError(t, resume(c, t.Context(), env.vpc))

				assert.Equal(t, tc.resumed(env, lb), writesSince(f, from))
				assert.NotContains(t, f.Store.Vpcs, env.vpc)
				requireIntact(t, f, foreign)
			})
		}
	}
}

// namingRule returns one rule that allows all traffic with security group
// id.
func namingRule(id string) []ec2types.IpPermission {
	return []ec2types.IpPermission{{IpProtocol: aws.String("-1"), UserIdGroupPairs: []ec2types.UserIdGroupPair{{GroupId: aws.String(id)}}}}
}

// peerGroup adds to e's VPC a security group of the same run with the
// ingress rules ingress.
func peerGroup(f *awsfake.Fake, e sweepEnv, id string, ingress []ec2types.IpPermission) *ec2types.SecurityGroup {
	sg := &ec2types.SecurityGroup{
		GroupId: aws.String(id), GroupName: aws.String("ci-main-" + id), VpcId: aws.String(e.vpc),
		OwnerId: aws.String(sweepAccount), Tags: sweepTags(mainEnvName, "1"), IpPermissions: ingress,
	}
	f.Store.SecurityGroups[id] = sg
	return sg
}

// TestCleanupGoesOnAfterDeniedRevoke: revoking the rules of a security group
// only prepares its delete, so a caller who may not revoke them gets a
// warning that names the group and the permission, and the cleanup deletes
// the VPC. The revoke names only the references to other groups. Address
// ranges, prefix lists and references of a group to itself cannot keep a
// group from being deleted, so the rules of a single-node environment need
// no revoke.
// Mutations: stop at a denied egress or ingress revoke -> its rows return
// the error -> RED; keep the address ranges, the prefix lists or the group's
// own pair in the request, or drop its IpPermissions -> the "mixed" rows are
// RED; count a group's own pair as a reference -> the first two rows are RED;
// clear the described rules in place -> the "mixed" rows are RED.
func TestCleanupGoesOnAfterDeniedRevoke(t *testing.T) {
	ec2Denied := &smithy.GenericAPIError{Code: "UnauthorizedOperation", Message: "You are not authorized to perform this operation."}
	accessDenied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}
	// mixed returns a rule that names the group itself, the default group,
	// address ranges and a prefix list.
	mixed := func(e sweepEnv) ec2types.IpPermission {
		return ec2types.IpPermission{
			IpProtocol: aws.String("tcp"), FromPort: aws.Int32(8080), ToPort: aws.Int32(8081),
			IpRanges:         []ec2types.IpRange{{CidrIp: aws.String("192.0.2.0/24")}},
			Ipv6Ranges:       []ec2types.Ipv6Range{{CidrIpv6: aws.String("2001:db8::/32")}},
			PrefixListIds:    []ec2types.PrefixListId{{PrefixListId: aws.String("pl-1")}},
			UserIdGroupPairs: []ec2types.UserIdGroupPair{{GroupId: aws.String(e.sg)}, {GroupId: aws.String(e.defaultSG)}},
		}
	}
	mixedRevoked := func(e sweepEnv) []ec2types.IpPermission {
		return []ec2types.IpPermission{{
			IpProtocol: aws.String("tcp"), FromPort: aws.Int32(8080), ToPort: aws.Int32(8081),
			UserIdGroupPairs: []ec2types.UserIdGroupPair{{GroupId: aws.String(e.defaultSG)}},
		}}
	}
	tests := []struct {
		name string
		// rules changes the environment's security group, which has the
		// rules of a single-node environment.
		rules func(sg *ec2types.SecurityGroup, e sweepEnv)
		// method is the revoke AWS denies. revoked is what it names, nil
		// when the cleanup makes no revoke.
		method  string
		denied  error
		revoked func(e sweepEnv) []ec2types.IpPermission
	}{
		{
			name:   "single-node rules, egress denied",
			method: "RevokeSecurityGroupEgress",
			denied: ec2Denied,
		},
		{
			name:   "single-node rules, ingress denied",
			method: "RevokeSecurityGroupIngress",
			denied: ec2Denied,
		},
		{
			name: "mixed egress rule",
			rules: func(sg *ec2types.SecurityGroup, e sweepEnv) {
				sg.IpPermissionsEgress = append(sg.IpPermissionsEgress, mixed(e))
			},
			method:  "RevokeSecurityGroupEgress",
			denied:  ec2Denied,
			revoked: mixedRevoked,
		},
		{
			name: "egress rule that names a group, AccessDenied",
			rules: func(sg *ec2types.SecurityGroup, e sweepEnv) {
				sg.IpPermissionsEgress = namingRule(e.defaultSG)
			},
			method:  "RevokeSecurityGroupEgress",
			denied:  accessDenied,
			revoked: func(e sweepEnv) []ec2types.IpPermission { return namingRule(e.defaultSG) },
		},
		{
			name: "mixed ingress rule",
			rules: func(sg *ec2types.SecurityGroup, e sweepEnv) {
				sg.IpPermissions = append(sg.IpPermissions, mixed(e))
			},
			method:  "RevokeSecurityGroupIngress",
			denied:  ec2Denied,
			revoked: mixedRevoked,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			f.Store.StrictSecurityGroups()
			env, foreign := seedSweep(t, f, nil)
			writes := fullDelete(env)
			var warnings []string
			sg := f.Store.SecurityGroups[env.sg]
			if tc.rules != nil {
				tc.rules(sg, env)
			}
			if tc.revoked != nil {
				writes = slices.Insert(writes, 1, tc.method+" "+env.sg)
				direction := strings.ToLower(strings.TrimPrefix(tc.method, "RevokeSecurityGroup"))
				warnings = []string{fmt.Sprintf("Failed to revoke %s rules for %s (ec2:%s): %v", direction, env.sg, tc.method, tc.denied)}
			}
			described, err := json.Marshal(sg)
			require.NoError(t, err)
			f.Store.FailNext(tc.method, tc.denied)
			c := newSweepCleaner(t, f, serveGitHub(t, finishedRun()))
			from := len(f.Store.CallLog())

			msgs := stdoutMessages(t, func() { err = c.CleanupVPC(t.Context(), env.vpc) })

			require.NoError(t, err)
			assert.Equal(t, warnings, msgs)
			assert.Equal(t, writes, writesSince(f, from))
			if tc.revoked != nil {
				assert.Equal(t, tc.revoked(env), revokedRules(t, f, tc.method, 0))
			}
			after, err := json.Marshal(sg)
			require.NoError(t, err)
			assert.JSONEq(t, string(described), string(after))
			assert.NotContains(t, f.Store.SecurityGroups, env.sg)
			assert.NotContains(t, f.Store.Vpcs, env.vpc)
			requireIntact(t, f, foreign)
		})
	}
}

// revokedRules returns the rules that the request number i of the revoke
// method names.
func revokedRules(t *testing.T, f *awsfake.Fake, method string, i int) []ec2types.IpPermission {
	t.Helper()
	inputs := f.Store.Inputs(method)
	require.Greater(t, len(inputs), i)
	switch in := inputs[i].(type) {
	case *ec2.RevokeSecurityGroupIngressInput:
		return in.IpPermissions
	case *ec2.RevokeSecurityGroupEgressInput:
		return in.IpPermissions
	}
	require.Fail(t, "not a revoke: "+method)
	return nil
}

// orderedEC2 lists the security groups named in order first, in that order.
// The fake lists them in no fixed order.
type orderedEC2 struct {
	internalaws.EC2Client
	order []string
}

func (c orderedEC2) DescribeSecurityGroups(ctx context.Context, in *ec2.DescribeSecurityGroupsInput,
	opts ...func(*ec2.Options)) (*ec2.DescribeSecurityGroupsOutput, error) {
	out, err := c.EC2Client.DescribeSecurityGroups(ctx, in, opts...)
	if err != nil {
		return nil, err
	}
	rank := func(sg ec2types.SecurityGroup) int {
		if i := slices.Index(c.order, aws.ToString(sg.GroupId)); i >= 0 {
			return i
		}
		return len(c.order)
	}
	slices.SortStableFunc(out.SecurityGroups, func(a, b ec2types.SecurityGroup) int { return rank(a) - rank(b) })
	return out, nil
}

// TestCleanupDeletesOneWayReferencesInAnyOrder: when the references between
// groups run one way, the groups can be deleted without a revoke, the one
// with the rule first. With every revoke denied, the cleanup deletes the VPC
// whatever order AWS lists the groups in, and does not report a group that a
// later pass deleted.
// Mutations: one pass over the groups, or only one more -> the "named first"
// row keeps a group -> RED; log a DependencyViolation of a pass that is not
// the last -> the "named first" row has more warnings -> RED.
func TestCleanupDeletesOneWayReferencesInAnyOrder(t *testing.T) {
	denied := &smithy.GenericAPIError{Code: "UnauthorizedOperation", Message: "You are not authorized to perform this operation."}
	// sg-far names sg-near, which names the environment's group.
	const near, far = "sg-near", "sg-far"
	tests := []struct {
		name    string
		order   func(e sweepEnv) []string
		deletes func(e sweepEnv) []string
	}{
		{
			name:    "named first",
			order:   func(e sweepEnv) []string { return []string{e.sg, near, far} },
			deletes: func(e sweepEnv) []string { return []string{e.sg, near, far, e.sg, near, e.sg} },
		},
		{
			name:    "naming first",
			order:   func(e sweepEnv) []string { return []string{far, near, e.sg} },
			deletes: func(e sweepEnv) []string { return []string{far, near, e.sg} },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			f.Store.StrictSecurityGroups()
			env, foreign := seedSweep(t, f, nil)
			peerGroup(f, env, near, namingRule(env.sg))
			peerGroup(f, env, far, namingRule(near))
			f.Store.FailNext("RevokeSecurityGroupIngress", denied)
			f.Store.FailNext("RevokeSecurityGroupIngress", denied)
			c := newSweepCleaner(t, f, serveGitHub(t, finishedRun()),
				cleanup.WithEC2Client(orderedEC2{EC2Client: f.EC2, order: tc.order(env)}))

			var err error
			msgs := stdoutMessages(t, func() { err = c.CleanupVPC(t.Context(), env.vpc) })

			require.NoError(t, err)
			assert.ElementsMatch(t, []string{
				fmt.Sprintf("Failed to revoke ingress rules for %s (ec2:RevokeSecurityGroupIngress): %v", near, denied),
				fmt.Sprintf("Failed to revoke ingress rules for %s (ec2:RevokeSecurityGroupIngress): %v", far, denied),
			}, msgs)
			assert.Equal(t, tc.deletes(env), groupDeletes(f))
			assert.NotContains(t, f.Store.Vpcs, env.vpc)
			requireIntact(t, f, foreign)
		})
	}
}

// groupDeletes returns the group of each DeleteSecurityGroup request, in
// call order.
func groupDeletes(f *awsfake.Fake) []string {
	var ids []string
	for _, in := range f.Store.Inputs("DeleteSecurityGroup") {
		ids = append(ids, writeTarget(in))
	}
	return ids
}

// TestCleanupRetriesOnlyBlockedGroups: a group delete that fails with
// anything but DependencyViolation is logged and not tried again, though the
// same pass deleted another group. A denied delete stops the cleanup, which
// still reports the group that was blocked before it.
// Mutations: try every failed group again -> the first row has a third delete
// -> RED; return at a denied delete without the blocked groups -> the second
// row has no warning -> RED.
func TestCleanupRetriesOnlyBlockedGroups(t *testing.T) {
	const peer = "sg-peer"
	failed := &smithy.GenericAPIError{Code: "InternalError", Message: "injected"}
	blocked := &smithy.GenericAPIError{Code: "DependencyViolation", Message: "injected"}
	denied := &smithy.GenericAPIError{Code: "UnauthorizedOperation", Message: "injected"}
	tests := []struct {
		name string
		// errs are the errors of the first deletes, nil for one that works.
		errs     []error
		wantErr  func(e sweepEnv) string
		warnings func(e sweepEnv) []string
	}{
		{
			name: "other error",
			errs: []error{failed, nil},
			wantErr: func(e sweepEnv) string {
				return "failed to delete VPC: failed to delete VPC " + e.vpc + " after 3 attempts"
			},
			warnings: func(e sweepEnv) []string {
				inUse := "DependencyViolation: The vpc '" + e.vpc + "' has dependencies and cannot be deleted"
				return []string{
					fmt.Sprintf("Failed to delete security group %s: %v", e.sg, failed),
					fmt.Sprintf("Failed to delete VPC %s (attempt 1/3): %s. Retrying in 30s...", e.vpc, inUse),
					fmt.Sprintf("Failed to delete VPC %s (attempt 2/3): %s. Retrying in 30s...", e.vpc, inUse),
				}
			},
		},
		{
			name: "denied after a blocked one",
			errs: []error{blocked, denied},
			wantErr: func(sweepEnv) string {
				return fmt.Sprintf("failed to delete security groups: delete security group %s: %v", peer, denied)
			},
			warnings: func(e sweepEnv) []string {
				return []string{fmt.Sprintf("Failed to delete security group %s: %v", e.sg, blocked)}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			f.Store.StrictSecurityGroups()
			env, foreign := seedSweep(t, f, nil)
			peerGroup(f, env, peer, nil)
			for _, err := range tc.errs {
				f.Store.FailNext("DeleteSecurityGroup", err)
			}
			c := newSweepCleaner(t, f, serveGitHub(t, finishedRun()),
				cleanup.WithEC2Client(orderedEC2{EC2Client: f.EC2, order: []string{env.sg, peer}}))

			var err error
			msgs := stdoutMessages(t, func() { err = c.CleanupVPC(t.Context(), env.vpc) })

			require.EqualError(t, err, tc.wantErr(env))
			assert.Equal(t, tc.warnings(env), msgs)
			assert.Equal(t, []string{env.sg, peer}, groupDeletes(f))
			assert.Contains(t, f.Store.SecurityGroups, env.sg)
			requireIntact(t, f, foreign)
		})
	}
}

// TestCleanupReportsGroupsADeniedRevokeKeeps: two security groups whose
// rules name each other cannot be deleted while the revoke is denied. The
// cleanup deletes the third group, warns once about each of the two and fails
// at the VPC, which still holds them, touches nothing of the other run's, and
// a later cleanup with the permission deletes the rest.
// Mutations: stop at a denied revoke -> the error is the revoke's -> RED;
// revoke no egress rules that name a group, or name no rule in the request ->
// the later cleanup fails too -> RED; log a blocked group at each pass ->
// more warnings -> RED.
func TestCleanupReportsGroupsADeniedRevokeKeeps(t *testing.T) {
	denied := &smithy.GenericAPIError{Code: "UnauthorizedOperation", Message: "You are not authorized to perform this operation."}
	f := awsfake.New()
	f.Store.StrictSecurityGroups()
	env, foreign := seedSweep(t, f, nil)
	const peer, free = "sg-peer", "sg-free"
	peerGroup(f, env, peer, nil).IpPermissionsEgress = namingRule(env.sg)
	peerGroup(f, env, free, nil)
	f.Store.SecurityGroups[env.sg].IpPermissionsEgress = namingRule(peer)
	f.Store.FailNext("RevokeSecurityGroupEgress", denied)
	f.Store.FailNext("RevokeSecurityGroupEgress", denied)
	c := newSweepCleaner(t, f, serveGitHub(t, finishedRun()))

	var err error
	msgs := stdoutMessages(t, func() { err = c.CleanupVPC(t.Context(), env.vpc) })

	require.EqualError(t, err, "failed to delete VPC: failed to delete VPC "+env.vpc+" after 3 attempts")
	vpcInUse := "DependencyViolation: The vpc '" + env.vpc + "' has dependencies and cannot be deleted"
	assert.ElementsMatch(t, []string{
		fmt.Sprintf("Failed to revoke egress rules for %s (ec2:RevokeSecurityGroupEgress): %v", env.sg, denied),
		fmt.Sprintf("Failed to revoke egress rules for %s (ec2:RevokeSecurityGroupEgress): %v", peer, denied),
		fmt.Sprintf("Failed to delete security group %[1]s: DependencyViolation: resource %[1]s has a dependent object", env.sg),
		fmt.Sprintf("Failed to delete security group %[1]s: DependencyViolation: resource %[1]s has a dependent object", peer),
		fmt.Sprintf("Failed to delete VPC %s (attempt 1/3): %s. Retrying in 30s...", env.vpc, vpcInUse),
		fmt.Sprintf("Failed to delete VPC %s (attempt 2/3): %s. Retrying in 30s...", env.vpc, vpcInUse),
	}, msgs)
	assert.Contains(t, f.Store.Vpcs, env.vpc)
	assert.Contains(t, f.Store.SecurityGroups, env.sg)
	assert.Contains(t, f.Store.SecurityGroups, peer)
	assert.NotContains(t, f.Store.SecurityGroups, free)
	requireIntact(t, f, foreign)

	require.NoError(t, c.CleanupVPC(t.Context(), env.vpc))

	assert.NotContains(t, f.Store.Vpcs, env.vpc)
	assert.NotContains(t, f.Store.SecurityGroups, env.sg)
	assert.NotContains(t, f.Store.SecurityGroups, peer)
	requireIntact(t, f, foreign)
}

// TestCleanupDeletesClusterMadeSecurityGroup: a security group that
// Kubernetes or EKS made for the VPC's cluster carries only the cluster's
// tag, not the run's, and is deleted with the VPC.
// Mutation: check it against the run's tags like a holodeck-made group ->
// the cleanup refuses -> RED.
func TestCleanupDeletesClusterMadeSecurityGroup(t *testing.T) {
	for _, key := range []string{"kubernetes.io/cluster/" + mainEnvName, "aws:eks:cluster-name", "elbv2.k8s.aws/cluster", "eks:cluster-name"} {
		t.Run(key, func(t *testing.T) {
			value := mainEnvName
			if strings.HasPrefix(key, "kubernetes.io/cluster/") {
				value = "owned"
			}
			f := awsfake.New()
			env, foreign := seedSweep(t, f, nil)
			f.Store.SecurityGroups["sg-k8s"] = &ec2types.SecurityGroup{
				GroupId: aws.String("sg-k8s"), GroupName: aws.String("k8s-elb"), VpcId: aws.String(env.vpc),
				OwnerId: aws.String(sweepAccount), Tags: []ec2types.Tag{{Key: aws.String(key), Value: aws.String(value)}},
			}
			c := newSweepCleaner(t, f, serveGitHub(t, finishedRun()))
			from := len(f.Store.CallLog())

			require.NoError(t, c.DeleteVPCResources(t.Context(), env.vpc))

			writes := writesSince(f, from)
			assert.Contains(t, writes, "DeleteSecurityGroup sg-k8s")
			assert.NotContains(t, f.Store.SecurityGroups, "sg-k8s")
			assert.NotContains(t, f.Store.Vpcs, env.vpc)
			requireIntact(t, f, foreign)
		})
	}
}

// extraTagsELBv2 answers each DescribeTags with one more description, of
// extra, a resource it was not asked about, tagged as the environment.
type extraTagsELBv2 struct {
	internalaws.ELBv2Client
	extra string
}

func (c extraTagsELBv2) DescribeTags(ctx context.Context, in *elasticloadbalancingv2.DescribeTagsInput,
	opts ...func(*elasticloadbalancingv2.Options)) (*elasticloadbalancingv2.DescribeTagsOutput, error) {
	out, err := c.ELBv2Client.DescribeTags(ctx, in, opts...)
	if err != nil {
		return nil, err
	}
	out.TagDescriptions = append(out.TagDescriptions, elbv2types.TagDescription{
		ResourceArn: aws.String(c.extra), Tags: elbv2Tags(sweepTags(mainEnvName, "1")),
	})
	return out, nil
}

// TestCleanupRefusesTagsOfUnaskedResource: a DescribeTags answer that
// describes a resource the cleanup did not ask about is an error, and
// nothing is deleted, rather than tags read for the wrong resource.
// Mutation: accept the extra description -> the VPC is deleted -> RED.
func TestCleanupRefusesTagsOfUnaskedResource(t *testing.T) {
	f := awsfake.New()
	env, foreign := seedSweep(t, f, nil)
	createLoadBalancer(t, f, env, "ci-main-nlb", sweepTags(mainEnvName, "1"))
	extra := "arn:aws:elasticloadbalancing:us-west-2:123456789012:loadbalancer/net/ci-other-nlb/abc"
	c := newSweepCleaner(t, f, serveGitHub(t, finishedRun()), cleanup.WithELBv2Client(extraTagsELBv2{ELBv2Client: f.ELBv2, extra: extra}))
	from := len(f.Store.CallLog())

	err := c.DeleteVPCResources(t.Context(), env.vpc)

	require.EqualError(t, err, "inventory of vpc "+env.vpc+": describe tags: unexpected resource "+extra)
	assert.Equal(t, []string{}, writesSince(f, from))
	requireIntact(t, f, env)
	requireIntact(t, f, foreign)
}

// plantingEC2 runs plant after the first TerminateInstances call, which
// comes after the cleanup has checked what it will delete.
type plantingEC2 struct {
	internalaws.EC2Client
	plant   func()
	planted *bool
}

func (c plantingEC2) TerminateInstances(ctx context.Context, in *ec2.TerminateInstancesInput,
	opts ...func(*ec2.Options)) (*ec2.TerminateInstancesOutput, error) {
	out, err := c.EC2Client.TerminateInstances(ctx, in, opts...)
	if !*c.planted {
		*c.planted = true
		c.plant()
	}
	return out, err
}

// TestDeleteVPCResourcesRefusesUnverifiedTarget: a resource that appears in
// the VPC after the cleanup checked it is not written to: the cleanup stops
// at it, before deleting the VPC.
// Mutation: log a refused revoke like a denied one -> the two "rule" rows
// stop only at the delete -> RED.
func TestDeleteVPCResourcesRefusesUnverifiedTarget(t *testing.T) {
	plantGroup := func(f *awsfake.Fake, e sweepEnv, ingress, egress []ec2types.IpPermission) {
		f.Store.SecurityGroups["sg-planted"] = &ec2types.SecurityGroup{
			GroupId: aws.String("sg-planted"), GroupName: aws.String("planted"), VpcId: aws.String(e.vpc),
			Tags:          withTag(sweepTags(mainEnvName, "1"), "GitHubRunId", "5151"),
			IpPermissions: ingress, IpPermissionsEgress: egress,
		}
	}
	tests := []struct {
		name   string
		target string
		plant  func(f *awsfake.Fake, e sweepEnv)
		want   func(e sweepEnv) string
	}{
		{
			name:   "security group",
			target: "sg-planted",
			plant: func(f *awsfake.Fake, e sweepEnv) {
				open := []ec2types.IpPermission{{IpProtocol: aws.String("-1"), IpRanges: []ec2types.IpRange{{CidrIp: aws.String("0.0.0.0/0")}}}}
				plantGroup(f, e, open, open)
			},
			want: func(e sweepEnv) string {
				return "failed to delete security groups: delete security group sg-planted: " +
					"security group sg-planted was not verified as part of vpc " + e.vpc
			},
		},
		{
			name:   "security group with an ingress rule that names a group",
			target: "sg-planted",
			plant:  func(f *awsfake.Fake, e sweepEnv) { plantGroup(f, e, namingRule(e.sg), nil) },
			want: func(e sweepEnv) string {
				return "failed to delete security groups: revoke ingress rules of security group sg-planted: " +
					"security group sg-planted was not verified as part of vpc " + e.vpc
			},
		},
		{
			name:   "security group with an egress rule that names a group",
			target: "sg-planted",
			plant:  func(f *awsfake.Fake, e sweepEnv) { plantGroup(f, e, nil, namingRule(e.sg)) },
			want: func(e sweepEnv) string {
				return "failed to delete security groups: revoke egress rules of security group sg-planted: " +
					"security group sg-planted was not verified as part of vpc " + e.vpc
			},
		},
		{
			name:   "network interface",
			target: "eni-planted",
			plant: func(f *awsfake.Fake, e sweepEnv) {
				f.Store.NetworkInterfaces["eni-planted"] = &ec2types.NetworkInterface{
					NetworkInterfaceId: aws.String("eni-planted"), VpcId: aws.String(e.vpc), SubnetId: aws.String(e.subnet),
					Status: ec2types.NetworkInterfaceStatusAvailable, OwnerId: aws.String(foreignAccount),
				}
			},
			want: func(e sweepEnv) string {
				return "failed to delete network interfaces: delete network interface eni-planted: " +
					`network interface eni-planted: owner account is "999999999999", not "123456789012"`
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			env, foreign := seedSweep(t, f, nil)
			planted := false
			c := newSweepCleaner(t, f, serveGitHub(t, finishedRun()), cleanup.WithEC2Client(plantingEC2{
				EC2Client: f.EC2, plant: func() { tc.plant(f, env) }, planted: &planted,
			}))
			from := len(f.Store.CallLog())

			err := c.DeleteVPCResources(t.Context(), env.vpc)

			require.EqualError(t, err, tc.want(env))
			writes := writesSince(f, from)
			require.NotEmpty(t, writes)
			assert.Equal(t, "TerminateInstances "+env.instance, writes[0])
			for _, w := range writes {
				assert.NotContains(t, w, tc.target)
			}
			assert.NotContains(t, writes, "DeleteVpc "+env.vpc)
			assert.Contains(t, f.Store.Vpcs, env.vpc)
			requireIntact(t, f, foreign)
		})
	}
}
