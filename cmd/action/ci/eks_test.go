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
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/internal/logger"
	cleanuppkg "github.com/NVIDIA/holodeck/pkg/cleanup"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	"github.com/NVIDIA/holodeck/pkg/provider/eks"
	"github.com/NVIDIA/holodeck/pkg/provider/envcache"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// actionEndpoint and actionCA are the API endpoint and CA that the fake gives
// the first cluster the Action creates.
const (
	actionEndpoint = "https://action.fake-eks.local"
	actionCA       = "YWN0aW9uLWNh" // base64("action-ca")
)

// actionRun is one Action workspace and the fake its runner acts on.
type actionRun struct {
	f  *awsfake.Fake
	ws string
	r  *runner
}

func (a *actionRun) cacheDir() string   { return filepath.Join(a.ws, ".cache") }
func (a *actionRun) cacheFile() string  { return filepath.Join(a.ws, ".cache", "holodeck.yaml") }
func (a *actionRun) kubeconfig() string { return filepath.Join(a.ws, "kubeconfig") }

// newActionRun writes env to <ws>/eks.yaml in a new workspace ws, sets what
// the Action reads from its environment (INPUT_HOLODECK_CONFIG=eks.yaml,
// GITHUB_SHA=0123456789abcdef, GITHUB_RUN_ATTEMPT=1, and every SSH key and
// credential input empty, so readInputs sets nothing) and returns a runner
// on ws whose eks providers and cleaners act on the fake clients of a new
// awsfake.Fake, with no-op sleeps, 1ms waiter delays, a fixed caller IP and a
// fixed EKS token, so nothing loads an AWS config. The runner's logger fails
// the test on log.Exit instead of exiting the test process.
func newActionRun(t *testing.T, env *v1alpha1.Environment) *actionRun {
	t.Helper()
	ws := t.TempDir()
	data, err := jyaml.MarshalYAML(env)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(ws, "eks.yaml"), data, 0o600))

	t.Setenv("INPUT_HOLODECK_CONFIG", "eks.yaml")
	t.Setenv("GITHUB_SHA", "0123456789abcdef")
	t.Setenv("GITHUB_RUN_ATTEMPT", "1")
	// getSSHKeyFile treats an empty AWS_SSH_KEY as unset.
	for _, k := range []string{
		"INPUT_AWS_SSH_KEY", "AWS_SSH_KEY", "INPUT_AWS_ACCESS_KEY_ID", "INPUT_AWS_SECRET_ACCESS_KEY",
		"INPUT_AWS_SESSION_TOKEN",
		"INPUT_VSPHERE_SSH_KEY", "INPUT_VSPHERE_USERNAME", "INPUT_VSPHERE_PASSWORD",
	} {
		t.Setenv(k, "")
	}

	f := awsfake.New()
	f.Store.SeedNextClusterEndpoint(actionEndpoint, actionCA)

	log := logger.NewLogger()
	log.Out = io.Discard
	log.ExitFunc = func(code int) { t.Fatalf("log.Exit(%d) called", code) }

	r := newRunner(log)
	r.workspace = ws
	r.eksOpts = []eks.Option{
		eks.WithEKSClient(f.EKS),
		eks.WithIAMClient(f.IAM),
		eks.WithEC2Client(f.EC2),
		eks.WithELBv2Client(f.ELBv2),
		eks.WithELBClient(f.ELB),
		eks.WithServiceQuotasClient(f.ServiceQuotas),
		eks.WithTokenSource(func(context.Context, string) (string, error) { return "k8s-aws-v1.fake", nil }),
		eks.WithCallerCIDR(func() (string, error) { return "203.0.113.7/32", nil }),
		eks.WithSleep(func(time.Duration) {}),
		eks.WithWaiterDelay(time.Millisecond),
	}
	r.cleanerOpts = []cleanuppkg.CleanerOption{
		cleanuppkg.WithEC2Client(f.EC2),
		cleanuppkg.WithELBv2Client(f.ELBv2),
		cleanuppkg.WithEKSClient(f.EKS),
		cleanuppkg.WithIAMClient(f.IAM),
		cleanuppkg.WithELBClient(f.ELB),
		cleanuppkg.WithSleep(func(ctx context.Context, _ time.Duration) error { return ctx.Err() }),
		cleanuppkg.WithEKSWaiterDelay(time.Millisecond),
	}
	return &actionRun{f: f, ws: ws, r: r}
}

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

