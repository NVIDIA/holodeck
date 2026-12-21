//go:build linux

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
	"crypto/rand"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// publicServer is the server RewriteKubeConfigServer sets in these tests;
// rewrittenKubeconfig holds it.
const publicServer = "https://public.example.com:6443"

// stdoutWriterEnv, set in the environment of the test binary, makes the
// test it runs write the kubeconfig to the path it holds, from the working
// directory the binary starts in, and rewrite its server there, as
// `holodeck get kubeconfig -o <path>` does with remote access on, then
// exit.
const stdoutWriterEnv = "HOLODECK_TEST_WRITE_KUBECONFIG_TO"

// writerPath returns the path stdoutWriterEnv names, and false unless it
// is one of the paths these tests give a writer: the path comes from that
// list, not from the environment.
func writerPath() (string, bool) {
	env := os.Getenv(stdoutWriterEnv)
	for _, p := range []string{"/dev/stdout", "dev/stdout", "stdout", "../dev/stdout"} {
		if p == env {
			return p, true
		}
	}
	return "", false
}

// writeAndExit is the process the tests that redirect standard output run:
// it writes the kubeconfig to path, rewrites its server, and exits 0, or
// prints the error to standard error and exits 1. It exits before the
// testing package prints anything to standard output.
func writeAndExit(path string) {
	err := WriteKubeconfigFile(path, []byte(servedKubeconfig))
	if err == nil {
		err = RewriteKubeConfigServer(path, publicServer)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// requireNothingNewInDev fails the test if /dev holds a file the writer
// would have created there.
func requireNothingNewInDev(t *testing.T) {
	t.Helper()
	found, err := filepath.Glob("/dev/.kubeconfig.*")
	require.NoError(t, err)
	require.Empty(t, found, "files created in /dev")
}

// requireWrittenToRedirectedStdout runs the test named test of this binary
// as the writer of path, in the working directory dir with PWD set to pwd
// when dir is not empty, and with standard output redirected to a new
// kc.yaml of mode 0644, as a shell's `> kc.yaml` makes it. It fails unless
// the writer exits 0, kc.yaml holds the rewritten kubeconfig, written in
// place, mode 0600, /dev/stdout is the link it was, and nothing is new in
// /dev.
func requireWrittenToRedirectedStdout(t *testing.T, test, path, dir, pwd string) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "kc.yaml")
	f, err := os.Create(out) //nolint:gosec // G304: a path under t.TempDir()
	require.NoError(t, err)
	defer f.Close()                          //nolint:errcheck // the child wrote through its own descriptor
	require.NoError(t, os.Chmod(out, 0o644)) //nolint:gosec // G302: the mode a shell gives kc.yaml, which the writer must change
	created, err := os.Lstat(out)
	require.NoError(t, err)
	devBefore, err := os.Lstat("/dev/stdout")
	require.NoError(t, err)

	// os.Args[0] may be relative, as in `./u.test`, and exec would look for
	// it in cmd.Dir; os.Executable is absolute.
	self, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.Command(self, "-test.run=^"+test+"$") //nolint:gosec // G204: the test binary itself
	cmd.Env = append(os.Environ(), stdoutWriterEnv+"="+path)
	if dir != "" {
		cmd.Dir = dir
		cmd.Env = append(cmd.Env, "PWD="+pwd)
	}
	cmd.Stdout = f
	var stderr strings.Builder
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	require.NoError(t, runErr, "standard error: %s", stderr.String())
	requireOwnKubeconfig(t, out, rewrittenKubeconfig)
	written, err := os.Lstat(out)
	require.NoError(t, err)
	require.True(t, os.SameFile(created, written), "kc.yaml was replaced, not written in place")
	devAfter, err := os.Lstat("/dev/stdout")
	require.NoError(t, err)
	require.Equal(t, devBefore.Mode(), devAfter.Mode())
	requireNothingNewInDev(t)
}

// TestKubeconfigWritersWriteTheFileStandardOutputIsRedirectedTo: with
// standard output redirected to a file, as `holodeck get kubeconfig -o
// /dev/stdout > kc.yaml` runs it, the writers write the kubeconfig into
// that file, in place, mode 0600, and read it back from there: /dev/stdout
// stays the link it was, and nothing is created in /dev.
// Mutation: replace /dev/stdout as any other link -> the process fails to
// create its file in /dev, or as root replaces /dev/stdout, and kc.yaml
// stays empty -> RED.
func TestKubeconfigWritersWriteTheFileStandardOutputIsRedirectedTo(t *testing.T) {
	if path, ok := writerPath(); ok {
		writeAndExit(path)
	}
	requireWrittenToRedirectedStdout(t, "TestKubeconfigWritersWriteTheFileStandardOutputIsRedirectedTo", "/dev/stdout", "", "")
}

