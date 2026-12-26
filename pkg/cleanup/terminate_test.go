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
package cleanup_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

// TestCleanupTerminatesXenInstances: EC2 refuses SkipOsShutdown for a whole
// request when one of its instances has a Xen type. The cleanup then
// terminates the same instances without the option and deletes the VPC. The
// other run's environment, also on a Xen type, stays intact.
// Mutation: call the EC2 API directly with SkipOsShutdown -> both rows fail
// with OperationNotPermitted -> RED.
func TestCleanupTerminatesXenInstances(t *testing.T) {
	tests := []struct {
		name string
		// extra is the type of a second instance in the VPC, "" for none.
		extra ec2types.InstanceType
	}{
		{name: "unsupported type only"},
		{name: "mixed batch", extra: ec2types.InstanceTypeM5Xlarge},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			f.Store.SeedInstanceTypeXen("m4.xlarge")
			env, foreign := seedSweep(t, f, nil)
			f.Store.Instances[env.instance].InstanceType = ec2types.InstanceTypeM4Xlarge
			f.Store.Instances[foreign.instance].InstanceType = ec2types.InstanceTypeM4Xlarge
			ids := []string{env.instance}
			if tc.extra != "" {
				out, err := f.EC2.RunInstances(t.Context(), &ec2.RunInstancesInput{
					ImageId: aws.String("ami-fake"), InstanceType: tc.extra,
					MinCount: aws.Int32(1), MaxCount: aws.Int32(1), SubnetId: aws.String(env.subnet),
					SecurityGroupIds: []string{env.sg},
					TagSpecifications: []ec2types.TagSpecification{{
						ResourceType: ec2types.ResourceTypeInstance, Tags: sweepTags(mainEnvName, "1"),
					}},
				})
				require.NoError(t, err)
				ids = append(ids, aws.ToString(out.Instances[0].InstanceId))
			}
			slices.Sort(ids)
			c := newSweepCleaner(t, f, serveGitHub(t, finishedRun()))

			require.NoError(t, c.CleanupVPC(t.Context(), env.vpc))

			assert.Equal(t, []string{
				fmt.Sprintf("%v skip=true", ids),
				fmt.Sprintf("%v skip=false", ids),
			}, terminateRequests(f))
			for _, id := range ids {
				assert.Equal(t, ec2types.InstanceStateNameTerminated, f.Store.Instances[id].State.Name, id)
			}
			assert.NotContains(t, f.Store.Vpcs, env.vpc)
			requireIntact(t, f, foreign)
		})
	}
}

// TestCleanupReportsTerminationProtection: termination protection has the
// error code of a refused SkipOsShutdown. The cleanup reports it after one
// request and deletes nothing.
// Mutation: retry on any OperationNotPermitted -> the second request
// terminates the instance -> RED.
func TestCleanupReportsTerminationProtection(t *testing.T) {
	f := awsfake.New()
	env, foreign := seedSweep(t, f, nil)
	f.Store.FailNext("TerminateInstances", &smithy.GenericAPIError{
		Code:    "OperationNotPermitted",
		Message: "The instance may not be terminated. Modify its 'disableApiTermination' instance attribute and try again.",
	})
	c := newSweepCleaner(t, f, serveGitHub(t, finishedRun()))

	err := c.CleanupVPC(t.Context(), env.vpc)

	require.EqualError(t, err, "failed to delete instances: failed to terminate instances: api error OperationNotPermitted: "+
		"The instance may not be terminated. Modify its 'disableApiTermination' instance attribute and try again.")
	assert.Equal(t, []string{fmt.Sprintf("[%s] skip=true", env.instance)}, terminateRequests(f))
	requireIntact(t, f, env)
	requireIntact(t, f, foreign)
}
