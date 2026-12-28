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
	"io"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/checkpoint"
	"github.com/NVIDIA/holodeck/internal/logger"
	awsprovider "github.com/NVIDIA/holodeck/pkg/provider/aws"
	"github.com/NVIDIA/holodeck/pkg/provider/envcache"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// sshKeyFileName is the checkpoint file the main phase stages the SSH key
// in.
const sshKeyFileName = "ssh-key"

// newEC2Run is newActionRun for a single-node aws environment in us-east-1,
// with the SSH key input set.
func newEC2Run(t *testing.T) *actionRun {
	t.Helper()
	a := newActionRun(t, testutil.ValidAWSEnvironment())
	t.Setenv("INPUT_AWS_SSH_KEY", "synthetic-private-key")
	return a
}

// properties returns the status properties of env by name.
func properties(env *v1alpha1.Environment) map[string]string {
	props := map[string]string{}
	for _, p := range env.Status.Properties {
		props[p.Name] = p.Value
	}
	return props
}

// ec2Teardown is the list of requests, as writeCalls formats them, that
// delete the single-node environment whose status properties are props and
// nothing else.
func ec2Teardown(props map[string]string) []string {
	return []string{
		"TerminateInstances " + props[awsprovider.InstanceID],
		"DeleteSecurityGroup " + props[awsprovider.SecurityGroupID],
		"DeleteSubnet " + props[awsprovider.SubnetID],
		"DeleteRouteTable " + props[awsprovider.RouteTable],
		"DetachInternetGateway " + props[awsprovider.InternetGwID] + " " + props[awsprovider.VpcID],
		"DeleteInternetGateway " + props[awsprovider.InternetGwID],
		"DeleteVpc " + props[awsprovider.VpcID],
	}
}

// foreignEC2 creates, outside the Action, another single-node environment
// in the fake and returns its status.
func foreignEC2(t *testing.T, a *actionRun) v1alpha1.EnvironmentStatus {
	t.Helper()
	env := testutil.ValidAWSEnvironment()
	env.Name = "ci9-foreign"
	cache := filepath.Join(t.TempDir(), "foreign.yaml")
	log := logger.NewLogger()
	log.Out = io.Discard
	p, err := awsprovider.New(log, *env, cache, a.r.awsOpts...)
	require.NoError(t, err)
	require.NoError(t, p.Create())
	created, err := envcache.Read(cache)
	require.NoError(t, err)
	return created.Status
}

// requireEC2Intact fails unless the instance, security group, subnet, route
// table, internet gateway and VPC props names are still in the fake, the
// instance running.
func requireEC2Intact(t *testing.T, a *actionRun, props map[string]string) {
	t.Helper()
	s := a.f.Store
	require.Contains(t, s.Instances, props[awsprovider.InstanceID])
	require.Equal(t, ec2types.InstanceStateNameRunning, s.Instances[props[awsprovider.InstanceID]].State.Name)
	require.Contains(t, s.SecurityGroups, props[awsprovider.SecurityGroupID])
	require.Contains(t, s.Subnets, props[awsprovider.SubnetID])
	require.Contains(t, s.RouteTables, props[awsprovider.RouteTable])
	require.Contains(t, s.InternetGateways, props[awsprovider.InternetGwID])
	require.Contains(t, s.Vpcs, props[awsprovider.VpcID])
}

// stagedKey is the SSH key file as the runner's provision found it.
type stagedKey struct {
	data string
	mode os.FileMode
}

// recordStagedKey makes a's provision read the key file it gets, into the
// returned stagedKey, before it does what it did.
func recordStagedKey(t *testing.T, a *actionRun) *stagedKey {
	t.Helper()
	got := &stagedKey{}
	provision := a.r.provision
	a.r.provision = func(cfg *v1alpha1.Environment, hostURL, keyFile, kubeconfig string) error {
		data, err := os.ReadFile(keyFile) //nolint:gosec // G304: a path under t.TempDir()
		require.NoError(t, err)
		info, err := os.Lstat(keyFile)
		require.NoError(t, err)
		got.data, got.mode = string(data), info.Mode()
		return provision(cfg, hostURL, keyFile, kubeconfig)
	}
	return got
}

