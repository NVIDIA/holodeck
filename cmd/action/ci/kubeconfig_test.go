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
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	internalaws "github.com/NVIDIA/holodeck/internal/aws"
	"github.com/NVIDIA/holodeck/internal/checkpoint"
	"github.com/NVIDIA/holodeck/internal/logger"
	awsprovider "github.com/NVIDIA/holodeck/pkg/provider/aws"
	eksprovider "github.com/NVIDIA/holodeck/pkg/provider/eks"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// beforeCreateVpc is the fake's EC2 client with a CreateVpc that first
// runs before, once: both providers create the VPC after the main phase
// made its checkpoint and before they write a kubeconfig.
type beforeCreateVpc struct {
	internalaws.EC2Client
	before func()
}

func (c *beforeCreateVpc) CreateVpc(ctx context.Context, in *ec2.CreateVpcInput,
	opts ...func(*ec2.Options)) (*ec2.CreateVpcOutput, error) {
	if c.before != nil {
		c.before()
		c.before = nil
	}
	return c.EC2Client.CreateVpc(ctx, in, opts...)
}

// onCreateVpc makes a's providers run before once, at their first
// CreateVpc.
func (a *actionRun) onCreateVpc(before func()) {
	hook := &beforeCreateVpc{EC2Client: a.f.EC2, before: before}
	a.r.eksOpts = append(a.r.eksOpts, eksprovider.WithEC2Client(hook))
	a.r.awsOpts = append(a.r.awsOpts, awsprovider.WithEC2Client(hook))
}

// openCheckpointDir returns the path the process reaches the open
// directory of the one checkpoint under a's HOME by, /proc/self/fd/<fd>, as
// a writer of the workspace can name it without knowing the handle; on a
// system without /proc it returns the directory's own path.
func openCheckpointDir(t *testing.T, a *actionRun) string {
	t.Helper()
	dirs, err := filepath.Glob(filepath.Join(a.home, checkpoint.StoreDir, "*"))
	require.NoError(t, err)
	require.Len(t, dirs, 1, "checkpoint directories")
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return dirs[0]
	}
	for _, fd := range fds {
		path := filepath.Join("/proc/self/fd", fd.Name())
		if target, err := os.Readlink(path); err == nil && target == dirs[0] {
			return path
		}
	}
	t.Fatalf("no open file descriptor on %s", dirs[0])
	return ""
}

// useWorkspaceGroup gives ws a group of the user's other than the
// process's when chown accepts one, and returns the owner and group of ws.
// When it accepts none, ws keeps the process's group, and an owner check
// still compares the kubeconfig with the workspace but cannot tell a
// skipped chown.
func useWorkspaceGroup(t *testing.T, ws string) (int, int) {
	t.Helper()
	if _, ok := otherGroup(t, ws); !ok {
		t.Log("chown accepts no group of the user's other than the process's: " +
			"the owner checks cannot tell a skipped chown")
	}
	return pathOwner(t, ws)
}

// otherGroup gives path the first group of the user's, other than the
// process's, that chown accepts, and returns it; it returns false when
// chown accepts none. In a user namespace a supplementary group that is
// not mapped reads as the overflow gid, which chown refuses with EINVAL.
func otherGroup(t *testing.T, path string) (int, bool) {
	t.Helper()
	groups, err := os.Getgroups()
	require.NoError(t, err)
	for _, g := range groups {
		if g != os.Getegid() && os.Chown(path, -1, g) == nil {
			return g, true
		}
	}
	return 0, false
}

// pathOwner returns the owner and group of path.
func pathOwner(t *testing.T, path string) (int, int) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	st, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok)
	return int(st.Uid), int(st.Gid)
}

