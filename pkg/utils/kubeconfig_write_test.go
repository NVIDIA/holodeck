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

package utils

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/sshutil/sshtest"
)

// servedKubeconfig is the kubeconfig the test SSH host prints for any
// command, so GetKubeConfig downloads it.
const servedKubeconfig = `apiVersion: v1
clusters:
- cluster:
    server: https://10.0.0.1:6443
  name: kubernetes
kind: Config
`

// otherKubeconfig is the kubeconfig of another checkout, which no write in
// these tests may change.
const otherKubeconfig = `apiVersion: v1
clusters:
- cluster:
    server: https://other.example.com:6443
  name: other
kind: Config
`

// rewrittenKubeconfig is servedKubeconfig after ApplyRemoteAccess for host
// "public.example.com".
const rewrittenKubeconfig = `apiVersion: v1
clusters:
- cluster:
    server: https://public.example.com:6443
  name: kubernetes
contexts: null
current-context: ""
kind: Config
users: null
`

// remoteKubeconfig is servedKubeconfig as GetKubeConfig writes it with
// remote access on, for the host it downloads it from: the server is
// https://<host>:6443. A test host's address carries its port, so the URL
// is not one a client could use; the tests compare bytes.
func remoteKubeconfig(host string) string {
	return strings.Replace(rewrittenKubeconfig, "public.example.com", host, 1)
}

// fileOpens is what a test counts of the opens of one file: the opens, the
// reads, and the closes of the file opened for writing and opened only for
// reading.
type fileOpens struct {
	Opened, Read, ClosedWritten, ClosedUnwritten int
}

// kubeconfigHost starts an SSH host that prints servedKubeconfig for any
// command and returns an environment that reaches it with remote access on,
// and the host's address. HOME and XDG_CACHE_HOME point at a new directory,
// so the host key is new and accepted on first use.
func kubeconfigHost(t *testing.T) (*v1alpha1.Environment, string) {
	t.Helper()
	return kubeconfigHostServing(t, servedKubeconfig)
}

// kubeconfigHostServing is kubeconfigHost with a host that prints served.
func kubeconfigHostServing(t *testing.T, served string) (*v1alpha1.Environment, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", home)
	keyPath, pub := sshtest.GenerateKey(t)
	srv := sshtest.NewServer(t, pub, sshtest.WithExecOutput(served))
	cfg := &v1alpha1.Environment{
		Spec: v1alpha1.EnvironmentSpec{
			Auth: v1alpha1.Auth{
				PrivateKey: keyPath,
				Username:   "tester",
				SSHConfig:  &v1alpha1.SSHConfig{MaxRetries: 1},
			},
			Kubernetes: v1alpha1.Kubernetes{RemoteAccess: true},
		},
	}
	return cfg, srv.Addr()
}

// fileState is what a test compares of one directory entry: its type and
// permission bits, its content when it is a regular file, and its target
// when it is a symbolic link.
type fileState struct {
	Mode   fs.FileMode
	Data   string
	Target string
}

// snapshot returns the state of every entry under dir, by path relative to
// dir, without following any link.
func snapshot(t *testing.T, dir string) map[string]fileState {
	t.Helper()
	states := map[string]fileState{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		s := fileState{Mode: info.Mode()}
		switch {
		case info.Mode().IsRegular():
			data, err := os.ReadFile(path) //nolint:gosec // G304: a path under t.TempDir()
			if err != nil {
				return err
			}
			s.Data = string(data)
		case info.Mode()&fs.ModeSymlink != 0:
			if s.Target, err = os.Readlink(path); err != nil {
				return err
			}
		}
		states[rel] = s
		return nil
	})
	require.NoError(t, err)
	return states
}

// writeFileMode writes data to path and sets mode, whatever the umask.
func writeFileMode(t *testing.T, path, data string, mode fs.FileMode) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(data), mode))
	require.NoError(t, os.Chmod(path, mode))
}

// checkout is a directory holding a kubeconfig of its own and two unrelated
// files, one of them hidden.
type checkout struct {
	dir string
}

// newCheckout makes a checkout at dir whose kubeconfig holds kubeconfig.
func newCheckout(t *testing.T, dir, kubeconfig string) checkout {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o750))
	writeFileMode(t, filepath.Join(dir, "kubeconfig"), kubeconfig, 0o644)
	writeFileMode(t, filepath.Join(dir, "README.md"), "unrelated\n", 0o644)
	writeFileMode(t, filepath.Join(dir, ".env.local"), "TOKEN=unrelated\n", 0o600)
	return checkout{dir: dir}
}

func (c checkout) kubeconfig() string { return filepath.Join(c.dir, "kubeconfig") }

// requireOwnKubeconfig fails unless path is a regular file with one link,
// mode 0600, owned by this process's user, that holds want.
func requireOwnKubeconfig(t *testing.T, path, want string) {
	t.Helper()
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular(), "%s is %v, not a regular file", path, info.Mode())
	require.Equal(t, fs.FileMode(0o600), info.Mode().Perm())
	st, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok)
	require.Equal(t, uint32(os.Getuid()), st.Uid) //nolint:gosec // G115: a uid fits in uint32
	require.Equal(t, uint64(1), uint64(st.Nlink)) //nolint:unconvert // Nlink is uint16 on darwin
	data, err := os.ReadFile(path)                //nolint:gosec // G304: a path under t.TempDir()
	require.NoError(t, err)
	require.Equal(t, want, string(data))
}

