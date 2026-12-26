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
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancing"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/internal/checkpoint"
	"github.com/NVIDIA/holodeck/internal/logger"
	cleanuppkg "github.com/NVIDIA/holodeck/pkg/cleanup"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	awsprovider "github.com/NVIDIA/holodeck/pkg/provider/aws"
	eksprovider "github.com/NVIDIA/holodeck/pkg/provider/eks"
)

// actionEndpoint and actionCA are the API endpoint and CA that the fake gives
// the first cluster the Action creates.
const (
	actionEndpoint = "https://action.fake-eks.local"
	actionCA       = "YWN0aW9uLWNh" // base64("action-ca")
)

// The GitHub context every test run gets.
const (
	testRepository = "NVIDIA/holodeck"
	testRunID      = "4242"
	testJob        = "e2e"
	// testAccount is the account the fake's STS reports.
	testAccount = "123456789012"
)

// actionRun is one Action invocation: its workspace, the HOME the runner
// keeps between its phases, the GITHUB_STATE file, and the fake its runner
// acts on.
type actionRun struct {
	t         *testing.T
	f         *awsfake.Fake
	ws        string
	home      string
	stateFile string
	r         *runner
	// provisioned records each call of the runner's provision.
	provisioned []provisionCall
}

// provisionCall is one call of the runner's provision.
type provisionCall struct {
	hostURL, keyFile, kubeconfig, username, privateKey string
}

// provisionedServer is the API server in the kubeconfig the runner's
// provision writes for an aws environment that installs Kubernetes.
const provisionedServer = "https://provisioned.fake.local:6443"

// provisionedKubeconfig is the kubeconfig the runner's provision writes.
const provisionedKubeconfig = `apiVersion: v1
kind: Config
clusters:
- name: kubernetes
  cluster:
    server: ` + provisionedServer + `
`

func (a *actionRun) kubeconfig() string { return filepath.Join(a.ws, "kubeconfig") }

// workspaceCache is where the Action exports the environment's cache for
// later workflow steps; it never reads it back.
func (a *actionRun) workspaceCache() string { return filepath.Join(a.ws, ".cache", "holodeck.yaml") }

// newActionRun writes env to <ws>/eks.yaml in a new workspace ws and sets
// what the Action reads from its environment: INPUT_HOLODECK_CONFIG=eks.yaml,
// the GitHub run context (GITHUB_SHA=0123456789abcdef, attempt 1, run
// testRunID of testRepository, job testJob), a new GITHUB_STATE file, no
// STATE_HOLODECK_CHECKPOINT, no AWS_REGION, and every SSH key and credential
// input empty. It returns a runner on ws whose checkpoints live under a new
// HOME and whose providers, cleaners and STS act on the fake clients of a new
// awsfake.Fake, with no-op sleeps, 1ms waiter delays, a fixed caller IP and
// a fixed EKS token, so nothing loads an AWS config. The runner's provision
// records its arguments and, for an environment that installs Kubernetes,
// writes provisionedKubeconfig to the kubeconfig path it gets, as
// GetKubeConfig does; then it succeeds. The runner's logger fails the test on
// log.Exit instead of exiting the test process.
func newActionRun(t *testing.T, env *v1alpha1.Environment) *actionRun {
	t.Helper()
	ws := t.TempDir()
	writeConfig(t, ws, "eks.yaml", env)
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	stateFile := filepath.Join(t.TempDir(), "save_state")
	require.NoError(t, os.WriteFile(stateFile, nil, 0o600))

	t.Setenv("INPUT_HOLODECK_CONFIG", "eks.yaml")
	t.Setenv("GITHUB_SHA", "0123456789abcdef")
	t.Setenv("GITHUB_RUN_ATTEMPT", "1")
	t.Setenv("GITHUB_RUN_ID", testRunID)
	t.Setenv("GITHUB_REPOSITORY", testRepository)
	t.Setenv("GITHUB_JOB", testJob)
	t.Setenv("GITHUB_STATE", stateFile)
	unset(t, "STATE_"+stateKey, "AWS_REGION", "INPUT_ACTION")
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

	a := &actionRun{t: t, f: f, ws: ws, home: home, stateFile: stateFile}
	r := newRunner(log)
	r.workspace = ws
	r.stateBase = home
	useFake(r, f)
	r.provision = func(cfg *v1alpha1.Environment, hostURL, keyFile, kubeconfig string) error {
		a.provisioned = append(a.provisioned, provisionCall{
			hostURL: hostURL, keyFile: keyFile, kubeconfig: kubeconfig,
			username: cfg.Spec.Username, privateKey: cfg.Spec.PrivateKey,
		})
		if !cfg.Spec.Kubernetes.Install {
			return nil
		}
		return os.WriteFile(kubeconfig, []byte(provisionedKubeconfig), 0o600)
	}
	a.r = r
	return a
}

