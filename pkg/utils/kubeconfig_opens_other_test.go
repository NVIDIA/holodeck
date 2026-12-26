//go:build unix && !linux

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

import "testing"

// watchOpens returns a function that returns false: only Linux reports the
// opens of a file to this test. On macOS a test still sees a read of
// /dev/fd/<n>, for n open only for writing, fail.
func watchOpens(*testing.T, string) func() (fileOpens, bool) {
	return func() (fileOpens, bool) { return fileOpens{}, false }
}