// TestGetKubeConfigReplacesThePath: GetKubeConfig leaves a new regular file
// at the path it is given, mode 0600, owned by the caller, with the
// downloaded content and, remote access on, the host's server, whatever
// the path named before. A file at the path
// keeps neither its mode nor its inode, a symbolic link is replaced and its
// target, in another checkout, is not written or created, and the other
// files of both checkouts keep their bytes and modes; no other file is left
// behind.
// Mutations: open the path with O_TRUNC -> the 0644 row keeps 0644, the
// link rows write the other checkout, the hard-link row rewrites the other
// checkout's file -> RED.
func TestGetKubeConfigReplacesThePath(t *testing.T) {
	tests := []struct {
		name string
		// before puts something at dest, in checkout ws, given the other
		// checkout.
		before func(t *testing.T, dest string, other checkout)
	}{
		{name: "no file", before: func(t *testing.T, dest string, _ checkout) { require.NoError(t, os.Remove(dest)) }},
		{name: "a file left at 0644", before: func(t *testing.T, dest string, _ checkout) {
			writeFileMode(t, dest, "stale", 0o644)
		}},
		{name: "a symbolic link to the kubeconfig of another checkout", before: func(t *testing.T, dest string, other checkout) {
			require.NoError(t, os.Remove(dest))
			require.NoError(t, os.Symlink(other.kubeconfig(), dest))
		}},
		{name: "a symbolic link to a missing file of another checkout", before: func(t *testing.T, dest string, other checkout) {
			require.NoError(t, os.Remove(dest))
			require.NoError(t, os.Symlink(filepath.Join(other.dir, "created"), dest))
		}},
		{name: "a hard link to the kubeconfig of another checkout", before: func(t *testing.T, dest string, other checkout) {
			require.NoError(t, os.Remove(dest))
			require.NoError(t, os.Link(other.kubeconfig(), dest))
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, host := kubeconfigHost(t)
			base := t.TempDir()
			ws := newCheckout(t, filepath.Join(base, "ws"), servedKubeconfig)
			other := newCheckout(t, filepath.Join(base, "other"), otherKubeconfig)
			tc.before(t, ws.kubeconfig(), other)
			wsBefore, otherBefore := snapshot(t, ws.dir), snapshot(t, other.dir)

			require.NoError(t, GetKubeConfig(logger.NewLogger(), cfg, host, ws.kubeconfig()))

			requireOwnKubeconfig(t, ws.kubeconfig(), remoteKubeconfig(host))
			require.Equal(t, otherBefore, snapshot(t, other.dir))
			wsAfter := snapshot(t, ws.dir)
			delete(wsBefore, "kubeconfig")
			delete(wsAfter, "kubeconfig")
			require.Equal(t, wsBefore, wsAfter)
		})
	}
}

// TestGetKubeConfigWritesTheRemoteKubeconfigOnce: with remote access on,
// GetKubeConfig sets the server of the downloaded kubeconfig before it
// writes the file, and writes it once. Given /dev/fd/<n> for a file open
// only for writing, as a shell's `> kc.yaml` holds standard output, it
// opens that file once, for writing, and never reads it: macOS opens
// /dev/fd/<n> as a copy of descriptor n, so a read there fails. The file
// ends with the rewritten kubeconfig, in place, mode 0600. On Linux,
// inotify counts the opens.
// Mutations: write the downloaded kubeconfig, then rewrite the file as
// ApplyRemoteAccess does -> two more opens, one of them only for reading
// -> RED; leave the server as downloaded -> RED.
func TestGetKubeConfigWritesTheRemoteKubeconfigOnce(t *testing.T) {
	cfg, host := kubeconfigHost(t)
	out := filepath.Join(t.TempDir(), "kc.yaml")
	writeFileMode(t, out, staleKubeconfig, 0o644)
	created, err := os.Lstat(out)
	require.NoError(t, err)
	f, err := os.OpenFile(out, os.O_WRONLY, 0) //nolint:gosec // G304: a path under t.TempDir()
	require.NoError(t, err)
	defer f.Close() //nolint:errcheck // written through another descriptor
	stop := watchOpens(t, out)

	err = GetKubeConfig(logger.NewLogger(), cfg, host, fmt.Sprintf("/dev/fd/%d", f.Fd()))
	opens, counted := stop()

	require.NoError(t, err)
	if counted {
		require.Equal(t, fileOpens{Opened: 1, ClosedWritten: 1}, opens)
	}
	requireOwnKubeconfig(t, out, remoteKubeconfig(host))
	written, err := os.Lstat(out)
	require.NoError(t, err)
	require.True(t, os.SameFile(created, written), "kc.yaml was replaced, not written in place")
}

// TestGetKubeConfigKeepsTheFileWhenTheServerCannotBeSet: with remote
// access on, a downloaded kubeconfig that does not parse fails
// GetKubeConfig with an error wrapping ErrRewriteFailed, and the file at
// the path keeps its content.
// Mutation: write the download when its server cannot be set -> no error,
// and the file holds the download -> RED.
func TestGetKubeConfigKeepsTheFileWhenTheServerCannotBeSet(t *testing.T) {
	const served = "clusters: [\n"
	var parsed kubeConfig
	parseErr := yaml.Unmarshal([]byte(served), &parsed)
	require.Error(t, parseErr)
	cfg, host := kubeconfigHostServing(t, served)
	dest := filepath.Join(t.TempDir(), "kubeconfig")
	writeFileMode(t, dest, otherKubeconfig, 0o600)

	err := GetKubeConfig(logger.NewLogger(), cfg, host, dest)

	require.ErrorIs(t, err, ErrRewriteFailed)
	require.EqualError(t, err, "kubeconfig server URL rewrite failed: parsing kubeconfig: "+parseErr.Error())
	requireOwnKubeconfig(t, dest, otherKubeconfig)
}

