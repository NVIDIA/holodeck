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

package cleanup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	internalaws "github.com/NVIDIA/holodeck/internal/aws"
)

const (
	// maxRunJobs is the most jobs a run attempt may report: GitHub Actions
	// allows 256 jobs in a matrix, so a larger total_count is not trusted.
	maxRunJobs = 1000
	// jobsPerPage is the page size asked of the jobs endpoint, its maximum.
	jobsPerPage = 100
	// maxGitHubBody bounds the size of one GitHub API response.
	maxGitHubBody = 4 << 20
	// maxGitHubErrorBody bounds what is read of a GitHub API answer with a
	// status other than 200.
	maxGitHubErrorBody = 64 << 10
	// githubTimeout bounds one GitHub API request.
	githubTimeout = 10 * time.Second
)

// The tags that name the GitHub Actions run that made an environment.
const (
	tagRepository = "GitHubRepository"
	tagRunID      = "GitHubRunId"
	tagRunAttempt = "GitHubRunAttempt"
	tagRunNumber  = "GitHubRunNumber"
	tagWorkflow   = "GitHubWorkflow"
)

// RunProofError is the refusal of CleanupVPC to delete a VPC because the
// GitHub Actions run that made it is not proven finished.
type RunProofError struct {
	VpcID  string
	Reason string
}

func (e *RunProofError) Error() string {
	return fmt.Sprintf("vpc %s was not deleted: no proof that its GitHub Actions run finished: %s", e.VpcID, e.Reason)
}

// runTags is what the tags of an environment say about the run that made
// it.
type runTags struct {
	repository string
	runID      int64
	attempt    int64
	number     int64
	workflow   string
}

// readRunTags reads the run tags from tags. Each must be set and well
// formed.
func readRunTags(tags map[string]string) (runTags, error) {
	var r runTags
	var err error
	if r.repository, err = requiredTag(tags, tagRepository); err != nil {
		return r, err
	}
	if !repoPattern.MatchString(r.repository) || dotSegment(r.repository) {
		return r, fmt.Errorf("tag %s is %q, not owner/name", tagRepository, r.repository)
	}
	for _, n := range []struct {
		key string
		to  *int64
	}{{tagRunID, &r.runID}, {tagRunAttempt, &r.attempt}, {tagRunNumber, &r.number}} {
		v, err := requiredTag(tags, n.key)
		if err != nil {
			return r, err
		}
		i, err := strconv.ParseInt(v, 10, 64)
		if err != nil || i < 1 || !runIDPattern.MatchString(v) {
			return r, fmt.Errorf("tag %s is %q, not a number", n.key, v)
		}
		*n.to = i
	}
	if r.workflow, err = requiredTag(tags, tagWorkflow); err != nil {
		return r, err
	}
	if !strings.HasPrefix(r.workflow, ".github/workflows/") || len(r.workflow) == len(".github/workflows/") {
		return r, fmt.Errorf("tag %s is %q, not a workflow file", tagWorkflow, r.workflow)
	}
	return r, nil
}

func requiredTag(tags map[string]string, key string) (string, error) {
	v := tags[key]
	if v == "" {
		return "", fmt.Errorf("tag %s is not set", key)
	}
	return v, nil
}

// dotSegment reports whether owner or name of repository is "." or "..".
func dotSegment(repository string) bool {
	owner, name, _ := strings.Cut(repository, "/")
	return owner == "." || owner == ".." || name == "." || name == ".."
}

