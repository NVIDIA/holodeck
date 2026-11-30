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

	"github.com/NVIDIA/holodeck/cmd/cli/dryrun"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// TestDryrunRejectsInvalidEKSEnv checks that dryrun runs Validate in its
// Before hook and names the failing field. Mutation: remove the Validate call
// from the Before hook -> RED.
func TestDryrunRejectsInvalidEKSEnv(t *testing.T) {
	env := testutil.ValidEKSEnvironment()
	env.Spec.EKS.NodeGroups = nil
	data, err := jyaml.MarshalYAML(env)
	require.NoError(t, err)
	p := filepath.Join(t.TempDir(), "env.yaml")
	require.NoError(t, os.WriteFile(p, data, 0o600))

	err = dryrun.NewCommand(logger.NewLogger()).Run(context.Background(), []string{"dryrun", "-f", p})
	require.EqualError(t, err, "invalid environment in "+p+": spec.eks.nodeGroups must have at least one entry")
}
