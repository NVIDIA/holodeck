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

package eks

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// readKubeconfig parses the kubeconfig at path into generic YAML values, so
// a comparison also catches keys that should not be there.
func readKubeconfig(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // path is the test's own temp file
	require.NoError(t, err)
	var kc map[string]any
	require.NoError(t, yaml.Unmarshal(data, &kc))
	return kc
}

// wantKubeconfig is the kubeconfig of cluster ci1-aaaa in us-west-2 at the
// fake's default endpoint and CA (base64 of "fake-ca"), with execEnv as the
// exec plugin's env; nil means no env key.
func wantKubeconfig(execEnv []any) map[string]any {
	exec := map[string]any{
		"apiVersion": "client.authentication.k8s.io/v1beta1",
		"command":    "aws",
		"args": []any{"eks", "get-token", "--output", "json",
			"--cluster-name", "ci1-aaaa", "--region", "us-west-2"},
	}
	if execEnv != nil {
		exec["env"] = execEnv
	}
	return map[string]any{
		"apiVersion":      "v1",
		"kind":            "Config",
		"current-context": "ci1-aaaa",
		"clusters": []any{map[string]any{
			"name": "ci1-aaaa",
			"cluster": map[string]any{
				"server":                     "https://ci1-aaaa.fake-eks.local",
				"certificate-authority-data": "ZmFrZS1jYQ==",
			},
		}},
		"contexts": []any{map[string]any{
			"name":    "ci1-aaaa",
			"context": map[string]any{"cluster": "ci1-aaaa", "user": "ci1-aaaa"},
		}},
		"users": []any{map[string]any{
			"name": "ci1-aaaa",
			"user": map[string]any{"exec": exec},
		}},
	}
}

// kubeconfigCache writes a cache whose status.eks records cluster ci1-aaaa
// in us-west-2 for an environment named "other" whose spec says us-east-1,
// and returns a provider for that environment over f.
func kubeconfigCache(t *testing.T, f *awsfake.Fake) *Provider {
	t.Helper()
	env := testutil.ValidEKSEnvironment()
	env.Name = "other"
	env.Spec.EKS.Region = "us-east-1"
	p, cache := newTestProvider(t, env, f)
	cached := env.DeepCopy()
	cached.Status.EKS = &v1alpha1.EKSStatus{ClusterName: "ci1-aaaa", Region: "us-west-2"}
	writeCache(t, cached, cache)
	return p
}

// TestWriteKubeconfig (RF 3): the kubeconfig names the cluster and region
// the cache's status.eks records, never the environment name, the spec
// region or AWS_REGION; it takes the endpoint and CA from one
// DescribeCluster, authenticates through `aws eks get-token`, passes
// AWS_PROFILE to it when set, and is written 0600 in a 0750 directory.
// Mutations: take the region from the spec or from AWS_REGION -> every row
// RED; name the cluster after the environment -> every row RED; drop the
// AWS_PROFILE pass-through -> the profile row RED; always write an env key ->
// the other rows RED; keep the mode of the file at the path (write over it
// without a chmod) -> the 0644 row RED.
func TestWriteKubeconfig(t *testing.T) {
	t.Setenv("AWS_REGION", "eu-west-1")
	cases := []struct {
		name        string
		profile     string
		preexisting bool
		wantEnv     []any
	}{
		{name: "without AWS_PROFILE the exec plugin has no env"},
		{
			name:    "AWS_PROFILE is passed to the exec plugin",
			profile: "sso-dev",
			wantEnv: []any{map[string]any{"name": "AWS_PROFILE", "value": "sso-dev"}},
		},
		{name: "a kubeconfig left at 0644 is rewritten at 0600", preexisting: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.profile != "" {
				t.Setenv("AWS_PROFILE", tc.profile)
			}
			f := awsfake.New()
			f.SeedEKSEnvironment("us-west-2", "ci1-aaaa")
			p := kubeconfigCache(t, f)

			dir := filepath.Join(t.TempDir(), "sub")
			path := filepath.Join(dir, "kubeconfig")
			if tc.preexisting {
				require.NoError(t, os.MkdirAll(dir, 0o750))
				require.NoError(t, os.WriteFile(path, []byte("stale"), 0o644)) //nolint:gosec // the fixture must start wider than 0600
				require.NoError(t, os.Chmod(path, 0o644))                      //nolint:gosec // WriteFile is subject to the umask
			}

			require.NoError(t, p.WriteKubeconfig(path))
			require.Equal(t, wantKubeconfig(tc.wantEnv), readKubeconfig(t, path))
			require.Equal(t, 1, f.Store.CallsTo("DescribeCluster"))
			info, err := os.Stat(path)
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
			info, err = os.Stat(dir)
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o750), info.Mode().Perm())
		})
	}
}

