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

// Package eksmock is the mock E2E suite of the eks provider. It is not part
// of package e2e in tests/: that package keeps real credentials for its
// real-aws specs, while this one runs every test isolated from real AWS
// (aws_isolation_test.go).
package eksmock

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestEKSMockE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "EKS Mock E2E")
}