// TestApplyRemoteAccessRewritesOnlyItsOwnFile: ApplyRemoteAccess rewrites
// the server of the kubeconfig GetKubeConfig left, and leaves it 0600 even
// when it was readable. A symbolic link or a second hard link at the path
// is not read or written: the rewrite fails and the other checkout keeps
// its kubeconfig.
// Mutations: write with os.WriteFile -> the 0644 row keeps 0644, the
// symbolic link row rewrites the other checkout -> RED; read through a
// hard link -> the hard-link row rewrites the other checkout -> RED.
func TestApplyRemoteAccessRewritesOnlyItsOwnFile(t *testing.T) {
	tests := []struct {
		name    string
		before  func(t *testing.T, dest string, other checkout)
		wantErr func(dest string) string
	}{
		{name: "a file left at 0644", before: func(t *testing.T, dest string, _ checkout) {
			require.NoError(t, os.Chmod(dest, 0o644)) //nolint:gosec // G302: the fixture must start wider than 0600
		}},
		{
			name: "a symbolic link to the kubeconfig of another checkout",
			before: func(t *testing.T, dest string, other checkout) {
				require.NoError(t, os.Remove(dest))
				require.NoError(t, os.Symlink(other.kubeconfig(), dest))
			},
			wantErr: func(dest string) string {
				return "kubeconfig server URL rewrite failed: reading kubeconfig: " + dest + " is not a regular file"
			},
		},
		{
			name: "a hard link to the kubeconfig of another checkout",
			before: func(t *testing.T, dest string, other checkout) {
				require.NoError(t, os.Remove(dest))
				require.NoError(t, os.Link(other.kubeconfig(), dest))
			},
			wantErr: func(dest string) string {
				return "kubeconfig server URL rewrite failed: reading kubeconfig: " + dest + " has 2 links"
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			ws := newCheckout(t, filepath.Join(base, "ws"), servedKubeconfig)
			require.NoError(t, os.Chmod(ws.kubeconfig(), 0o600))
			other := newCheckout(t, filepath.Join(base, "other"), otherKubeconfig)
			tc.before(t, ws.kubeconfig(), other)
			wsBefore, otherBefore := snapshot(t, ws.dir), snapshot(t, other.dir)
			cfg := &v1alpha1.Environment{Spec: v1alpha1.EnvironmentSpec{
				Kubernetes: v1alpha1.Kubernetes{RemoteAccess: true},
			}}

			err := ApplyRemoteAccess(cfg, "public.example.com", ws.kubeconfig())

			require.Equal(t, otherBefore, snapshot(t, other.dir))
			if tc.wantErr != nil {
				require.EqualError(t, err, tc.wantErr(ws.kubeconfig()))
				require.Equal(t, wsBefore, snapshot(t, ws.dir))
				return
			}
			require.NoError(t, err)
			requireOwnKubeconfig(t, ws.kubeconfig(), rewrittenKubeconfig)
			wsAfter := snapshot(t, ws.dir)
			delete(wsBefore, "kubeconfig")
			delete(wsAfter, "kubeconfig")
			require.Equal(t, wsBefore, wsAfter)
		})
	}
}

// TestApplyRemoteAccessMissingDirectory: a kubeconfig path whose directory
// does not exist fails as a rewrite failure that wraps fs.ErrNotExist and
// creates nothing.
// Mutation: ignore the read error -> no error -> RED.
func TestApplyRemoteAccessMissingDirectory(t *testing.T) {
	base := t.TempDir()
	dest := filepath.Join(base, "does-not-exist", "kubeconfig")
	cfg := &v1alpha1.Environment{Spec: v1alpha1.EnvironmentSpec{
		Kubernetes: v1alpha1.Kubernetes{RemoteAccess: true},
	}}

	err := ApplyRemoteAccess(cfg, "public.example.com", dest)

	require.ErrorIs(t, err, ErrRewriteFailed)
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.Contains(t, err.Error(), "does-not-exist")
	require.Len(t, snapshot(t, base), 1, "entries under %s", base)
}

