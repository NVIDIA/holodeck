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

package main

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/internal/logger"
	pkgcleanup "github.com/NVIDIA/holodeck/pkg/cleanup"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	"github.com/NVIDIA/holodeck/pkg/provider/eks"
	"github.com/NVIDIA/holodeck/pkg/provider/envcache"
	"github.com/NVIDIA/holodeck/pkg/sshutil/sshtest"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// dispatchID is the instance ID of the eks environment in every row's cache
// directory.
const dispatchID = "1a2b3c4d"

// createdEndpoint and createdCA are the API endpoint and CA that the fake
// gives the next cluster it creates, which is the create row's cluster.
const (
	createdEndpoint = "https://created.fake-eks.local"
	createdCA       = "Y3JlYXRlZC1jYQ==" // base64("created-ca")
)

// dispatchRun is what one TestEKSCommandDispatch row runs against and what
// it left behind.
type dispatchRun struct {
	f *awsfake.Fake
	// st is the status.eks of the environment the row seeded and
	// testutil.WriteEKSCache wrote.
	st v1alpha1.EKSStatus
	// dir is the cache directory; it holds <dispatchID>.yaml.
	dir string
	// envFile holds testutil.ValidEKSEnvironment.
	envFile string
	// kubeconfig is the path create -k writes to; out the path get
	// kubeconfig -o and the scp rows write to.
	kubeconfig string
	out        string
	// cacheBefore is dispatchID's cache file as it was right before the
	// row's command ran.
	cacheBefore []byte
	// probe, when a row's setup set it, is the host of the node that
	// useNodeHost wrote into the cache.
	probe *dialProbe
	// log is what the logger wrote to log.Out; stdout what the last run
	// wrote to os.Stdout (logger.Loading, Check, Warning and Error print
	// there).
	log    *bytes.Buffer
	stdout string
	// run runs one holodeck command line through a new NewApp over the
	// fake clients, logging to log and keeping its stdout in stdout.
	run func(args ...string) error
}

// cacheFile returns the path of dispatchID's cache file.
func (r *dispatchRun) cacheFile() string {
	return filepath.Join(r.dir, dispatchID+".yaml")
}

// longEnvName returns a metadata.name of 53 characters. ClusterRoleName
// appends "-eks-cluster" (12 characters), so a cluster named after it would
// need a 65-character IAM role name, one over the limit of 64; create names
// the cluster after the 8-character instance ID instead.
func longEnvName() string { return strings.Repeat("a", 53) }

// useLongEnvName points r.envFile at testutil.ValidEKSEnvironment renamed to
// longEnvName.
func useLongEnvName(t *testing.T, r *dispatchRun) {
	t.Helper()
	env := testutil.ValidEKSEnvironment()
	env.Name = longEnvName()
	r.envFile = writeEnvFile(t, env)
}

// editCache rewrites dispatchID's cache file with edit applied.
func editCache(t *testing.T, r *dispatchRun, edit func(env *v1alpha1.Environment)) {
	t.Helper()
	env, err := envcache.Read(r.cacheFile())
	require.NoError(t, err)
	edit(env)
	require.NoError(t, envcache.Write(env, r.cacheFile()))
}

// requireUntouched checks that a failed command made no AWS call and kept
// dispatchID's cache file.
func requireUntouched(t *testing.T, r *dispatchRun) {
	t.Helper()
	require.Zero(t, r.f.Store.CallCount())
	require.FileExists(t, r.cacheFile())
}

// requireRejected checks what a rejected command left: no AWS call, nothing
// on stdout, dispatchID's cache file byte for byte as before, and, when the
// row has a dial probe, no connection to it.
func requireRejected(t *testing.T, r *dispatchRun) {
	t.Helper()
	requireUntouched(t, r)
	require.Empty(t, r.stdout)
	after, err := os.ReadFile(r.cacheFile())
	require.NoError(t, err)
	require.Equal(t, string(r.cacheBefore), string(after))
	if r.probe != nil {
		require.Zero(t, r.probe.dials.Load(), "connections to the node host")
	}
}

// missingProfile points AWS_PROFILE at a profile that no config file has, so
// any AWS config load in the row fails.
func missingProfile(t *testing.T) { t.Setenv("AWS_PROFILE", "holodeck-missing-profile") }

