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

package create_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/cmd/cli/create"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// TestCreateRejectsUnpinnedCalico checks that create rejects a Calico
// release it cannot pin in its Before hook, for a provider whose
// Environment.Validate does not reach Kubernetes: before an instance ID, a
// cache file or any cloud resource exists.
func TestCreateRejectsUnpinnedCalico(t *testing.T) {
	env := testutil.ValidAWSEnvironment()
	env.Spec.Kubernetes.Install = true
	env.Spec.Kubernetes.CalicoVersion = "v3.30.0"
	data, err := jyaml.MarshalYAML(env)
	require.NoError(t, err)
	p := filepath.Join(t.TempDir(), "env.yaml")
	require.NoError(t, os.WriteFile(p, data, 0o600))
	dir := t.TempDir()

	err = create.NewCommand(logger.NewLogger()).Run(context.Background(), []string{"create", "-f", p, "-c", dir})
	require.EqualError(t, err, "invalid kubernetes in "+p+
		": kubernetes CalicoVersion v3.30.0 requires CalicoOperatorSHA256 and CalicoCustomResourcesSHA256")

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}
