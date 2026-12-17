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
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	internalaws "github.com/NVIDIA/holodeck/internal/aws"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/internal/checkpoint"
	cleanuppkg "github.com/NVIDIA/holodeck/pkg/cleanup"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	eksprovider "github.com/NVIDIA/holodeck/pkg/provider/eks"
	"github.com/NVIDIA/holodeck/pkg/provider/envcache"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// kubeconfigServer returns the server of the one cluster in the kubeconfig
// at path.
func kubeconfigServer(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // G304: a path under t.TempDir()
	require.NoError(t, err)
	var kc struct {
		Clusters []struct {
			Cluster struct {
				Server string `json:"server"`
			} `json:"cluster"`
		} `json:"clusters"`
	}
	require.NoError(t, yaml.Unmarshal(data, &kc))
	require.Len(t, kc.Clusters, 1)
	return kc.Clusters[0].Cluster.Server
}

// routeAssociations returns the IDs of the subnet associations of route
// table rt in the fake.
func routeAssociations(t *testing.T, f *awsfake.Fake, rt string) []string {
	t.Helper()
	table, ok := f.Store.RouteTables[rt]
	require.True(t, ok, "no route table %s", rt)
	ids := []string{}
	for _, a := range table.Associations {
		if !aws.ToBool(a.Main) {
			ids = append(ids, aws.ToString(a.RouteTableAssociationId))
		}
	}
	return ids
}

// eksTeardown is the list of requests, as writeCalls formats them, that
// tear down the eks environment st records and nothing else: its node groups
// and cluster, its two roles with the managed policies the eks provider
// attaches, then its network. assocs are the subnet associations of
// st.RouteTableID.
func eksTeardown(st *v1alpha1.EKSStatus, assocs []string) []string {
	calls := []string{}
	for _, ng := range st.NodeGroups {
		calls = append(calls, "DeleteNodegroup "+st.ClusterName+"/"+ng)
	}
	calls = append(calls,
		"DeleteCluster "+st.ClusterName,
		"DetachRolePolicy "+st.ClusterRoleName+" arn:aws:iam::aws:policy/AmazonEKSClusterPolicy",
		"DeleteRole "+st.ClusterRoleName,
		"DetachRolePolicy "+st.NodeRoleName+" arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy",
		"DetachRolePolicy "+st.NodeRoleName+" arn:aws:iam::aws:policy/AmazonEKS_CNI_Policy",
		"DetachRolePolicy "+st.NodeRoleName+" arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryReadOnly",
		"DeleteRole "+st.NodeRoleName,
		"DetachInternetGateway "+st.InternetGatewayID+" "+st.VpcID,
		"DeleteInternetGateway "+st.InternetGatewayID,
	)
	for _, a := range assocs {
		calls = append(calls, "DisassociateRouteTable "+a)
	}
	calls = append(calls, "DeleteRouteTable "+st.RouteTableID)
	for _, s := range st.SubnetIDs {
		calls = append(calls, "DeleteSubnet "+s)
	}
	return append(calls, "DeleteVpc "+st.VpcID)
}

// requireEKSIntact fails unless every resource st names is still in the
// fake.
func requireEKSIntact(t *testing.T, f *awsfake.Fake, st *v1alpha1.EKSStatus) {
	t.Helper()
	require.Contains(t, f.Store.Clusters, st.ClusterName)
	for _, ng := range st.NodeGroups {
		require.Contains(t, f.Store.Nodegroups, st.ClusterName+"/"+ng)
	}
	require.Contains(t, f.Store.Roles, st.ClusterRoleName)
	require.Contains(t, f.Store.Roles, st.NodeRoleName)
	require.Contains(t, f.Store.Vpcs, st.VpcID)
	for _, s := range st.SubnetIDs {
		require.Contains(t, f.Store.Subnets, s)
	}
	require.Contains(t, f.Store.InternetGateways, st.InternetGatewayID)
	require.Contains(t, f.Store.RouteTables, st.RouteTableID)
}

// TestActionCreateEKS: the main phase creates the cluster under the name it
// drew, writes the kubeconfig to <ws>/kubeconfig, saves a checkpoint handle
// to GITHUB_STATE, and records the environment in a checkpoint under HOME
// bound to this run, account and region. The workspace gets a copy of the
// record for later steps.
// Mutations: bind the region from AWS_REGION -> Region "" -> RED; skip the
// GITHUB_STATE write -> no handle -> RED; skip the workspace copy -> RED.
func TestActionCreateEKS(t *testing.T) {
	a := newActionRun(t, testutil.ValidEKSEnvironment())

	require.NoError(t, a.create())

	require.Equal(t, actionEndpoint, kubeconfigServer(t, a.kubeconfig()))
	handle := a.handle()
	require.Regexp(t, `^[0-9a-f]{32}$`, handle)
	require.Equal(t, map[string]string{stateKey: handle}, a.savedState())

	env := a.recorded()
	st := env.Status.EKS
	require.NotNil(t, st)
	require.Regexp(t, `^ci1-01234567-[a-z0-9]{8}$`, env.Name)
	require.Equal(t, env.Name, st.ClusterName)
	require.Equal(t, []string{st.ClusterName}, slices.Collect(maps.Keys(a.f.Store.Clusters)))
	require.Zero(t, a.f.Store.CallsTo("RunInstances"))

	cp, err := checkpoint.NewStore(a.home).Open(handle)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cp.Close() })
	require.False(t, cp.Deleted())
	require.Equal(t, checkpoint.Binding{
		Repository: testRepository, RunID: testRunID, RunAttempt: "1", Job: testJob, Invocation: handle,
		Provider: "eks", Name: env.Name, Account: testAccount, Region: "us-west-2",
	}, cp.Binding())
	info, err := os.Stat(a.checkpointDir())
	require.NoError(t, err)
	require.Equal(t, os.ModeDir|0o700, info.Mode())
	info, err = os.Stat(filepath.Join(a.checkpointDir(), checkpoint.EnvironmentFile))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode())

	exported, err := envcache.Read(a.workspaceCache())
	require.NoError(t, err)
	require.Equal(t, st, exported.Status.EKS)
}

