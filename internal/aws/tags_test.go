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

package aws_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	internalaws "github.com/NVIDIA/holodeck/internal/aws"
)

// TestStandardTags pins the tag set every Holodeck resource carries, in
// order. Mutation: drop the 8-char SHA cut -> the "long SHA" row is RED.
// Mutation: drop the length check before the cut -> the "short SHA" row
// panics.
func TestStandardTags(t *testing.T) {
	tests := []struct {
		name    string
		sha     string
		wantSHA string
	}{
		{name: "long SHA is cut to 8 characters", sha: "0123456789abcdef", wantSHA: "01234567"},
		{name: "short SHA is kept whole", sha: "0123", wantSHA: "0123"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GITHUB_SHA", tc.sha)
			t.Setenv("GITHUB_ACTOR", "a")
			t.Setenv("GITHUB_REF_NAME", "b")
			t.Setenv("GITHUB_REPOSITORY", "o/r")
			t.Setenv("GITHUB_RUN_ID", "11")
			t.Setenv("GITHUB_RUN_NUMBER", "12")
			t.Setenv("GITHUB_JOB", "j")
			t.Setenv("GITHUB_RUN_ATTEMPT", "2")
			t.Setenv("GITHUB_WORKFLOW_REF", "o/r/.github/workflows/e2e.yaml@refs/heads/main")

			require.Equal(t, []internalaws.Tag{
				{Key: "Product", Value: "Cloud Native"},
				{Key: "Name", Value: "env1"},
				{Key: "Project", Value: "holodeck"},
				{Key: "Environment", Value: "cicd"},
				{Key: "CommitSHA", Value: tc.wantSHA},
				{Key: "Actor", Value: "a"},
				{Key: "Branch", Value: "b"},
				{Key: "GitHubRepository", Value: "o/r"},
				{Key: "GitHubRunId", Value: "11"},
				{Key: "GitHubRunNumber", Value: "12"},
				{Key: "GitHubJob", Value: "j"},
				{Key: "GitHubRunAttempt", Value: "2"},
				{Key: "GitHubWorkflow", Value: ".github/workflows/e2e.yaml"},
			}, internalaws.StandardTags("env1"))
		})
	}
}

// TestStandardTagsWorkflow: the GitHubWorkflow tag holds the path of the
// workflow file that GITHUB_WORKFLOW_REF names in GITHUB_REPOSITORY, the
// value the GitHub API reports as a run's path, so a cleanup can check that
// a run it is shown is the run of the workflow that made the resource. A
// reference it cannot read, one in another repository, or a path longer
// than the 256 characters a tag value holds gives an empty value: a check
// against it then fails instead of matching another workflow. Every value
// matches the tag value pattern that Elastic Load Balancing and IAM share,
// [\p{L}\p{Z}\p{N}_.:/=+\-@]* (their API references, type Tag): a rune
// outside it becomes '_', so a workflow file named with one does not fail
// the CreateLoadBalancer or CreateRole that carries the tag.
// Mutations: keep the "@<ref>" suffix -> the "branch" row is RED; drop the
// repository check -> the "another repository" row is RED; drop the length
// check -> the "too long" row is RED; keep the refused runes -> the
// "characters" row is RED.
func TestStandardTagsWorkflow(t *testing.T) {
	tagValue := regexp.MustCompile(`^[\p{L}\p{Z}\p{N}_.:/=+\-@]*$`)
	long := "o/r/.github/workflows/" + strings.Repeat("w", 240) + ".yaml@refs/heads/main"
	tests := []struct {
		name string
		ref  string
		want string
	}{
		{name: "branch", ref: "o/r/.github/workflows/e2e.yaml@refs/heads/main", want: ".github/workflows/e2e.yaml"},
		{name: "pull request", ref: "o/r/.github/workflows/ci.yml@refs/pull/12/merge", want: ".github/workflows/ci.yml"},
		{name: "repository in another case", ref: "O/R/.github/workflows/ci.yml@refs/heads/main", want: ".github/workflows/ci.yml"},
		{name: "unset", ref: "", want: ""},
		{name: "another repository", ref: "x/y/.github/workflows/ci.yml@refs/heads/main", want: ""},
		{name: "no ref", ref: "o/r/.github/workflows/ci.yml", want: ""},
		{name: "not a workflow file", ref: "o/r/ci.yml@refs/heads/main", want: ""},
		{name: "no file name", ref: "o/r/.github/workflows/@refs/heads/main", want: ""},
		{name: "too long", ref: long, want: ""},
		{
			name: "characters ELB and IAM refuse",
			ref:  "o/r/.github/workflows/e2e (gpu)~1!#.yaml@refs/heads/main",
			want: ".github/workflows/e2e _gpu__1__.yaml",
		},
		{name: "letters of any script", ref: "o/r/.github/workflows/prüfung.yaml@refs/heads/main", want: ".github/workflows/prüfung.yaml"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GITHUB_REPOSITORY", "o/r")
			t.Setenv("GITHUB_WORKFLOW_REF", tc.ref)

			tags := internalaws.StandardTags("env1")

			last := tags[len(tags)-1]
			require.Equal(t, internalaws.Tag{Key: "GitHubWorkflow", Value: tc.want}, last)
			require.Regexp(t, tagValue, last.Value)
		})
	}
}

// TestIAMTagValue: IAM accepts tag values matching
// [\p{L}\p{Z}\p{N}_.:/=+\-@]*; every other rune becomes '_', and a value
// that already matches is unchanged.
// Mutation: keep the brackets -> the first two rows RED.
func TestIAMTagValue(t *testing.T) {
	tests := []struct{ in, want string }{
		{in: "gpu-test[a100]", want: "gpu-test_a100_"},
		{in: "dependabot[bot]", want: "dependabot_bot_"},
		{in: "a,b;c*d", want: "a_b_c_d"},
		{in: "ci1-01234567-abcdefgh", want: "ci1-01234567-abcdefgh"},
		{in: "us-west-2", want: "us-west-2"},
		{in: "Ünïcode 9_.:/=+-@", want: "Ünïcode 9_.:/=+-@"},
		{in: "", want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			require.Equal(t, tc.want, internalaws.IAMTagValue(tc.in))
		})
	}
}
