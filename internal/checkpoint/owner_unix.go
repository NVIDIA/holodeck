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
	"fmt"
	"io/fs"
	"syscall"
)

// checkOwned returns an error, which names what, unless info describes a
// directory (dir) or a regular file with one link (!dir) that is not a
// symbolic link, is owned by uid and has mode 0700 (dir) or 0600 (!dir).
func checkOwned(what string, info fs.FileInfo, uid int, dir bool) error {
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symbolic link", what)
	}
	want := fs.FileMode(0o600)
	if dir {
		want = 0o700
		if !info.IsDir() {
			return fmt.Errorf("%s is not a directory", what)
		}
	} else if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", what)
	}
	if perm := info.Mode().Perm(); perm != want || info.Mode()&(fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky) != 0 {
		return fmt.Errorf("%s has mode %04o, want %04o", what, perm, want)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s reports no owner", what)
	}
	if int(st.Uid) != uid {
		return fmt.Errorf("%s is owned by uid %d, want %d", what, st.Uid, uid)
	}
	if !dir && uint64(st.Nlink) != 1 { //nolint:unconvert // Nlink is uint16 on darwin
		return fmt.Errorf("%s has %d links, want 1", what, st.Nlink)
	}
	return nil
}