// TestActionPostDeletesRecordedEKS: the post phase sends exactly the
// requests that tear down what the main phase recorded, removes the
// kubeconfig and the checkpoint, and a second post phase finds nothing to do.
// Mutations: build the post provider from the config input -> it draws a
// new name and the teardown differs or fails -> RED; keep the checkpoint
// after a successful delete -> the directory remains -> RED.
func TestActionPostDeletesRecordedEKS(t *testing.T) {
	a := newActionRun(t, testutil.ValidEKSEnvironment())
	require.NoError(t, a.create())
	st := a.recorded().Status.EKS
	want := eksTeardown(st, routeAssociations(t, a.f, st.RouteTableID))
	dir := a.checkpointDir()
	from := a.f.Store.CallCount()

	require.NoError(t, a.post())

	requireCalls(t, want, writeCalls(a.f, from))
	require.True(t, a.f.Store.Empty(), "resources left: %v", a.f.Store.ResourceCounts())
	require.NoFileExists(t, a.kubeconfig())
	require.NoDirExists(t, dir)

	from = a.f.Store.CallCount()
	require.NoError(t, a.post())
	require.Equal(t, from, a.f.Store.CallCount())
}

// failNodegroup is the fake's EKS client with a CreateNodegroup that fails
// after it notes what the checkpoint records at that moment.
type failNodegroup struct {
	internalaws.EKSClient
	t      *testing.T
	a      *actionRun
	st     *v1alpha1.EKSStatus
	assocs []string
}

func (c *failNodegroup) CreateNodegroup(context.Context, *eks.CreateNodegroupInput,
	...func(*eks.Options)) (*eks.CreateNodegroupOutput, error) {
	c.st = c.a.recorded().Status.EKS
	c.assocs = routeAssociations(c.t, c.a.f, c.st.RouteTableID)
	return nil, errors.New("injected: node group quota exceeded")
}

// TestActionRollbackAfterPartialCreate: when the node group create fails,
// the main phase deletes exactly what the checkpoint recorded by then,
// removes the checkpoint, and fails. The node group was never made, so no
// node group delete is sent even if the checkpoint names it. The post phase
// then finds no checkpoint and sends no request.
// Mutation: return the create error without the teardown and keep the
// checkpoint -> the post phase still deletes, but the main phase leaves the
// checkpoint directory -> RED.
func TestActionRollbackAfterPartialCreate(t *testing.T) {
	a := newActionRun(t, testutil.ValidEKSEnvironment())
	fail := &failNodegroup{EKSClient: a.f.EKS, t: t, a: a}
	a.r.eksOpts = append(a.r.eksOpts, eksprovider.WithEKSClient(fail))

	err := a.create()

	require.ErrorContains(t, err, "injected: node group quota exceeded")
	require.NotNil(t, fail.st)
	made := *fail.st
	made.NodeGroups = nil
	requireCalls(t, eksTeardown(&made, fail.assocs), deleteCalls(a.f, 0))
	require.True(t, a.f.Store.Empty(), "resources left: %v", a.f.Store.ResourceCounts())
	require.NoDirExists(t, a.checkpointDir())

	from := a.f.Store.CallCount()
	require.NoError(t, a.post())
	require.Equal(t, from, a.f.Store.CallCount())
}