// requireLine checks that out has line as one whole line.
func requireLine(t *testing.T, out, line string) {
	t.Helper()
	require.Contains(t, strings.Split(out, "\n"), line, "output:\n%s", out)
}

// dialProbe is a TCP listener on 127.0.0.1 that counts the connections it
// accepts and closes each one at once, so an SSH dial to it fails right
// after the TCP connect.
type dialProbe struct {
	ln    net.Listener
	dials atomic.Int32
}

// newDialProbe starts a dialProbe that t.Cleanup stops.
func newDialProbe(t *testing.T) *dialProbe {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &dialProbe{ln: ln}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return // the listener was closed
			}
			p.dials.Add(1)
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return p
}

// useNodeHost gives dispatchID's cache a valid SSH key and a node whose
// public IP is a new dial probe, so a command that looked up an SSH host for
// the eks environment would find one and dial it. An eks cache never names
// such a node; the rows check that the rejections key on the provider, not
// on a failed host lookup.
func useNodeHost(t *testing.T, r *dispatchRun) {
	t.Helper()
	r.probe = newDialProbe(t)
	keyPath, _ := sshtest.GenerateKey(t)
	editCache(t, r, func(env *v1alpha1.Environment) {
		env.Spec.PrivateKey = keyPath
		env.Spec.Cluster = &v1alpha1.ClusterSpec{Region: "us-west-2"}
		env.Status.Cluster = &v1alpha1.ClusterStatus{Nodes: []v1alpha1.NodeStatus{
			{Name: "node-0", Role: "control-plane", PublicIP: r.probe.ln.Addr().String()},
		}}
	})
}

// rowCommand reports whether a TestEKSCommandDispatch row named name runs
// the command (or "<command> <subcommand>") cmd: the name is cmd or starts
// with cmd followed by a space or a comma.
func rowCommand(name, cmd string) bool {
	return name == cmd || strings.HasPrefix(name, cmd+" ") || strings.HasPrefix(name, cmd+",")
}

// fakeOptions returns the app options that route every eks provider and
// cleaner the commands build to the fake clients of f, with no-op sleeps,
// 1ms waiter delays, a fixed caller IP and a fixed EKS token, so no command
// loads an AWS config.
func fakeOptions(f *awsfake.Fake) []AppOption {
	return []AppOption{
		WithEKSOptions(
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
		),
		WithCleanerOptions(
			pkgcleanup.WithEC2Client(f.EC2),
			pkgcleanup.WithELBv2Client(f.ELBv2),
			pkgcleanup.WithEKSClient(f.EKS),
			pkgcleanup.WithIAMClient(f.IAM),
			pkgcleanup.WithELBClient(f.ELB),
			pkgcleanup.WithSTSClient(f.STS),
			pkgcleanup.WithSleep(func(ctx context.Context, _ time.Duration) error { return ctx.Err() }),
			pkgcleanup.WithEKSWaiterDelay(time.Millisecond),
		),
	}
}

// writeEnvFile stores env as an environment file and returns its path.
func writeEnvFile(t *testing.T, env *v1alpha1.Environment) string {
	t.Helper()
	data, err := jyaml.MarshalYAML(env)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "env.yaml")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

// captureStdout runs fn with os.Stdout redirected and returns what fn wrote
// to it.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	orig := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = orig }()

	copied := make(chan string)
	go func() {
		var b bytes.Buffer
		_, _ = io.Copy(&b, r)
		copied <- b.String()
	}()
	fn()
	os.Stdout = orig
	require.NoError(t, w.Close())
	out := <-copied
	require.NoError(t, r.Close())
	return out
}

// dispatchKubeconfig is the part of a written kubeconfig the rows check.
type dispatchKubeconfig struct {
	CurrentContext string `json:"current-context"`
	Clusters       []struct {
		Cluster struct {
			Server string `json:"server"`
		} `json:"cluster"`
	} `json:"clusters"`
}

// readKubeconfig loads the kubeconfig at path, which must name one cluster.
func readKubeconfig(t *testing.T, path string) dispatchKubeconfig {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // G304: a path under t.TempDir()
	require.NoError(t, err)
	var kc dispatchKubeconfig
	require.NoError(t, yaml.Unmarshal(data, &kc))
	require.Len(t, kc.Clusters, 1)
	return kc
}

