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

package testutil_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// TestValidEKSEnvironment pins the fixture later tasks build on: one CPU node
// group in us-west-2, valid as is. Mutation: drop the node group -> RED.
func TestValidEKSEnvironment(t *testing.T) {
	env := testutil.ValidEKSEnvironment()
	require.Equal(t, "test-eks", env.Name)
	require.Equal(t, v1alpha1.ProviderEKS, env.Spec.Provider)
	require.Equal(t, &v1alpha1.EKSSpec{
		Region:     "us-west-2",
		NodeGroups: []v1alpha1.EKSNodeGroupSpec{{Name: "cpu", InstanceType: "t3.medium", Count: 1}},
	}, env.Spec.EKS)
	require.NoError(t, env.Validate())

	// Each call returns a fresh value, so a test may mutate it freely.
	env.Spec.EKS.NodeGroups[0].Name = "changed"
	require.Equal(t, "cpu", testutil.ValidEKSEnvironment().Spec.EKS.NodeGroups[0].Name)
}
