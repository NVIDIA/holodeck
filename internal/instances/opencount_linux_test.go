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

package instances

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// countOpens runs fn several times and returns, for each file in dir, the
// fewest opens of it seen in one run, keyed by file name; a file some run
// did not open has no entry. The kernel reports the opens through inotify,
// so the count covers every reader of the files, whichever package opens
// them. Opens of dir itself are not counted.
//
// Other processes, such as a malware scanner reading files just written, may
// open the files during a run too. Their opens can only raise a run's count,
// so the fewest opens seen is the number fn makes once one run has none.
func countOpens(t *testing.T, dir string, fn func()) map[string]int {
	t.Helper()
	const runs = 5
	fewest := countOpensOnce(t, dir, fn)
	for range runs - 1 {
		opens := countOpensOnce(t, dir, fn)
		for name, n := range fewest {
			if opens[name] < n {
				fewest[name] = opens[name]
			}
			if fewest[name] == 0 {
				delete(fewest, name)
			}
		}
	}
	return fewest
}

// countOpensOnce runs fn once and returns how many times each file in dir
// was opened while it ran, keyed by file name.
func countOpensOnce(t *testing.T, dir string, fn func()) map[string]int {
	t.Helper()
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	require.NoError(t, err)
	defer func() { _ = syscall.Close(fd) }()
	// The close events are watched too: inotify merges an event into the
	// previous unread one when the two are identical, so without them two
	// opens of one file in a row would be reported as one.
	_, err = syscall.InotifyAddWatch(fd, dir,
		syscall.IN_OPEN|syscall.IN_CLOSE_WRITE|syscall.IN_CLOSE_NOWRITE)
	require.NoError(t, err)

	fn()

	// The kernel queues an open's event before the open returns, so every
	// event of fn is queued by now.
	opens := map[string]int{}
	buf := make([]byte, 64*1024)
	for {
		n, err := syscall.Read(fd, buf)
		if errors.Is(err, syscall.EAGAIN) {
			return opens
		}
		require.NoError(t, err)
		require.Positive(t, n)
		for off := 0; off < n; {
			mask := binary.NativeEndian.Uint32(buf[off+4:])
			nameLen := int(binary.NativeEndian.Uint32(buf[off+12:]))
			start := off + syscall.SizeofInotifyEvent
			require.Zero(t, mask&syscall.IN_Q_OVERFLOW, "the inotify queue overflowed")
			name := string(bytes.TrimRight(buf[start:start+nameLen], "\x00"))
			if mask&syscall.IN_OPEN != 0 && name != "" {
				opens[name]++
			}
			off = start + nameLen
		}
	}
}

// TestCountOpens checks the counter the cache read tests of ListInstances
// rely on: two reads of one file in a row count as two, a file nobody opens
// has no entry, and listing the directory is not counted. Mutation: watch
// IN_OPEN alone -> inotify merges the two opens -> 1.
func TestCountOpens(t *testing.T) {
	dir := t.TempDir()
	read := filepath.Join(dir, "1a2b3c4d.yaml")
	require.NoError(t, os.WriteFile(read, []byte("kind: Environment\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "2b3c4d5e.yaml"), nil, 0o600))

	opens := countOpens(t, dir, func() {
		_, err := os.ReadDir(dir)
		require.NoError(t, err)
		for range 2 {
			_, err := os.ReadFile(read) //nolint:gosec // a file in t.TempDir
			require.NoError(t, err)
		}
	})
	require.Equal(t, map[string]int{"1a2b3c4d.yaml": 2}, opens)
}
