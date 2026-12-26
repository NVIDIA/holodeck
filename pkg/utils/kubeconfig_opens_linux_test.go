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
	"encoding/binary"
	"errors"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// watchOpens starts counting the opens, reads and closes of the file at
// path, by inotify, and returns a function that stops the count and
// returns it, and true. inotify merges an event with the one before it
// when both are the same, so Read counts runs of reads; an open is always
// followed by its close, so Opened counts every open.
func watchOpens(t *testing.T, path string) func() (fileOpens, bool) {
	t.Helper()
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	require.NoError(t, err)
	mask := uint32(syscall.IN_OPEN | syscall.IN_ACCESS | syscall.IN_CLOSE_WRITE | syscall.IN_CLOSE_NOWRITE)
	if _, err := syscall.InotifyAddWatch(fd, path, mask); err != nil {
		_ = syscall.Close(fd)
		require.NoError(t, err)
	}
	return func() (fileOpens, bool) {
		defer syscall.Close(fd) //nolint:errcheck // the count is read
		var counts fileOpens
		buf := make([]byte, 4096)
		for {
			n, err := syscall.Read(fd, buf)
			if errors.Is(err, syscall.EAGAIN) {
				return counts, true
			}
			require.NoError(t, err)
			for off := 0; off+syscall.SizeofInotifyEvent <= n; {
				// struct inotify_event: wd, mask, cookie, len, then len
				// bytes of name.
				m := binary.NativeEndian.Uint32(buf[off+4:])
				nameLen := binary.NativeEndian.Uint32(buf[off+12:])
				off += syscall.SizeofInotifyEvent + int(nameLen)
				switch {
				case m&syscall.IN_OPEN != 0:
					counts.Opened++
				case m&syscall.IN_ACCESS != 0:
					counts.Read++
				case m&syscall.IN_CLOSE_WRITE != 0:
					counts.ClosedWritten++
				case m&syscall.IN_CLOSE_NOWRITE != 0:
					counts.ClosedUnwritten++
				}
			}
		}
	}
}