// TestKubeconfigWritersFollowLinkedDirectories: symbolic links in the
// directory path of the kubeconfig, as a dotfile manager makes of ~/.kube,
// macOS makes of /tmp, or a host makes of a home directory on shared
// storage, are followed, and a ".." after a link leads to the parent of
// the directory the link leads to, as it does for the kernel. GetKubeConfig,
// ApplyRemoteAccess and RewriteKubeConfigServer write the kubeconfig in the
// directory the links lead to, the file a later open of the path reads, as
// a new regular file, mode 0600, and leave the links and every other file
// as they were.
// A relative path is taken from the working directory as the kernel takes
// it.
// Mutations: refuse a directory that is a symbolic link -> the ~/.kube and
// /tmp rows RED; drop the ".." from the path before resolving its links ->
// the ".." rows replace the file beside the link or find no kubeconfig to
// rewrite -> RED; join a relative path to the working directory with
// filepath.Join, which drops the ".." too -> the relative ".." row RED.
func TestKubeconfigWritersFollowLinkedDirectories(t *testing.T) {
	layouts := []struct {
		name string
		// layout makes the directories and links under base and returns the
		// path the writer is given and the path the links lead it to.
		layout func(t *testing.T, base string) (dest, real string)
		// relative: dest is relative to base, the working directory of the
		// write.
		relative bool
	}{
		{
			name: "the directory is a link, as a managed ~/.kube",
			layout: func(t *testing.T, base string) (string, string) {
				managed := filepath.Join(base, "dotfiles", "kube")
				home := filepath.Join(base, "home")
				require.NoError(t, os.MkdirAll(managed, 0o750))
				require.NoError(t, os.Mkdir(home, 0o750))
				require.NoError(t, os.Symlink(managed, filepath.Join(home, ".kube")))
				return filepath.Join(home, ".kube", "config"), filepath.Join(managed, "config")
			},
		},
		{
			name: "the directory is a relative link, as /tmp on macOS",
			layout: func(t *testing.T, base string) (string, string) {
				private := filepath.Join(base, "private", "tmp")
				require.NoError(t, os.MkdirAll(private, 0o750))
				require.NoError(t, os.Symlink(filepath.Join("private", "tmp"), filepath.Join(base, "tmp")))
				return filepath.Join(base, "tmp", "kubeconfig"), filepath.Join(private, "kubeconfig")
			},
		},
		{
			name: "an ancestor is a link, as a home directory on shared storage",
			layout: func(t *testing.T, base string) (string, string) {
				user := filepath.Join(base, "export", "home", "user")
				require.NoError(t, os.MkdirAll(filepath.Join(user, ".kube"), 0o750))
				require.NoError(t, os.Symlink(user, filepath.Join(base, "home")))
				return filepath.Join(base, "home", ".kube", "config"), filepath.Join(user, ".kube", "config")
			},
		},
		{
			name: "a .. follows a linked directory, with a file beside the link",
			layout: func(t *testing.T, base string) (string, string) {
				real := filepath.Join(base, "A", "real")
				require.NoError(t, os.MkdirAll(real, 0o750))
				require.NoError(t, os.Symlink(real, filepath.Join(base, "L")))
				writeFileMode(t, filepath.Join(base, "out"), otherKubeconfig, 0o644)
				return base + "/L/../out", filepath.Join(base, "A", "out")
			},
		},
		{
			name:     "a relative .. follows a linked directory, with a file beside the link",
			relative: true,
			layout: func(t *testing.T, base string) (string, string) {
				real := filepath.Join(base, "A", "real")
				require.NoError(t, os.MkdirAll(real, 0o750))
				require.NoError(t, os.Symlink(real, filepath.Join(base, "L")))
				writeFileMode(t, filepath.Join(base, "out"), otherKubeconfig, 0o644)
				return "L/../out", filepath.Join(base, "A", "out")
			},
		},
	}
	writers := []struct {
		name string
		// existing: the writer rewrites a kubeconfig already at the path.
		existing bool
		write    func(cfg *v1alpha1.Environment, host, dest string) error
		// want returns the kubeconfig written, given the host.
		want func(host string) string
	}{
		{
			name: "GetKubeConfig",
			write: func(cfg *v1alpha1.Environment, host, dest string) error {
				return GetKubeConfig(logger.NewLogger(), cfg, host, dest)
			},
			want: remoteKubeconfig,
		},
		{
			name:     "ApplyRemoteAccess",
			existing: true,
			write: func(cfg *v1alpha1.Environment, _, dest string) error {
				return ApplyRemoteAccess(cfg, "public.example.com", dest)
			},
			want: func(string) string { return rewrittenKubeconfig },
		},
		{
			name:     "RewriteKubeConfigServer",
			existing: true,
			write: func(_ *v1alpha1.Environment, _, dest string) error {
				return RewriteKubeConfigServer(dest, "https://public.example.com:6443")
			},
			want: func(string) string { return rewrittenKubeconfig },
		},
	}
	for _, l := range layouts {
		for _, w := range writers {
			t.Run(w.name+", "+l.name, func(t *testing.T) {
				cfg, host := kubeconfigHost(t)
				base := t.TempDir()
				dest, real := l.layout(t, base)
				writeFileMode(t, filepath.Join(filepath.Dir(real), "README.md"), "unrelated\n", 0o644)
				if w.existing {
					writeFileMode(t, real, servedKubeconfig, 0o600)
				}
				rel, err := filepath.Rel(base, real)
				require.NoError(t, err)
				before := snapshot(t, base)
				delete(before, rel)
				if l.relative {
					t.Chdir(base)
				}

				require.NoError(t, w.write(cfg, host, dest))

				want := w.want(host)
				requireOwnKubeconfig(t, real, want)
				data, err := os.ReadFile(dest) //nolint:gosec // G304: a path under t.TempDir()
				require.NoError(t, err)
				require.Equal(t, want, string(data), "the kernel reads %s elsewhere", dest)
				after := snapshot(t, base)
				delete(after, rel)
				require.Equal(t, before, after)
			})
		}
	}
}

// swapper replaces one path again and again until stop is called, so that
// a write races with each state it gives the path.
type swapper struct {
	done chan struct{}
	wg   sync.WaitGroup
}

// startSwapper runs step in a loop on a new goroutine until stop.
func startSwapper(step func()) *swapper {
	s := &swapper{done: make(chan struct{})}
	s.wg.Go(func() {
		for {
			select {
			case <-s.done:
				return
			default:
				step()
			}
		}
	})
	return s
}

// stop ends the loop after its current step.
func (s *swapper) stop() {
	close(s.done)
	s.wg.Wait()
}