// TestActionKubeconfigStaysInWorkspace: Main runs the main phase as root and
// holds its checkpoint open while the provider writes the kubeconfig, so a
// symbolic link a workflow step left at <ws>/kubeconfig must not lead that
// write anywhere. The kubeconfig is written to a private file and installed
// as a new regular file in the workspace, mode 0600, owned by the
// workspace's owner and group, in place of the link: the checkpoint record,
// a file outside the workspace and a directory a linked parent leads to keep
// their content, and the post phase deletes the environment.
// Mutations: write the kubeconfig at <ws>/kubeconfig by path -> every row
// RED; skip the chown -> the owner check RED when chown accepts a second
// group of the user's. A chown by path reaches the same file here, as
// nothing replaces it in between: TestRunnerChownsTheOpenFileNotItsName
// covers that.
func TestActionKubeconfigStaysInWorkspace(t *testing.T) {
	providers := []struct {
		name   string
		env    func() *v1alpha1.Environment
		server string
	}{
		{name: "eks", env: testutil.ValidEKSEnvironment, server: actionEndpoint},
		{name: "aws", env: testutil.ValidEnvironmentWithKubernetes, server: provisionedServer},
	}
	links := []struct {
		name string
		// plant makes <ws>/kubeconfig a symbolic link once the checkpoint
		// exists, and returns a check that what the link leads to is
		// unchanged.
		plant func(t *testing.T, a *actionRun) func(t *testing.T)
	}{
		{
			name: "a link to the open checkpoint's record",
			plant: func(t *testing.T, a *actionRun) func(t *testing.T) {
				require.NoError(t, os.Symlink(filepath.Join(openCheckpointDir(t, a), checkpoint.RecordFile), a.kubeconfig()))
				return func(t *testing.T) {
					cp, err := checkpoint.NewStore(a.home).Open(a.handle())
					require.NoError(t, err)
					defer cp.Close() //nolint:errcheck // read-only
					require.False(t, cp.Deleted())
					require.Equal(t, checkpoint.Binding{
						Repository: testRepository, RunID: testRunID, RunAttempt: "1", Job: testJob,
						Invocation: a.handle(), Provider: string(a.recorded().Spec.Provider),
						Name: a.recorded().Name, Account: testAccount, Region: cp.Binding().Region,
					}, cp.Binding())
					require.NotEmpty(t, cp.Binding().Region)
				}
			},
		},
		{
			name: "a link to a file outside the workspace",
			plant: func(t *testing.T, a *actionRun) func(t *testing.T) {
				outside := filepath.Join(t.TempDir(), "credentials")
				require.NoError(t, os.WriteFile(outside, []byte("outside the workspace\n"), 0o600))
				require.NoError(t, os.Symlink(outside, a.kubeconfig()))
				return func(t *testing.T) {
					data, err := os.ReadFile(outside) //nolint:gosec // G304: a path under t.TempDir()
					require.NoError(t, err)
					require.Equal(t, "outside the workspace\n", string(data))
				}
			},
		},
		{
			name: "a link through a linked parent directory",
			plant: func(t *testing.T, a *actionRun) func(t *testing.T) {
				outside := t.TempDir()
				require.NoError(t, os.Symlink(outside, filepath.Join(a.ws, "linked")))
				require.NoError(t, os.Symlink(filepath.Join("linked", "kubeconfig"), a.kubeconfig()))
				return func(t *testing.T) {
					entries, err := os.ReadDir(outside)
					require.NoError(t, err)
					require.Empty(t, entries)
				}
			},
		},
	}
	for _, p := range providers {
		for _, l := range links {
			t.Run(p.name+"/"+l.name, func(t *testing.T) {
				a := newActionRun(t, p.env())
				if p.name == "aws" {
					t.Setenv("INPUT_AWS_SSH_KEY", "synthetic-private-key")
				}
				uid, gid := useWorkspaceGroup(t, a.ws)
				var unchanged func(t *testing.T)
				a.onCreateVpc(func() { unchanged = l.plant(t, a) })

				require.NoError(t, a.create())

				require.NotNil(t, unchanged, "the link was never planted")
				unchanged(t)
				info, err := os.Lstat(a.kubeconfig())
				require.NoError(t, err)
				require.True(t, info.Mode().IsRegular(), "kubeconfig mode %v", info.Mode())
				require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
				st, ok := info.Sys().(*syscall.Stat_t)
				require.True(t, ok)
				require.Equal(t, [2]int{uid, gid}, [2]int{int(st.Uid), int(st.Gid)})
				require.Equal(t, p.server, kubeconfigServer(t, a.kubeconfig()))

				require.NoError(t, a.post())
				require.True(t, a.f.Store.Empty(), "resources left: %v", a.f.Store.ResourceCounts())
				require.NoFileExists(t, a.kubeconfig())
			})
		}
	}
}

