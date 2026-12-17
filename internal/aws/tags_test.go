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
			}, internalaws.StandardTags("env1"))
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
