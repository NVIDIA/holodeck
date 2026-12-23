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

// containerdCommitTransport answers every request with a GitHub commit
// response naming sha, and records the URLs it was asked for.
type containerdCommitTransport struct {
	sha  string
	urls []string
}

func (c *containerdCommitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.urls = append(c.urls, req.URL.String())
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"sha":"` + c.sha + `"}`)),
		Request:    req,
	}, nil
}

// TestContainerdDependency_RendersResolvedFullCommit checks that the
// containerd step passes both the short and the full SHA the git ref
// resolves to into the git template. The GitHub resolver uses
// http.DefaultTransport, which the test replaces for its duration.
func TestContainerdDependency_RendersResolvedFullCommit(t *testing.T) {
	const fullSHA = "1c4457e00facac03ce1d75f7b6777a7a851e5c41"
	rt := &containerdCommitTransport{sha: fullSHA}
	orig := http.DefaultTransport
	http.DefaultTransport = rt
	t.Cleanup(func() { http.DefaultTransport = orig })

	env := v1alpha1.Environment{
		Spec: v1alpha1.EnvironmentSpec{
			ContainerRuntime: v1alpha1.ContainerRuntime{
				Install: true,
				Name:    v1alpha1.ContainerRuntimeContainerd,
				Source:  v1alpha1.RuntimeSourceGit,
				Git:     &v1alpha1.RuntimeGitSpec{Ref: "refs/tags/v2.2.0"},
			},
		},
	}
	deps := provisioner.NewDependencies(&env).Resolve()
	require.Len(t, deps, 1)
	var buf bytes.Buffer
	require.NoError(t, deps[0](&buf, env))

	assert.Equal(t, []string{"https://api.github.com/repos/containerd/containerd/commits/v2.2.0"}, rt.urls)
	assert.Contains(t, buf.String(), "\nGIT_COMMIT=\"1c4457e0\"\n")
	assert.Contains(t, buf.String(), "\nGIT_COMMIT_SHA=\""+fullSHA+"\"\n")
}
