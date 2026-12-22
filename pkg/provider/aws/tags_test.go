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
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
)

// TestNewConvertsStandardTags pins the conversion of internalaws.StandardTags
// into the EC2 tags New stores on the provider. The periodic cleanup selects
// resources on these tags (Project=holodeck), so a wrong key or value leaks
// resources. Mutations that turn it RED: `Value: aws.String(t.Key)` in the
// conversion loop, or `Tags: nil` in the Provider literal.
func TestNewConvertsStandardTags(t *testing.T) {
	t.Setenv("GITHUB_SHA", "0123456789abcdef")
	t.Setenv("GITHUB_ACTOR", "a")
	t.Setenv("GITHUB_REF_NAME", "b")
	t.Setenv("GITHUB_REPOSITORY", "o/r")
	t.Setenv("GITHUB_RUN_ID", "11")
	t.Setenv("GITHUB_RUN_NUMBER", "12")
	t.Setenv("GITHUB_JOB", "j")
	t.Setenv("GITHUB_RUN_ATTEMPT", "2")
	t.Setenv("GITHUB_WORKFLOW_REF", "o/r/.github/workflows/e2e.yaml@refs/heads/main")

	f := awsfake.New()
	env := v1alpha1.Environment{}
	env.Name = "env1"
	env.Spec.Provider = v1alpha1.ProviderAWS
	env.Spec.Region = "us-west-2"

	p, err := New(mockLogger(), env, filepath.Join(t.TempDir(), "cache.yaml"),
		WithEC2Client(f.EC2), WithSSMClient(f.SSM), WithELBv2Client(f.ELBv2), WithSleep(noopSleep))
	require.NoError(t, err)

	tag := func(k, v string) types.Tag { return types.Tag{Key: aws.String(k), Value: aws.String(v)} }
	require.Equal(t, []types.Tag{
		tag("Product", "Cloud Native"),
		tag("Name", "env1"),
		tag("Project", "holodeck"),
		tag("Environment", "cicd"),
		tag("CommitSHA", "01234567"),
		tag("Actor", "a"),
		tag("Branch", "b"),
		tag("GitHubRepository", "o/r"),
		tag("GitHubRunId", "11"),
		tag("GitHubRunNumber", "12"),
		tag("GitHubJob", "j"),
		tag("GitHubRunAttempt", "2"),
		tag("GitHubWorkflow", ".github/workflows/e2e.yaml"),
	}, p.Tags)
}