// TestRunnerChownsTheOpenFileNotItsName: the runner gives the new
// kubeconfig to the workspace's owner through its descriptor. A writer of
// the workspace can list the file's random name and put a link there
// between the create and the chown; a chown by that name would follow the
// link and give away the file it leads to.
// Mutation: chown by f.Name() in newRunner -> the file the link leads to
// takes the group and the opened file keeps its own -> RED.
func TestRunnerChownsTheOpenFileNotItsName(t *testing.T) {
	probe := filepath.Join(t.TempDir(), "probe")
	require.NoError(t, os.WriteFile(probe, nil, 0o600))
	gid, ok := otherGroup(t, probe)
	if !ok {
		t.Skip("chown accepts no group of the user's other than the process's")
	}
	outside := filepath.Join(t.TempDir(), "credentials")
	require.NoError(t, os.WriteFile(outside, []byte("outside the workspace\n"), 0o600))
	_, outsideGid := pathOwner(t, outside)
	require.NotEqual(t, gid, outsideGid)
	ws := t.TempDir()
	root, err := os.OpenRoot(ws)
	require.NoError(t, err)
	defer root.Close() //nolint:errcheck // closes the directory handle
	const tmp = ".kubeconfig.0123456789abcdef"
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	require.NoError(t, err)
	defer f.Close() //nolint:errcheck // the test only chowns it
	require.NoError(t, root.Rename(tmp, "opened"))
	require.NoError(t, os.Symlink(outside, filepath.Join(ws, tmp)))

	require.NoError(t, newRunner(logger.NewLogger()).chown(f, -1, gid))

	_, got := pathOwner(t, outside)
	require.Equal(t, outsideGid, got, "group of the file the link leads to")
	_, got = pathOwner(t, filepath.Join(ws, "opened"))
	require.Equal(t, gid, got, "group of the opened file")
}