// TestActionPostIgnoresWorkspaceState: whatever a workflow step does to the
// workspace between the phases, the post phase deletes exactly what the
// checkpoint records, and another environment in the account stays intact.
// Mutations: read the workspace cache in the post phase -> the first row
// deletes the other environment, the second deletes nothing, the third
// creates again -> RED; read the config input in the post phase -> the last
// two rows RED.
func TestActionPostIgnoresWorkspaceState(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, a *actionRun, foreign v1alpha1.EKSStatus)
	}{
		{
			name: "the workspace cache names another environment",
			setup: func(t *testing.T, a *actionRun, foreign v1alpha1.EKSStatus) {
				env := a.recorded()
				env.Name = foreign.ClusterName
				env.Status.EKS = &foreign
				a.writeWorkspaceCache(env)
			},
		},
		{
			name: "the workspace cache says Terminated",
			setup: func(t *testing.T, a *actionRun, _ v1alpha1.EKSStatus) {
				env := a.recorded()
				env.Status.Conditions = envcache.Conditions(v1alpha1.ConditionTerminated, "v1alpha1.Terminated", "done")
				a.writeWorkspaceCache(env)
			},
		},
		{
			name: "the workspace cache is gone",
			setup: func(t *testing.T, a *actionRun, _ v1alpha1.EKSStatus) {
				require.NoError(t, os.RemoveAll(filepath.Join(a.ws, ".cache")))
			},
		},
		{
			name: "the config input names another environment",
			setup: func(t *testing.T, a *actionRun, foreign v1alpha1.EKSStatus) {
				env := testutil.ValidEKSEnvironment()
				env.Name = foreign.ClusterName
				env.Status.EKS = &foreign
				writeConfig(t, a.ws, "eks.yaml", env)
			},
		},
		{
			name: "the config input is unset",
			setup: func(t *testing.T, _ *actionRun, _ v1alpha1.EKSStatus) {
				unset(t, "INPUT_HOLODECK_CONFIG")
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newActionRun(t, testutil.ValidEKSEnvironment())
			require.NoError(t, a.create())
			foreign := a.f.SeedEKSEnvironment("us-west-2", "ci9-foreign")
			st := a.recorded().Status.EKS
			want := eksTeardown(st, routeAssociations(t, a.f, st.RouteTableID))
			tc.setup(t, a, foreign)
			from := a.f.Store.CallCount()

			require.NoError(t, a.post())

			requireCalls(t, want, writeCalls(a.f, from))
			requireEKSIntact(t, a.f, &foreign)
			require.Len(t, a.f.Store.Clusters, 1)
		})
	}
}

// TestActionCreateDiscardsSubmittedStatus: a status in the config input
// (here one naming another environment, Terminated) never reaches the
// checkpoint, so the post phase deletes only what this run created.
// Mutation: keep the submitted status -> the checkpoint records the other
// environment's status.eks -> RED.
func TestActionCreateDiscardsSubmittedStatus(t *testing.T) {
	env := testutil.ValidEKSEnvironment()
	a := newActionRun(t, env)
	foreign := a.f.SeedEKSEnvironment("us-west-2", "ci9-foreign")
	env.Status.EKS = &foreign
	env.Status.Conditions = envcache.Conditions(v1alpha1.ConditionTerminated, "v1alpha1.Terminated", "done")
	writeConfig(t, a.ws, "eks.yaml", env)

	require.NoError(t, a.create())
	recorded := a.recorded()
	st := recorded.Status.EKS
	require.NotEqual(t, foreign.ClusterName, st.ClusterName)
	require.NotEqual(t, foreign.VpcID, st.VpcID)
	require.Equal(t, v1alpha1.ConditionAvailable, recorded.Status.Conditions[0].Type)
	want := eksTeardown(st, routeAssociations(t, a.f, st.RouteTableID))
	from := a.f.Store.CallCount()

	require.NoError(t, a.post())

	requireCalls(t, want, writeCalls(a.f, from))
	requireEKSIntact(t, a.f, &foreign)
}

// otherHandle is a valid handle no test run draws.
const otherHandle = "0123456789abcdef0123456789abcdef"