// TestActionEC2CreateAndPost: the main phase stages the SSH key in the
// checkpoint, never in the workspace, provisions the instance it recorded
// with it, removes it before it returns, and binds the checkpoint to the
// instance region. The post phase sends exactly the requests that delete
// what was recorded.
// Mutations: stage the key in <ws>/.cache/key -> RED; keep the key in the
// checkpoint after the main phase -> RED; build the post provider from the
// config input -> RED (the name differs from the binding).
func TestActionEC2CreateAndPost(t *testing.T) {
	a := newEC2Run(t)
	staged := recordStagedKey(t, a)

	require.NoError(t, a.create())

	env := a.recorded()
	props := properties(env)
	keyFile := filepath.Join(a.checkpointDir(), sshKeyFileName)
	require.Equal(t, []provisionCall{{
		hostURL: props[awsprovider.PublicDnsName], keyFile: keyFile,
		kubeconfig: filepath.Join(a.checkpointDir(), "kubeconfig"), username: "ubuntu", privateKey: keyFile,
	}}, a.provisioned)
	require.Equal(t, stagedKey{data: "synthetic-private-key", mode: 0o600}, *staged)
	require.NoFileExists(t, keyFile)
	require.NoFileExists(t, filepath.Join(a.ws, ".cache", "key"))
	cp, err := checkpoint.NewStore(a.home).Open(a.handle())
	require.NoError(t, err)
	require.Equal(t, checkpoint.Binding{
		Repository: testRepository, RunID: testRunID, RunAttempt: "1", Job: testJob, Invocation: a.handle(),
		Provider: "aws", Name: env.Name, Account: testAccount, Region: "us-east-1",
	}, cp.Binding())
	require.NoError(t, cp.Close())
	want := ec2Teardown(props)
	dir := a.checkpointDir()
	from := a.f.Store.CallCount()

	require.NoError(t, a.post())

	requireCalls(t, want, writeCalls(a.f, from))
	require.True(t, a.f.Store.Empty(), "resources left: %v", a.f.Store.ResourceCounts())
	require.NoDirExists(t, dir)
}

// TestActionEC2RollbackWhenProvisioningFails: a failed provisioning fails
// the main phase, which deletes exactly what it recorded and removes the
// checkpoint, the SSH key with it.
// Mutation: return the provisioning error without the teardown -> RED.
func TestActionEC2RollbackWhenProvisioningFails(t *testing.T) {
	a := newEC2Run(t)
	var props map[string]string
	a.r.provision = func(*v1alpha1.Environment, string, string, string) error {
		props = properties(a.recorded())
		return errors.New("injected: ssh handshake failed")
	}

	require.EqualError(t, a.create(), "injected: ssh handshake failed")

	require.NotEmpty(t, props[awsprovider.InstanceID])
	requireCalls(t, ec2Teardown(props), deleteCalls(a.f, 0))
	require.True(t, a.f.Store.Empty(), "resources left: %v", a.f.Store.ResourceCounts())
	require.NoDirExists(t, a.checkpointDir())
}

// TestActionEC2RollbackWhenCreateFails: a create that fails after it made
// resources is deleted in the main phase, in the region and account it
// recorded, which removes the checkpoint; the post phase then has nothing
// to do. Mutation: let the create's rollback drop the recorded region and
// account -> the main phase keeps the checkpoint -> RED.
func TestActionEC2RollbackWhenCreateFails(t *testing.T) {
	a := newEC2Run(t)
	a.f.Store.FailNext("RunInstances", errors.New("InsufficientInstanceCapacity: injected"))

	err := a.create()

	require.ErrorContains(t, err, "InsufficientInstanceCapacity: injected")
	require.NotContains(t, err.Error(), "delete")
	require.True(t, a.f.Store.Empty(), "resources left: %v", a.f.Store.ResourceCounts())
	require.NoDirExists(t, a.checkpointDir())
	require.NoError(t, a.post())
}

