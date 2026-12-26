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

package aws_test

import (
	"context"
	"testing"

	internalaws "github.com/NVIDIA/holodeck/internal/aws"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
)

// TestCallerAccountRefusesAnEmptyAccount: CallerAccount returns an error,
// not an empty account, when GetCallerIdentity reports none. Create would
// record an empty account, and Delete takes a cache file without an
// account for one from an earlier holodeck.
//
// Mutation: drop the empty-account check -> RED.
func TestCallerAccountRefusesAnEmptyAccount(t *testing.T) {
	f := awsfake.New()
	f.Store.SetAccount("")

	account, err := internalaws.CallerAccount(context.Background(), f.STS)

	const want = "get caller identity: the response has no account"
	if err == nil || err.Error() != want {
		t.Errorf("CallerAccount error = %v, want %q", err, want)
	}
	if account != "" {
		t.Errorf("CallerAccount account = %q, want none", account)
	}
}
