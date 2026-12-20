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

package scp

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCopyDirToRemoteRefusesFIFO plants a named pipe in the source tree. A
// blocking open of it waits for a writer that never comes, so the upload must
// refuse the pipe promptly instead of hanging.
func TestCopyDirToRemoteRefusesFIFO(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	src := filepath.Join(base, "src")
	writeFile(t, filepath.Join(src, "keep.txt"), "keep")
	fifo := filepath.Join(src, "pipe")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	remote := filepath.Join(base, "remote")
	require.NoError(t, os.MkdirAll(remote, 0o750))
	client := fsPeer(t, remote)

	done := make(chan error, 1)
	go func() { done <- recursiveCommand().copyToRemote(client, src, filepath.Join(remote, "dst")) }()

	select {
	case err := <-done:
		assert.EqualError(t, err, fifo+" is not a regular file")
	case <-time.After(5 * time.Second):
		// Give the blocked open a writer so the copy can return before the
		// temporary directories are removed.
		if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil { //nolint:gosec // test fixture path
			_ = w.Close()
		}
		select {
		case err := <-done:
			t.Logf("copy returned once the FIFO had a writer: %v", err)
		case <-time.After(5 * time.Second):
		}
		t.Fatal("upload of a tree that holds a FIFO did not return within 5s")
	}
	_, err := os.Lstat(filepath.Join(remote, "dst", "pipe"))
	assert.ErrorIs(t, err, fs.ErrNotExist, "the FIFO must not reach the peer")
}

// TestCopyDirFromRemoteRefusesNonRegularEntries plants remote entries that are
// not regular files. Opening a FIFO blocks the remote server and /dev/zero
// never ends, so the download must refuse each entry, or the target of a link,
// before it opens it and before it creates a local file for it.
func TestCopyDirFromRemoteRefusesNonRegularEntries(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		plant func(t *testing.T, entry string)
		// wait bounds the copy; a regression that streams /dev/zero writes
		// until then, so that case waits briefly.
		wait time.Duration
		// release unblocks a copy that is stuck on the entry, so that it
		// returns before the temporary directories are removed.
		release func(entry string, client *sftp.Client)
	}{
		{
			name:    "link to a character device",
			plant:   func(t *testing.T, entry string) { symlink(t, "/dev/zero", entry) },
			wait:    time.Second,
			release: func(_ string, client *sftp.Client) { _ = client.Close() },
		},
		{
			name:  "FIFO",
			plant: func(t *testing.T, entry string) { require.NoError(t, syscall.Mkfifo(entry, 0o600)) },
			wait:  5 * time.Second,
			release: func(entry string, _ *sftp.Client) {
				if w, err := os.OpenFile(entry, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil { //nolint:gosec // test fixture path
					_ = w.Close()
				}
			},
		},
		{
			name:    "link to a directory",
			plant:   func(t *testing.T, entry string) { symlink(t, "..", entry) },
			wait:    5 * time.Second,
			release: func(string, *sftp.Client) {},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			remote := filepath.Join(base, "remote")
			entry := filepath.Join(remote, "src", "entry")
			require.NoError(t, os.MkdirAll(filepath.Dir(entry), 0o750))
			tc.plant(t, entry)
			dst := filepath.Join(base, "dst")
			client := fsPeer(t, remote)

			done := make(chan error, 1)
			go func() { done <- recursiveCommand().copyFromRemote(client, "src", dst) }()

			select {
			case err := <-done:
				assert.EqualError(t, err, "src/entry is not a regular file")
			case <-time.After(tc.wait):
				tc.release(entry, client)
				select {
				case err := <-done:
					t.Logf("copy returned once released: %v", err)
				case <-time.After(5 * time.Second):
				}
				t.Fatalf("download of a remote tree that holds the entry did not return within %s", tc.wait)
			}
			_, err := os.Lstat(filepath.Join(dst, "entry"))
			assert.ErrorIs(t, err, fs.ErrNotExist, "no local file may be created for the entry")
		})
	}
}