// TestActionCreateEKS runs the Action's main step (no cache directory yet)
// on an eks environment: the eks provider creates the cluster under the name
// setCfgName drew and writes the kubeconfig to <ws>/kubeconfig, and nothing
// asks for an SSH key.
// Mutations: send eks through the SSH branch of entrypoint -> run returns
// "ssh key not provided" -> RED; drop WithKubeconfigPath from the eks
// provider -> no <ws>/kubeconfig -> RED.
func TestActionCreateEKS(t *testing.T) {
	a := newActionRun(t, testutil.ValidEKSEnvironment())

	require.NoError(t, a.r.run())

	require.Equal(t, actionEndpoint, kubeconfigServer(t, a.kubeconfig()))
	cache, err := envcache.Read(a.cacheFile())
	require.NoError(t, err)
	require.NotNil(t, cache.Status.EKS)
	require.Regexp(t, `^ci1-01234567-[a-z0-9]{8}$`, cache.Status.EKS.ClusterName)
	require.Len(t, a.f.Store.Clusters, 1)
	require.Contains(t, a.f.Store.Clusters, cache.Status.EKS.ClusterName)
	require.Zero(t, a.f.Store.CallsTo("RunInstances"))
	require.NoFileExists(t, filepath.Join(a.ws, ".cache", "key"))
}

// TestActionCleanupEKSUsesCachedNames (RF 2) runs the main step and then the
// post step, which finds the cache directory and cleans up. The post step
// draws a new environment name (setCfgName), so the delete must find every
// resource by the names in the cache's status.eks.
// Mutation: make the eks provider's Delete name the roles after the
// environment name (pkg/provider/eks/delete.go) -> both roles remain -> RED.
func TestActionCleanupEKSUsesCachedNames(t *testing.T) {
	a := newActionRun(t, testutil.ValidEKSEnvironment())
	require.NoError(t, a.r.run())
	require.FileExists(t, a.kubeconfig())

	require.NoError(t, a.r.run())

	require.True(t, a.f.Store.Empty(), "resources left: %v", a.f.Store.ResourceCounts())
	require.NoFileExists(t, a.kubeconfig())
}

// chownCall is one call of the runner's chown.
type chownCall struct {
	name     string
	uid, gid int
}

// TestActionGivesEKSKubeconfigToWorkspaceOwner (RF 13): the Action runs as
// root in its container, and the steps after it run on the runner host as
// the user that owns the workspace, so the main step chowns the kubeconfig
// to the workspace's owner and group and leaves it 0600. The file holds the
// endpoint, the CA and an exec stanza, no credential.
// Mutations: drop the chown -> the first row RED; chown to the process's
// uid and gid -> the first row RED (the workspace gets another group of the
// user's when it has one); ignore the chown error -> the second row RED.
func TestActionGivesEKSKubeconfigToWorkspaceOwner(t *testing.T) {
	// workspaceOwner gives ws a group other than the process's when the
	// user has one, and returns the owner and group of ws.
	workspaceOwner := func(t *testing.T, ws string) (int, int) {
		t.Helper()
		groups, err := os.Getgroups()
		require.NoError(t, err)
		for _, g := range groups {
			if g != os.Getegid() {
				require.NoError(t, os.Chown(ws, -1, g))
				break
			}
		}
		info, err := os.Stat(ws)
		require.NoError(t, err)
		st, ok := info.Sys().(*syscall.Stat_t)
		require.True(t, ok)
		return int(st.Uid), int(st.Gid)
	}

	t.Run("the kubeconfig goes to the workspace's owner", func(t *testing.T) {
		a := newActionRun(t, testutil.ValidEKSEnvironment())
		uid, gid := workspaceOwner(t, a.ws)
		var calls []chownCall
		a.r.chown = func(name string, uid, gid int) error {
			calls = append(calls, chownCall{name, uid, gid})
			return nil
		}

		require.NoError(t, a.r.run())
		require.Equal(t, []chownCall{{a.kubeconfig(), uid, gid}}, calls)
		info, err := os.Stat(a.kubeconfig())
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	})

	t.Run("a failed chown fails the main step, which deletes the environment", func(t *testing.T) {
		a := newActionRun(t, testutil.ValidEKSEnvironment())
		uid, gid := workspaceOwner(t, a.ws)
		a.r.chown = func(string, int, int) error { return errors.New("injected: operation not permitted") }

		require.EqualError(t, a.r.run(), fmt.Sprintf("chown kubeconfig %s to the workspace owner %d:%d: "+
			"injected: operation not permitted", a.kubeconfig(), uid, gid))
		require.True(t, a.f.Store.Empty(), "left after the cleanup: %v", a.f.Store.ResourceCounts())
		require.NoFileExists(t, a.kubeconfig())
	})
}

