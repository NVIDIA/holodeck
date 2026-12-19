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
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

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

// kubeconfigHost starts an SSH host that prints servedKubeconfig for any
// command and returns an environment that reaches it with remote access on,
// and the host's address. HOME and XDG_CACHE_HOME point at a new directory,
// so the host key is new and accepted on first use.
func kubeconfigHost(t *testing.T) (*v1alpha1.Environment, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", home)
	keyPath, pub := sshtest.GenerateKey(t)
	srv := sshtest.NewServer(t, pub, sshtest.WithExecOutput(servedKubeconfig))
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
// downloaded content, whatever the path named before. A file at the path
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

			requireOwnKubeconfig(t, ws.kubeconfig(), servedKubeconfig)
			require.Equal(t, otherBefore, snapshot(t, other.dir))
			wsAfter := snapshot(t, ws.dir)
			delete(wsBefore, "kubeconfig")
			delete(wsAfter, "kubeconfig")
			require.Equal(t, wsBefore, wsAfter)
		})
	}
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

// TestKubeconfigWritersRefuseALinkedDirectory: when the directory of the
// path is a symbolic link, to another checkout, GetKubeConfig and
// ApplyRemoteAccess fail and write nothing there.
// Mutation: open the directory by following the link -> both rows write
// the other checkout -> RED.
func TestKubeconfigWritersRefuseALinkedDirectory(t *testing.T) {
	tests := []struct {
		name    string
		write   func(cfg *v1alpha1.Environment, host, dest string) error
		wantErr func(dest, dir string) string
	}{
		{
			name: "GetKubeConfig",
			write: func(cfg *v1alpha1.Environment, host, dest string) error {
				return GetKubeConfig(logger.NewLogger(), cfg, host, dest)
			},
			wantErr: func(dest, dir string) string {
				return "error writing local file " + dest + ": " + dir + " is a symbolic link"
			},
		},
		{
			name: "ApplyRemoteAccess",
			write: func(cfg *v1alpha1.Environment, _, dest string) error {
				return ApplyRemoteAccess(cfg, "public.example.com", dest)
			},
			wantErr: func(_, dir string) string {
				return "kubeconfig server URL rewrite failed: reading kubeconfig: " + dir + " is a symbolic link"
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, host := kubeconfigHost(t)
			base := t.TempDir()
			other := newCheckout(t, filepath.Join(base, "other"), otherKubeconfig)
			linked := filepath.Join(base, "linked")
			require.NoError(t, os.Symlink(other.dir, linked))
			before := snapshot(t, other.dir)
			dest := filepath.Join(linked, "kubeconfig")

			require.EqualError(t, tc.write(cfg, host, dest), tc.wantErr(dest, linked))

			require.Equal(t, before, snapshot(t, other.dir))
		})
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
// the kubeconfig path, or its directory, with a symbolic link into another
// checkout, no write of GetKubeConfig or ApplyRemoteAccess, over many
// rounds, changes or creates anything in the other checkout or changes the
// unrelated files of its own. Once the swapping stops, the write succeeds.
// The result does not depend on the interleaving: each write either fails
// or replaces the path in the directory it opened.
// Mutations: open the path with O_TRUNC or follow the directory link ->
// some round writes the other checkout -> RED.
func TestKubeconfigWritersStayInTheirDirectory(t *testing.T) {
	const rounds = 200
	writers := []struct {
		name  string
		write func(cfg *v1alpha1.Environment, host, dest string) error
		want  string
	}{
		{
			name: "GetKubeConfig",
			write: func(cfg *v1alpha1.Environment, host, dest string) error {
				return GetKubeConfig(logger.NewLogger(), cfg, host, dest)
			},
			want: servedKubeconfig,
		},
		{
			name: "ApplyRemoteAccess",
			write: func(cfg *v1alpha1.Environment, _, dest string) error {
				return ApplyRemoteAccess(cfg, "public.example.com", dest)
			},
			want: rewrittenKubeconfig,
		},
	}
	swaps := []struct {
		name string
		// step gives ws.dir, or its kubeconfig, its next state; stage is a
		// private directory on the same file system. After the last step
		// the checkout is back in place.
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
		{
			name: "the directory swapped with a link",
			step: func(t *testing.T, ws, other checkout, stage string) func() {
				parked, link := filepath.Join(stage, "dir"), filepath.Join(stage, "link")
				require.NoError(t, os.Symlink(other.dir, link))
				return func() {
					_ = os.Rename(ws.dir, parked)
					_ = os.Rename(link, ws.dir)
					_ = os.Rename(ws.dir, link)
					_ = os.Rename(parked, ws.dir)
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
				requireOwnKubeconfig(t, ws.kubeconfig(), w.want)
			})
		}
	}
}

// TestKubeconfigDirRefusesADirectorySwappedAfterTheOpen: when the
// directory's path is a symbolic link to another checkout as it is opened,
// and a real directory by the time it is checked, the open fails and the
// write leaves the other checkout as it was. The lstat passed in makes the
// swap at that point, between the open and the check.
// Mutation: drop the os.SameFile check -> the write lands in the other
// checkout -> RED.
func TestKubeconfigDirRefusesADirectorySwappedAfterTheOpen(t *testing.T) {
	base := t.TempDir()
	other := newCheckout(t, filepath.Join(base, "other"), otherKubeconfig)
	ws := filepath.Join(base, "ws")
	parked := filepath.Join(base, "parked")
	require.NoError(t, os.Mkdir(parked, 0o750))
	require.NoError(t, os.Symlink(other.dir, ws))
	before := snapshot(t, other.dir)
	swapThenLstat := func(name string) (fs.FileInfo, error) {
		require.NoError(t, os.Remove(ws))
		require.NoError(t, os.Rename(parked, ws))
		return os.Lstat(name)
	}

	d, err := openKubeconfigDirWith(filepath.Join(ws, "kubeconfig"), swapThenLstat)
	if err == nil {
		writeErr := d.replace([]byte(servedKubeconfig), nil)
		d.close()
		require.NoError(t, writeErr)
	}

	require.EqualError(t, err, ws+" changed while it was opened")
	require.Equal(t, before, snapshot(t, other.dir))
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

// TestKubeconfigReplaceChownFailureKeepsTheFile: a chown the system
// refuses fails the replacement with ErrChownFailed and leaves the
// directory as it was, the old kubeconfig and no new file.
// Mutation: skip the chown -> no error and the file replaced -> RED.
func TestKubeconfigReplaceChownFailureKeepsTheFile(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may give a file to any user")
	}
	ws := newCheckout(t, filepath.Join(t.TempDir(), "ws"), "old kubeconfig\n")
	before := snapshot(t, ws.dir)
	d, err := openKubeconfigDir(ws.kubeconfig())
	require.NoError(t, err)
	defer d.close()

	err = d.replace([]byte(servedKubeconfig), &fileOwner{uid: os.Getuid() + 1, gid: os.Getgid()})

	require.ErrorIs(t, err, ErrChownFailed)
	require.Equal(t, before, snapshot(t, ws.dir))
}
