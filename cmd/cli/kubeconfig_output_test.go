//go:build unix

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

package main

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	"github.com/NVIDIA/holodeck/pkg/sshutil/sshtest"
)

// sshKubeconfig is the kubeconfig the ssh environment's host prints for any
// command.
const sshKubeconfig = `apiVersion: v1
clusters:
- cluster:
    server: https://10.0.0.1:6443
  name: kubernetes
kind: Config
`

// sshEnvID is the instance ID of the ssh environment in the cache.
const sshEnvID = "5e6f7a8b"

// TestGetKubeconfigOutput: holodeck get kubeconfig downloads the kubeconfig
// of an ssh environment that installs Kubernetes to ~/.kube/config-<id>, or
// to the -o path, as a new regular file, mode 0600, owned by the user. A
// file at -o that was left readable ends 0600, and a symbolic link at -o is
// replaced while the file it pointed to, in another checkout, is unchanged.
// A ~/.kube, or a directory of -o, that is a symbolic link is followed, and
// the link stays.
// Mutations: open the output with O_TRUNC -> the 0644 row keeps 0644 and
// the link row writes the other checkout -> RED; refuse a linked directory
// -> the linked ~/.kube and linked directory rows RED.
func TestGetKubeconfigOutput(t *testing.T) {
	const other = "other checkout's kubeconfig\n"
	tests := []struct {
		name string
		// out is the -o path under dir; empty means no -o.
		out    func(dir string) string
		before func(t *testing.T, dir, home string)
		// want is the path the kubeconfig must be written to under dir and
		// home.
		want func(dir, home string) string
		// link, when set, is a symbolic link under dir and home that must
		// still be one afterwards.
		link func(dir, home string) string
	}{
		{
			name: "the default path",
			out:  func(string) string { return "" },
			want: func(_, home string) string { return filepath.Join(home, ".kube", "config-"+sshEnvID) },
		},
		{
			name: "-o names a file left at 0644",
			out:  func(dir string) string { return filepath.Join(dir, "ws", "kubeconfig") },
			before: func(t *testing.T, dir, _ string) {
				path := filepath.Join(dir, "ws", "kubeconfig")
				require.NoError(t, os.WriteFile(path, []byte("stale"), 0o600))
				require.NoError(t, os.Chmod(path, 0o644)) //nolint:gosec // G302: the fixture must start wider than 0600
			},
			want: func(dir, _ string) string { return filepath.Join(dir, "ws", "kubeconfig") },
		},
		{
			name: "-o names a link to another checkout's kubeconfig",
			out:  func(dir string) string { return filepath.Join(dir, "ws", "kubeconfig") },
			before: func(t *testing.T, dir, _ string) {
				require.NoError(t, os.Symlink(filepath.Join(dir, "other", "kubeconfig"), filepath.Join(dir, "ws", "kubeconfig")))
			},
			want: func(dir, _ string) string { return filepath.Join(dir, "ws", "kubeconfig") },
		},
		{
			name: "the default path through a ~/.kube that is a link",
			out:  func(string) string { return "" },
			before: func(t *testing.T, dir, home string) {
				require.NoError(t, os.Mkdir(filepath.Join(dir, "dotfiles-kube"), 0o750))
				require.NoError(t, os.Symlink(filepath.Join(dir, "dotfiles-kube"), filepath.Join(home, ".kube")))
			},
			want: func(dir, _ string) string { return filepath.Join(dir, "dotfiles-kube", "config-"+sshEnvID) },
			link: func(_, home string) string { return filepath.Join(home, ".kube") },
		},
		{
			name: "-o names a file in a directory that is a link",
			out:  func(dir string) string { return filepath.Join(dir, "linked", "kubeconfig") },
			before: func(t *testing.T, dir, _ string) {
				require.NoError(t, os.Symlink(filepath.Join(dir, "ws"), filepath.Join(dir, "linked")))
			},
			want: func(dir, _ string) string { return filepath.Join(dir, "ws", "kubeconfig") },
			link: func(dir, _ string) string { return filepath.Join(dir, "linked") },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CACHE_HOME", home)
			keyPath, pub := sshtest.GenerateKey(t)
			srv := sshtest.NewServer(t, pub, sshtest.WithExecOutput(sshKubeconfig))

			cacheDir := t.TempDir()
			env := v1alpha1.Environment{
				ObjectMeta: metav1.ObjectMeta{Name: "ssh-env"},
				Spec: v1alpha1.EnvironmentSpec{
					Provider:   v1alpha1.ProviderSSH,
					Instance:   v1alpha1.Instance{HostUrl: srv.Addr()},
					Auth:       v1alpha1.Auth{PrivateKey: keyPath, Username: "tester"},
					Kubernetes: v1alpha1.Kubernetes{Install: true},
				},
			}
			data, err := jyaml.MarshalYAML(&env)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(cacheDir, sshEnvID+".yaml"), data, 0o600))

			dir := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(dir, "ws"), 0o750))
			require.NoError(t, os.Mkdir(filepath.Join(dir, "other"), 0o750))
			otherFile := filepath.Join(dir, "other", "kubeconfig")
			require.NoError(t, os.WriteFile(otherFile, []byte(other), 0o600))
			require.NoError(t, os.Chmod(otherFile, 0o644)) //nolint:gosec // G302: another checkout's file
			if tc.before != nil {
				tc.before(t, dir, home)
			}

			args := []string{"holodeck", "get", "kubeconfig", "-c", cacheDir}
			if out := tc.out(dir); out != "" {
				args = append(args, "-o", out)
			}
			log := logger.NewLogger()
			var logged bytes.Buffer
			log.Out = &logged
			require.NoError(t, NewApp(log).Run(context.Background(), append(args, sshEnvID)), "log:\n%s", logged.String())

			path := tc.want(dir, home)
			info, err := os.Lstat(path)
			require.NoError(t, err)
			require.True(t, info.Mode().IsRegular(), "%s is %v, not a regular file", path, info.Mode())
			require.Equal(t, fs.FileMode(0o600), info.Mode().Perm())
			st, ok := info.Sys().(*syscall.Stat_t)
			require.True(t, ok)
			require.Equal(t, uint32(os.Getuid()), st.Uid) //nolint:gosec // G115: a uid fits in uint32
			got, err := os.ReadFile(path)                 //nolint:gosec // G304: a path under t.TempDir()
			require.NoError(t, err)
			require.Equal(t, sshKubeconfig, string(got))

			if tc.link != nil {
				info, err := os.Lstat(tc.link(dir, home))
				require.NoError(t, err)
				require.Equal(t, fs.ModeSymlink, info.Mode().Type())
			}

			got, err = os.ReadFile(otherFile) //nolint:gosec // G304: a path under t.TempDir()
			require.NoError(t, err)
			require.Equal(t, other, string(got))
			info, err = os.Stat(otherFile)
			require.NoError(t, err)
			require.Equal(t, fs.FileMode(0o644), info.Mode().Perm())
		})
	}
}
