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

package ci

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/checkpoint"
	awsprovider "github.com/NVIDIA/holodeck/pkg/provider/aws"
)

// requireKeyGoneRecordKept fails unless the checkpoint of a's main phase
// holds no SSH key and still records the environment named name, active,
// so that a later delete can find what to delete.
func requireKeyGoneRecordKept(t *testing.T, a *actionRun, name string) {
	t.Helper()
	require.NoFileExists(t, filepath.Join(a.checkpointDir(), sshKeyFileName))
	cp, err := checkpoint.NewStore(a.home).Open(a.handle())
	require.NoError(t, err)
	defer cp.Close() //nolint:errcheck // read-only
	require.False(t, cp.Deleted())
	require.Equal(t, name, cp.Binding().Name)
	require.NoError(t, cp.CheckFile(checkpoint.EnvironmentFile))
}

// restageKey puts an SSH key back into the checkpoint of a's main phase,
// as a main phase stopped between staging the key and removing it, for
// example by a cancelled job, leaves it.
func restageKey(t *testing.T, a *actionRun) {
	t.Helper()
	path := filepath.Join(a.checkpointDir(), sshKeyFileName)
	require.NoError(t, os.WriteFile(path, []byte("synthetic-private-key"), 0o600))
}

// unloadableAWSConfig makes any AWS config load fail: AWS_PROFILE names a
// profile that the empty config and credentials files do not have.
func unloadableAWSConfig(t *testing.T) {
	t.Helper()
	empty := filepath.Join(t.TempDir(), "empty")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))
	t.Setenv("AWS_CONFIG_FILE", empty)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", empty)
	t.Setenv("AWS_PROFILE", "holodeck-missing-profile")
}

// denied is the error AWS returns for a request the caller may not make.
var denied = &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}

// terminateDenied is the error of an aws delete whose TerminateInstances
// requests the account denies.
const terminateDenied = "error destroying AWS resources: failed to delete EC2 instances: " +
	"error terminating instances: api error AccessDenied: denied"

// awsTries is how many times the aws provider sends a delete request
// before it gives up.
const awsTries = 10

// failEveryTry makes the next awsTries calls to method fail with err, so
// that one delete request of the aws provider fails.
func failEveryTry(a *actionRun, method string, err error) {
	for range awsTries {
		a.f.Store.FailNext(method, err)
	}
}

// TestActionMainPhaseRemovesStagedKey: the main phase removes the SSH key
// it staged once provisioning ends, whether the environment is ready or
// its rollback is denied; the record stays, and the post phase deletes
// what it records.
// Mutations: remove the key only when the main phase succeeds -> the
// denied rollback row RED; never remove it -> both rows RED.
func TestActionMainPhaseRemovesStagedKey(t *testing.T) {
	tests := []struct {
		name string
		// fail makes the main phase fail; nil lets it succeed.
		fail    func(t *testing.T, a *actionRun)
		wantErr func(props map[string]string) string
	}{
		{name: "the environment is ready"},
		{
			name: "provisioning fails and the rollback is denied",
			fail: func(t *testing.T, a *actionRun) {
				a.r.provision = func(*v1alpha1.Environment, string, string, string) error {
					return errors.New("injected: ssh handshake failed")
				}
				failEveryTry(a, "TerminateInstances", denied)
			},
			wantErr: func(props map[string]string) string {
				return "injected: ssh handshake failed\nfailed to delete environment: " + terminateDenied
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newEC2Run(t)
			if tc.fail != nil {
				tc.fail(t, a)
			}

			err := a.create()

			env := a.recorded()
			props := properties(env)
			if tc.wantErr != nil {
				require.EqualError(t, err, tc.wantErr(props))
			} else {
				require.NoError(t, err)
			}
			requireKeyGoneRecordKept(t, a, env.Name)
			from := a.f.Store.CallCount()

			require.NoError(t, a.post())

			requireCalls(t, ec2Teardown(props), deleteCalls(a.f, from))
			require.True(t, a.f.Store.Empty(), "resources left: %v", a.f.Store.ResourceCounts())
			require.NoDirExists(t, a.checkpointDir())
		})
	}
}

