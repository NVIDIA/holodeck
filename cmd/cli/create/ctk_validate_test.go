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

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/cmd/cli/create"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// TestCreateRejectsInvalidCTKImageDigest checks that create validates the
// toolkit in its Before hook, for a provider whose Environment.Validate does
// not reach the toolkit: a bad image digest is rejected before an instance
// ID, a cache file or any cloud resource exists.
func TestCreateRejectsInvalidCTKImageDigest(t *testing.T) {
	env := testutil.ValidAWSEnvironment()
	env.Spec.NVIDIAContainerToolkit = v1alpha1.NVIDIAContainerToolkit{
		Install: true,
		Source:  v1alpha1.CTKSourceGit,
		Git: &v1alpha1.CTKGitSpec{
			Ref:         "v1.17.5",
			ImageDigest: "13bccdda-packaging",
		},
	}
	data, err := jyaml.MarshalYAML(env)
	require.NoError(t, err)
	p := filepath.Join(t.TempDir(), "env.yaml")
	require.NoError(t, os.WriteFile(p, data, 0o600))
	dir := t.TempDir()

	err = create.NewCommand(logger.NewLogger()).Run(context.Background(), []string{"create", "-f", p, "-c", dir})
	require.EqualError(t, err, "invalid nvidiaContainerToolkit in "+p+
		`: CTK git imageDigest "13bccdda-packaging" is not sha256:<64 lowercase hex digits>`)

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}