// TestKubeconfigWritersStayInTheirDirectory: while another goroutine swaps
// the kubeconfig path with a symbolic link into another checkout, no write
// of GetKubeConfig or ApplyRemoteAccess, over many rounds, changes or
// creates anything in the other checkout or changes the unrelated files of
// its own. Once the swapping stops, the write succeeds. The result does not
// depend on the interleaving: each write either fails or replaces the path
// in the directory it opened.
// Mutation: open the path with O_TRUNC -> some round writes the other
// checkout -> RED.
func TestKubeconfigWritersStayInTheirDirectory(t *testing.T) {
	const rounds = 200
	writers := []struct {
		name  string
		write func(cfg *v1alpha1.Environment, host, dest string) error
		// want returns the kubeconfig written, given the host.
		want func(host string) string
	}{
		{
			name: "GetKubeConfig",
			write: func(cfg *v1alpha1.Environment, host, dest string) error {
				return GetKubeConfig(logger.NewLogger(), cfg, host, dest)
			},
			want: remoteKubeconfig,
		},
		{
			name: "ApplyRemoteAccess",
			write: func(cfg *v1alpha1.Environment, _, dest string) error {
				return ApplyRemoteAccess(cfg, "public.example.com", dest)
			},
			want: func(string) string { return rewrittenKubeconfig },
		},
	}
	swaps := []struct {
		name string
		// step gives ws's kubeconfig its next state; stage is a private
		// directory on the same file system. After the last step the
		// checkout is back in place.
		step func(t *testing.T, ws, other checkout, stage string) func()
	}{
		{
			name: "the path swapped with a link",
			step: func(t *testing.T, ws, other checkout, stage string) func() {
				return func() {
					link, file := filepath.Join(stage, "link"), filepath.Join(stage, "file")
					_ = os.Remove(link)
					_ = os.Symlink(other.kubeconfig(), link)
					_ = os.Rename(link, ws.kubeconfig())
					_ = os.WriteFile(file, []byte(servedKubeconfig), 0o600)
					_ = os.Rename(file, ws.kubeconfig())
				}
			},
		},
	}
	for _, w := range writers {
		for _, sw := range swaps {
			t.Run(w.name+", "+sw.name, func(t *testing.T) {
				cfg, host := kubeconfigHost(t)
				base := t.TempDir()
				ws := newCheckout(t, filepath.Join(base, "ws"), servedKubeconfig)
				require.NoError(t, os.Chmod(ws.kubeconfig(), 0o600))
				other := newCheckout(t, filepath.Join(base, "other"), otherKubeconfig)
				stage := filepath.Join(base, "stage")
				require.NoError(t, os.Mkdir(stage, 0o700))
				wsBefore, otherBefore := snapshot(t, ws.dir), snapshot(t, other.dir)
				delete(wsBefore, "kubeconfig")

				s := startSwapper(sw.step(t, ws, other, stage))
				for range rounds {
					_ = w.write(cfg, host, ws.kubeconfig())
				}
				s.stop()

				require.Equal(t, otherBefore, snapshot(t, other.dir))
				wsAfter := snapshot(t, ws.dir)
				delete(wsAfter, "kubeconfig")
				require.Equal(t, wsBefore, wsAfter)
				require.NoError(t, w.write(cfg, host, ws.kubeconfig()))
				requireOwnKubeconfig(t, ws.kubeconfig(), w.want(host))
			})
		}
	}
}

// TestWriteKubeconfigFileModeUnderARestrictiveUmask: the kubeconfig ends
// 0600 even when the umask would take the owner's write bit off a new file.
// Mutation: drop the f.Chmod(0o600) -> the file is 0400 -> RED.
func TestWriteKubeconfigFileModeUnderARestrictiveUmask(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "kubeconfig")
	old := syscall.Umask(0o277)
	err := WriteKubeconfigFile(dest, []byte(servedKubeconfig))
	syscall.Umask(old)

	require.NoError(t, err)
	requireOwnKubeconfig(t, dest, servedKubeconfig)
}

