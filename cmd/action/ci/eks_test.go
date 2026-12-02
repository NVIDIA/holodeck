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
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
