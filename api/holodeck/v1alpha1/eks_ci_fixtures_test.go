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

package v1alpha1_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
)

// TestEKSCIFixturesValidate loads the env files the real-eks workflow hands
// to a paid run. Each must parse strictly and pass Validate, so a malformed
// fixture fails make test rather than a CI run that creates a cluster first.
// The CLI reads env files leniently and would drop a misspelled key in
// silence. The design pins each variant to one node in us-west-1 (the CI
// account's G quota), and the real spec expects exactly one node, so the
// whole spec.eks is compared.
// Mutations: misspell instanceType as instanceTyp in either file -> RED;
// count 2 -> RED; region us-west-2 -> RED.
func TestEKSCIFixturesValidate(t *testing.T) {
	tests := []struct {
		file string
		want v1alpha1.EKSSpec
	}{
		{
			file: "test_eks.yml",
			want: v1alpha1.EKSSpec{
				Region:     "us-west-1",
				NodeGroups: []v1alpha1.EKSNodeGroupSpec{{Name: "cpu", InstanceType: "t3.medium", Count: 1}},
			},
		},
		{
			file: "test_eks_gpu.yml",
			want: v1alpha1.EKSSpec{
				Region:     "us-west-1",
				NodeGroups: []v1alpha1.EKSNodeGroupSpec{{Name: "gpu", InstanceType: "g4dn.xlarge", Count: 1}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			b, err := os.ReadFile(filepath.Join("..", "..", "..", "tests", "data", tt.file))
			require.NoError(t, err)
			var env v1alpha1.Environment
			require.NoError(t, yaml.UnmarshalStrict(b, &env))
			require.NoError(t, env.Validate())
			require.Equal(t, v1alpha1.ProviderEKS, env.Spec.Provider)
			require.NotNil(t, env.Spec.EKS)
			require.Equal(t, tt.want, *env.Spec.EKS)
		})
	}
}