// TestApplyRemoteAccessKeepsTheCallersOwnership: ApplyRemoteAccess, as
// the CLI calls it, leaves the rewritten kubeconfig to the calling user even
// in a directory another user owns, such as /tmp: it hands the file to no
// one. The test needs a directory owned by another user that it may write,
// and skips without one.
// Mutation: give the file to the owner of its directory -> the chown to
// that owner fails, or as root succeeds -> RED.
func TestApplyRemoteAccessKeepsTheCallersOwnership(t *testing.T) {
	const dir = "/tmp"
	info, err := os.Stat(dir)
	if err != nil {
		t.Skipf("no %s: %v", dir, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok)
	if int(st.Uid) == os.Getuid() {
		t.Skipf("%s is owned by the calling user", dir)
	}
	f, err := os.CreateTemp(dir, "holodeck-kubeconfig-")
	if err != nil {
		t.Skipf("cannot create a file in %s: %v", dir, err)
	}
	dest := f.Name()
	t.Cleanup(func() { _ = os.Remove(dest) })
	_, err = f.WriteString(servedKubeconfig)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	cfg := &v1alpha1.Environment{Spec: v1alpha1.EnvironmentSpec{
		Kubernetes: v1alpha1.Kubernetes{RemoteAccess: true},
	}}

	require.NoError(t, ApplyRemoteAccess(cfg, "public.example.com", dest))

	requireOwnKubeconfig(t, dest, rewrittenKubeconfig)
}

// TestWriteKubeconfigFileRefusesANonRegularOutput: a path that names a
// directory, a FIFO, or a symbolic link to one, such as /dev/stdout or a
// shell's process substitution, is refused before anything is written: the
// directory holds no new file and the entry at the path is as it was.
// Mutation: replace whatever the path names -> the FIFO and link rows
// succeed and the directory row fails another way -> RED.
func TestWriteKubeconfigFileRefusesANonRegularOutput(t *testing.T) {
	tests := []struct {
		name string
		// before puts the entry at dest, using a directory other outside
		// the output's directory.
		before func(t *testing.T, dest, other string)
	}{
		{name: "a directory", before: func(t *testing.T, dest, _ string) {
			require.NoError(t, os.Mkdir(dest, 0o750))
		}},
		{name: "a FIFO", before: func(t *testing.T, dest, _ string) {
			require.NoError(t, syscall.Mkfifo(dest, 0o600))
		}},
		{name: "a link to a FIFO", before: func(t *testing.T, dest, other string) {
			fifo := filepath.Join(other, "fifo")
			require.NoError(t, syscall.Mkfifo(fifo, 0o600))
			require.NoError(t, os.Symlink(fifo, dest))
		}},
		{name: "a link to a directory", before: func(t *testing.T, dest, other string) {
			require.NoError(t, os.Symlink(other, dest))
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			ws, other := filepath.Join(base, "ws"), filepath.Join(base, "other")
			require.NoError(t, os.Mkdir(ws, 0o750))
			require.NoError(t, os.Mkdir(other, 0o750))
			dest := filepath.Join(ws, "kubeconfig")
			tc.before(t, dest, other)
			before := snapshot(t, base)

			err := WriteKubeconfigFile(dest, []byte(servedKubeconfig))

			require.EqualError(t, err, dest+" exists and is not a regular file")
			require.Equal(t, before, snapshot(t, base))
		})
	}
}

// TestKubeconfigDirRefusesADirectorySwappedBeforeTheOpen: when the
// resolved directory is replaced after it is resolved and before it is
// opened, by a symbolic link to another checkout or by another checkout
// moved there, the open fails and the other checkout is left as it was.
// Mutation: drop the device and inode comparison after the open -> the
// write lands in the other checkout -> RED.
func TestKubeconfigDirRefusesADirectorySwappedBeforeTheOpen(t *testing.T) {
	tests := []struct {
		name string
		// swap replaces ws with other, parking ws at parked.
		swap func(t *testing.T, ws, parked string, other checkout)
	}{
		{name: "a symbolic link to another checkout", swap: func(t *testing.T, ws, parked string, other checkout) {
			require.NoError(t, os.Rename(ws, parked))
			require.NoError(t, os.Symlink(other.dir, ws))
		}},
		{name: "another checkout moved in its place", swap: func(t *testing.T, ws, parked string, other checkout) {
			require.NoError(t, os.Rename(ws, parked))
			require.NoError(t, os.Rename(other.dir, ws))
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			ws := newCheckout(t, filepath.Join(base, "ws"), servedKubeconfig)
			other := newCheckout(t, filepath.Join(base, "other"), otherKubeconfig)
			parked := filepath.Join(base, "parked")
			before := snapshot(t, other.dir)
			resolved, err := filepath.EvalSymlinks(ws.dir)
			require.NoError(t, err)
			hooks := kubeconfigHooks{beforeOpenDir: func() { tc.swap(t, ws.dir, parked, other) }}

			d, err := openKubeconfigDirWith(ws.kubeconfig(), hooks)
			if err == nil {
				writeErr := d.replace([]byte("written\n"))
				d.close()
				require.NoError(t, writeErr)
			}

			require.EqualError(t, err, resolved+" changed while it was opened")
			// The other checkout is at its own path, or at ws after the move.
			otherNow := other.dir
			if _, statErr := os.Lstat(otherNow); statErr != nil {
				otherNow = ws.dir
			}
			require.Equal(t, before, snapshot(t, otherNow))
		})
	}
}

// TestKubeconfigDirRefusesAFIFOSwappedBeforeTheOpen: when the resolved
// directory is replaced after it is checked and before it is opened, by a
// FIFO or by a symbolic link to one, the open fails without waiting for a
// writer to the FIFO.
// Mutation: open the directory by its own name -> the open waits on the
// FIFO -> RED after the bound.
func TestKubeconfigDirRefusesAFIFOSwappedBeforeTheOpen(t *testing.T) {
	tests := []struct {
		name string
		// link: the directory is replaced by a link to a FIFO beside it,
		// not by the FIFO itself.
		link bool
	}{
		{name: "a FIFO"},
		{name: "a symbolic link to a FIFO", link: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			ws := newCheckout(t, filepath.Join(base, "ws"), servedKubeconfig)
			resolved, err := filepath.EvalSymlinks(ws.dir)
			require.NoError(t, err)
			fifo := ws.dir
			if tc.link {
				fifo = filepath.Join(base, "fifo")
			}
			swap := func() error {
				if err := os.Rename(ws.dir, filepath.Join(base, "parked")); err != nil {
					return err
				}
				if err := syscall.Mkfifo(fifo, 0o600); err != nil {
					return fmt.Errorf("mkfifo %s: %w", fifo, err)
				}
				if tc.link {
					return os.Symlink(fifo, ws.dir)
				}
				return nil
			}
			// The hook runs on the goroutine below, where a failed require
			// would not stop the test: it records its error for the test
			// goroutine to check once the open returns.
			var swapErr error
			hooks := kubeconfigHooks{beforeOpenDir: func() { swapErr = swap() }}

			done := make(chan error, 1)
			go func() {
				d, err := openKubeconfigDirWith(ws.kubeconfig(), hooks)
				if err == nil {
					d.close()
				}
				done <- err
			}()
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
				// Let the blocked open return, so the goroutine ends.
				if f, openErr := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); openErr == nil { //nolint:gosec // G304: a path under t.TempDir()
					_ = f.Close()
				}
				err = <-done
				require.NoError(t, swapErr)
				t.Fatalf("the open of the directory waited on the FIFO, then returned %v", err)
			}

			require.NoError(t, swapErr)
			require.EqualError(t, err, resolved+" changed while it was opened")
		})
	}
}