// TestKubeconfigWritersWriteStdoutNamedFromTheWorkingDirectory: a relative
// path that leads to /dev/stdout is written as /dev/stdout is, into the
// file standard output is redirected to, whether it is taken from /, from
// /dev, from /proc through "..", or from a link to /dev that PWD names.
// Mutations: check the directory as resolved, relative -> every row creates
// its file in /dev, which fails as a user and as root replaces /dev/stdout
// -> RED; make the resolved directory absolute from PWD as written -> the
// link row does the same -> RED.
func TestKubeconfigWritersWriteStdoutNamedFromTheWorkingDirectory(t *testing.T) {
	if path, ok := writerPath(); ok {
		writeAndExit(path)
	}
	tests := []struct {
		name string
		// dir is the working directory; empty for a new link to /dev,
		// which PWD then names.
		dir  string
		path string
	}{
		{name: "dev/stdout from /", dir: "/", path: "dev/stdout"},
		{name: "stdout from /dev", dir: "/dev", path: "stdout"},
		{name: "../dev/stdout from /proc", dir: "/proc", path: "../dev/stdout"},
		{name: "stdout from a link to /dev that PWD names", path: "stdout"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := tc.dir
			if dir == "" {
				dir = filepath.Join(t.TempDir(), "dev")
				require.NoError(t, os.Symlink("/dev", dir))
			}
			requireWrittenToRedirectedStdout(t, "TestKubeconfigWritersWriteStdoutNamedFromTheWorkingDirectory", tc.path, dir, dir)
		})
	}
}

// TestKubeconfigWritersWriteThroughAnOpenDescriptor: a path in /dev/fd,
// /proc/self/fd or /proc/thread-self/fd names a file the process holds
// open. The writers write the kubeconfig into that file, longer before, in
// place, mode 0600 and truncated, and read it back from there; nothing
// else is created in its directory.
// Mutations: replace the path as any other link -> the create in the
// descriptor directory fails -> RED; take only /proc/<pid>/fd for a
// descriptor directory -> the thread's /proc/<pid>/task/<tid>/fd row
// fails -> RED.
func TestKubeconfigWritersWriteThroughAnOpenDescriptor(t *testing.T) {
	tests := []struct {
		name string
		path func(fd uintptr) string
	}{
		{name: "/dev/fd/<n>", path: func(fd uintptr) string { return fmt.Sprintf("/dev/fd/%d", fd) }},
		{name: "/proc/self/fd/<n>", path: func(fd uintptr) string { return fmt.Sprintf("/proc/self/fd/%d", fd) }},
		{name: "/proc/thread-self/fd/<n>", path: func(fd uintptr) string { return fmt.Sprintf("/proc/thread-self/fd/%d", fd) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			out := filepath.Join(dir, "kc.yaml")
			writeFileMode(t, out, staleKubeconfig, 0o644)
			opened, err := os.Lstat(out)
			require.NoError(t, err)
			f, err := os.OpenFile(out, os.O_WRONLY, 0) //nolint:gosec // G304: a path under t.TempDir()
			require.NoError(t, err)
			defer f.Close() //nolint:errcheck // written through another descriptor
			path := tc.path(f.Fd())

			require.NoError(t, WriteKubeconfigFile(path, []byte(servedKubeconfig)))
			require.NoError(t, RewriteKubeConfigServer(path, publicServer))

			requireOwnKubeconfig(t, out, rewrittenKubeconfig)
			written, err := os.Lstat(out)
			require.NoError(t, err)
			require.True(t, os.SameFile(opened, written), "kc.yaml was replaced, not written in place")
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Len(t, entries, 1, "files beside kc.yaml: %v", entries)
		})
	}
}