// TestActionEC2InstanceNotFoundAfterLaunch: EC2 can answer NotFound for an
// instance it launched and already reported as running. One such answer does
// not fail the main phase. When the main phase fails for another reason
// after the launch, it leaves nothing, whether EC2 answers NotFound to the
// rollback's first request, to its first three, or to all of them: then the
// rollback fails and the delete that follows it in the main phase finds the
// instance. The post phase has nothing left to delete.
// Mutations: describe the instance again after the wait, or take the first
// NotFound for a deleted instance -> every row RED.
func TestActionEC2InstanceNotFoundAfterLaunch(t *testing.T) {
	const refused = "error creating EC2 instance: error disabling source/dest check: api error UnauthorizedOperation: injected"
	for _, tc := range []struct {
		name string
		// notFound is how many DescribeInstances requests, after the one that
		// sees the instance running, get NotFound.
		notFound int
		// fail makes the main phase fail after the launch.
		fail bool
		// rollbackFails is set when the create's rollback fails too.
		rollbackFails bool
	}{
		{name: "the create goes on", notFound: 1},
		{name: "one NotFound in the rollback", notFound: 1, fail: true},
		{name: "three NotFound in the rollback", notFound: 3, fail: true},
		{name: "only NotFound in the rollback", notFound: 8, fail: true, rollbackFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := newEC2Run(t)
				a.r.awsOpts = append(a.r.awsOpts, awsprovider.WithSleep(time.Sleep))
				a.f.Store.StrictDependencies()
				a.f.Store.StrictSecurityGroups()
				a.f.Store.FailNext("DescribeInstances", nil)
				for range tc.notFound {
					a.f.Store.FailNext("DescribeInstances", &smithy.GenericAPIError{Code: "InvalidInstanceID.NotFound", Message: "injected"})
				}
				if tc.fail {
					a.f.Store.FailNext("ModifyNetworkInterfaceAttribute", &smithy.GenericAPIError{Code: "UnauthorizedOperation", Message: "injected"})
				}

				err := a.create()

				switch {
				case !tc.fail:
					require.NoError(t, err)
					require.Equal(t, 1, a.f.Store.ResourceCounts()["instances"])
				case tc.rollbackFails:
					require.ErrorContains(t, err, refused+"; error rolling back the create, ")
				default:
					require.EqualError(t, err, refused)
				}
				if tc.fail {
					require.True(t, a.f.Store.Empty(), "resources left by the main phase: %v", a.f.Store.ResourceCounts())
					require.NoDirExists(t, a.checkpointDir())
				}
				require.NoError(t, a.post())
				require.True(t, a.f.Store.Empty(), "resources left: %v", a.f.Store.ResourceCounts())
			})
		})
	}
}

// TestActionEC2IgnoresForgedState: a status in the config input, before
// the main phase or before the post phase, or a workspace cache naming
// another environment's instance, never reaches the post phase's delete.
// Mutations: keep the submitted status -> the first row terminates the
// other instance -> RED; build the post provider from the config input ->
// the second row RED; read the workspace cache -> the third row RED.
func TestActionEC2IgnoresForgedState(t *testing.T) {
	// forged returns an environment whose status names the other
	// environment's resources, its instance also as a cluster node, and
	// says Terminated.
	forged := func(name string, foreign v1alpha1.EnvironmentStatus) *v1alpha1.Environment {
		env := testutil.ValidAWSEnvironment()
		env.Name = name
		env.Status = *foreign.DeepCopy()
		env.Status.Cluster = &v1alpha1.ClusterStatus{Nodes: []v1alpha1.NodeStatus{{
			Name: "node-0", Role: "worker", InstanceID: properties(&v1alpha1.Environment{Status: foreign})[awsprovider.InstanceID],
		}}}
		env.Status.Conditions = envcache.Conditions(v1alpha1.ConditionTerminated, "v1alpha1.Terminated", "done")
		return env
	}
	tests := []struct {
		name   string
		before func(t *testing.T, a *actionRun, foreign v1alpha1.EnvironmentStatus)
		after  func(t *testing.T, a *actionRun, foreign v1alpha1.EnvironmentStatus)
	}{
		{
			name: "a status in the config input of the main phase",
			before: func(t *testing.T, a *actionRun, foreign v1alpha1.EnvironmentStatus) {
				writeConfig(t, a.ws, "eks.yaml", forged("test-env", foreign))
			},
		},
		{
			name: "a status in the config input of the post phase",
			after: func(t *testing.T, a *actionRun, foreign v1alpha1.EnvironmentStatus) {
				writeConfig(t, a.ws, "eks.yaml", forged(a.recorded().Name, foreign))
			},
		},
		{
			name: "a workspace cache naming another environment",
			after: func(t *testing.T, a *actionRun, foreign v1alpha1.EnvironmentStatus) {
				a.writeWorkspaceCache(forged(a.recorded().Name, foreign))
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newEC2Run(t)
			foreign := foreignEC2(t, a)
			foreignProps := properties(&v1alpha1.Environment{Status: foreign})
			if tc.before != nil {
				tc.before(t, a, foreign)
			}
			require.NoError(t, a.create())
			recorded := a.recorded()
			require.Nil(t, recorded.Status.Cluster)
			want := ec2Teardown(properties(recorded))
			if tc.after != nil {
				tc.after(t, a, foreign)
			}
			from := a.f.Store.CallCount()

			require.NoError(t, a.post())

			requireCalls(t, want, writeCalls(a.f, from))
			requireEC2Intact(t, a, foreignProps)
		})
	}
}