// createdID returns the instance ID of the one cache file in dir besides
// dispatchID's.
func createdID(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var ids []string
	for _, e := range entries {
		if id := strings.TrimSuffix(e.Name(), ".yaml"); id != dispatchID {
			ids = append(ids, id)
		}
	}
	require.Len(t, ids, 1, "cache files besides %s.yaml", dispatchID)
	return ids[0]
}

// dispatchRow is one TestEKSCommandDispatch row. Its name starts with the
// command it runs (TestDispatchTableCoversEveryCommand reads it).
type dispatchRow struct {
	name string
	// noOptions runs the command through NewApp(log) with no options, as
	// a user runs it, instead of over the fake clients.
	noOptions bool
	// before runs first: a row sets its environment there, or skips when
	// it cannot pass yet.
	before func(t *testing.T)
	// setup, when set, changes the row's files after the seed is
	// written and before args runs.
	setup func(t *testing.T, r *dispatchRun)
	args  func(r *dispatchRun) []string
	// wantErr, when set, returns the exact error args must give;
	// otherwise args must succeed.
	wantErr func(r *dispatchRun) string
	check   func(t *testing.T, r *dispatchRun)
}

// dispatchRows returns the TestEKSCommandDispatch rows. Each row names the
// mutation that turns it RED.
func dispatchRows() []dispatchRow {
	return []dispatchRow{
		{
			// Mutations: drop create's eks case -> no cache file is written
			// and create fails; drop WithClusterName(instanceID) -> the
			// cluster and the kubeconfig context are "test-eks"; drop
			// WithKubeconfigPath -> no kubeconfig; drop the eks success
			// message -> no "holodeck get kubeconfig <id>" line; add an
			// SSH line to the eks success message -> it contains "ssh".
			name: "create",
			args: func(r *dispatchRun) []string {
				return []string{"create", "-f", r.envFile, "-c", r.dir, "-k", r.kubeconfig}
			},
			check: func(t *testing.T, r *dispatchRun) {
				id := createdID(t, r.dir)
				require.Equal(t, 2, r.f.Store.ResourceCounts()["clusters"])
				kc := readKubeconfig(t, r.kubeconfig)
				require.Equal(t, id, kc.CurrentContext)
				require.Equal(t, createdEndpoint, kc.Clusters[0].Cluster.Server)
				require.Zero(t, r.f.Store.CallsTo("RunInstances"))
				require.Contains(t, r.log.String(), "holodeck get kubeconfig "+id+"\n")
				// The nodes of an eks environment take no SSH, so the
				// success message has no SSH lines.
				i := strings.Index(r.log.String(), "Successfully created EKS environment: "+id)
				require.GreaterOrEqual(t, i, 0, "log:\n%s", r.log.String())
				require.NotContains(t, strings.ToLower(r.log.String()[i:]), "ssh")
			},
		},
		{
			// create names the cluster after the instance ID, so it accepts a
			// metadata.name too long to name the IAM roles; get kubeconfig
			// and delete must build their provider with the cluster name
			// create used. Mutations: drop WithClusterName from get
			// kubeconfig or from DeleteInstance -> that command fails with
			// `eks provider: IAM role name "<53 a>-eks-cluster" is 65
			// characters; the limit is 64` and delete leaves every resource
			// of the new environment.
			name:  "create, get kubeconfig and delete with a 53-character name",
			setup: useLongEnvName,
			args: func(r *dispatchRun) []string {
				return []string{"create", "-f", r.envFile, "-c", r.dir}
			},
			check: func(t *testing.T, r *dispatchRun) {
				id := createdID(t, r.dir)
				require.NoError(t, r.run("get", "kubeconfig", "-c", r.dir, "-o", r.out, id), "log:\n%s", r.log.String())
				require.Equal(t, createdEndpoint, readKubeconfig(t, r.out).Clusters[0].Cluster.Server)
				require.NoError(t, r.run("delete", "-c", r.dir, id, dispatchID), "log:\n%s", r.log.String())
				require.True(t, r.f.Store.Empty(), "resources left: %v", r.f.Store.ResourceCounts())
				entries, err := os.ReadDir(r.dir)
				require.NoError(t, err)
				require.Empty(t, entries)
			},
		},
		{
			// Mutation: drop the --provision rejection from create's
			// Before -> the cluster is created and provisioning fails
			// later with another error.
			name: "create --provision",
			args: func(r *dispatchRun) []string {
				return []string{"create", "-p", "-f", r.envFile, "-c", r.dir}
			},
			wantErr: func(*dispatchRun) string { return "create --provision is not supported for provider eks" },
			check: func(t *testing.T, r *dispatchRun) {
				require.Zero(t, r.f.Store.CallCount())
				entries, err := os.ReadDir(r.dir)
				require.NoError(t, err)
				require.Len(t, entries, 1)
			},
		},
		{
			// Mutations: drop dryrun's eks case -> "unknown provider eks";
			// run provisioner.Dryrun for eks -> stdout has "Resolving
			// dependencies".
			name: "dryrun",
			args: func(r *dispatchRun) []string {
				return []string{"dryrun", "-f", r.envFile}
			},
			check: func(t *testing.T, r *dispatchRun) {
				require.Equal(t, 1, r.f.Store.CallsTo("GetServiceQuota"))
				require.NotContains(t, r.stdout, "Resolving dependencies")
			},
		},
		{
			// dryrun checks the IAM role names at the length create gives
			// them: create names the cluster after an 8-character instance
			// ID, so dryrun names it "<new-id>". Mutation: drop dryrun's
			// WithClusterName -> `eks provider: IAM role name "<53
			// a>-eks-cluster" is 65 characters; the limit is 64`.
			name:  "dryrun with a 53-character name",
			setup: useLongEnvName,
			args: func(r *dispatchRun) []string {
				return []string{"dryrun", "-f", r.envFile}
			},
			check: func(t *testing.T, r *dispatchRun) {
				require.Equal(t, 1, r.f.Store.CallsTo("GetServiceQuota"))
				require.Contains(t, r.log.String(), "Dry run passed for EKS environment <new-id> in us-west-2\n")
			},
		},
		{
			// Mutation: drop get kubeconfig's eks branch -> "instance
			// 1a2b3c4d does not have Kubernetes installed".
			name: "get kubeconfig",
			args: func(r *dispatchRun) []string {
				return []string{"get", "kubeconfig", "-c", r.dir, "-o", r.out, dispatchID}
			},
			check: func(t *testing.T, r *dispatchRun) {
				cached, err := envcache.Read(filepath.Join(r.dir, dispatchID+".yaml"))
				require.NoError(t, err)
				require.False(t, cached.Spec.Kubernetes.Install)
				kc := readKubeconfig(t, r.out)
				require.Equal(t, dispatchID, kc.CurrentContext)
				require.NotEmpty(t, r.st.Endpoint)
				require.Equal(t, r.st.Endpoint, kc.Clusters[0].Cluster.Server)
			},
		},
		{
			// Mutation: change get kubeconfig's "failed to create EKS
			// provider" wrapper -> the message differs.
			name: "get kubeconfig without spec.eks",
			setup: func(t *testing.T, r *dispatchRun) {
				editCache(t, r, func(env *v1alpha1.Environment) { env.Spec.EKS = nil })
			},
			args: func(r *dispatchRun) []string {
				return []string{"get", "kubeconfig", "-c", r.dir, "-o", r.out, dispatchID}
			},
			wantErr: func(*dispatchRun) string {
				return "failed to create EKS provider: eks provider: spec.eks is required"
			},
			check: func(t *testing.T, r *dispatchRun) {
				requireUntouched(t, r)
				require.NoFileExists(t, r.out)
			},
		},
		{
			// A cache with no status.eks (create failed before recording
			// any) still builds the provider: the cluster name falls back
			// to the instance ID. Mutations: read status.eks.clusterName
			// without the nil check -> panic; change the "failed to write
			// kubeconfig" wrapper -> the message differs.
			name: "get kubeconfig without status.eks",
			setup: func(t *testing.T, r *dispatchRun) {
				editCache(t, r, func(env *v1alpha1.Environment) { env.Status.EKS = nil })
			},
			args: func(r *dispatchRun) []string {
				return []string{"get", "kubeconfig", "-c", r.dir, "-o", r.out, dispatchID}
			},
			wantErr: func(r *dispatchRun) string {
				return "failed to write kubeconfig: write kubeconfig: " + r.cacheFile() +
					" records no status.eks.clusterName or status.eks.region"
			},
			check: func(t *testing.T, r *dispatchRun) {
				requireUntouched(t, r)
				require.NoFileExists(t, r.out)
			},
		},
		{
			// Mutation: drop DeleteInstance's eks case -> the cache file
			// goes but every seeded resource stays.
			name: "delete",
			args: func(r *dispatchRun) []string {
				return []string{"delete", "-c", r.dir, dispatchID}
			},
			check: func(t *testing.T, r *dispatchRun) {
				require.True(t, r.f.Store.Empty(), "resources left: %v", r.f.Store.ResourceCounts())
				_, err := os.Stat(filepath.Join(r.dir, dispatchID+".yaml"))
				require.ErrorIs(t, err, fs.ErrNotExist)
			},
		},
		{
			// Mutation: change DeleteInstance's "failed to create EKS
			// provider" wrapper -> the message differs.
			name: "delete without spec.eks",
			setup: func(t *testing.T, r *dispatchRun) {
				editCache(t, r, func(env *v1alpha1.Environment) { env.Spec.EKS = nil })
			},
			args: func(r *dispatchRun) []string {
				return []string{"delete", "-c", r.dir, dispatchID}
			},
			wantErr: func(*dispatchRun) string {
				return "failed to delete instance 1a2b3c4d: failed to create EKS provider: eks provider: spec.eks is required"
			},
			check: requireUntouched,
		},
		{
			// A cache with no status.eks still builds the provider: the
			// cluster name falls back to the instance ID. Mutations: read
			// status.eks.clusterName without the nil check -> panic; change
			// the "failed to delete EKS resources" wrapper -> the message
			// differs.
			name: "delete without status.eks",
			setup: func(t *testing.T, r *dispatchRun) {
				editCache(t, r, func(env *v1alpha1.Environment) { env.Status.EKS = nil })
			},
			args: func(r *dispatchRun) []string {
				return []string{"delete", "-c", r.dir, dispatchID}
			},
			wantErr: func(r *dispatchRun) string {
				return "failed to delete instance 1a2b3c4d: failed to delete EKS resources: delete eks environment: " +
					r.cacheFile() + " records no status.eks.region"
			},
			check: requireUntouched,
		},
		{
			// The cleanup command tears down the eks environment in the VPC.
			// Mutations: drop the cleaner options where the cleanup command
			// builds its cleaner (cmd/cli/cleanup) or where NewApp builds the
			// command (cmd/cli/main.go) -> the cleaner loads a real AWS
			// config and the fake keeps every resource -> RED.
			name: "cleanup",
			args: func(r *dispatchRun) []string {
				return []string{"cleanup", "--region", "us-west-2", "--force", r.st.VpcID}
			},
			check: func(t *testing.T, r *dispatchRun) {
				require.True(t, r.f.Store.Empty(), "resources left: %v", r.f.Store.ResourceCounts())
			},
		},

		// The commands that need SSH reject eks before any AWS call or SSH
		// dial. These rows run over the fake clients so that an AWS call
		// through them would count; ssh, scp, update and status take no
		// eks options, so for them an AWS call would instead load a
		// config.
		{
			// Mutation: drop get ssh-config's eks rejection -> "failed to
			// get host URL: provider eks has no SSH host".
			name: "get ssh-config",
			args: func(r *dispatchRun) []string {
				return []string{"get", "ssh-config", "-c", r.dir, dispatchID}
			},
			wantErr: func(*dispatchRun) string { return "get ssh-config is not supported for provider eks" },
			check:   requireRejected,
		},
		{
			// Mutation: reject eks only when no host is found -> get
			// ssh-config prints a Host block for the node.
			name:  "get ssh-config with a node host",
			setup: useNodeHost,
			args: func(r *dispatchRun) []string {
				return []string{"get", "ssh-config", "-c", r.dir, dispatchID}
			},
			wantErr: func(*dispatchRun) string { return "get ssh-config is not supported for provider eks" },
			check:   requireRejected,
		},
		{
			// Mutation: drop ssh's eks rejection -> "failed to get host
			// URL: provider eks has no SSH host".
			name: "ssh",
			args: func(r *dispatchRun) []string {
				return []string{"ssh", "-c", r.dir, dispatchID}
			},
			wantErr: func(*dispatchRun) string { return "ssh is not supported for provider eks" },
			check:   requireRejected,
		},
		{
			// Mutation: reject eks only when no host is found -> ssh dials
			// the node: the probe counts connections and the error is
			// "failed to connect: ...".
			name:  "ssh with a node host",
			setup: useNodeHost,
			args: func(r *dispatchRun) []string {
				return []string{"ssh", "-c", r.dir, dispatchID, "--", "true"}
			},
			wantErr: func(*dispatchRun) string { return "ssh is not supported for provider eks" },
			check:   requireRejected,
		},
		{
			// Mutation: drop scp's eks rejection -> "failed to get host
			// URL: provider eks has no SSH host".
			name: "scp",
			args: func(r *dispatchRun) []string {
				return []string{"scp", "-c", r.dir, dispatchID + ":/tmp/x", r.out}
			},
			wantErr: func(*dispatchRun) string { return "scp is not supported for provider eks" },
			check: func(t *testing.T, r *dispatchRun) {
				requireRejected(t, r)
				require.NoFileExists(t, r.out)
			},
		},
		{
			// Mutation: reject eks only when no host is found -> scp dials
			// the node: the probe counts connections and the error is
			// "failed to connect: ...".
			name:  "scp with a node host",
			setup: useNodeHost,
			args: func(r *dispatchRun) []string {
				return []string{"scp", "-c", r.dir, dispatchID + ":/tmp/x", r.out}
			},
			wantErr: func(*dispatchRun) string { return "scp is not supported for provider eks" },
			check: func(t *testing.T, r *dispatchRun) {
				requireRejected(t, r)
				require.NoFileExists(t, r.out)
			},
		},
		{
			// Mutations: drop update's eks rejection -> update succeeds
			// and writes the label a=b into the cache; reject after the
			// labels are applied and written -> the cache file differs.
			name: "update",
			args: func(r *dispatchRun) []string {
				return []string{"update", "-c", r.dir, "--label", "a=b", dispatchID}
			},
			wantErr: func(*dispatchRun) string { return "update is not supported for provider eks" },
			check:   requireRejected,
		},
		{
			// Mutation: drop status's --live rejection -> status succeeds
			// and prints the status block.
			name: "status --live",
			args: func(r *dispatchRun) []string {
				return []string{"status", "-c", r.dir, "--live", dispatchID}
			},
			wantErr: func(*dispatchRun) string { return "status --live is not supported for provider eks" },
			check:   requireRejected,
		},

		// The read-only commands read the cache only: they run as a user
		// runs them (no fake clients) with an AWS_PROFILE that names a
		// missing profile, so loading an AWS config would fail.
		{
			// Mutations: drop getProviderStatus's eks branch -> "Status:
			// unknown"; load an AWS config in it -> the missing profile
			// fails the load -> "Status: unknown".
			name:      "status",
			noOptions: true,
			before:    missingProfile,
			args: func(r *dispatchRun) []string {
				return []string{"status", "-c", r.dir, dispatchID}
			},
			check: func(t *testing.T, r *dispatchRun) {
				requireLine(t, r.stdout, "Instance ID: "+dispatchID)
				requireLine(t, r.stdout, "Provider: eks")
				requireLine(t, r.stdout, "Status: running")
			},
		},
		{
			// Mutation: drop getProviderStatus's eks branch -> the STATUS
			// column is "unknown".
			name:      "list",
			noOptions: true,
			before:    missingProfile,
			args: func(r *dispatchRun) []string {
				return []string{"list", "-c", r.dir}
			},
			check: func(t *testing.T, r *dispatchRun) {
				var row []string
				for _, line := range strings.Split(r.stdout, "\n") {
					if f := strings.Fields(line); len(f) > 0 && f[0] == dispatchID {
						row = f
					}
				}
				// INSTANCE ID, NAME, PROVIDER, TYPE, NODES, STATUS,
				// PROVISIONED, then AGE, which varies.
				require.Len(t, row, 8, "stdout:\n%s", r.stdout)
				require.Equal(t, []string{dispatchID, "test-eks", "eks", "single", "1", "running", "false"}, row[:7])
			},
		},
		{
			// Mutations: drop describe's EKS section -> no "=== EKS ==="
			// block; drop one of its fields -> the block differs; drop
			// getProviderStatus's eks branch -> "State: unknown".
			name:      "describe",
			noOptions: true,
			before:    missingProfile,
			args: func(r *dispatchRun) []string {
				return []string{"describe", "-c", r.dir, dispatchID}
			},
			check: func(t *testing.T, r *dispatchRun) {
				requireLine(t, r.stdout, "ID:           "+dispatchID)
				requireLine(t, r.stdout, "State: running")
				require.NotEmpty(t, r.st.Endpoint)
				require.Contains(t, r.stdout, "\n=== EKS ===\n"+
					"Cluster:             "+dispatchID+"\n"+
					"Region:              us-west-2\n"+
					"Endpoint:            "+r.st.Endpoint+"\n"+
					"Kubernetes Version:  1.37\n"+
					"Node Groups:         ng\n")
			},
		},
		{
			// A cache with no status.eks has no EKS section. Mutation: read
			// status.eks without the nil check -> panic.
			name:      "describe without status.eks",
			noOptions: true,
			before:    missingProfile,
			setup: func(t *testing.T, r *dispatchRun) {
				editCache(t, r, func(env *v1alpha1.Environment) { env.Status.EKS = nil })
			},
			args: func(r *dispatchRun) []string {
				return []string{"describe", "-c", r.dir, dispatchID}
			},
			check: func(t *testing.T, r *dispatchRun) {
				requireLine(t, r.stdout, "ID:           "+dispatchID)
				require.NotContains(t, r.stdout, "=== EKS ===")
			},
		},
	}
}

