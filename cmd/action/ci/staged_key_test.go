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
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	internalaws "github.com/NVIDIA/holodeck/internal/aws"
	"github.com/NVIDIA/holodeck/internal/checkpoint"
	awsprovider "github.com/NVIDIA/holodeck/pkg/provider/aws"
)

// hookedSTS calls before with the number, from 1, of each account lookup
// it receives, then fails the lookup with the error before returns or
// passes it to the wrapped client.
type hookedSTS struct {
	internalaws.STSClient
	before func(n int) error
	n      int
}

func (s *hookedSTS) GetCallerIdentity(ctx context.Context, params *sts.GetCallerIdentityInput,
	optFns ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	s.n++
	if err := s.before(s.n); err != nil {
		return nil, err
	}
	return s.STSClient.GetCallerIdentity(ctx, params, optFns...)
}

// watchFirstAWSRequest records, when a's next phase sends its first AWS
// request, the account lookup, whether the SSH key is still staged in the
// checkpoint. The function it returns fails the test unless that request
// was sent and the key was gone by then.
func watchFirstAWSRequest(t *testing.T, a *actionRun) func() {
	t.Helper()
	key := filepath.Join(a.checkpointDir(), sshKeyFileName)
	sent, staged := false, false
	a.r.sts = &hookedSTS{STSClient: a.r.sts, before: func(n int) error {
		if n == 1 {
			sent = true
			_, err := os.Lstat(key)
			staged = err == nil
		}
		return nil
	}}
	return func() {
		t.Helper()
		require.True(t, sent, "the phase sent no AWS request")
		require.False(t, staged, "the SSH key was still staged at the first AWS request")
	}
}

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

// denySecondAccountLookup lets a's first account lookup, the main phase's,
// pass and denies the second, the one its rollback starts with, so that a
// failed create keeps its record.
func denySecondAccountLookup(a *actionRun) {
	a.r.sts = &hookedSTS{STSClient: a.r.sts, before: func(n int) error {
		if n == 2 {
			return denied
		}
		return nil
	}}
}

// rollbackDenied is the error of a main phase whose rollback is denied at
// its account lookup.
const rollbackDenied = "get the AWS account: get caller identity: api error AccessDenied: denied"

// TestActionMainPhaseRemovesStagedKey: the main phase removes the SSH key
// it staged when it ends, whether the environment is ready, provisioning
// fails, or the provider fails to create the environment, and the rollback
// is denied; the record stays, and the post phase deletes what it records.
// Mutations: remove the key only when the main phase succeeds -> the
// failure rows RED; remove it only after provisioning, not on every return
// -> the create failure rows RED; never remove it -> every row RED.
func TestActionMainPhaseRemovesStagedKey(t *testing.T) {
	tests := []struct {
		name string
		// fail makes the main phase fail; nil lets it succeed.
		fail    func(t *testing.T, a *actionRun)
		wantErr func(props map[string]string) string
		// partial: the create failed before the instance existed, so the
		// post phase deletes less than a full environment.
		partial bool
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
		{
			name:    "the instance is not created and the rollback is denied",
			partial: true,
			fail: func(t *testing.T, a *actionRun) {
				a.f.Store.FailNext("RunInstances", &smithy.GenericAPIError{
					Code: "InsufficientInstanceCapacity", Message: "no capacity",
				})
				denySecondAccountLookup(a)
			},
			wantErr: func(map[string]string) string {
				return "error creating EC2 instance: error creating instance: " +
					"api error InsufficientInstanceCapacity: no capacity\n" + rollbackDenied
			},
		},
		{
			name:    "the network is not created and the rollback is denied",
			partial: true,
			fail: func(t *testing.T, a *actionRun) {
				a.f.Store.FailNext("CreateSubnet", denied)
				denySecondAccountLookup(a)
			},
			wantErr: func(map[string]string) string {
				return "error creating subnet: error creating subnet: api error AccessDenied: denied\n" + rollbackDenied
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

			if !tc.partial {
				requireCalls(t, ec2Teardown(props), deleteCalls(a.f, from))
			}
			require.True(t, a.f.Store.Empty(), "resources left: %v", a.f.Store.ResourceCounts())
			require.NoDirExists(t, a.checkpointDir())
		})
	}
}

