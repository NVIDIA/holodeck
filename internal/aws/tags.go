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

package aws

import (
	"os"
	"strings"
	"unicode"
)

// Tag is one service-neutral key/value tag. Each provider converts it to its
// SDK's tag type (ec2 types.Tag, eks map[string]string, iam types.Tag).
type Tag struct {
	Key   string
	Value string
}

// StandardTags returns the tags every Holodeck resource carries, in a fixed
// order: the product markers, the environment name, and the GitHub Actions
// context read from the environment (empty outside a workflow run).
// CommitSHA is cut to its first 8 characters. GitHubWorkflow is the path of
// the workflow file (workflowPath), as WorkflowTagValue writes it.
func StandardTags(envName string) []Tag {
	commitSHA := os.Getenv("GITHUB_SHA")
	if len(commitSHA) > 8 {
		commitSHA = commitSHA[:8]
	}

	return []Tag{
		{Key: "Product", Value: "Cloud Native"},
		{Key: "Name", Value: envName},
		{Key: "Project", Value: "holodeck"},
		{Key: "Environment", Value: "cicd"},
		{Key: "CommitSHA", Value: commitSHA},
		{Key: "Actor", Value: os.Getenv("GITHUB_ACTOR")},
		{Key: "Branch", Value: os.Getenv("GITHUB_REF_NAME")},
		{Key: "GitHubRepository", Value: os.Getenv("GITHUB_REPOSITORY")},
		{Key: "GitHubRunId", Value: os.Getenv("GITHUB_RUN_ID")},
		{Key: "GitHubRunNumber", Value: os.Getenv("GITHUB_RUN_NUMBER")},
		{Key: "GitHubJob", Value: os.Getenv("GITHUB_JOB")},
		{Key: "GitHubRunAttempt", Value: os.Getenv("GITHUB_RUN_ATTEMPT")},
		{Key: "GitHubWorkflow", Value: workflowPath(os.Getenv("GITHUB_WORKFLOW_REF"), os.Getenv("GITHUB_REPOSITORY"))},
	}
}

// maxTagValue is the length limit AWS sets on a tag value.
const maxTagValue = 256

// WorkflowTagValue returns the GitHubWorkflow tag value of the workflow
// file at path: path with every rune outside the tag value pattern that
// Elastic Load Balancing and IAM share, [\p{L}\p{Z}\p{N}_.:/=+\-@]*,
// replaced by '_'. Both refuse a whole create call over one such value,
// and a workflow file name may hold any of them. EC2 and EKS accept the
// value either way, so every resource carries the same one.
func WorkflowTagValue(path string) string {
	return tagValue(path)
}

// workflowPath returns the path of the workflow file that ref, a
// GITHUB_WORKFLOW_REF of the form <owner>/<repo>/<path>@<ref>, names in
// repository, such as ".github/workflows/ci.yaml": the path the GitHub API
// reports for a run of that workflow, through WorkflowTagValue. It returns
// "" when ref is in another repository, names no file under
// .github/workflows/, or gives a path longer than a tag value holds.
func workflowPath(ref, repository string) string {
	prefix := repository + "/"
	if repository == "" || len(ref) < len(prefix) || !strings.EqualFold(ref[:len(prefix)], prefix) {
		return ""
	}
	path, _, ok := strings.Cut(ref[len(prefix):], "@")
	const dir = ".github/workflows/"
	if !ok || len(path) <= len(dir) || !strings.HasPrefix(path, dir) || len(path) > maxTagValue {
		return ""
	}
	return WorkflowTagValue(path)
}

// IAMTagValue returns v with every rune outside IAM's tag value pattern,
// [\p{L}\p{Z}\p{N}_.:/=+\-@]*, replaced by '_'. IAM refuses a whole
// CreateRole over one such value, and the standard tags carry free text
// from the GitHub context: the GITHUB_ACTOR of a GitHub App is
// "<app>[bot]". EC2 and EKS tag values have no such pattern, so only role
// tags go through it, and a check of a role tag compares it with the
// expected value passed through IAMTagValue. A valid cluster name or region
// is unchanged.
func IAMTagValue(v string) string {
	return tagValue(v)
}

// tagValue returns v with every rune outside [\p{L}\p{Z}\p{N}_.:/=+\-@]*,
// the tag value pattern Elastic Load Balancing and IAM share, replaced by
// '_'.
func tagValue(v string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.Is(unicode.Z, r) || unicode.IsNumber(r) || strings.ContainsRune("_.:/=+-@", r) {
			return r
		}
		return '_'
	}, v)
}