// TestEKSCommandDispatch runs each command through NewApp on an eks
// environment and checks that the command reached the eks provider (or the
// cleaner), rejected eks, or read the cache only, and what it left behind.
func TestEKSCommandDispatch(t *testing.T) {
	for _, tt := range dispatchRows() {
		t.Run(tt.name, func(t *testing.T) {
			if tt.before != nil {
				tt.before(t)
			}
			// A command that reaches a prompt must not wait on stdin.
			t.Setenv("HOLODECK_NONINTERACTIVE", "true")

			f := awsfake.New()
			r := &dispatchRun{
				f:          f,
				dir:        t.TempDir(),
				envFile:    writeEnvFile(t, testutil.ValidEKSEnvironment()),
				kubeconfig: filepath.Join(t.TempDir(), "create-kubeconfig"),
				out:        filepath.Join(t.TempDir(), "get-kubeconfig"),
				log:        &bytes.Buffer{},
			}
			// The CLI tags an environment's resources with its name and
			// names the cluster after the instance ID.
			r.st = f.SeedEKSEnvironmentNamed("us-west-2", dispatchID, testutil.ValidEKSEnvironment().Name)
			testutil.WriteEKSCache(t, r.dir, dispatchID, r.st)
			f.Store.SeedNextClusterEndpoint(createdEndpoint, createdCA)

			log := logger.NewLogger()
			log.Out = r.log
			opts := fakeOptions(f)
			if tt.noOptions {
				opts = nil
			}
			r.run = func(args ...string) error {
				app := NewApp(log, opts...)
				var err error
				r.stdout = captureStdout(t, func() {
					err = app.Run(context.Background(), append([]string{"holodeck"}, args...))
				})
				return err
			}
			if tt.setup != nil {
				tt.setup(t, r)
			}
			before, err := os.ReadFile(r.cacheFile())
			require.NoError(t, err)
			r.cacheBefore = before
			err = r.run(tt.args(r)...)

			if tt.wantErr != nil {
				require.EqualError(t, err, tt.wantErr(r))
			} else {
				require.NoError(t, err, "log:\n%s\nstdout:\n%s", r.log.String(), r.stdout)
			}
			tt.check(t, r)
		})
	}
}

// TestDispatchTableCoversEveryCommand checks that TestEKSCommandDispatch has
// a row for every command NewApp builds, and for every subcommand of a
// command that has them, so no command is added without deciding what it
// does for eks. Mutations: add a command (or a get subcommand) without a row
// -> RED; drop the update rows -> RED.
func TestDispatchTableCoversEveryCommand(t *testing.T) {
	// The commands that act on no environment.
	excluded := map[string]string{
		"os":    "no environment",
		"skill": "no environment",
	}
	rows := dispatchRows()
	covered := func(cmd string) bool {
		for _, row := range rows {
			if rowCommand(row.name, cmd) {
				return true
			}
		}
		return false
	}

	for _, c := range NewApp(logger.NewLogger()).Commands {
		if _, ok := excluded[c.Name]; ok {
			continue
		}
		names := []string{c.Name}
		if len(c.Commands) > 0 {
			names = names[:0]
			for _, sub := range c.Commands {
				names = append(names, c.Name+" "+sub.Name)
			}
		}
		for _, name := range names {
			require.True(t, covered(name), "TestEKSCommandDispatch has no row for %q", name)
		}
	}
}
