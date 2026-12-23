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

package provisioner_test

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/pkg/provisioner"
)

// ctkCommitTransport answers every request with a GitHub commit response
// naming sha, and records the URLs it was asked for.
type ctkCommitTransport struct {
	sha  string
	urls []string
}

func (c *ctkCommitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.urls = append(c.urls, req.URL.String())
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"sha":"` + c.sha + `"}`)),
		Request:    req,
	}, nil
}

// TestContainerToolkitDependency_RendersResolvedFullCommit checks that the
// toolkit step passes both the short and the full SHA the git ref resolves
// to into the git template. The GitHub resolver uses http.DefaultTransport,
// which the test replaces for its duration.
func TestContainerToolkitDependency_RendersResolvedFullCommit(t *testing.T) {
	const fullSHA = "13bccdda73173237d5cd72a99f4fab5063401663"
	rt := &ctkCommitTransport{sha: fullSHA}
	orig := http.DefaultTransport
	http.DefaultTransport = rt
	t.Cleanup(func() { http.DefaultTransport = orig })

	env := v1alpha1.Environment{
		Spec: v1alpha1.EnvironmentSpec{
			NVIDIAContainerToolkit: v1alpha1.NVIDIAContainerToolkit{
				Install: true,
				Source:  v1alpha1.CTKSourceGit,
				Git: &v1alpha1.CTKGitSpec{
					Ref:         "refs/tags/v1.17.5",
					ImageDigest: "sha256:221214735ff4e28551b1f7041af66d0b699d9fc9bf5ef7cef7479b14256229ee",
				},
			},
		},
	}
	deps := provisioner.NewDependencies(&env).Resolve()
	require.Len(t, deps, 1)
	var buf bytes.Buffer
	require.NoError(t, deps[0](&buf, env))

	assert.Equal(t, []string{"https://api.github.com/repos/NVIDIA/nvidia-container-toolkit/commits/v1.17.5"}, rt.urls)
	assert.Contains(t, buf.String(), "\nGIT_COMMIT=\"13bccdda\"\n")
	assert.Contains(t, buf.String(), "\nGIT_COMMIT_SHA=\""+fullSHA+"\"\n")
}