// TestWriteKubeconfigDoesNotFollowLinks: a symbolic link at the path is
// replaced by the kubeconfig, 0600, and the file it pointed to, in another
// checkout, keeps its bytes and its 0644 mode; a path whose directory is a
// symbolic link to another checkout is refused and nothing there changes.
// Mutations: write with os.WriteFile and Chmod -> the first row rewrites
// the other checkout's file and makes it 0600 -> RED; follow the directory
// link -> the second row writes the other checkout -> RED.
func TestWriteKubeconfigDoesNotFollowLinks(t *testing.T) {
	const other = "other checkout's kubeconfig\n"
	cases := []struct {
		name string
		// path returns the kubeconfig path, given base and the other
		// checkout's directory, after putting links in place.
		path    func(t *testing.T, base, otherDir string) string
		wantErr func(base string) string
	}{
		{
			name: "a symbolic link to another checkout's kubeconfig",
			path: func(t *testing.T, base, otherDir string) string {
				path := filepath.Join(base, "kubeconfig")
				require.NoError(t, os.Symlink(filepath.Join(otherDir, "kubeconfig"), path))
				return path
			},
		},
		{
			name: "a directory that is a link to another checkout",
			path: func(t *testing.T, base, otherDir string) string {
				linked := filepath.Join(base, "linked")
				require.NoError(t, os.Symlink(otherDir, linked))
				return filepath.Join(linked, "kubeconfig")
			},
			wantErr: func(base string) string {
				return "write kubeconfig for cluster ci1-aaaa: write file: " + filepath.Join(base, "linked") +
					" is a symbolic link"
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			f.SeedEKSEnvironment("us-west-2", "ci1-aaaa")
			p := kubeconfigCache(t, f)
			base := t.TempDir()
			otherDir := filepath.Join(base, "other")
			require.NoError(t, os.Mkdir(otherDir, 0o750))
			otherFile := filepath.Join(otherDir, "kubeconfig")
			require.NoError(t, os.WriteFile(otherFile, []byte(other), 0o600))
			require.NoError(t, os.Chmod(otherFile, 0o644)) //nolint:gosec // G302: another checkout's file
			path := tc.path(t, base, otherDir)

			err := p.WriteKubeconfig(path)

			data, readErr := os.ReadFile(otherFile) //nolint:gosec // G304: a path under t.TempDir()
			require.NoError(t, readErr)
			require.Equal(t, other, string(data))
			info, statErr := os.Stat(otherFile)
			require.NoError(t, statErr)
			require.Equal(t, os.FileMode(0o644), info.Mode().Perm())
			entries, readErr := os.ReadDir(otherDir)
			require.NoError(t, readErr)
			require.Len(t, entries, 1, "files in the other checkout")
			if tc.wantErr != nil {
				require.EqualError(t, err, tc.wantErr(base))
				return
			}
			require.NoError(t, err)
			info, err = os.Lstat(path)
			require.NoError(t, err)
			require.True(t, info.Mode().IsRegular(), "%s is %v, not a regular file", path, info.Mode())
			require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
			require.Equal(t, wantKubeconfig(nil), readKubeconfig(t, path))
		})
	}
}