// TestActionRejectsInvalidEKSBeforeAnyCall: an eks environment without node
// groups fails Validate in the main step, before any AWS call. run returns
// that error, and the test process is still alive: the cleanup after the
// failed entrypoint finds no cache file and returns nil instead of exiting.
// Mutations: drop Validate from entrypoint -> Create runs and calls AWS ->
// RED; restore os.Exit(1) for a missing cache file in cleanup -> the test
// binary exits before this test reports -> RED.
func TestActionRejectsInvalidEKSBeforeAnyCall(t *testing.T) {
	env := testutil.ValidEKSEnvironment()
	env.Spec.EKS.NodeGroups = nil
	a := newActionRun(t, env)

	err := a.r.run()

	require.EqualError(t, err, "invalid environment in "+a.ws+"/eks.yaml: spec.eks.nodeGroups must have at least one entry")
	require.Zero(t, a.f.Store.CallCount())
}

// TestActionEKSKeepsCacheDirWhenProviderFails: the main step makes the cache
// directory before it builds the eks provider, so when the build fails the
// post step takes the cleanup path (it finds the directory) and never runs
// create a second time.
// Mutation: make the cache directory only for provider aws -> no
// <ws>/.cache after the main step -> RED.
func TestActionEKSKeepsCacheDirWhenProviderFails(t *testing.T) {
	a := newActionRun(t, testutil.ValidEKSEnvironment())
	long := strings.Repeat("a", 60)
	a.r.eksOpts = append(a.r.eksOpts, eks.WithClusterName(long))

	err := a.r.run()

	require.EqualError(t, err, `failed to create provider: eks provider: IAM role name "`+long+
		`-eks-cluster" is 72 characters; the limit is 64`)
	require.DirExists(t, a.cacheDir())
	require.NoError(t, a.r.run())
	require.Zero(t, a.f.Store.CallCount())
}