// TestActionRemovesOnlyItsOwnKubeconfig: several Holodeck steps can run in
// one job, and <ws>/kubeconfig may be another step's. Main removes it only
// in a phase whose checkpoint records that this invocation installed it: a
// create that fails before any cloud write, an aws rollback of an
// environment without Kubernetes, the post phase of such an environment,
// and the rollback of a create whose own kubeconfig install fails leave it
// as it was.
// Mutations: remove <ws>/kubeconfig in every finish -> every row RED;
// record the install before reading the kubeconfig -> the install failure
// row RED.
func TestActionRemovesOnlyItsOwnKubeconfig(t *testing.T) {
	const other = "the kubeconfig of another step\n"
	tests := []struct {
		name string
		env  func() *v1alpha1.Environment
		// run runs the phases of the invocation and returns the error of
		// the main phase.
		run func(t *testing.T, a *actionRun) error
		// wantErr returns the error the main phase fails with; nil for none.
		wantErr func(t *testing.T, a *actionRun) string
	}{
		{
			name: "a create that fails before any cloud write",
			env:  testutil.ValidEKSEnvironment,
			run: func(t *testing.T, a *actionRun) error {
				a.r.eksOpts = append(a.r.eksOpts, eksprovider.WithClusterName(strings.Repeat("a", 60)))
				return a.create()
			},
			wantErr: func(*testing.T, *actionRun) string {
				return `failed to create provider: eks provider: IAM role name "` + strings.Repeat("a", 60) +
					`-eks-cluster" is 72 characters; the limit is 64`
			},
		},
		{
			name: "the rollback of an aws environment without Kubernetes",
			env:  testutil.ValidAWSEnvironment,
			run: func(t *testing.T, a *actionRun) error {
				a.r.provision = func(*v1alpha1.Environment, string, string, string) error {
					return errors.New("injected: ssh handshake failed")
				}
				return a.create()
			},
			wantErr: func(*testing.T, *actionRun) string { return "injected: ssh handshake failed" },
		},
		{
			name: "the post phase of an aws environment without Kubernetes",
			env:  testutil.ValidAWSEnvironment,
			run: func(t *testing.T, a *actionRun) error {
				err := a.create()
				require.NoError(t, a.post())
				return err
			},
		},
		{
			name: "the rollback of a create whose kubeconfig install fails",
			env:  testutil.ValidEKSEnvironment,
			run: func(t *testing.T, a *actionRun) error {
				a.r.chown = func(*os.File, int, int) error { return errors.New("injected: operation not permitted") }
				return a.create()
			},
			wantErr: func(t *testing.T, a *actionRun) string {
				uid, gid := pathOwner(t, a.ws)
				return fmt.Sprintf("chown kubeconfig %s to the workspace owner %d:%d: "+
					"injected: operation not permitted", a.kubeconfig(), uid, gid)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newActionRun(t, tc.env())
			t.Setenv("INPUT_AWS_SSH_KEY", "synthetic-private-key")
			require.NoError(t, os.WriteFile(a.kubeconfig(), []byte(other), 0o600))

			err := tc.run(t, a)

			if tc.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.wantErr(t, a))
			}
			require.True(t, a.f.Store.Empty(), "resources left: %v", a.f.Store.ResourceCounts())
			data, err := os.ReadFile(a.kubeconfig())
			require.NoError(t, err)
			require.Equal(t, other, string(data))
		})
	}
}

// requireNoKubeconfigIn fails the test if dir holds a kubeconfig or a
// temporary file of the install.
func requireNoKubeconfigIn(t *testing.T, dir string) {
	t.Helper()
	for _, pattern := range []string{kubeconfigFile, "." + kubeconfigFile + ".*"} {
		found, err := filepath.Glob(filepath.Join(dir, pattern))
		require.NoError(t, err)
		require.Empty(t, found, "kubeconfig files in %s", dir)
	}
}

// requireNoWorkspaceFilesIn fails the test if dir holds a kubeconfig, a
// temporary file of the install, or the environment record the main phase
// exports for later steps.
func requireNoWorkspaceFilesIn(t *testing.T, dir string) {
	t.Helper()
	requireNoKubeconfigIn(t, dir)
	_, err := os.Lstat(filepath.Join(dir, ".cache", "holodeck.yaml"))
	require.ErrorIs(t, err, os.ErrNotExist, "environment record in %s", dir)
}