// TestActionPostRemovesStagedKey: a post phase that finds an SSH key in
// the checkpoint, as a main phase stopped before removing it leaves it,
// removes it whether the delete fails before any request, is denied, or
// stops partway. The record stays active, and a later post phase, once the
// failure is gone, deletes what it records.
// Mutations: remove the key only when the delete succeeds -> every row
// RED; remove the whole checkpoint on a failure -> the retry deletes
// nothing -> RED.
func TestActionPostRemovesStagedKey(t *testing.T) {
	tests := []struct {
		name string
		// fail makes the next post phase fail; restore undoes it.
		fail    func(t *testing.T, a *actionRun)
		restore func(t *testing.T, a *actionRun)
		wantErr func(props map[string]string) string
		// afterFail checks what the failed post phase deleted; nil means
		// nothing.
		afterFail func(t *testing.T, a *actionRun, props map[string]string)
	}{
		{
			name: "the AWS config does not load",
			fail: func(t *testing.T, a *actionRun) {
				a.r.sts = nil
				unloadableAWSConfig(t)
			},
			restore: func(t *testing.T, a *actionRun) {
				a.r.sts = a.f.STS
				unset(t, "AWS_PROFILE")
			},
			wantErr: func(map[string]string) string {
				return "get the AWS account: failed to get shared config profile, holodeck-missing-profile"
			},
		},
		{
			name: "the account lookup is denied",
			fail: func(t *testing.T, a *actionRun) {
				a.f.Store.FailNext("GetCallerIdentity", denied)
			},
			wantErr: func(map[string]string) string {
				return "get the AWS account: get caller identity: api error AccessDenied: denied"
			},
		},
		{
			name: "the checkpoint is bound to another region",
			fail: func(t *testing.T, _ *actionRun) {
				t.Setenv("AWS_REGION", "eu-west-1")
			},
			restore: func(t *testing.T, _ *actionRun) {
				unset(t, "AWS_REGION")
			},
			wantErr: func(map[string]string) string {
				return `checkpoint does not match this run: checkpoint was recorded for region "us-east-1", ` +
					`the current region is "eu-west-1"`
			},
		},
		{
			name: "the provider cannot be built",
			fail: func(t *testing.T, a *actionRun) {
				a.r.awsOpts = nil
				unloadableAWSConfig(t)
			},
			restore: func(t *testing.T, a *actionRun) {
				useFake(a.r, a.f)
				unset(t, "AWS_PROFILE")
			},
			wantErr: func(map[string]string) string {
				return "failed to create provider: failed to get shared config profile, holodeck-missing-profile"
			},
		},
		{
			name: "the delete is denied",
			fail: func(t *testing.T, a *actionRun) {
				failEveryTry(a, "TerminateInstances", denied)
			},
			wantErr: func(map[string]string) string {
				return "failed to delete environment: " + terminateDenied
			},
		},
		{
			name: "the delete stops partway",
			fail: func(t *testing.T, a *actionRun) {
				failEveryTry(a, "DeleteSubnet", errors.New("injected"))
			},
			wantErr: func(props map[string]string) string {
				return "failed to delete environment: error destroying AWS resources: failed to delete VPC resources: " +
					"error deleting subnet " + props[awsprovider.SubnetID] + ": injected"
			},
			afterFail: func(t *testing.T, a *actionRun, props map[string]string) {
				id := props[awsprovider.InstanceID]
				require.Equal(t, ec2types.InstanceStateNameTerminated, a.f.Store.Instances[id].State.Name)
				require.Contains(t, a.f.Store.Subnets, props[awsprovider.SubnetID])
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newEC2Run(t)
			require.NoError(t, a.create())
			env := a.recorded()
			props := properties(env)
			restageKey(t, a)
			tc.fail(t, a)

			require.EqualError(t, a.post(), tc.wantErr(props))

			requireKeyGoneRecordKept(t, a, env.Name)
			if tc.afterFail != nil {
				tc.afterFail(t, a, props)
			} else {
				requireEC2Intact(t, a, props)
			}
			if tc.restore != nil {
				tc.restore(t, a)
			}

			require.NoError(t, a.post())

			require.True(t, a.f.Store.Empty(), "resources left: %v", a.f.Store.ResourceCounts())
			require.NoDirExists(t, a.checkpointDir())
		})
	}
}