// TestActionPostDeletesNothingWithoutAMatchingCheckpoint: each row leaves
// the post phase without a checkpoint it can trust for this run, account
// and region. The post phase then sends no delete request, keeps the
// environment, and returns the row's error (nil when there is nothing to
// delete).
// Mutations: skip the binding check -> the run, job, attempt, repository,
// name, region and account rows delete -> RED; treat a Deleted checkpoint as
// active -> the replay row deletes -> RED; return an error for an absent
// checkpoint -> the two absent rows RED.
func TestActionPostDeletesNothingWithoutAMatchingCheckpoint(t *testing.T) {
	// rewriteEnvironment edits the checkpointed environment in place.
	rewriteEnvironment := func(t *testing.T, a *actionRun, edit func(env *v1alpha1.Environment)) {
		t.Helper()
		env := a.recorded()
		edit(env)
		data, err := jyaml.MarshalYAML(env)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(a.checkpointDir(), checkpoint.EnvironmentFile), data, 0o600))
	}
	tests := []struct {
		name     string
		noCreate bool
		setup    func(t *testing.T, a *actionRun)
		// want returns post's error; "" means nil.
		want func(a *actionRun, name, handle string) string
	}{
		{
			name:     "no create ran",
			noCreate: true,
			want:     func(*actionRun, string, string) string { return "" },
		},
		{
			name:  "the handle names no checkpoint",
			setup: func(t *testing.T, a *actionRun) { a.saveHandle(otherHandle) },
			want:  func(*actionRun, string, string) string { return "" },
		},
		{
			name:  "the handle is not a handle",
			setup: func(t *testing.T, a *actionRun) { a.saveHandle("../../etc") },
			want: func(*actionRun, string, string) string {
				return `open checkpoint: checkpoint handle "../../etc" is not 32 lowercase hex digits`
			},
		},
		{
			name: "the checkpoint record is corrupted",
			setup: func(t *testing.T, a *actionRun) {
				require.NoError(t, os.WriteFile(filepath.Join(a.checkpointDir(), checkpoint.RecordFile), []byte("garbage"), 0o600))
			},
			want: func(*actionRun, string, string) string {
				return "open checkpoint: decode checkpoint record: invalid character 'g' looking for beginning of value"
			},
		},
		{
			name: "the checkpoint directory is group writable",
			setup: func(t *testing.T, a *actionRun) {
				require.NoError(t, os.Chmod(a.checkpointDir(), 0o770)) //nolint:gosec // G302: the fixture
			},
			want: func(_ *actionRun, _, handle string) string {
				return "open checkpoint: checkpoint directory " + handle + " has mode 0770, want 0700"
			},
		},
		{
			name: "the checkpoint was already used (replay)",
			setup: func(t *testing.T, a *actionRun) {
				cp, err := checkpoint.NewStore(a.home).Open(a.handle())
				require.NoError(t, err)
				defer cp.Close() //nolint:errcheck // test
				require.NoError(t, cp.MarkDeleted())
			},
			want: func(*actionRun, string, string) string { return "" },
		},
		{
			name: "another invocation's checkpoint",
			setup: func(t *testing.T, a *actionRun) {
				require.NoError(t, os.Rename(a.checkpointDir(), filepath.Join(a.home, checkpoint.StoreDir, otherHandle)))
				a.saveHandle(otherHandle)
			},
			want: func(_ *actionRun, _, handle string) string {
				return "open checkpoint: checkpoint " + otherHandle + " records invocation " + handle
			},
		},
		{
			name:  "another run",
			setup: func(t *testing.T, _ *actionRun) { t.Setenv("GITHUB_RUN_ID", "4243") },
			want: func(*actionRun, string, string) string {
				return `checkpoint does not match this run: checkpoint was recorded for run ID "4242", the current run ID is "4243"`
			},
		},
		{
			name:  "another run attempt",
			setup: func(t *testing.T, _ *actionRun) { t.Setenv("GITHUB_RUN_ATTEMPT", "2") },
			want: func(*actionRun, string, string) string {
				return `checkpoint does not match this run: checkpoint was recorded for run attempt "1", the current run attempt is "2"`
			},
		},
		{
			name:  "another job",
			setup: func(t *testing.T, _ *actionRun) { t.Setenv("GITHUB_JOB", "lint") },
			want: func(*actionRun, string, string) string {
				return `checkpoint does not match this run: checkpoint was recorded for job "e2e", the current job is "lint"`
			},
		},
		{
			name:  "another repository",
			setup: func(t *testing.T, _ *actionRun) { t.Setenv("GITHUB_REPOSITORY", "someone/holodeck") },
			want: func(*actionRun, string, string) string {
				return `checkpoint does not match this run: checkpoint was recorded for repository "NVIDIA/holodeck", ` +
					`the current repository is "someone/holodeck"`
			},
		},
		{
			name:  "another account",
			setup: func(t *testing.T, a *actionRun) { a.f.Store.SetAccount("210987654321") },
			want: func(*actionRun, string, string) string {
				return `checkpoint does not match this run: checkpoint was recorded for account "123456789012", ` +
					`the current account is "210987654321"`
			},
		},
		{
			name: "another region in the checkpointed environment",
			setup: func(t *testing.T, a *actionRun) {
				rewriteEnvironment(t, a, func(env *v1alpha1.Environment) { env.Status.EKS.Region = "eu-west-1" })
			},
			want: func(*actionRun, string, string) string {
				return `checkpoint does not match this run: checkpoint was recorded for region "us-west-2", ` +
					`the current region is "eu-west-1"`
			},
		},
		{
			name: "another name in the checkpointed environment",
			setup: func(t *testing.T, a *actionRun) {
				rewriteEnvironment(t, a, func(env *v1alpha1.Environment) { env.Name = "ci9-foreign" })
			},
			want: func(_ *actionRun, name, _ string) string {
				return `checkpoint does not match this run: checkpoint was recorded for name "` + name +
					`", the current name is "ci9-foreign"`
			},
		},
		{
			name: "the checkpointed environment is a symbolic link",
			setup: func(t *testing.T, a *actionRun) {
				path := filepath.Join(a.checkpointDir(), checkpoint.EnvironmentFile)
				copied := filepath.Join(t.TempDir(), "environment.yaml")
				data, err := os.ReadFile(path) //nolint:gosec // G304: the fixture
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(copied, data, 0o600)) //nolint:gosec // G703: a path under t.TempDir()
				require.NoError(t, os.Remove(path))
				require.NoError(t, os.Symlink(copied, path))
			},
			want: func(*actionRun, string, string) string {
				return "read checkpointed environment: checkpoint file environment.yaml is a symbolic link"
			},
		},
		{
			name: "the account cannot be read",
			setup: func(t *testing.T, a *actionRun) {
				a.f.Store.FailNext("GetCallerIdentity", &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"})
			},
			want: func(*actionRun, string, string) string {
				return "get the AWS account: get caller identity: api error AccessDenied: denied"
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newActionRun(t, testutil.ValidEKSEnvironment())
			var name, handle string
			var st *v1alpha1.EKSStatus
			if !tc.noCreate {
				require.NoError(t, a.create())
				handle = a.handle()
				env := a.recorded()
				name, st = env.Name, env.Status.EKS
			}
			if tc.setup != nil {
				tc.setup(t, a)
			}
			from := a.f.Store.CallCount()

			err := a.post()

			if want := tc.want(a, name, handle); want == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, want)
			}
			require.Empty(t, deleteCalls(a.f, from))
			if tc.noCreate {
				require.Zero(t, a.f.Store.CallCount())
			} else {
				requireEKSIntact(t, a.f, st)
			}
		})
	}
}

