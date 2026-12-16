//go:build !linux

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

import "testing"

// countOpens skips the test: it counts opens through inotify, which only
// Linux has, so the cache read counts of ListInstances are checked on Linux.
func countOpens(t *testing.T, _ string, _ func()) map[string]int {
	t.Helper()
	t.Skip("counting file opens needs inotify (Linux only)")
	return nil
}