// TestActionRefusesALinkedWorkspace: the main phase reads and writes the
// workspace directory itself, never where a symbolic link at the workspace
// leads. When the workspace is a link from the start, the phase fails
// before it reads the config or the SSH key file or sends any request, and
// creates no checkpoint. When a workflow step replaces it with a link
// during the create, neither the environment record nor the kubeconfig is
// written, and the main phase deletes the environment.
// Mutations: open the workspace without checking it -> no error and a
// kubeconfig where the link leads -> RED; check it with Stat, which follows
// the link -> the same -> RED; skip the link check and keep only the check
// that the opened directory is the one checked -> another message -> RED;
// check the link only at the install -> requests, a checkpoint, the SSH key
// file removed and the record exported through the link -> RED.
func TestActionRefusesALinkedWorkspace(t *testing.T) {
	providers := []struct {
		name string
		env  func() *v1alpha1.Environment
	}{
		{name: "eks", env: testutil.ValidEKSEnvironment},
		{name: "aws", env: testutil.ValidEnvironmentWithKubernetes},
	}
	layouts := []struct {
		name string
		// link makes the runner's workspace a symbolic link, at once or
		// during the create. It returns the link and the directories it
		// led to or leads to.
		link func(t *testing.T, a *actionRun) (string, []string)
		// fromStart: the workspace is a link before the main phase starts.
		fromStart bool
	}{
		{
			name:      "the workspace is a link",
			fromStart: true,
			link: func(t *testing.T, a *actionRun) (string, []string) {
				link := filepath.Join(t.TempDir(), "workspace")
				require.NoError(t, os.Symlink(a.ws, link))
				a.r.workspace = link
				return link, []string{a.ws}
			},
		},
		{
			name: "a step replaces the workspace with a link during the create",
			link: func(t *testing.T, a *actionRun) (string, []string) {
				moved := a.ws + "-moved"
				outside := t.TempDir()
				a.onCreateVpc(func() {
					require.NoError(t, os.Rename(a.ws, moved))
					require.NoError(t, os.Symlink(outside, a.ws))
				})
				return a.ws, []string{moved, outside}
			},
		},
	}
	for _, p := range providers {
		for _, l := range layouts {
			t.Run(p.name+"/"+l.name, func(t *testing.T) {
				a := newActionRun(t, p.env())
				t.Setenv("INPUT_AWS_SSH_KEY", "synthetic-private-key")
				keyFile := filepath.Join(a.ws, holodeckSSHKey)
				require.NoError(t, os.WriteFile(keyFile, []byte("synthetic-key-file\n"), 0o600))
				link, dirs := l.link(t, a)

				err := a.create()

				require.EqualError(t, err, "workspace "+link+" is a symbolic link")
				require.True(t, a.f.Store.Empty(), "resources left: %v", a.f.Store.ResourceCounts())
				for _, dir := range dirs {
					requireNoWorkspaceFilesIn(t, dir)
				}
				if l.fromStart {
					require.Empty(t, a.f.Store.CallLog(), "requests sent")
					_, err := os.Lstat(filepath.Join(a.home, checkpoint.StoreDir))
					require.ErrorIs(t, err, os.ErrNotExist, "a checkpoint was created")
					key, err := os.ReadFile(keyFile) //nolint:gosec // G304: a path under t.TempDir()
					require.NoError(t, err, "the SSH key file was read through the link")
					require.Equal(t, "synthetic-key-file\n", string(key))
				}
			})
		}
	}
}