// TestActionRetryAfterDeniedDelete: a delete the account denies fails the
// post phase and keeps the checkpoint active, so a second post phase, once
// the permission is back, finishes the teardown.
// Mutations: mark the checkpoint deleted before Delete -> the retry finds
// it Deleted and leaves the cluster -> RED; remove the checkpoint on a
// failed delete -> RED.
func TestActionRetryAfterDeniedDelete(t *testing.T) {
	a := newActionRun(t, testutil.ValidEKSEnvironment())
	require.NoError(t, a.create())
	env := a.recorded()
	st := env.Status.EKS
	a.f.Store.FailNext("DeleteCluster", &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"})
	from := a.f.Store.CallCount()

	err := a.post()

	require.EqualError(t, err, fmt.Sprintf("failed to delete environment: delete eks environment %[1]s: "+
		"teardown eks cluster %[1]s: delete cluster: api error AccessDenied: denied", st.ClusterName))
	require.Equal(t, []string{"DeleteNodegroup " + st.ClusterName + "/cpu", "DeleteCluster " + st.ClusterName},
		deleteCalls(a.f, from))
	require.Contains(t, a.f.Store.Clusters, st.ClusterName)
	cp, err := checkpoint.NewStore(a.home).Open(a.handle())
	require.NoError(t, err)
	require.False(t, cp.Deleted())
	require.NoError(t, cp.Close())

	require.NoError(t, a.post())

	require.True(t, a.f.Store.Empty(), "resources left: %v", a.f.Store.ResourceCounts())
	require.NoDirExists(t, a.checkpointDir())
}

// TestActionPostRetriesDeniedRollback: when the main phase fails after the
// environment exists and the account denies its rollback, the checkpoint
// stays active, and the post phase of the same step, the only retry GitHub
// runs, deletes the environment.
// Mutation: remove the checkpoint after a failed rollback in create -> the
// post phase finds no checkpoint and the cluster stays -> RED.
func TestActionPostRetriesDeniedRollback(t *testing.T) {
	a := newActionRun(t, testutil.ValidEKSEnvironment())
	uid, gid := useWorkspaceGroup(t, a.ws)
	a.r.chown = func(*os.File, int, int) error { return errors.New("injected: operation not permitted") }
	a.f.Store.FailNext("DeleteCluster", &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"})

	err := a.create()

	st := a.recorded().Status.EKS
	require.EqualError(t, err, fmt.Sprintf("chown kubeconfig %[1]s to the workspace owner %[2]d:%[3]d: "+
		"injected: operation not permitted\n"+
		"failed to delete environment: delete eks environment %[4]s: "+
		"teardown eks cluster %[4]s: delete cluster: api error AccessDenied: denied",
		a.kubeconfig(), uid, gid, st.ClusterName))
	require.Contains(t, a.f.Store.Clusters, st.ClusterName)
	cp, err := checkpoint.NewStore(a.home).Open(a.handle())
	require.NoError(t, err)
	require.False(t, cp.Deleted())
	require.NoError(t, cp.Close())
	require.NoFileExists(t, a.kubeconfig())

	require.NoError(t, a.post())

	require.True(t, a.f.Store.Empty(), "resources left: %v", a.f.Store.ResourceCounts())
	require.NoDirExists(t, a.checkpointDir())
}

// chownCall is one call of the runner's chown.
type chownCall struct {
	uid, gid int
}

// TestActionGivesEKSKubeconfigToWorkspaceOwner: the Action runs as root in
// its container, and the steps after it run on the runner host as the user
// that owns the workspace, so the main phase chowns the kubeconfig to the
// workspace's owner and group and leaves it 0600. The file holds the
// endpoint, the CA and an exec stanza, no credential.
// Mutations: drop the chown -> the first row RED; chown to the process's
// uid and gid -> the first row RED (the workspace gets another group of the
// user's when it has one); ignore the chown error -> the second row RED.
func TestActionGivesEKSKubeconfigToWorkspaceOwner(t *testing.T) {
	t.Run("the kubeconfig goes to the workspace's owner", func(t *testing.T) {
		a := newActionRun(t, testutil.ValidEKSEnvironment())
		uid, gid := useWorkspaceGroup(t, a.ws)
		var calls []chownCall
		a.r.chown = func(f *os.File, uid, gid int) error {
			calls = append(calls, chownCall{uid, gid})
			return nil
		}

		require.NoError(t, a.create())
		require.Equal(t, []chownCall{{uid, gid}}, calls)
		info, err := os.Stat(a.kubeconfig())
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	})

	t.Run("a failed chown fails the main phase, which deletes the environment", func(t *testing.T) {
		a := newActionRun(t, testutil.ValidEKSEnvironment())
		uid, gid := useWorkspaceGroup(t, a.ws)
		a.r.chown = func(*os.File, int, int) error { return errors.New("injected: operation not permitted") }

		require.EqualError(t, a.create(), fmt.Sprintf("chown kubeconfig %s to the workspace owner %d:%d: "+
			"injected: operation not permitted", a.kubeconfig(), uid, gid))
		require.True(t, a.f.Store.Empty(), "left after the cleanup: %v", a.f.Store.ResourceCounts())
		require.NoFileExists(t, a.kubeconfig())
		require.NoDirExists(t, a.checkpointDir())
	})
}

// TestActionRejectsInvalidEKSBeforeAnyCall: an eks environment without node
// groups fails Validate in the main phase, before any AWS call and before a
// checkpoint exists.
// Mutation: drop Validate from create -> Create runs and calls AWS -> RED.
func TestActionRejectsInvalidEKSBeforeAnyCall(t *testing.T) {
	env := testutil.ValidEKSEnvironment()
	env.Spec.EKS.NodeGroups = nil
	a := newActionRun(t, env)

	err := a.create()

	require.EqualError(t, err, "invalid environment in "+a.ws+"/eks.yaml: spec.eks.nodeGroups must have at least one entry")
	require.Zero(t, a.f.Store.CallCount())
	require.Empty(t, a.savedState())
	require.NoDirExists(t, filepath.Join(a.home, checkpoint.StoreDir))
}

// TestActionProviderBuildFailureLeavesNothing: when the eks provider cannot
// be built, nothing was created: the main phase removes its empty checkpoint
// and the post phase sends no request.
// Mutation: keep the checkpoint when nothing was recorded -> RED.
func TestActionProviderBuildFailureLeavesNothing(t *testing.T) {
	a := newActionRun(t, testutil.ValidEKSEnvironment())
	long := strings.Repeat("a", 60)
	a.r.eksOpts = append(a.r.eksOpts, eksprovider.WithClusterName(long))

	err := a.create()

	require.EqualError(t, err, `failed to create provider: eks provider: IAM role name "`+long+
		`-eks-cluster" is 72 characters; the limit is 64`)
	require.Empty(t, writeCalls(a.f, 0))
	require.NoDirExists(t, a.checkpointDir())
	from := a.f.Store.CallCount()
	require.NoError(t, a.post())
	require.Equal(t, from, a.f.Store.CallCount())
}

// TestActionCreateRequiresGitHubState: without GITHUB_STATE the post phase
// could not find the checkpoint, so the main phase creates nothing.
// Mutation: drop the check -> the environment is created -> RED.
func TestActionCreateRequiresGitHubState(t *testing.T) {
	a := newActionRun(t, testutil.ValidEKSEnvironment())
	unset(t, "GITHUB_STATE")

	require.EqualError(t, a.create(), "GITHUB_STATE is not set")
	require.Zero(t, a.f.Store.CallCount())
}

// TestActionConfigStaysInWorkspace: INPUT_HOLODECK_CONFIG names a file in
// the workspace; a path that leaves it, by "..", as an absolute path or
// through a symbolic link, fails the main phase before any AWS call.
// Mutation: join the input to the workspace path and read it -> the
// environment outside the workspace is created -> RED.
func TestActionConfigStaysInWorkspace(t *testing.T) {
	tests := []struct {
		name  string
		input string
		setup func(t *testing.T, ws, outside string)
		want  string
	}{
		{
			name:  "a path with ..",
			input: "../outside/eks.yaml",
			want:  `config file "../outside/eks.yaml" is not a path inside the workspace`,
		},
		{
			name:  "an absolute path",
			input: "/etc/eks.yaml",
			want:  `config file "/etc/eks.yaml" is not a path inside the workspace`,
		},
		{
			name:  "a symbolic link to a file outside",
			input: "link.yaml",
			setup: func(t *testing.T, ws, outside string) {
				require.NoError(t, os.Symlink(filepath.Join(outside, "eks.yaml"), filepath.Join(ws, "link.yaml")))
			},
			want: "read config file link.yaml: openat link.yaml: path escapes from parent",
		},
		{
			name:  "a directory that links outside",
			input: "dir/eks.yaml",
			setup: func(t *testing.T, ws, outside string) {
				require.NoError(t, os.Symlink(outside, filepath.Join(ws, "dir")))
			},
			want: "read config file dir/eks.yaml: openat dir/eks.yaml: path escapes from parent",
		},
		{
			name:  "a directory",
			input: "sub",
			setup: func(t *testing.T, ws, _ string) {
				require.NoError(t, os.Mkdir(filepath.Join(ws, "sub"), 0o700))
			},
			want: "read config file sub: not a regular file",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newActionRun(t, testutil.ValidEKSEnvironment())
			outside := filepath.Join(filepath.Dir(a.ws), "outside")
			require.NoError(t, os.Mkdir(outside, 0o700))
			writeConfig(t, outside, "eks.yaml", testutil.ValidEKSEnvironment())
			if tc.setup != nil {
				tc.setup(t, a.ws, outside)
			}
			t.Setenv("INPUT_HOLODECK_CONFIG", tc.input)

			require.EqualError(t, a.create(), tc.want)
			require.Zero(t, a.f.Store.CallCount())
			require.Empty(t, a.savedState())
		})
	}
}

// TestActionMainDispatch: the program name picks the phase. The post phase
// of a cleanup run has no checkpoint and sends no request: the VPC cleanup
// runs once, in the main phase.
// Mutations: dispatch the post phase on INPUT_ACTION -> the cleanup row
// deletes the VPC again -> RED; drop the unknown-action error -> RED.
func TestActionMainDispatch(t *testing.T) {
	t.Run("the post phase of a cleanup run deletes nothing", func(t *testing.T) {
		a := newActionRun(t, testutil.ValidEKSEnvironment())
		s := a.f.SeedEKSEnvironment("us-west-2", "ci1-old")
		t.Setenv("INPUT_ACTION", "cleanup")
		t.Setenv("INPUT_VPC_IDS", s.VpcID)
		t.Setenv("INPUT_AWS_REGION", "us-west-2")
		t.Setenv("INPUT_FORCE_CLEANUP", "true")

		require.NoError(t, a.post())

		require.Zero(t, a.f.Store.CallCount())
		requireEKSIntact(t, a.f, &s)
	})
	t.Run("an unknown action fails the main phase", func(t *testing.T) {
		a := newActionRun(t, testutil.ValidEKSEnvironment())
		t.Setenv("INPUT_ACTION", "destroy")

		require.EqualError(t, a.r.main("/go/bin/holodeck"), "unknown action: destroy. Valid actions: create, cleanup")
		require.Zero(t, a.f.Store.CallCount())
	})
	t.Run("the main program creates", func(t *testing.T) {
		a := newActionRun(t, testutil.ValidEKSEnvironment())

		require.NoError(t, a.r.main("/go/bin/holodeck"))

		require.Len(t, a.f.Store.Clusters, 1)
		require.Regexp(t, `^[0-9a-f]{32}$`, a.handle())
	})
}

// seedOrphanRole creates, 7h ago, a /holodeck/ role tagged for cluster
// "<name>-cluster" in us-west-2, a cluster that does not exist, with a
// managed policy attached.
func seedOrphanRole(t *testing.T, f *awsfake.Fake, name string) {
	t.Helper()
	seedOrphanRoleAt(t, f, name, time.Now().Add(-7*time.Hour))
}

// seedOrphanRoleAt is seedOrphanRole for a role created at created.
func seedOrphanRoleAt(t *testing.T, f *awsfake.Fake, name string, created time.Time) {
	t.Helper()
	f.Store.SetClock(func() time.Time { return created })
	defer f.Store.SetClock(nil)
	_, err := f.IAM.CreateRole(t.Context(), &iam.CreateRoleInput{
		RoleName: aws.String(name), Path: aws.String("/holodeck/"),
		AssumeRolePolicyDocument: aws.String(`{"Version":"2012-10-17"}`),
		Tags: []iamtypes.Tag{
			{Key: aws.String("holodeck.nvidia.com/cluster"), Value: aws.String(name + "-cluster")},
			{Key: aws.String("holodeck.nvidia.com/region"), Value: aws.String("us-west-2")},
		},
	})
	require.NoError(t, err)
	_, err = f.IAM.AttachRolePolicy(t.Context(), &iam.AttachRolePolicyInput{
		RoleName: aws.String(name), PolicyArn: aws.String("arn:aws:iam::aws:policy/AmazonEKSClusterPolicy"),
	})
	require.NoError(t, err)
}

// TestRunCleanupWithoutVPCIDsSweepsRoles: the periodic cleanup with no VPC
// selected still sweeps orphaned eks roles. The roles are the two the
// Action's own create made 7h ago, so the sweep matches the path and tags the
// eks provider sets; their cluster is then deleted out of band. Only the
// roles go: the sweep touches no VPC. A third orphan, created 1h ago, stands
// for the roles of a create still in progress (eks create makes its roles
// before CreateCluster, so DescribeCluster is NotFound until then): runCleanup
// sweeps with the 6h floor, so it is kept.
// Mutations: keep the old empty-input error -> "INPUT_VPC_IDS is required for
// cleanup action" -> RED; drop the sweep from runCleanup -> both roles remain
// -> RED; match a tag key the eks provider does not set -> both roles remain
// -> RED; X1, sweep with floor 0 instead of OrphanRoleFloor -> the 1h role is
// deleted -> RED; X2, sweep with OrphanRoleFloor/6 (1h) -> the 1h role is
// deleted -> RED.
func TestRunCleanupWithoutVPCIDsSweepsRoles(t *testing.T) {
	now := time.Now()
	a := newActionRun(t, testutil.ValidEKSEnvironment())
	a.f.Store.SetClock(func() time.Time { return now.Add(-7 * time.Hour) })
	require.NoError(t, a.create())
	a.f.Store.SetClock(nil)
	st := a.recorded().Status.EKS
	require.NotNil(t, st)
	require.Len(t, a.f.Store.Roles, 2)
	for key := range a.f.Store.Nodegroups {
		if strings.HasPrefix(key, st.ClusterName+"/") {
			delete(a.f.Store.Nodegroups, key)
		}
	}
	delete(a.f.Store.Clusters, st.ClusterName)
	seedOrphanRoleAt(t, a.f, "ci1-young-eks-node", now.Add(-time.Hour))
	a.r.cleanerOpts = append(a.r.cleanerOpts, cleanuppkg.WithClock(func() time.Time { return now }))
	t.Setenv("INPUT_VPC_IDS", "")
	t.Setenv("INPUT_AWS_REGION", "us-west-2")

	require.NoError(t, a.r.runCleanup())

	require.Equal(t, []string{"ci1-young-eks-node"}, slices.Sorted(maps.Keys(a.f.Store.Roles)))
	require.Contains(t, a.f.Store.Vpcs, st.VpcID)
}

// TestRunCleanupSweepsRolesAfterVPCs: with a VPC to clean up, here one that
// holds an eks environment, runCleanup tears the VPC down first and sweeps
// the orphaned roles after it.
// Mutations: sweep before the VPCs -> ListRoles precedes DeleteVpc -> RED;
// drop the sweep -> the orphan remains -> RED.
func TestRunCleanupSweepsRolesAfterVPCs(t *testing.T) {
	a := newActionRun(t, testutil.ValidEKSEnvironment())
	s := a.f.SeedEKSEnvironment("us-west-2", "ci1-old")
	seedOrphanRole(t, a.f, "ci1-gone-eks-node")
	t.Setenv("INPUT_VPC_IDS", s.VpcID)
	t.Setenv("INPUT_AWS_REGION", "us-west-2")
	t.Setenv("INPUT_FORCE_CLEANUP", "true")

	require.NoError(t, a.r.runCleanup())

	require.True(t, a.f.Store.Empty(), "resources left: %v", a.f.Store.ResourceCounts())
	log := a.f.Store.CallLog()
	lastDeleteVpc := -1
	for i, m := range log {
		if m == "DeleteVpc" {
			lastDeleteVpc = i
		}
	}
	firstListRoles := slices.Index(log, "ListRoles")
	require.NotEqual(t, -1, lastDeleteVpc, "DeleteVpc never called: %v", log)
	require.NotEqual(t, -1, firstListRoles, "ListRoles never called: %v", log)
	require.Less(t, lastDeleteVpc, firstListRoles, "%v", log)
}

// TestRunCleanupErrors: a failed sweep fails runCleanup, a sweep whose
// iam:ListRoles is denied is skipped and runCleanup succeeds, and a failed
// VPC does not stop the sweep; when both fail, both errors are returned.
// Mutations: log a sweep error and return nil -> the "sweep fails" row RED;
// fail on a denied iam:ListRoles -> the "sweep denied" row RED; skip the
// sweep after a failed VPC -> the orphan remains in the "vpc fails" row ->
// RED; return only the VPC error -> the "both fail" row RED.
func TestRunCleanupErrors(t *testing.T) {
	const sweepErr = "sweep orphan eks roles: list roles: injected"
	const vpcErr = "cleanup completed with errors: 0 succeeded, 1 failed"
	injected := errors.New("injected")
	// denied is the error IAM returns to a principal without iam:ListRoles.
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}
	tests := []struct {
		name    string
		failVPC bool
		// sweepErr is what ListRoles returns, or nil for no failure.
		sweepErr error
		// want is runCleanup's error; "" means nil.
		want string
		// orphanLeft is whether the orphan role is still there afterwards.
		orphanLeft bool
	}{
		{name: "sweep fails", sweepErr: injected, want: sweepErr, orphanLeft: true},
		{name: "sweep denied", sweepErr: denied, orphanLeft: true},
		{name: "vpc fails", failVPC: true, want: vpcErr},
		{name: "both fail", failVPC: true, sweepErr: injected, want: vpcErr + "\n" + sweepErr, orphanLeft: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newActionRun(t, testutil.ValidEKSEnvironment())
			s := a.f.SeedEKSEnvironment("us-west-2", "ci1-old")
			seedOrphanRole(t, a.f, "ci1-gone-eks-node")
			t.Setenv("INPUT_VPC_IDS", "")
			if tc.failVPC {
				t.Setenv("INPUT_VPC_IDS", s.VpcID)
				t.Setenv("INPUT_FORCE_CLEANUP", "true")
				a.f.Store.FailNext("ListClusters", errors.New("injected"))
			}
			if tc.sweepErr != nil {
				a.f.Store.FailNext("ListRoles", tc.sweepErr)
			}
			t.Setenv("INPUT_AWS_REGION", "us-west-2")

			err := a.r.runCleanup()

			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.want)
			}
			if tc.orphanLeft {
				require.Contains(t, a.f.Store.Roles, "ci1-gone-eks-node")
			} else {
				require.NotContains(t, a.f.Store.Roles, "ci1-gone-eks-node")
			}
		})
	}
}