// renameFailing returns a rename hook that fails with errno, as rename(2)
// does onto a bind-mounted file.
func renameFailing(errno syscall.Errno) func(oldname, newname string) error {
	return func(oldname, newname string) error {
		return &os.LinkError{Op: "renameat", Old: oldname, New: newname, Err: errno}
	}
}

// staleKubeconfig is longer than servedKubeconfig, so that a write in place
// that keeps the old length leaves part of it behind.
const staleKubeconfig = `apiVersion: v1
clusters:
- cluster:
    server: https://stale.example.com:6443
  name: stale
kind: Config
users:
- name: stale
  user:
    token: stale-token
`

// TestKubeconfigReplaceWritesInPlaceWhenTheRenameCannot: when the rename
// fails because the kubeconfig is a mount point (EBUSY) or on another file
// system (EXDEV), the kubeconfig, longer than the new one, is written in
// place: the same file, now mode 0600 with exactly the new content, and no
// other file is left in the directory. A file with a second link, or one
// whose mode cannot be changed as the caller does not own it, is not
// written in place, and any other rename failure is returned; either way
// the directory is as it was.
// A second link made after the check is caught when the file is opened.
// Mutations: return every rename error -> the EBUSY and EXDEV rows RED;
// write in place without the link check -> the hard-link row rewrites the
// other checkout -> RED; write in place without truncating -> the file
// keeps the tail of the stale kubeconfig -> RED; truncate before changing
// the mode -> the not-owned row empties the kubeconfig -> RED; compare only
// the device and inode of the file opened -> the row with a second link
// made after the check writes the kubeconfig through it -> RED.
func TestKubeconfigReplaceWritesInPlaceWhenTheRenameCannot(t *testing.T) {
	tests := []struct {
		name   string
		errno  syscall.Errno
		before func(t *testing.T, dest string, other checkout)
		// afterCheck runs after the kubeconfig is checked, before it is
		// opened to be written in place.
		afterCheck func(t *testing.T, dest string, other checkout)
		// notOwned: changing the mode of the existing kubeconfig fails, as
		// it does for a file of another user that the caller may write.
		notOwned bool
		// wantErr, when set, is the error replace must return.
		wantErr func(dest string) string
	}{
		{name: "the kubeconfig is a mount point", errno: syscall.EBUSY},
		{name: "the kubeconfig is on another file system", errno: syscall.EXDEV},
		{
			name:  "a mount point with a second link",
			errno: syscall.EBUSY,
			before: func(t *testing.T, dest string, other checkout) {
				require.NoError(t, os.Remove(dest))
				require.NoError(t, os.Link(other.kubeconfig(), dest))
			},
			wantErr: func(dest string) string { return dest + " has 2 links" },
		},
		{
			name:  "a mount point given a second link after the check",
			errno: syscall.EBUSY,
			afterCheck: func(t *testing.T, dest string, other checkout) {
				require.NoError(t, os.Link(dest, filepath.Join(filepath.Dir(other.dir), "second-link")))
			},
			wantErr: func(dest string) string { return dest + " changed while it was opened" },
		},
		{
			name:     "a mount point of another user",
			errno:    syscall.EBUSY,
			notOwned: true,
			wantErr:  func(string) string { return "injected: chmod: operation not permitted" },
		},
		{
			name:  "any other rename failure",
			errno: syscall.EACCES,
			wantErr: func(string) string {
				return "renameat <tmp> kubeconfig: permission denied"
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			ws := newCheckout(t, filepath.Join(base, "ws"), staleKubeconfig)
			other := newCheckout(t, filepath.Join(base, "other"), otherKubeconfig)
			if tc.before != nil {
				tc.before(t, ws.kubeconfig(), other)
			}
			wsBefore, otherBefore := snapshot(t, ws.dir), snapshot(t, other.dir)
			inode, err := os.Lstat(ws.kubeconfig())
			require.NoError(t, err)
			var tmp string
			rename := renameFailing(tc.errno)
			hooks := kubeconfigHooks{rename: func(oldname, newname string) error {
				tmp = oldname
				return rename(oldname, newname)
			}}
			if tc.afterCheck != nil {
				hooks.beforeOpenFile = func() { tc.afterCheck(t, ws.kubeconfig(), other) }
			}
			if tc.notOwned {
				hooks.chmod = func(f *os.File, mode fs.FileMode) error {
					info, err := f.Stat()
					require.NoError(t, err)
					if os.SameFile(info, inode) {
						return errors.New("injected: chmod: operation not permitted")
					}
					return f.Chmod(mode)
				}
			}
			d, err := openKubeconfigDirWith(ws.kubeconfig(), hooks)
			require.NoError(t, err)
			defer d.close()

			err = d.replace([]byte(servedKubeconfig))

			require.Equal(t, otherBefore, snapshot(t, other.dir))
			if tc.wantErr != nil {
				require.Error(t, err)
				msg := err.Error()
				if tmp != "" {
					msg = strings.ReplaceAll(msg, tmp, "<tmp>")
				}
				require.Equal(t, tc.wantErr(ws.kubeconfig()), msg)
				require.Equal(t, wsBefore, snapshot(t, ws.dir))
				return
			}
			require.NoError(t, err)
			requireOwnKubeconfig(t, ws.kubeconfig(), servedKubeconfig)
			after, err := os.Lstat(ws.kubeconfig())
			require.NoError(t, err)
			require.True(t, os.SameFile(inode, after), "the kubeconfig was replaced, not written in place")
			wsAfter := snapshot(t, ws.dir)
			delete(wsBefore, "kubeconfig")
			delete(wsAfter, "kubeconfig")
			require.Equal(t, wsBefore, wsAfter)
		})
	}
}