// useFake points every client r builds at f, with no-op sleeps, 1ms waiter
// delays, a fixed caller IP and a fixed EKS token.
func useFake(r *runner, f *awsfake.Fake) {
	r.sts = f.STS
	r.eksOpts = []eksprovider.Option{
		eksprovider.WithEKSClient(f.EKS),
		eksprovider.WithIAMClient(f.IAM),
		eksprovider.WithEC2Client(f.EC2),
		eksprovider.WithELBv2Client(f.ELBv2),
		eksprovider.WithELBClient(f.ELB),
		eksprovider.WithServiceQuotasClient(f.ServiceQuotas),
		eksprovider.WithTokenSource(func(context.Context, string) (string, error) { return "k8s-aws-v1.fake", nil }),
		eksprovider.WithCallerCIDR(func() (string, error) { return "203.0.113.7/32", nil }),
		eksprovider.WithSleep(func(time.Duration) {}),
		eksprovider.WithWaiterDelay(time.Millisecond),
	}
	r.awsOpts = []awsprovider.Option{
		awsprovider.WithEC2Client(f.EC2),
		awsprovider.WithSSMClient(f.SSM),
		awsprovider.WithELBv2Client(f.ELBv2),
		awsprovider.WithSTSClient(f.STS),
		awsprovider.WithSleep(func(time.Duration) {}),
		awsprovider.WithCallerCIDR(func() (string, error) { return "203.0.113.7/32", nil }),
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
}

// unset removes each variable from the environment for the test.
func unset(t *testing.T, keys ...string) {
	t.Helper()
	for _, k := range keys {
		t.Setenv(k, "")
		require.NoError(t, os.Unsetenv(k))
	}
}

// writeConfig writes env as YAML to name in ws.
func writeConfig(t *testing.T, ws, name string, env *v1alpha1.Environment) {
	t.Helper()
	data, err := jyaml.MarshalYAML(env)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(ws, name), data, 0o600))
}

// create runs the main phase.
func (a *actionRun) create() error { return a.r.main("holodeck") }

// post runs the post phase as the runner would start it: with each value
// the main phase saved to GITHUB_STATE as STATE_<name>.
func (a *actionRun) post() error {
	a.t.Helper()
	for name, value := range a.savedState() {
		a.t.Setenv("STATE_"+name, value)
	}
	return a.r.main("/usr/local/bin/" + PostProgram)
}

// savedState parses the GITHUB_STATE file as the runner does.
func (a *actionRun) savedState() map[string]string {
	a.t.Helper()
	file, err := os.Open(a.stateFile)
	require.NoError(a.t, err)
	defer file.Close() //nolint:errcheck // read-only
	state := map[string]string{}
	sc := bufio.NewScanner(file)
	for sc.Scan() {
		name, value, ok := strings.Cut(sc.Text(), "=")
		require.True(a.t, ok, "GITHUB_STATE line %q", sc.Text())
		state[name] = value
	}
	require.NoError(a.t, sc.Err())
	return state
}

// saveHandle replaces what the main phase saved to GITHUB_STATE with a
// handle h.
func (a *actionRun) saveHandle(h string) {
	a.t.Helper()
	require.NoError(a.t, os.WriteFile(a.stateFile, []byte(stateKey+"="+h+"\n"), 0o600))
}

// handle is the checkpoint handle the main phase saved.
func (a *actionRun) handle() string {
	a.t.Helper()
	h, ok := a.savedState()[stateKey]
	require.True(a.t, ok, "no %s in GITHUB_STATE", stateKey)
	return h
}

// checkpointDir is the directory of the main phase's checkpoint.
func (a *actionRun) checkpointDir() string {
	return filepath.Join(a.home, checkpoint.StoreDir, a.handle())
}

// recorded returns the environment the checkpoint records.
func (a *actionRun) recorded() *v1alpha1.Environment {
	a.t.Helper()
	env, err := jyaml.UnmarshalFromFile[v1alpha1.Environment](filepath.Join(a.checkpointDir(), checkpoint.EnvironmentFile))
	require.NoError(a.t, err)
	return &env
}

// writeWorkspaceCache writes env to the workspace cache path, as a later
// workflow step could.
func (a *actionRun) writeWorkspaceCache(env *v1alpha1.Environment) {
	a.t.Helper()
	require.NoError(a.t, os.MkdirAll(filepath.Dir(a.workspaceCache()), 0o750))
	data, err := jyaml.MarshalYAML(env)
	require.NoError(a.t, err)
	require.NoError(a.t, os.WriteFile(a.workspaceCache(), data, 0o600))
}

// isRead reports whether method only reads.
func isRead(method string) bool {
	return strings.HasPrefix(method, "Describe") || strings.HasPrefix(method, "List") ||
		strings.HasPrefix(method, "Get")
}

// writeCalls returns, in call order, every request the fake recorded from
// its from-th call on that changes state, as "<method> <target>".
func writeCalls(f *awsfake.Fake, from int) []string {
	seen := map[string]int{}
	calls := []string{}
	for i, method := range f.Store.CallLog() {
		in := f.Store.Inputs(method)[seen[method]]
		seen[method]++
		if i < from || isRead(method) {
			continue
		}
		calls = append(calls, method+" "+target(in))
	}
	return calls
}