// TestActionEC2SSHKey: the key comes from <ws>/holodeck_ssh_key, a regular
// file the main phase moves into the checkpoint, or from the aws_ssh_key
// input. A key file that is a symbolic link, or no key at all, fails the
// main phase before any AWS call.
// Mutations: follow the link -> the second row creates the environment ->
// RED; read the key after Create -> the rows that fail make AWS calls ->
// RED.
func TestActionEC2SSHKey(t *testing.T) {
	t.Run("a key file in the workspace is moved into the checkpoint", func(t *testing.T) {
		a := newEC2Run(t)
		t.Setenv("INPUT_AWS_SSH_KEY", "")
		require.NoError(t, os.WriteFile(filepath.Join(a.ws, "holodeck_ssh_key"), []byte("workspace-key"), 0o600))
		staged := recordStagedKey(t, a)

		require.NoError(t, a.create())

		require.Equal(t, stagedKey{data: "workspace-key", mode: 0o600}, *staged)
		require.NoFileExists(t, filepath.Join(a.checkpointDir(), sshKeyFileName))
		require.NoFileExists(t, filepath.Join(a.ws, "holodeck_ssh_key"))
	})
	t.Run("a key file that links outside the workspace", func(t *testing.T) {
		a := newEC2Run(t)
		t.Setenv("INPUT_AWS_SSH_KEY", "")
		outside := filepath.Join(t.TempDir(), "id_ed25519")
		require.NoError(t, os.WriteFile(outside, []byte("outside-key"), 0o600))
		require.NoError(t, os.Symlink(outside, filepath.Join(a.ws, "holodeck_ssh_key")))

		require.EqualError(t, a.create(), "ssh key file holodeck_ssh_key in the workspace is not a regular file")

		require.Zero(t, a.f.Store.CallCount())
		require.Empty(t, a.savedState())
		data, err := os.ReadFile(outside) //nolint:gosec // G304: a path under t.TempDir()
		require.NoError(t, err)
		require.Equal(t, "outside-key", string(data))
	})
	t.Run("no key", func(t *testing.T) {
		a := newEC2Run(t)
		t.Setenv("INPUT_AWS_SSH_KEY", "")

		require.EqualError(t, a.create(), "ssh key not provided")

		require.Zero(t, a.f.Store.CallCount())
	})
}

// TestActionEC2RegionChange: AWS_REGION set between the phases does not
// move the post phase. The environment read from the checkpoint records
// the region the main phase created it in, the post phase's binding check
// and provider both use it, and the delete empties the environment there.
// Mutation: build the post phase's provider for AWS_REGION -> the delete
// refuses another region than the cache file records -> RED.
func TestActionEC2RegionChange(t *testing.T) {
	a := newEC2Run(t)
	require.NoError(t, a.create())
	t.Setenv("AWS_REGION", "eu-west-1")

	require.NoError(t, a.post())
	require.True(t, a.f.Store.Empty(), "resources left: %v", a.f.Store.ResourceCounts())
}
