//go:build !unix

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

import "io/fs"

// otherOwner returns false on non-Unix platforms (Windows, Plan9), which
// have no POSIX ownership model: the kubeconfig keeps the owner the
// platform gives it and its 0600 mode.
func otherOwner(fs.FileInfo) (fileOwner, bool) {
	return fileOwner{}, false
}

// linkCount reports no count on non-Unix platforms.
func linkCount(fs.FileInfo) (uint64, bool) {
	return 0, false
}