// githubRun is the part of a workflow run the proof reads.
type githubRun struct {
	ID         int64  `json:"id"`
	RunNumber  int64  `json:"run_number"`
	RunAttempt int64  `json:"run_attempt"`
	Status     string `json:"status"`
	Path       string `json:"path"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

// githubJobs is one page of the jobs of a run attempt.
type githubJobs struct {
	TotalCount int64 `json:"total_count"`
	Jobs       []struct {
		ID         int64  `json:"id"`
		RunID      int64  `json:"run_id"`
		RunAttempt int64  `json:"run_attempt"`
		Status     string `json:"status"`
	} `json:"jobs"`
}

// proveRunFinished returns nil only when the GitHub API shows that the run
// tags name finished: the run is in the tagged repository, of the tagged
// workflow (its path as internalaws.WorkflowTagValue writes it) and number,
// completed, at the tagged attempt or a later one, and every job of the
// tagged attempt and of the latest attempt is completed, each listed once,
// on pages that add up to total_count. Any other answer, including an
// error, a redirect or an unexpected body, is an error that says why. A 403
// or 404 for the run that is not a rate limit names the permission the
// token needs, and a 404 also a deleted run. The commit is
// not compared: a pull_request run reports the head of the pull request,
// not the merge commit the CommitSHA tag holds, and the run ID, read under
// the tagged repository, already names one run.
func (c *Cleaner) proveRunFinished(ctx context.Context, tags map[string]string) error {
	r, err := readRunTags(tags)
	if err != nil {
		return err
	}
	if c.githubToken == "" {
		return errors.New("no GitHub token")
	}
	base, err := githubBase(c.githubAPI)
	if err != nil {
		return err
	}
	runPath := fmt.Sprintf("/repos/%s/actions/runs/%d", r.repository, r.runID)
	var run githubRun
	if err := c.getGitHub(ctx, base, runPath, &run); err != nil {
		var status *httpStatusError
		if errors.As(err, &status) && !status.rateLimited() {
			switch status.code {
			case http.StatusForbidden:
				return fmt.Errorf("%w: the GitHub token needs actions: read on %s", err, r.repository)
			case http.StatusNotFound:
				return fmt.Errorf("%w: the run was deleted, or the GitHub token needs actions: read on %s",
					err, r.repository)
			}
		}
		return err
	}
	switch {
	case run.ID != r.runID:
		return fmt.Errorf("run %d reports id %d", r.runID, run.ID)
	case !strings.EqualFold(run.Repository.FullName, r.repository):
		return fmt.Errorf("run %d is of repository %q, not %q", r.runID, run.Repository.FullName, r.repository)
	case internalaws.WorkflowTagValue(run.Path) != r.workflow:
		return fmt.Errorf("run %d is of workflow %q, not %q", r.runID, run.Path, r.workflow)
	case run.RunNumber != r.number:
		return fmt.Errorf("run %d has number %d, not %d", r.runID, run.RunNumber, r.number)
	case run.RunAttempt < r.attempt:
		return fmt.Errorf("run %d reports attempt %d, older than attempt %d", r.runID, run.RunAttempt, r.attempt)
	case run.Status != "completed":
		return fmt.Errorf("run %d is %q", r.runID, run.Status)
	}
	attempts := []int64{r.attempt}
	if run.RunAttempt != r.attempt {
		attempts = append(attempts, run.RunAttempt)
	}
	for _, attempt := range attempts {
		if err := c.proveAttemptFinished(ctx, base, runPath, r.runID, attempt); err != nil {
			return err
		}
	}
	return nil
}

// proveAttemptFinished reads every page of the jobs of attempt of run and
// returns nil only when each job is listed once, belongs to that run and
// attempt, and is completed, and the pages list total_count jobs.
func (c *Cleaner) proveAttemptFinished(ctx context.Context, base, runPath string, run, attempt int64) error {
	fail := func(format string, a ...any) error {
		return fmt.Errorf("attempt %d of run %d: %s", attempt, run, fmt.Sprintf(format, a...))
	}
	seen := map[int64]bool{}
	total := int64(-1)
	for page := 1; ; page++ {
		var jobs githubJobs
		path := fmt.Sprintf("%s/attempts/%d/jobs?per_page=%d&page=%d", runPath, attempt, jobsPerPage, page)
		if err := c.getGitHub(ctx, base, path, &jobs); err != nil {
			return err
		}
		switch {
		case total == -1:
			total = jobs.TotalCount
		case jobs.TotalCount != total:
			return fail("total_count changed from %d to %d", total, jobs.TotalCount)
		}
		if total > maxRunJobs {
			return fail("total_count %d is over %d", total, maxRunJobs)
		}
		if total <= 0 {
			return fail("no jobs")
		}
		for _, job := range jobs.Jobs {
			if seen[job.ID] {
				return fail("job %d is listed twice", job.ID)
			}
			seen[job.ID] = true
			if job.RunID != run || job.RunAttempt != attempt {
				return fail("job %d belongs to run %d attempt %d", job.ID, job.RunID, job.RunAttempt)
			}
			if job.Status != "completed" {
				return fail("job %d is %q", job.ID, job.Status)
			}
		}
		listed := int64(len(seen))
		switch {
		case listed > total:
			return fail("%d jobs listed, total_count is %d", listed, total)
		case listed == total:
			return nil
		case len(jobs.Jobs) == 0:
			return fail("%d of %d jobs listed", listed, total)
		}
	}
}

// githubBase returns raw, the base URL of the GitHub API, without trailing
// slashes, or an error unless it is https://<host>[/<path>] with no user,
// query or fragment: the token goes to that host only.
func githubBase(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("GitHub API URL is not a URL")
	}
	if u.Scheme != "https" || u.Host == "" || u.Opaque != "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", fmt.Errorf("GitHub API URL %q is not https://<host>[/<path>]", u.Redacted())
	}
	return strings.TrimRight(raw, "/"), nil
}

// httpStatusError is a GitHub API answer with a status other than 200, with
// the rate limit headers it came with.
type httpStatusError struct {
	path string
	code int
	// remaining is X-RateLimit-Remaining, and retryAfter Retry-After.
	remaining, retryAfter string
	// limitBody reports whether the body names a rate limit.
	limitBody bool
}

// rateLimited reports whether the answer is GitHub's for a spent primary or
// secondary rate limit: a 429, or a 403 with no requests remaining, with a
// time to retry after, or with a body that names a rate limit. GitHub may
// answer a secondary rate limit with neither header.
func (e *httpStatusError) rateLimited() bool {
	switch e.code {
	case http.StatusTooManyRequests:
		return true
	case http.StatusForbidden:
		return e.remaining == "0" || e.retryAfter != "" || e.limitBody
	}
	return false
}

// namesRateLimit reports whether body, a GitHub API error of at most
// maxGitHubErrorBody bytes, names a rate limit: its message says "rate
// limit", or its documentation_url points at secondary rate limits. It
// reads at most one byte past that bound; a longer body names nothing.
func namesRateLimit(body io.Reader) bool {
	b, err := io.ReadAll(io.LimitReader(body, maxGitHubErrorBody+1))
	if err != nil || len(b) > maxGitHubErrorBody {
		return false
	}
	var answer struct {
		Message          string `json:"message"`
		DocumentationURL string `json:"documentation_url"`
	}
	if err := json.Unmarshal(b, &answer); err != nil {
		return false
	}
	return strings.Contains(answer.Message, "rate limit") ||
		strings.Contains(answer.DocumentationURL, "secondary-rate-limits")
}

func (e *httpStatusError) Error() string {
	if e.rateLimited() {
		return fmt.Sprintf("GET %s: HTTP %d: GitHub API rate limit exceeded", e.path, e.code)
	}
	return fmt.Sprintf("GET %s: HTTP %d", e.path, e.code)
}

// getGitHub GETs path from the GitHub API at base and decodes its JSON body
// into v. It does not follow redirects. Anything but a 200 with one JSON
// value of at most maxGitHubBody bytes is an error that names path; for
// another status, an *httpStatusError that reads at most
// maxGitHubErrorBody+1 bytes of the body.
func (c *Cleaner) getGitHub(ctx context.Context, base, path string, v any) error {
	fail := func(format string, a ...any) error {
		return fmt.Errorf("GET %s: %s", path, fmt.Sprintf(format, a...))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return fail("%v", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.githubToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "holodeck-cleanup/1.0")
	client := &http.Client{
		Timeout:   githubTimeout,
		Transport: c.githubTransport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req) //nolint:gosec // G704: path is built from tags readRunTags validated
	if err != nil {
		return fail("%v", err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			c.log.Warning("Failed to close response body: %v", err)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return &httpStatusError{
			path:       path,
			code:       resp.StatusCode,
			remaining:  strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining")),
			retryAfter: strings.TrimSpace(resp.Header.Get("Retry-After")),
			limitBody:  namesRateLimit(resp.Body),
		}
	}
	ct := resp.Header.Get("Content-Type")
	if mt, _, err := mime.ParseMediaType(ct); err != nil || mt != "application/json" {
		return fail("content type %q, not JSON", ct)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxGitHubBody+1))
	if err != nil {
		return fail("%v", err)
	}
	if len(body) > maxGitHubBody {
		return fail("response over %d bytes", maxGitHubBody)
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(v); err != nil {
		return fail("malformed response")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fail("malformed response")
	}
	return nil
}