// TestActionErrorPathsReturnErrors drives every site that exited the process
// (os.Exit or log.Exit) before the runner: each now returns, and a row that
// reaches its assertions shows the test process is still alive. Each row
// names its former site and the mutation that turns it RED.
func TestActionErrorPathsReturnErrors(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, a *actionRun)
		call  func(t *testing.T, a *actionRun) error
		// want returns the exact error call must return; "" means nil.
		want  func(a *actionRun) string
		check func(t *testing.T, a *actionRun)
	}{
		{
			// entrypoint.go:37. Mutations: restore os.Exit(1) -> the
			// binary exits; ignore configPath's error in entrypoint ->
			// "error reading config file: ..." -> RED.
			name:  "entrypoint without INPUT_HOLODECK_CONFIG",
			setup: func(t *testing.T, _ *actionRun) { t.Setenv("INPUT_HOLODECK_CONFIG", "") },
			call:  func(_ *testing.T, a *actionRun) error { return a.r.entrypoint() },
			want:  func(*actionRun) string { return "config file not provided" },
		},
		{
			// cleanup.go:37. Mutations: restore os.Exit(1) -> the binary
			// exits; ignore configPath's error in cleanup -> RED.
			name:  "cleanup without INPUT_HOLODECK_CONFIG",
			setup: func(t *testing.T, _ *actionRun) { t.Setenv("INPUT_HOLODECK_CONFIG", "") },
			call:  func(_ *testing.T, a *actionRun) error { return a.r.cleanup() },
			want:  func(*actionRun) string { return "config file not provided" },
		},
		{
			// cleanup.go:91. Mutations: restore os.Exit(1) -> the binary
			// exits; ignore configPath's error in isTerminated -> RED.
			name:  "isTerminated without INPUT_HOLODECK_CONFIG",
			setup: func(t *testing.T, _ *actionRun) { t.Setenv("INPUT_HOLODECK_CONFIG", "") },
			call: func(t *testing.T, a *actionRun) error {
				terminated, err := a.r.isTerminated()
				require.False(t, terminated)
				return err
			},
			want: func(*actionRun) string { return "config file not provided" },
		},
		{
			// cleanup.go:52, cache file absent: nothing was created, so
			// there is nothing to delete. Mutation: restore os.Exit(1) ->
			// the binary exits -> RED.
			name: "cleanup without a cache file",
			call: func(_ *testing.T, a *actionRun) error { return a.r.cleanup() },
			want: func(*actionRun) string { return "" },
			check: func(t *testing.T, a *actionRun) {
				require.Zero(t, a.f.Store.CallCount())
				require.NoDirExists(t, a.cacheDir())
			},
		},
		{
			// cleanup.go:52, cache file unreadable: whether anything was
			// created is unknown, so cleanup fails. Mutation: return nil for
			// every stat error -> RED.
			name: "cleanup with an unreadable cache directory",
			setup: func(t *testing.T, a *actionRun) {
				if os.Geteuid() == 0 {
					t.Skip("root reads a directory of mode 0000")
				}
				require.NoError(t, os.Mkdir(a.cacheDir(), 0o000))
				t.Cleanup(func() { _ = os.Chmod(a.cacheDir(), 0o700) }) //nolint:gosec // G302: restores a test dir for t.TempDir removal
			},
			call: func(_ *testing.T, a *actionRun) error { return a.r.cleanup() },
			want: func(a *actionRun) string {
				return "error reading cache file: stat " + a.cacheFile() + ": permission denied"
			},
			check: func(t *testing.T, a *actionRun) { require.Zero(t, a.f.Store.CallCount()) },
		},
		{
			// cleanup.go:62 (log.Exit after a failed Delete), through the
			// post step. The kubeconfig stays, as it did when the process
			// exited there. Mutations: restore log.Error and log.Exit(1) ->
			// the logger's ExitFunc fails the row; drop the Delete error ->
			// run returns nil and the kubeconfig is removed -> RED.
			name: "post step when Delete fails",
			setup: func(t *testing.T, a *actionRun) {
				require.NoError(t, envcache.Write(testutil.ValidEKSEnvironment(), a.cacheFile()))
				require.NoError(t, os.WriteFile(a.kubeconfig(), []byte("kubeconfig"), 0o600))
			},
			call: func(_ *testing.T, a *actionRun) error { return a.r.run() },
			want: func(a *actionRun) string {
				return "failed to delete environment: delete eks environment: " + a.cacheFile() +
					" records no status.eks.region"
			},
			check: func(t *testing.T, a *actionRun) {
				require.FileExists(t, a.kubeconfig())
				require.Zero(t, a.f.Store.CallCount())
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newActionRun(t, testutil.ValidEKSEnvironment())
			if tc.setup != nil {
				tc.setup(t, a)
			}

			err := tc.call(t, a)

			if want := tc.want(a); want == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, want)
			}
			if tc.check != nil {
				tc.check(t, a)
			}
		})
	}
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
	require.NoError(t, a.r.run())
	a.f.Store.SetClock(nil)
	cache, err := envcache.Read(a.cacheFile())
	require.NoError(t, err)
	st := cache.Status.EKS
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