// deleteCalls returns the requests of writeCalls(f, from) that delete,
// detach, disassociate, revoke, release, deregister or terminate.
func deleteCalls(f *awsfake.Fake, from int) []string {
	calls := []string{}
	for _, c := range writeCalls(f, from) {
		for _, prefix := range []string{"Delete", "Detach", "Disassociate", "Revoke", "Release", "Deregister", "Terminate"} {
			if strings.HasPrefix(c, prefix) {
				calls = append(calls, c)
				break
			}
		}
	}
	return calls
}

// requireCalls fails unless the request lists want and got are equal once
// each run of consecutive requests to one method is sorted in both: a
// teardown sends, for example, one DeleteSubnet per subnet in the order the
// describe call returns them, which the fake does not fix.
func requireCalls(t *testing.T, want, got []string) {
	t.Helper()
	require.Equal(t, sortRuns(want), sortRuns(got))
}

// sortRuns returns calls with each run of consecutive requests to one
// method sorted.
func sortRuns(calls []string) []string {
	out := slices.Clone(calls)
	method := func(c string) string { m, _, _ := strings.Cut(c, " "); return m }
	for i := 0; i < len(out); {
		j := i + 1
		for j < len(out) && method(out[j]) == method(out[i]) {
			j++
		}
		slices.Sort(out[i:j])
		i = j
	}
	return out
}

// target names what one recorded request acts on.
func target(in any) string {
	s := aws.ToString
	switch in := in.(type) {
	case *ec2.CreateVpcInput:
		return s(in.CidrBlock)
	case *ec2.ModifyVpcAttributeInput:
		return s(in.VpcId)
	case *ec2.DeleteVpcInput:
		return s(in.VpcId)
	case *ec2.CreateSubnetInput:
		return s(in.VpcId) + " " + s(in.CidrBlock)
	case *ec2.ModifySubnetAttributeInput:
		return s(in.SubnetId)
	case *ec2.DeleteSubnetInput:
		return s(in.SubnetId)
	case *ec2.CreateInternetGatewayInput:
		return ""
	case *ec2.AttachInternetGatewayInput:
		return s(in.InternetGatewayId) + " " + s(in.VpcId)
	case *ec2.DetachInternetGatewayInput:
		return s(in.InternetGatewayId) + " " + s(in.VpcId)
	case *ec2.DeleteInternetGatewayInput:
		return s(in.InternetGatewayId)
	case *ec2.CreateRouteTableInput:
		return s(in.VpcId)
	case *ec2.CreateRouteInput:
		return s(in.RouteTableId)
	case *ec2.AssociateRouteTableInput:
		return s(in.RouteTableId) + " " + s(in.SubnetId)
	case *ec2.DisassociateRouteTableInput:
		return s(in.AssociationId)
	case *ec2.DeleteRouteTableInput:
		return s(in.RouteTableId)
	case *ec2.CreateSecurityGroupInput:
		return s(in.VpcId) + " " + s(in.GroupName)
	case *ec2.AuthorizeSecurityGroupIngressInput:
		return s(in.GroupId)
	case *ec2.RevokeSecurityGroupIngressInput:
		return s(in.GroupId)
	case *ec2.DeleteSecurityGroupInput:
		return s(in.GroupId)
	case *ec2.RunInstancesInput:
		return s(in.SubnetId)
	case *ec2.TerminateInstancesInput:
		return strings.Join(in.InstanceIds, ",")
	case *ec2.CreateTagsInput:
		return strings.Join(in.Resources, ",")
	case *ec2.DeleteNetworkInterfaceInput:
		return s(in.NetworkInterfaceId)
	case *ec2.ModifyNetworkInterfaceAttributeInput:
		return s(in.NetworkInterfaceId)
	case *ec2.DeleteVolumeInput:
		return s(in.VolumeId)
	case *eks.CreateClusterInput:
		return s(in.Name)
	case *eks.DeleteClusterInput:
		return s(in.Name)
	case *eks.CreateNodegroupInput:
		return s(in.ClusterName) + "/" + s(in.NodegroupName)
	case *eks.DeleteNodegroupInput:
		return s(in.ClusterName) + "/" + s(in.NodegroupName)
	case *iam.CreateRoleInput:
		return s(in.RoleName)
	case *iam.AttachRolePolicyInput:
		return s(in.RoleName) + " " + s(in.PolicyArn)
	case *iam.DetachRolePolicyInput:
		return s(in.RoleName) + " " + s(in.PolicyArn)
	case *iam.DeleteRoleInput:
		return s(in.RoleName)
	case *elasticloadbalancingv2.DeleteLoadBalancerInput:
		return s(in.LoadBalancerArn)
	case *elasticloadbalancingv2.DeleteTargetGroupInput:
		return s(in.TargetGroupArn)
	case *elasticloadbalancingv2.DeleteListenerInput:
		return s(in.ListenerArn)
	case *elasticloadbalancing.DeleteLoadBalancerInput:
		return s(in.LoadBalancerName)
	}
	return fmt.Sprintf("%T", in)
}
