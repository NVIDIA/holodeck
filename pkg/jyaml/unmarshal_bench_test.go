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

package jyaml_test

import (
	"strings"
	"testing"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
)

// BenchmarkUnmarshal decodes Environment documents of several sizes. The
// two 100-template cases differ in script length; the small, malformed,
// coerced and strict cases are controls.
func BenchmarkUnmarshal(b *testing.B) {
	malformed := append(templatesYAML(1, 1), "    - name: broken\n      env: [unclosed\n"...)
	// A bare number in a string field takes the coercing decode path.
	coerced := []byte(strings.Replace(envHeaderYAML, "version: v1.31.1", "version: 1.30", 1))

	cases := []struct {
		name    string
		data    []byte
		strict  bool
		wantErr bool
	}{
		{name: "templates=100/steps=1", data: templatesYAML(100, 1)},
		{name: "templates=100/steps=10", data: templatesYAML(100, 10)},
		{name: "templates=10/steps=1", data: templatesYAML(10, 1)},
		{name: "templates=0", data: []byte(envHeaderYAML)},
		{name: "malformed", data: malformed, wantErr: true},
		{name: "coerced", data: coerced},
		{name: "strict/templates=100/steps=1", data: templatesYAML(100, 1), strict: true},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			decode := jyaml.Unmarshal[v1alpha1.Environment]
			if tc.strict {
				decode = jyaml.UnmarshalStrict[v1alpha1.Environment]
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := decode(tc.data); (err != nil) != tc.wantErr {
					b.Fatalf("decode error = %v, want error %t", err, tc.wantErr)
				}
			}
		})
	}
}