// TestKubeconfigWritersRefuseADescriptorThatIsNotAFile: /dev/fd/<n> naming
// a FIFO with no writer left is refused by both writers with the same
// message, without waiting for a writer, and the FIFO keeps what is queued
// in it. (A reopened anonymous pipe never waits, so the FIFO is a named
// one.)
// Mutations: drop the regular-file check of the open through the name ->
// the rewrite reads the FIFO and fails to parse it -> RED; open without
// O_NONBLOCK -> the rewrite waits for a writer -> RED.
func TestKubeconfigWritersRefuseADescriptorThatIsNotAFile(t *testing.T) {
	writers := []struct {
		name  string
		write func(path string) error
		// prefix of the error, before the path.
		prefix string
	}{
		{
			name:  "WriteKubeconfigFile",
			write: func(path string) error { return WriteKubeconfigFile(path, []byte(servedKubeconfig)) },
		},
		{
			name:   "RewriteKubeConfigServer",
			write:  func(path string) error { return RewriteKubeConfigServer(path, publicServer) },
			prefix: "reading kubeconfig: ",
		},
	}
	for _, w := range writers {
		t.Run(w.name, func(t *testing.T) {
			fifo := filepath.Join(t.TempDir(), "fifo")
			require.NoError(t, syscall.Mkfifo(fifo, 0o600))
			r, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // G304: a path under t.TempDir()
			require.NoError(t, err)
			defer r.Close()                                                 //nolint:errcheck // read end of a test FIFO
			wr, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // G304: a path under t.TempDir()
			require.NoError(t, err)
			_, err = wr.Write([]byte("queued\n"))
			require.NoError(t, err)
			require.NoError(t, wr.Close())
			path := fmt.Sprintf("/dev/fd/%d", r.Fd())

			done := make(chan error, 1)
			go func() { done <- w.write(path) }()
			var got error
			select {
			case got = <-done:
			case <-time.After(10 * time.Second):
				// Let the blocked open return, so the goroutine ends.
				if f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil { //nolint:gosec // G304: the test's own FIFO
					_ = f.Close()
				}
				<-done //nolint:errcheck // the test fails on the next line
				t.Fatal("the writer waited for a writer of the FIFO")
			}

			require.EqualError(t, got, w.prefix+path+" exists and is not a regular file")
			data, err := io.ReadAll(r)
			require.NoError(t, err)
			require.Equal(t, "queued\n", string(data))
		})
	}
}

// TestWriteKubeconfigFileCreatesNothingInDev: a path in /dev that names
// nothing fails as the open of a missing file does, and nothing is created
// there.
// Mutation: create the kubeconfig as anywhere else -> another error as a
// user, a new file in /dev as root -> RED.
func TestWriteKubeconfigFileCreatesNothingInDev(t *testing.T) {
	path := "/dev/holodeck-test-" + rand.Text()

	err := WriteKubeconfigFile(path, []byte(servedKubeconfig))

	require.EqualError(t, err, "open "+path+": no such file or directory")
	_, statErr := os.Lstat(path)
	require.ErrorIs(t, statErr, fs.ErrNotExist)
	requireNothingNewInDev(t)
}

// TestWriteKubeconfigFileWritesInDevShmAsAnywhere: /dev/shm is a tmpfs
// users write to, not a directory of descriptors. A kubeconfig written in
// it, or in a directory under it, is a new regular file, mode 0600, and a
// symbolic link at the path is replaced, its target left as it was, as in
// any other directory. The test skips without a writable /dev/shm.
// Mutation: treat every directory under /dev as /dev itself -> the new
// file fails as a missing one, and the link is followed and its target
// overwritten -> RED.
func TestWriteKubeconfigFileWritesInDevShmAsAnywhere(t *testing.T) {
	probe, err := os.MkdirTemp("/dev/shm", "holodeck-test-")
	if err != nil {
		t.Skipf("no writable /dev/shm: %v", err)
	}
	require.NoError(t, os.Remove(probe))
	dirs := []struct {
		name string
		// dir returns the directory to write in; private: no other process
		// writes in it, so it must hold nothing but the kubeconfig after.
		dir     func(t *testing.T) string
		private bool
	}{
		{name: "in /dev/shm", dir: func(*testing.T) string { return "/dev/shm" }},
		{name: "in a directory under /dev/shm", private: true, dir: func(t *testing.T) string {
			sub, err := os.MkdirTemp("/dev/shm", "holodeck-test-")
			require.NoError(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(sub) })
			return sub
		}},
	}
	outputs := []struct {
		name string
		// before puts something at path; target is a file elsewhere.
		before func(t *testing.T, path, target string)
	}{
		{name: "a new file", before: func(*testing.T, string, string) {}},
		{name: "a symbolic link to a file elsewhere", before: func(t *testing.T, path, target string) {
			require.NoError(t, os.Symlink(target, path))
		}},
	}
	for _, d := range dirs {
		for _, o := range outputs {
			t.Run(o.name+", "+d.name, func(t *testing.T) {
				dir := d.dir(t)
				path := filepath.Join(dir, "holodeck-test-"+rand.Text())
				t.Cleanup(func() { _ = os.Remove(path) })
				target := filepath.Join(t.TempDir(), "target")
				writeFileMode(t, target, otherKubeconfig, 0o644)
				o.before(t, path, target)

				require.NoError(t, WriteKubeconfigFile(path, []byte(servedKubeconfig)))

				requireOwnKubeconfig(t, path, servedKubeconfig)
				data, err := os.ReadFile(target) //nolint:gosec // G304: a path under t.TempDir()
				require.NoError(t, err)
				require.Equal(t, otherKubeconfig, string(data))
				if d.private {
					entries, err := os.ReadDir(dir)
					require.NoError(t, err)
					require.Len(t, entries, 1, "files beside the kubeconfig: %v", entries)
				}
			})
		}
	}
}
