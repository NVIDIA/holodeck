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

	"github.com/stretchr/testify/require"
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
