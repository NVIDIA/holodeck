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

package envcache_test

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/pkg/provider/envcache"
)

// TestWriteModeIgnoresUmask: the cache is mode 0600 even under a umask that
// would leave a new file 0400. The umask is per process, so this test does
// not run in parallel.
// Mutation: drop the Chmod of the temp file -> the cache is 0400 -> RED.
func TestWriteModeIgnoresUmask(t *testing.T) {
	// The directory is made before the umask, which would make it 0500.
	path := filepath.Join(t.TempDir(), "env.yaml")
	old := syscall.Umask(0o277)
	t.Cleanup(func() { syscall.Umask(old) })

	require.NoError(t, envcache.Write(&v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "env1"}}, path))

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}