// TestActionPostRemovesStagedKey: a post phase that finds an SSH key in
// the checkpoint, as a main phase stopped before removing it leaves it,
// removes it before its first AWS request, whether the delete then fails
// before any request, is denied, or stops partway. The record stays
// active, and a later post phase, once the failure is gone, deletes what
// it records.
// Mutations: remove the key only when the delete succeeds -> every row
// RED; remove it after the delete, whatever the delete returns -> every
// row that sends a request, and the undescribed run row, RED; remove the
// whole checkpoint on a failure -> the retry deletes nothing -> RED.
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
		// noRequest: the post phase fails before it sends an AWS request.
		noRequest bool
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
			noRequest: true,
		},
		{
			name: "the run is not described",
			fail: func(t *testing.T, _ *actionRun) {
				unset(t, "GITHUB_RUN_ID")
			},
			restore: func(t *testing.T, _ *actionRun) {
				t.Setenv("GITHUB_RUN_ID", testRunID)
			},
			wantErr: func(map[string]string) string {
				return "GITHUB_RUN_ID is not set"
			},
			noRequest: true,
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
			keyGoneAtFirstRequest := watchFirstAWSRequest(t, a)
			tc.fail(t, a)

			require.EqualError(t, a.post(), tc.wantErr(props))

			if !tc.noRequest {
				keyGoneAtFirstRequest()
			}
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

// TestActionPostRemovesStagedKeyAfterARegionChange: a post phase that
// finds an SSH key in the checkpoint removes it before its first AWS
// request when the delete then succeeds. AWS_REGION set between the phases
// does not move the delete from the region the checkpoint records, so the
// environment is emptied and the checkpoint removed.
// Mutations: never remove the key in the post phase -> RED; remove it
// after the delete -> RED; bind the post phase to AWS_REGION -> the
// binding check refuses -> RED.
func TestActionPostRemovesStagedKeyAfterARegionChange(t *testing.T) {
	a := newEC2Run(t)
	require.NoError(t, a.create())
	restageKey(t, a)
	keyGoneAtFirstRequest := watchFirstAWSRequest(t, a)
	t.Setenv("AWS_REGION", "eu-west-1")

	require.NoError(t, a.post())

	keyGoneAtFirstRequest()
	require.True(t, a.f.Store.Empty(), "resources left: %v", a.f.Store.ResourceCounts())
	require.NoDirExists(t, a.checkpointDir())
}

// TestActionPostRemovesKeyOfDeletedCheckpoint: a post phase that finds the
// checkpoint marked deleted, as a main phase leaves it when it deletes the
// environment and then fails to remove the checkpoint, sends no request but
// still removes the SSH key the checkpoint holds.
// Mutation: remove the key after the return for a deleted checkpoint ->
// RED.
func TestActionPostRemovesKeyOfDeletedCheckpoint(t *testing.T) {
	a := newEC2Run(t)
	require.NoError(t, a.create())
	cp, err := checkpoint.NewStore(a.home).Open(a.handle())
	require.NoError(t, err)
	require.NoError(t, cp.MarkDeleted())
	require.NoError(t, cp.Close())
	restageKey(t, a)
	from := a.f.Store.CallCount()

	require.NoError(t, a.post())

	require.NoFileExists(t, filepath.Join(a.checkpointDir(), sshKeyFileName))
	require.Equal(t, from, a.f.Store.CallCount(), "the post phase sent a request")
	require.FileExists(t, filepath.Join(a.checkpointDir(), checkpoint.EnvironmentFile))
}
