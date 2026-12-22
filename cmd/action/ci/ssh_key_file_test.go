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

package ci

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// TestKeyFileIsCheckedHoldsTheOpenedFileToTheCheck: the SSH key file
// opened is the file checked only if it has the checked file's device and
// inode and is still a regular file. A file system may give the checked
// file's inode number, once the file is removed, to a FIFO made in its
// place, so the FIFO row passes the same FIFO as checked and as opened, as
// such a reuse does; reading it returns nothing without an error.
// Mutations: drop the type check -> the FIFO row RED; drop the device and
// inode comparison -> the row of another file RED.
func TestKeyFileIsCheckedHoldsTheOpenedFileToTheCheck(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, holodeckSSHKey), []byte("synthetic-key-file\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "other"), []byte("synthetic-other-key\n"), 0o600))
	require.NoError(t, syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600))

	tests := []struct {
		name            string
		checked, opened string
		want            bool
	}{
		{name: "the regular file checked", checked: holodeckSSHKey, opened: holodeckSSHKey, want: true},
		{name: "a FIFO with the checked file's device and inode", checked: "fifo", opened: "fifo", want: false},
		{name: "another regular file", checked: holodeckSSHKey, opened: "other", want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			checked, err := os.Lstat(filepath.Join(dir, tc.checked))
			require.NoError(t, err)
			opened, err := os.Lstat(filepath.Join(dir, tc.opened))
			require.NoError(t, err)

			require.Equal(t, tc.want, keyFileIsChecked(checked, opened))
		})
	}
}

const (
	// keyFileContent is the SSH key file a swapped read starts from.
	keyFileContent = "synthetic-key-file\n"
	// otherFileContent is the file outside the workspace a swap may link.
	otherFileContent = "synthetic-other-key\n"
)

// swappedRead is a read of the SSH key file in a new workspace, changed by
// a swap after its check and before its open.
type swappedRead struct {
	keyFile, otherFile string
	key                []byte
	err                error
}

// readSwapped writes keyFileContent to the SSH key file of a new workspace
// and otherFileContent to otherFile outside it, then reads the key file
// with swap run after the check and before the open. swap runs on the
// goroutine that reads, where a failed require would not stop the test, so
// it returns its error, which fails the test once the read returns. An
// open that waits on a FIFO fails the test after 10s.
func readSwapped(t *testing.T, swap func(keyFile, otherFile string) error) swappedRead {
	t.Helper()
	a := newActionRun(t, testutil.ValidAWSEnvironment())
	r := swappedRead{keyFile: filepath.Join(a.ws, holodeckSSHKey), otherFile: filepath.Join(t.TempDir(), "other")}
	require.NoError(t, os.WriteFile(r.keyFile, []byte(keyFileContent), 0o600))
	require.NoError(t, os.WriteFile(r.otherFile, []byte(otherFileContent), 0o600))
	var swapErr error
	a.r.beforeOpenKeyFile = func() { swapErr = swap(r.keyFile, r.otherFile) }

	done := make(chan struct{})
	go func() {
		r.key, r.err = a.r.readSSHKey()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		// Let the blocked open return, so the goroutine ends.
		if f, err := os.OpenFile(r.keyFile, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil { //nolint:gosec // G304: a path under t.TempDir()
			_ = f.Close()
		}
		<-done
		require.NoError(t, swapErr)
		t.Fatalf("the open of the SSH key file waited on the FIFO, then returned %v", r.err)
	}
	require.NoError(t, swapErr)
	return r
}

// replaceWithFIFO removes the file at path and makes a FIFO in its place.
func replaceWithFIFO(path string) error {
	if err := os.Remove(path); err != nil {
		return err
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		return &os.PathError{Op: "mkfifo", Path: path, Err: err}
	}
	return nil
}

// requireRefused fails the test unless r failed as a read of a key file
// that changed while it was opened: no key, the file swapped in left in
// place and the file outside the workspace unchanged.
func requireRefused(t *testing.T, r swappedRead) {
	t.Helper()
	require.EqualError(t, r.err, "ssh key file "+holodeckSSHKey+" changed while it was opened")
	require.Nil(t, r.key)
	_, err := os.Lstat(r.keyFile)
	require.NoError(t, err, "the file swapped in was removed")
	other, err := os.ReadFile(r.otherFile)
	require.NoError(t, err)
	require.Equal(t, otherFileContent, string(other))
}

// TestReadSSHKeyRefusesAFileSwappedAfterTheCheck: when the SSH key file in
// the workspace is replaced after it is checked and before it is opened,
// by a hard link to another file or by a FIFO, the read fails, returns no
// key and removes nothing. Unchanged, the key file is read and removed.
// Mutations: drop the comparison -> both swap rows RED; open without
// O_NONBLOCK -> the FIFO row waits -> RED after the bound.
func TestReadSSHKeyRefusesAFileSwappedAfterTheCheck(t *testing.T) {
	t.Run("nothing swapped", func(t *testing.T) {
		r := readSwapped(t, func(string, string) error { return nil })

		require.NoError(t, r.err)
		require.Equal(t, keyFileContent, string(r.key))
		_, err := os.Lstat(r.keyFile)
		require.ErrorIs(t, err, os.ErrNotExist, "the SSH key file was not removed")
	})
	t.Run("a hard link to another file", func(t *testing.T) {
		requireRefused(t, readSwapped(t, func(keyFile, otherFile string) error {
			if err := os.Remove(keyFile); err != nil {
				return err
			}
			return os.Link(otherFile, keyFile)
		}))
	})
	t.Run("a FIFO", func(t *testing.T) {
		requireRefused(t, readSwapped(t, func(keyFile, _ string) error { return replaceWithFIFO(keyFile) }))
	})
}

// TestReadSSHKeyRefusesAFIFOWithTheKeyFileInode: a file system such as
// ext4 gives the removed key file's inode number to the FIFO made in its
// place, so the file opened has the checked file's device and inode, and
// only the type check on the opened file refuses it. The test retries
// until the FIFO takes the inode number, and skips where the file system
// never gives it, such as tmpfs; each read is refused all the same.
// Mutations: compare the device and inode only, or check the type of the
// checked file -> RED where the inode number is reused.
func TestReadSSHKeyRefusesAFIFOWithTheKeyFileInode(t *testing.T) {
	const attempts = 10
	for range attempts {
		var took bool
		r := readSwapped(t, func(keyFile, _ string) error {
			checked, err := os.Lstat(keyFile)
			if err != nil {
				return err
			}
			if err := replaceWithFIFO(keyFile); err != nil {
				return err
			}
			fifo, err := os.Lstat(keyFile)
			if err != nil {
				return err
			}
			took = os.SameFile(checked, fifo)
			return nil
		})

		requireRefused(t, r)
		if took {
			return
		}
	}
	t.Skipf("the file system gave the FIFO a new inode number in each of %d attempts", attempts)
}
