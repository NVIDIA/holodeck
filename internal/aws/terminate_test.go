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
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"

	internalaws "github.com/NVIDIA/holodeck/internal/aws"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
)

// TestTerminateInstances pins each request TerminateInstances sends and the
// error it returns.
// Mutation: drop the retry -> the Xen rows are RED; retry on any
// OperationNotPermitted -> the "termination protection" row sends a second
// request -> RED; match the message without the code -> the "same text under
// another code" row is RED; return the first error after a failed retry ->
// the "retry fails" row is RED; look for the API error in err itself and not
// in the errors it wraps -> the Xen rows are RED.
func TestTerminateInstances(t *testing.T) {
	const (
		nitro = "m5.xlarge"
		xen   = "m4.xlarge"
	)
	protected := &smithy.GenericAPIError{
		Code: "OperationNotPermitted",
		Message: "The instance 'i-a' may not be terminated. Modify its 'disableApiTermination' " +
			"instance attribute and try again.",
	}
	unsupportedText := "SkipOsShutdown is not supported on Xen instance types."
	tests := []struct {
		name string
		// types maps each instance to its type; ids is the call's argument.
		types map[string]string
		ids   []string
		// failures are the errors of the first requests; nil lets one through.
		failures []error
		requests []string
		wantErr  string
	}{
		{
			name:     "supported types only",
			types:    map[string]string{"i-a": nitro, "i-b": nitro},
			ids:      []string{"i-a", "i-b"},
			requests: []string{"[i-a i-b] skip=true"},
		},
		{
			name:     "unsupported types only",
			types:    map[string]string{"i-a": xen, "i-b": xen},
			ids:      []string{"i-a", "i-b"},
			requests: []string{"[i-a i-b] skip=true", "[i-a i-b] skip=false"},
		},
		{
			name:     "mixed batch, an instance outside it stays",
			types:    map[string]string{"i-a": nitro, "i-b": xen, "i-other": xen},
			ids:      []string{"i-a", "i-b"},
			requests: []string{"[i-a i-b] skip=true", "[i-a i-b] skip=false"},
		},
		{
			name:     "termination protection",
			types:    map[string]string{"i-a": nitro, "i-b": nitro},
			ids:      []string{"i-a", "i-b"},
			failures: []error{protected},
			requests: []string{"[i-a i-b] skip=true"},
			wantErr: "api error OperationNotPermitted: The instance 'i-a' may not be terminated. " +
				"Modify its 'disableApiTermination' instance attribute and try again.",
		},
		{
			name:     "termination protection, wrapped as ec2.Client does",
			types:    map[string]string{"i-a": nitro, "i-b": nitro},
			ids:      []string{"i-a", "i-b"},
			failures: []error{awsfake.EC2Error("TerminateInstances", protected)},
			requests: []string{"[i-a i-b] skip=true"},
			wantErr: "operation error EC2: TerminateInstances, https response error StatusCode: 400, " +
				"RequestID: fake-request-id, api error OperationNotPermitted: The instance 'i-a' may not be " +
				"terminated. Modify its 'disableApiTermination' instance attribute and try again.",
		},
		{
			name:     "same text under another code",
			types:    map[string]string{"i-a": nitro},
			ids:      []string{"i-a"},
			failures: []error{&smithy.GenericAPIError{Code: "UnauthorizedOperation", Message: unsupportedText}},
			requests: []string{"[i-a] skip=true"},
			wantErr:  "api error UnauthorizedOperation: SkipOsShutdown is not supported on Xen instance types.",
		},
		{
			name:     "retry fails",
			types:    map[string]string{"i-a": xen},
			ids:      []string{"i-a"},
			failures: []error{nil, protected},
			requests: []string{"[i-a] skip=true", "[i-a] skip=false"},
			wantErr: "api error OperationNotPermitted: The instance 'i-a' may not be terminated. " +
				"Modify its 'disableApiTermination' instance attribute and try again.",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			f.Store.SeedInstanceTypeXen(xen)
			for id, instanceType := range tc.types {
				f.Store.Instances[id] = &ec2types.Instance{
					InstanceId: aws.String(id), InstanceType: ec2types.InstanceType(instanceType),
					State: &ec2types.InstanceState{Name: ec2types.InstanceStateNameRunning},
				}
			}
			for _, failure := range tc.failures {
				f.Store.FailNext("TerminateInstances", failure)
			}

			err := internalaws.TerminateInstances(t.Context(), f.EC2, tc.ids)

			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.wantErr)
			}
			var requests []string
			for _, in := range f.Store.Inputs("TerminateInstances") {
				req := in.(*ec2.TerminateInstancesInput)
				requests = append(requests, fmt.Sprintf("%v skip=%t", req.InstanceIds, aws.ToBool(req.SkipOsShutdown)))
			}
			require.Equal(t, tc.requests, requests)
			for id := range tc.types {
				want := ec2types.InstanceStateNameRunning
				if tc.wantErr == "" && id != "i-other" {
					want = ec2types.InstanceStateNameTerminated
				}
				require.Equal(t, want, f.Store.Instances[id].State.Name, id)
			}
		})
	}
}
