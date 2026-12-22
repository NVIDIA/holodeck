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

package cleanup

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Cleanup", func() {

	Describe("safeString", func() {
		It("should return the string value when pointer is not nil", func() {
			value := "test-value"
			result := safeString(&value)
			Expect(result).To(Equal("test-value"))
		})

		It("should return <nil> when pointer is nil", func() {
			result := safeString(nil)
			Expect(result).To(Equal("<nil>"))
		})

		It("should return empty string when value is empty", func() {
			value := ""
			result := safeString(&value)
			Expect(result).To(Equal(""))
		})
	})

	Describe("Input validation patterns", func() {
		Describe("repoPattern", func() {
			DescribeTable("validating repository names",
				func(repo string, shouldMatch bool) {
					result := repoPattern.MatchString(repo)
					Expect(result).To(Equal(shouldMatch))
				},
				Entry("valid simple repo", "owner/repo", true),
				Entry("valid repo with numbers", "owner123/repo456", true),
				Entry("valid repo with dashes", "my-org/my-repo", true),
				Entry("valid repo with underscores", "my_org/my_repo", true),
				Entry("valid repo with dots", "my.org/my.repo", true),
				Entry("valid NVIDIA repo", "NVIDIA/holodeck", true),
				Entry("invalid - no slash", "ownerrepo", false),
				Entry("invalid - double slash", "owner//repo", false),
				Entry("invalid - leading slash", "/owner/repo", false),
				Entry("invalid - trailing slash", "owner/repo/", false),
				Entry("invalid - special chars", "owner/repo@123", false),
				Entry("empty string", "", false),
			)
		})

		Describe("runIDPattern", func() {
			DescribeTable("validating run IDs",
				func(runID string, shouldMatch bool) {
					result := runIDPattern.MatchString(runID)
					Expect(result).To(Equal(shouldMatch))
				},
				Entry("valid numeric ID", "12345", true),
				Entry("valid single digit", "1", true),
				Entry("valid large number", "9876543210", true),
				Entry("invalid - contains letters", "123abc", false),
				Entry("invalid - contains dashes", "123-456", false),
				Entry("invalid - contains spaces", "123 456", false),
				Entry("invalid - empty string", "", false),
				Entry("invalid - negative sign", "-123", false),
			)
		})
	})

})
