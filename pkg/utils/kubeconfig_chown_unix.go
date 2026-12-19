//go:build unix

/*
 * Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 */

package utils

import (
	"io/fs"
	"os"
	"syscall"
)

// otherOwner returns the owner and group of info, and true, when the
// calling process's user is not its owner. In the GitHub Actions container
// info is the bind-mounted workspace, owned by the runner user, and a
// kubeconfig given to that owner can be read by the steps after the Action,
// which run as that user, not as the Action container's root.
//
// It returns false when the calling user already owns info, which covers
// normal CLI use where the user runs holodeck as themselves.
func otherOwner(info fs.FileInfo) (fileOwner, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileOwner{}, false
	}
	if int(st.Uid) == os.Getuid() {
		return fileOwner{}, false
	}
	return fileOwner{uid: int(st.Uid), gid: int(st.Gid)}, true
}

// linkCount returns the number of hard links info reports, and true.
func linkCount(info fs.FileInfo) (uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Nlink), true //nolint:unconvert // Nlink is uint16 on darwin
}