// TestWriteKubeconfigErrors: without a cache that records the cluster and
// its region the write refuses before any AWS call, a DescribeCluster
// failure is returned wrapped, and no file is written either way.
// Mutations: fall back to the spec when status.eks lacks the cluster or the
// region -> those rows RED; ignore the DescribeCluster error -> the describe
// row RED.
func TestWriteKubeconfigErrors(t *testing.T) {
	cases := []struct {
		name string
		// status is the status.eks the cache records; no cache file when
		// noCache is set.
		status  *v1alpha1.EKSStatus
		noCache bool
		seed    func(f *awsfake.Fake)
		wantErr func(cache string) string
		// calls is how many AWS calls the fake sees.
		calls int
	}{
		{
			name:    "no cache file",
			noCache: true,
			wantErr: func(cache string) string {
				return "write kubeconfig: read env cache: open " + cache + ": no such file or directory"
			},
		},
		{
			name: "no status.eks",
			wantErr: func(cache string) string {
				return "write kubeconfig: " + cache + " records no status.eks.clusterName or status.eks.region"
			},
		},
		{
			name:   "status.eks without a region",
			status: &v1alpha1.EKSStatus{ClusterName: "ci1-aaaa"},
			wantErr: func(cache string) string {
				return "write kubeconfig: " + cache + " records no status.eks.clusterName or status.eks.region"
			},
		},
		{
			name:   "status.eks without a cluster name",
			status: &v1alpha1.EKSStatus{Region: "us-west-2"},
			wantErr: func(cache string) string {
				return "write kubeconfig: " + cache + " records no status.eks.clusterName or status.eks.region"
			},
		},
		{
			name:   "DescribeCluster fails",
			status: &v1alpha1.EKSStatus{ClusterName: "ci1-aaaa", Region: "us-west-2"},
			seed: func(f *awsfake.Fake) {
				f.SeedEKSEnvironment("us-west-2", "ci1-aaaa")
				f.Store.FailNext("DescribeCluster", errors.New("injected"))
			},
			wantErr: func(string) string {
				return "write kubeconfig for cluster ci1-aaaa: describe cluster ci1-aaaa: injected"
			},
			calls: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			if tc.seed != nil {
				tc.seed(f)
			}
			p, cache := newTestProvider(t, testutil.ValidEKSEnvironment(), f)
			if !tc.noCache {
				cached := testutil.ValidEKSEnvironment()
				cached.Status.EKS = tc.status
				writeCache(t, cached, cache)
			}
			path := filepath.Join(t.TempDir(), "kubeconfig")

			require.EqualError(t, p.WriteKubeconfig(path), tc.wantErr(cache))
			require.Equal(t, tc.calls, f.Store.CallCount())
			_, err := os.Stat(path)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

// TestWriteKubeconfigLoadsConfigInStatusRegion (RF 3): with no client
// injected, WriteKubeconfig loads its AWS config, and so sends its
// DescribeCluster, in status.eks.region, not the spec region and not
// AWS_REGION; a config that does not load fails the write, naming that
// region, and no file is written. The missing profile makes the load fail
// before any AWS call.
// Mutation: delete `p.region = st.Region` in WriteKubeconfig (the config
// loads in the spec region us-east-1) -> RED.
func TestWriteKubeconfigLoadsConfigInStatusRegion(t *testing.T) {
	t.Setenv("AWS_REGION", "eu-west-1")
	t.Setenv("AWS_PROFILE", "holodeck-missing-profile")
	env := testutil.ValidEKSEnvironment()
	env.Spec.EKS.Region = "us-east-1"
	cached := testutil.ValidEKSEnvironment()
	cached.Status.EKS = &v1alpha1.EKSStatus{ClusterName: "ci1-aaaa", Region: "us-west-2"}
	cache := filepath.Join(t.TempDir(), "cache.yaml")
	writeCache(t, cached, cache)
	path := filepath.Join(t.TempDir(), "kubeconfig")

	p, err := New(testLogger(), *env, cache)
	require.NoError(t, err)
	require.EqualError(t, p.WriteKubeconfig(path), "write kubeconfig for cluster ci1-aaaa: "+
		"load aws config for region us-west-2: failed to get shared config profile, holodeck-missing-profile")
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
}

// TestCreateWritesKubeconfig: with WithKubeconfigPath, Create writes the
// kubeconfig of the cluster it made, then marks the cache Available.
// Mutation: skip the kubeconfig step -> RED.
func TestCreateWritesKubeconfig(t *testing.T) {
	f := awsfake.New()
	path := filepath.Join(t.TempDir(), "kc")
	p, cache := newTestProvider(t, testutil.ValidEKSEnvironment(), f, WithKubeconfigPath(path))

	require.NoError(t, p.Create())
	var kc struct {
		CurrentContext string `json:"current-context"`
		Clusters       []struct {
			Name    string `json:"name"`
			Cluster struct {
				Server string `json:"server"`
			} `json:"cluster"`
		} `json:"clusters"`
	}
	data, err := os.ReadFile(path) //nolint:gosec // path is the test's own temp file
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(data, &kc))
	require.Equal(t, "test-eks", kc.CurrentContext)
	require.Len(t, kc.Clusters, 1)
	require.Equal(t, "test-eks", kc.Clusters[0].Name)
	require.Equal(t, "https://test-eks.fake-eks.local", kc.Clusters[0].Cluster.Server)
	require.Equal(t, availableStates, conditionStates(readCache(t, cache).Status.Conditions))
}

// TestCreateKubeconfigFailureRollsBack: a kubeconfig that cannot be written
// fails the create, which rolls back. Mutation: ignore the write error -> RED.
func TestCreateKubeconfigFailureRollsBack(t *testing.T) {
	f := awsfake.New()
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))
	p, cache := newTestProvider(t, testutil.ValidEKSEnvironment(), f,
		WithKubeconfigPath(filepath.Join(blocker, "kc")))

	require.EqualError(t, p.Create(), "create eks environment test-eks: write kubeconfig for cluster test-eks: "+
		"create kubeconfig directory: mkdir "+blocker+": not a directory")
	require.True(t, f.Store.Empty(), "left after the rollback: %v", f.Store.ResourceCounts())
	require.Equal(t, terminatedStates, conditionStates(readCache(t, cache).Status.Conditions))
}
