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

package checkpoint

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestOpenedIsCheckedHoldsTheOpenedFileToTheChecks: what an open returned
// is what was checked only if it has the checked file's or directory's
// device and inode and still passes the checks: an owner-only regular file
// with one link, or an owner-only directory. A file system may give the
// inode number of a removed file or directory to the next one it creates,
// so the rows of a changed file pass the same file as checked and as
// opened, as such a reuse does.
// Mutations: compare only the device and inode -> every row of a changed
// file RED; drop the device and inode comparison -> the rows of another
// file and another directory RED.
func TestOpenedIsCheckedHoldsTheOpenedFileToTheChecks(t *testing.T) {
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	file := func(name string, mode fs.FileMode) {
		require.NoError(t, os.WriteFile(path(name), []byte(name), mode))
		require.NoError(t, os.Chmod(path(name), mode))
	}
	directory := func(name string, mode fs.FileMode) {
		require.NoError(t, os.Mkdir(path(name), mode))
		require.NoError(t, os.Chmod(path(name), mode))
	}
	file("file", 0o600)
	file("other", 0o600)
	file("linked", 0o600)
	require.NoError(t, os.Link(path("linked"), path("second-link")))
	file("readable", 0o644)
	file("executable", 0o700)
	require.NoError(t, syscall.Mkfifo(path("fifo"), 0o600))
	directory("dir", 0o700)
	directory("other-dir", 0o700)
	directory("open-dir", 0o755)
	uid := os.Geteuid()

	tests := []struct {
		name            string
		checked, opened string
		uid             int
		dir             bool
		want            bool
	}{
		{name: "the owner-only file with one link checked", checked: "file", opened: "file", uid: uid, want: true},
		{name: "another owner-only file with one link", checked: "file", opened: "other", uid: uid},
		{name: "a FIFO with the checked file's device and inode", checked: "fifo", opened: "fifo", uid: uid},
		{name: "a file with a second link, with the checked file's device and inode", checked: "linked", opened: "linked", uid: uid},
		{name: "a file readable by others, with the checked file's device and inode", checked: "readable", opened: "readable", uid: uid},
		{name: "a file of another owner, with the checked file's device and inode", checked: "file", opened: "file", uid: uid + 1},
		{name: "a directory with the checked file's device and inode", checked: "dir", opened: "dir", uid: uid},
		{name: "the owner-only directory checked", checked: "dir", opened: "dir", uid: uid, dir: true, want: true},
		{name: "another owner-only directory", checked: "dir", opened: "other-dir", uid: uid, dir: true},
		{name: "a directory readable by others, with the checked directory's device and inode", checked: "open-dir", opened: "open-dir", uid: uid, dir: true},
		{name: "a directory of another owner, with the checked directory's device and inode", checked: "dir", opened: "dir", uid: uid + 1, dir: true},
		{name: "a file of mode 0700 with the checked directory's device and inode", checked: "executable", opened: "executable", uid: uid, dir: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			checked, err := os.Lstat(path(tc.checked))
			require.NoError(t, err)
			opened, err := os.Lstat(path(tc.opened))
			require.NoError(t, err)

			require.Equal(t, tc.want, openedIsChecked(checked, opened, tc.uid, tc.dir))
		})
	}
}

// TestReadFileRefusesAFileChangedAfterTheCheck: when a checkpoint file
// passes its checks and is then, before it is opened, given a second link,
// made readable by others, or replaced by a FIFO, ReadFile fails without
// waiting and returns nothing.
// Mutations: compare only the device and inode of the file opened -> the
// second-link and readable rows read the file -> RED; open without
// O_NONBLOCK -> the FIFO row waits for a writer -> RED.
// tmpfs gives the FIFO a new inode, so there the FIFO row guards only
// O_NONBLOCK; TestOpenedIsCheckedHoldsTheOpenedFileToTheChecks covers the
// file type check whatever the file system.
func TestReadFileRefusesAFileChangedAfterTheCheck(t *testing.T) {
	tests := []struct {
		name   string
		change func(path, base string) error
	}{
		{name: "given a second link", change: func(path, base string) error {
			return os.Link(path, filepath.Join(base, "second-link"))
		}},
		{name: "made readable by others", change: func(path, _ string) error {
			return os.Chmod(path, 0o644) //nolint:gosec // G302: the change under test
		}},
		{name: "replaced by a FIFO", change: func(path, _ string) error {
			if err := os.Remove(path); err != nil {
				return err
			}
			return syscall.Mkfifo(path, 0o600)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, base := newStore(t)
			c, err := s.Create(binding())
			require.NoError(t, err)
			defer c.Close() //nolint:errcheck // closes the directory handle
			require.NoError(t, c.WriteFile(EnvironmentFile, []byte("environment\n")))
			path := filepath.Join(dirOf(base, handle), EnvironmentFile)
			var changeErr error
			c.beforeOpen = func(name string) {
				if name == EnvironmentFile {
					changeErr = tc.change(path, base)
				}
			}

			data, err := readFileWithin(t, c, EnvironmentFile, path, 5*time.Second)

			require.NoError(t, changeErr)
			require.EqualError(t, err, "checkpoint file "+EnvironmentFile+" changed while it was opened")
			require.Nil(t, data)
		})
	}
}

// TestOpenRefusesADirectoryChangedAfterTheCheck: when the store directory
// or a checkpoint directory passes its checks and is then made readable by
// others before it is opened, Open fails.
// Mutation: compare only the device and inode of the directory opened ->
// both rows open the checkpoint -> RED.
func TestOpenRefusesADirectoryChangedAfterTheCheck(t *testing.T) {
	tests := []struct {
		name string
		path func(base string) string
		mode fs.FileMode
	}{
		{name: StoreDir, path: func(base string) string { return filepath.Join(base, StoreDir) }, mode: 0o711},
		{name: handle, path: func(base string) string { return dirOf(base, handle) }, mode: 0o755},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, base := newStore(t)
			c, err := s.Create(binding())
			require.NoError(t, err)
			require.NoError(t, c.Close())
			var changeErr error
			s.beforeOpen = func(name string) {
				if name == tc.name {
					changeErr = os.Chmod(tc.path(base), tc.mode)
				}
			}

			c, err = s.Open(handle)
			if err == nil {
				_ = c.Close()
			}

			require.NoError(t, changeErr)
			require.EqualError(t, err, "checkpoint directory "+tc.name+" changed while it was opened")
		})
	}
}

// readFileWithin returns c.ReadFile(name), and fails the test when the read
// takes longer than limit, as an open of a FIFO at path that waits for a
// writer does. It then opens the FIFO for writing so that the read ends.
func readFileWithin(t *testing.T, c *Checkpoint, name, path string, limit time.Duration) ([]byte, error) {
	t.Helper()
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, err := c.ReadFile(name)
		done <- result{data, err}
	}()
	select {
	case r := <-done:
		return r.data, r.err
	case <-time.After(limit):
	}
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		// O_NONBLOCK: the open fails with ENXIO until a reader waits.
		w, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // G304: a path under t.TempDir()
		if err == nil {
			_ = w.Close()
			break
		}
	}
	select {
	case <-done:
	case <-time.After(limit):
	}
	t.Fatalf("ReadFile(%s) waited more than %v", name, limit)
	return nil, nil
}
