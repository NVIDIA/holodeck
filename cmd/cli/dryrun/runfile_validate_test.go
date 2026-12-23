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

package dryrun_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/cmd/cli/dryrun"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// TestDryrunRejectsInvalidRunfile checks that dryrun validates the driver
// runfile in its Before hook, for a provider whose Environment.Validate does
// not reach the driver, before any cloud or SSH call.
func TestDryrunRejectsInvalidRunfile(t *testing.T) {
	env := testutil.ValidAWSEnvironment()
	env.Spec.NVIDIADriver = v1alpha1.NVIDIADriver{
		Install: true,
		Source:  v1alpha1.DriverSourceRunfile,
		Runfile: &v1alpha1.DriverRunfileSpec{
			URL:      "http://download.nvidia.com/driver.run",
			Checksum: "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		},
	}
	data, err := jyaml.MarshalYAML(env)
	require.NoError(t, err)
	p := filepath.Join(t.TempDir(), "env.yaml")
	require.NoError(t, os.WriteFile(p, data, 0o600))

	err = dryrun.NewCommand(logger.NewLogger()).Run(context.Background(), []string{"dryrun", "-f", p})
	require.EqualError(t, err, "invalid nvidiaDriver in "+p+
		`: driver runfile url "http://download.nvidia.com/driver.run" must be an https URL with a host`)
}