// TestActionRefusesAWorkspaceSwappedBeforeTheOpen: each step of the main
// phase that uses the workspace checks that it is a directory, then opens
// it. A step that replaces the workspace in between, with a link or with
// another directory, makes that open fail, as the directory it opened is
// not the one it checked. Before the config or the SSH key file is read,
// the phase fails before any request and the key file stays; before the
// kubeconfig is installed, the install writes nothing and the main phase
// deletes the environment.
// Mutations: skip the check that the opened directory is the checked one ->
// no error and a kubeconfig in the other directory -> RED; read the config
// or the SSH key file without the check -> the swap reaches a later step,
// after the requests, or none -> RED.
func TestActionRefusesAWorkspaceSwappedBeforeTheOpen(t *testing.T) {
	opens := []struct {
		name string
		env  func() *v1alpha1.Environment
		// now reports whether the n-th open of the workspace, about to
		// happen, is the one to swap the workspace before.
		now func(a *actionRun, n int) bool
		// before: the swap comes before any request.
		before bool
	}{
		{
			name:   "before the config is read",
			env:    testutil.ValidEKSEnvironment,
			now:    func(_ *actionRun, n int) bool { return n == 1 },
			before: true,
		},
		{
			// The main phase of an aws environment reads the config, then
			// the SSH key file.
			name:   "before the SSH key file is read",
			env:    testutil.ValidAWSEnvironment,
			now:    func(_ *actionRun, n int) bool { return n == 2 },
			before: true,
		},
		{
			// The main phase exports the environment record, then installs
			// the kubeconfig.
			name: "before the kubeconfig is installed",
			env:  testutil.ValidEKSEnvironment,
			now: func(a *actionRun, _ int) bool {
				_, err := os.Lstat(a.workspaceCache())
				return err == nil
			},
		},
	}
	swaps := []struct {
		name string
		// swap replaces the directory at ws, already moved to moved, and
		// returns the directory ws now leads to.
		swap func(t *testing.T, ws string) string
	}{
		{
			name: "with a link to another directory",
			swap: func(t *testing.T, ws string) string {
				outside := t.TempDir()
				require.NoError(t, os.Symlink(outside, ws))
				return outside
			},
		},
		{
			name: "with another directory",
			swap: func(t *testing.T, ws string) string {
				require.NoError(t, os.Mkdir(ws, 0o750))
				return ws
			},
		},
	}
	for _, o := range opens {
		for _, tc := range swaps {
			t.Run(o.name+"/"+tc.name, func(t *testing.T) {
				a := newActionRun(t, o.env())
				require.NoError(t, os.WriteFile(filepath.Join(a.ws, holodeckSSHKey), []byte("synthetic-key-file\n"), 0o600))
				moved := a.ws + "-moved"
				var reached string
				n := 0
				open := a.r.openRoot
				a.r.openRoot = func(name string) (*os.Root, error) {
					n++
					if reached == "" && o.now(a, n) {
						require.NoError(t, os.Rename(a.ws, moved))
						reached = tc.swap(t, a.ws)
					}
					return open(name)
				}

				err := a.create()

				require.EqualError(t, err, "workspace "+a.ws+" changed while it was opened")
				require.NotEmpty(t, reached, "the workspace was never swapped")
				require.True(t, a.f.Store.Empty(), "resources left: %v", a.f.Store.ResourceCounts())
				requireNoKubeconfigIn(t, reached)
				requireNoKubeconfigIn(t, moved)
				if o.before {
					require.Empty(t, a.f.Store.CallLog(), "requests sent")
					key, err := os.ReadFile(filepath.Join(moved, holodeckSSHKey)) //nolint:gosec // G304: a path under t.TempDir()
					require.NoError(t, err, "the SSH key file was removed")
					require.Equal(t, "synthetic-key-file\n", string(key))
				}
			})
		}
	}
}

// TestActionPostPhaseRemovesNothingThroughALinkedWorkspace: when a workflow
// step replaced the workspace with a symbolic link after the main phase
// installed the kubeconfig, the post phase still deletes the environment,
// and removes no kubeconfig where the link leads: the file there belongs
// to someone else.
// Mutation: remove the installed kubeconfig through the workspace path
// without checking it -> the other kubeconfig is removed -> RED.
func TestActionPostPhaseRemovesNothingThroughALinkedWorkspace(t *testing.T) {
	const other = "the kubeconfig of another checkout\n"
	a := newActionRun(t, testutil.ValidEKSEnvironment())
	require.NoError(t, a.create())
	installed, err := os.ReadFile(a.kubeconfig())
	require.NoError(t, err)
	moved := a.ws + "-moved"
	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, kubeconfigFile), []byte(other), 0o600))
	require.NoError(t, os.Rename(a.ws, moved))
	require.NoError(t, os.Symlink(outside, a.ws))

	require.NoError(t, a.post())

	require.True(t, a.f.Store.Empty(), "resources left: %v", a.f.Store.ResourceCounts())
	data, err := os.ReadFile(filepath.Join(outside, kubeconfigFile)) //nolint:gosec // G304: a path under t.TempDir()
	require.NoError(t, err, "the other checkout's kubeconfig was removed")
	require.Equal(t, other, string(data))
	data, err = os.ReadFile(filepath.Join(moved, kubeconfigFile)) //nolint:gosec // G304: a path under t.TempDir()
	require.NoError(t, err)
	require.Equal(t, string(installed), string(data))
}