// TestKubeconfigReadRefusesAFileSwappedAfterTheCheck: when the kubeconfig
// passes its checks and is then replaced, before it is opened, by a hard
// link to another checkout's kubeconfig, a symbolic link to another file in
// the same directory, or a FIFO, or is given a second link, read fails
// without waiting and returns nothing.
// Mutations: drop the comparison of the file opened with the file checked
// -> the link rows read the other file and the FIFO row reads nothing ->
// RED; open without O_NONBLOCK -> the FIFO row waits for a writer -> RED;
// compare only the device and inode of the file opened -> the second-link
// row reads the kubeconfig -> RED.
func TestKubeconfigReadRefusesAFileSwappedAfterTheCheck(t *testing.T) {
	tests := []struct {
		name string
		// swap runs on the goroutine that reads, where a failed require
		// would not stop the test, so it returns its error instead.
		swap func(dest string, other checkout) error
	}{
		{name: "a hard link to another checkout's kubeconfig", swap: func(dest string, other checkout) error {
			if err := os.Remove(dest); err != nil {
				return err
			}
			return os.Link(other.kubeconfig(), dest)
		}},
		{name: "a symbolic link to another file in the directory", swap: func(dest string, _ checkout) error {
			if err := os.Remove(dest); err != nil {
				return err
			}
			return os.Symlink(".env.local", dest)
		}},
		{name: "a FIFO", swap: func(dest string, _ checkout) error {
			if err := os.Remove(dest); err != nil {
				return err
			}
			if err := syscall.Mkfifo(dest, 0o600); err != nil {
				return fmt.Errorf("mkfifo %s: %w", dest, err)
			}
			return nil
		}},
		{name: "the kubeconfig given a second link", swap: func(dest string, other checkout) error {
			return os.Link(dest, filepath.Join(filepath.Dir(other.dir), "second-link"))
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			ws := newCheckout(t, filepath.Join(base, "ws"), servedKubeconfig)
			other := newCheckout(t, filepath.Join(base, "other"), otherKubeconfig)
			var swapErr error
			hooks := kubeconfigHooks{beforeOpenFile: func() { swapErr = tc.swap(ws.kubeconfig(), other) }}
			d, err := openKubeconfigDirWith(ws.kubeconfig(), hooks)
			require.NoError(t, err)
			defer d.close()

			type result struct {
				data []byte
				err  error
			}
			done := make(chan result, 1)
			go func() {
				data, err := d.read()
				done <- result{data, err}
			}()
			var got result
			select {
			case got = <-done:
			case <-time.After(10 * time.Second):
				// Let the blocked open return, so the goroutine ends.
				if f, err := os.OpenFile(ws.kubeconfig(), os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
					_ = f.Close()
				}
				<-done
				require.NoError(t, swapErr)
				t.Fatal("read waited on the FIFO")
			}

			require.NoError(t, swapErr)
			require.EqualError(t, got.err, ws.kubeconfig()+" changed while it was opened")
			require.Nil(t, got.data)
		})
	}
}

// TestOpenedIsCheckedHoldsTheOpenedFileToTheChecks: the file opened is the
// kubeconfig checked only if it has the checked file's device and inode and
// is still a regular file with one link. A file system may give the
// checked file's inode number, once the file is removed, to a FIFO made in
// its place, so each row passes the same file as checked and as opened, as
// such a reuse does, and only the regular file with one link passes.
// Mutations: drop the type check -> the FIFO row RED; drop the link check
// -> the second-link row RED; drop the device and inode comparison -> the
// row of another file RED.
func TestOpenedIsCheckedHoldsTheOpenedFileToTheChecks(t *testing.T) {
	dir := t.TempDir()
	writeFileMode(t, filepath.Join(dir, "kubeconfig"), servedKubeconfig, 0o600)
	writeFileMode(t, filepath.Join(dir, "other"), otherKubeconfig, 0o600)
	require.NoError(t, syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600))
	writeFileMode(t, filepath.Join(dir, "linked"), servedKubeconfig, 0o600)
	require.NoError(t, os.Link(filepath.Join(dir, "linked"), filepath.Join(dir, "second-link")))

	tests := []struct {
		name            string
		checked, opened string
		want            bool
	}{
		{name: "the regular file with one link checked", checked: "kubeconfig", opened: "kubeconfig", want: true},
		{name: "a FIFO with the checked file's device and inode", checked: "fifo", opened: "fifo", want: false},
		{name: "a file with a second link, with the checked file's device and inode", checked: "linked", opened: "linked", want: false},
		{name: "another regular file with one link", checked: "kubeconfig", opened: "other", want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			checked, err := os.Lstat(filepath.Join(dir, tc.checked))
			require.NoError(t, err)
			opened, err := os.Lstat(filepath.Join(dir, tc.opened))
			require.NoError(t, err)

			require.Equal(t, tc.want, openedIsChecked(checked, opened))
		})
	}
}
