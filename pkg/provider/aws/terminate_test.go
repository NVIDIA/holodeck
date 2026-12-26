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
package aws

import (
	"fmt"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
)

// terminateRequests returns each TerminateInstances request the fake
// recorded, as its sorted instance IDs and its SkipOsShutdown.
func terminateRequests(f *awsfake.Fake) []string {
	var out []string
	for _, in := range f.Store.Inputs("TerminateInstances") {
		req := in.(*ec2.TerminateInstancesInput)
		out = append(out, fmt.Sprintf("%v skip=%t", slices.Sorted(slices.Values(req.InstanceIds)), aws.ToBool(req.SkipOsShutdown)))
	}
	return out
}

// TestDelete_XenInstances: EC2 refuses SkipOsShutdown for a whole request
// when one of its instances has a Xen type. Delete then terminates the same
// instances without the option and deletes the rest. Another environment,
// also on a Xen type, stays as it was.
// Mutation: call the EC2 API directly with SkipOsShutdown -> both rows fail
// with OperationNotPermitted -> RED.
func TestDelete_XenInstances(t *testing.T) {
	xenNode := func(name string) v1alpha1.Environment {
		env := singleNodeEnv(name)
		env.Spec.Type = "m4.xlarge"
		return env
	}
	tests := []struct {
		name string
		own  v1alpha1.Environment
		ids  func(t *testing.T, cacheFile string) []string
	}{
		{
			name: "single node of an unsupported type",
			own:  xenNode("own-single"),
			ids: func(t *testing.T, cacheFile string) []string {
				return []string{cacheProps(t, cacheFile)[InstanceID]}
			},
		},
		{
			name: "cluster with mixed types",
			own: func() v1alpha1.Environment {
				env := haClusterEnv("own-ha-cluster")
				env.Spec.Cluster.ControlPlane.InstanceType = "m4.xlarge"
				return env
			}(),
			ids: clusterInstanceIDs,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := awsfake.New()
			f.Store.SeedInstanceTypeXen("m4.xlarge")
			createEnv(t, f, xenNode("foreign-single"))
			foreign := liveResources(f)
			ownCache := createEnv(t, f, tt.own)
			ids := tt.ids(t, ownCache)

			require.NoError(t, newDeleteTestProvider(t, f, tt.own, ownCache).Delete())

			assert.Equal(t, []string{
				fmt.Sprintf("%v skip=true", ids),
				fmt.Sprintf("%v skip=false", ids),
			}, terminateRequests(f))
			assertLive(t, f, foreign, "after delete")
		})
	}
}

// TestDelete_ReportsTerminationProtection: termination protection has the
// error code of a refused SkipOsShutdown. Delete repeats the same request as
// for any other error, never sends one without the option, and reports it.
// Mutation: retry on any OperationNotPermitted -> a request without the
// option terminates the instance -> RED.
func TestDelete_ReportsTerminationProtection(t *testing.T) {
	f := awsfake.New()
	own := singleNodeEnv("own-single")
	ownCache := createEnv(t, f, own)
	before := liveResources(f)
	id := cacheProps(t, ownCache)[InstanceID]
	for range maxRetries {
		f.Store.FailNext("TerminateInstances", &smithy.GenericAPIError{
			Code:    "OperationNotPermitted",
			Message: "The instance may not be terminated. Modify its 'disableApiTermination' instance attribute and try again.",
		})
	}

	err := newDeleteTestProvider(t, f, own, ownCache).Delete()

	require.EqualError(t, err, "error destroying AWS resources: failed to delete EC2 instances: error terminating instances: "+
		"api error OperationNotPermitted: The instance may not be terminated. "+
		"Modify its 'disableApiTermination' instance attribute and try again.")
	assert.Equal(t, slices.Repeat([]string{fmt.Sprintf("[%s] skip=true", id)}, maxRetries), terminateRequests(f))
	assertLive(t, f, before, "after refused delete")
}
