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

package provisioner

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/sshutil/sshtest"
)

// Synthetic join data in the formats kubeadm and openssl print.
const (
	testJoinToken = "abcdef.0123456789abcdef"
	testCAHash    = "1111111111111111111111111111111111111111111111111111111111111111"
	testCertKey   = "2222222222222222222222222222222222222222222222222222222222222222"

	// testInitToken and testInitCertKey are the ones kubeadm init generates and
	// prints itself, before holodeck asks for its own.
	testInitToken   = "fedcba.fedcba9876543210"
	testInitCertKey = "3333333333333333333333333333333333333333333333333333333333333333"
)

// kubeadmInitOutput is what kubeadm init --upload-certs prints about joining.
const kubeadmInitOutput = `[upload-certs] Storing the certificates in Secret "kubeadm-certs" in the "kube-system" Namespace
[upload-certs] Using certificate key:
` + testInitCertKey + `
[bootstrap-token] Using token: ` + testInitToken + `

You can now join any number of control-plane nodes running the following command on each as root:

  kubeadm join 10.0.0.10:6443 --token ` + testInitToken + ` \
	--discovery-token-ca-cert-hash sha256:` + testCAHash + ` \
	--control-plane --certificate-key ` + testInitCertKey + `
`

// clusterPhase names the provisioning step a remote command belongs to.
func clusterPhase(command string) string {
	switch {
	case strings.Contains(command, `COMPONENT="docker"`):
		return "docker"
	case strings.Contains(command, `COMPONENT="kubernetes-prereq"`):
		return "prereq"
	case strings.Contains(command, `COMPONENT="kubernetes-kubeadm-init"`):
		return "init"
	case strings.Contains(command, "kubeadm token create"):
		return "credentials"
	case strings.Contains(command, `COMPONENT="kubernetes-kubeadm-join"`):
		return "join"
	case strings.Contains(command, "kubectl label nodes --all"):
		return "configure"
	default:
		return "unknown"
	}
}

// testNode is a synthetic cluster node that records the commands it is sent.
type testNode struct {
	NodeInfo
	on       map[string]sshtest.ExecHandler // answers for some phases
	mu       sync.Mutex
	commands []string
}

func (n *testNode) phases() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	phases := []string{}
	for _, c := range n.commands {
		phases = append(phases, clusterPhase(c))
	}
	return phases
}

// testCluster is a first control plane, a second control plane and a worker.
type testCluster struct {
	cp    *ClusterProvisioner
	log   *os.File
	first *testNode
	peers []*testNode
}

// newTestCluster starts one SSH server per node. The first control plane
// answers the credentials command with credentials; onJoin answers the join
// script on the peers.
func newTestCluster(t *testing.T, ha bool, credentials string, onJoin sshtest.ExecHandler, opts ...sshtest.Option) *testCluster {
	t.Helper()
	t.Setenv("HOME", t.TempDir()) // isolate known_hosts
	keyPath, pub := sshtest.GenerateKey(t)

	node := func(name, role, privateIP string) *testNode {
		n := &testNode{NodeInfo: NodeInfo{Name: name, Role: role, PrivateIP: privateIP}}
		srv := sshtest.NewServer(t, pub, append(opts, sshtest.WithExec(func(command string, stdout, stderr io.Writer) uint32 {
			n.mu.Lock()
			n.commands = append(n.commands, command)
			n.mu.Unlock()
			if answer := n.on[clusterPhase(command)]; answer != nil {
				return answer(command, stdout, stderr)
			}
			switch clusterPhase(command) {
			case "init":
				_, _ = io.WriteString(stdout, kubeadmInitOutput)
			case "credentials":
				_, _ = io.WriteString(stderr, "W1225 could not fetch a Kubernetes version from the internet\n")
				_, _ = io.WriteString(stdout, credentials)
			case "join":
				return onJoin(command, stdout, stderr)
			}
			return 0
		}))...)
		n.PublicIP = srv.Addr()
		return n
	}

	env := &v1alpha1.Environment{Spec: v1alpha1.EnvironmentSpec{
		ContainerRuntime: v1alpha1.ContainerRuntime{Name: "containerd"},
		Kubernetes:       v1alpha1.Kubernetes{Install: true, KubernetesVersion: "v1.31.0"},
		Cluster:          &v1alpha1.ClusterSpec{},
	}}
	if ha {
		env.Spec.Cluster.HighAvailability = &v1alpha1.HAConfig{Enabled: true}
	}
	// Nodes are provisioned in parallel and the logger does not lock its output.
	logFile, err := os.Create(filepath.Join(t.TempDir(), "log"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = logFile.Close() })
	c := &testCluster{log: logFile}
	log := logger.NewLogger()
	log.Out = c.log
	log.SetVerbosity(logger.VerbosityDebug)
	c.cp = NewClusterProvisioner(log, keyPath, "tester", env)
	c.first = node("cp-0", "control-plane", "10.0.0.10")
	c.peers = []*testNode{
		node("cp-1", "control-plane", "10.0.0.11"),
		node("worker-0", "worker", "10.0.0.12"),
	}
	return c
}

// provision runs ProvisionCluster and returns everything it printed or logged.
func (c *testCluster) provision(t *testing.T) (string, error) {
	t.Helper()
	nodes := []NodeInfo{c.first.NodeInfo}
	for _, p := range c.peers {
		nodes = append(nodes, p.NodeInfo)
	}
	var err error
	printed := captureStdout(t, func() { err = c.cp.ProvisionCluster(nodes) })
	logged, readErr := os.ReadFile(c.log.Name())
	require.NoError(t, readErr)
	return printed + string(logged), err
}

func captureStdout(t *testing.T, f func()) string {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	require.NoError(t, err)
	defer func() { _ = file.Close() }()
	stdout := os.Stdout
	os.Stdout = file
	defer func() { os.Stdout = stdout }()
	f()
	data, err := os.ReadFile(file.Name())
	require.NoError(t, err)
	return string(data)
}

func joinSucceeds(string, io.Writer, io.Writer) uint32 { return 0 }

func TestProvisionCluster_RefusesMalformedJoinData(t *testing.T) {
	const touch = "touch /tmp/holodeck-join-data"
	tests := []struct {
		name     string
		notHA    bool
		token    string
		caHash   string
		key      string
		raw      string // replaces the three lines when set
		endpoint string
		field    string
	}{
		{name: "token with a command substitution", token: "$(" + touch + ")", field: "token"},
		{name: "token that closes the quote", token: testJoinToken + `"; ` + touch + `; "`, field: "token"},
		{name: "token with backquotes", token: "`" + touch + "`", field: "token"},
		{name: "token with text before it", token: touch + " " + testJoinToken, field: "token"},
		{name: "token with an option", token: testJoinToken + " --config=/tmp/x", field: "token"},
		{name: "token that is an option", token: "--config=/tmp/x", field: "token"}, //nolint:gosec // G101: not a credential
		{name: "token with surrounding spaces", token: " " + testJoinToken + " ", field: "token"},
		{name: "token with a carriage return", token: testJoinToken + "\r", field: "token"},
		{name: "token in upper case", token: strings.ToUpper(testJoinToken), field: "token"},
		{name: "token without a dot", token: strings.Replace(testJoinToken, ".", "x", 1), field: "token"},
		{name: "token one character short", token: testJoinToken[:22], field: "token"},
		{name: "empty token", raw: "\n" + testCAHash + "\n" + testCertKey, field: "token"},
		{name: "warning before the token", raw: "W1225 warning\n" + testJoinToken + "\n" + testCAHash + "\n" + testCertKey, field: "token"},

		{name: "CA hash with a command substitution", caHash: "$(" + touch + ")", field: "CA certificate hash"},
		{name: "CA hash that closes the quote", caHash: testCAHash + `"; ` + touch + `; "`, field: "CA certificate hash"},
		{name: "CA hash with an option", caHash: testCAHash + " --config=/tmp/x", field: "CA certificate hash"},
		{name: "CA hash with a second algorithm prefix", caHash: "sha256:" + testCAHash, field: "CA certificate hash"},
		{name: "CA hash one digit short", caHash: testCAHash[:63], field: "CA certificate hash"},
		{name: "CA hash one digit long", caHash: testCAHash + "1", field: "CA certificate hash"},
		{name: "CA hash that is not hexadecimal", caHash: "g" + testCAHash[1:], field: "CA certificate hash"},
		{name: "text between the token and the CA hash", raw: testJoinToken + "\n" + touch + "\n" + testCAHash + "\n" + testCertKey, field: "CA certificate hash"},
		{name: "only a token", raw: testJoinToken, field: "CA certificate hash"},

		{name: "certificate key with a command substitution", key: "$(" + touch + ")", field: "certificate key"},
		{name: "certificate key that closes the quote", key: testCertKey + `"; ` + touch + `; "`, field: "certificate key"},
		{name: "certificate key with an option", key: testCertKey + " --config=/tmp/x", field: "certificate key"},
		{name: "certificate key one digit short", key: testCertKey[:63], field: "certificate key"},
		{name: "certificate key one digit long", key: testCertKey + "2", field: "certificate key"},
		{name: "text after the certificate key", key: testCertKey + "\n" + touch, field: "certificate key"},
		{name: "no certificate key with high availability", raw: testJoinToken + "\n" + testCAHash + "\n", field: "certificate key"},
		{name: "certificate key without high availability", notHA: true, key: testCertKey, field: "certificate key"},

		{name: "endpoint with a command substitution", endpoint: "$(" + touch + ")", field: "endpoint"},
		{name: "endpoint that closes the quote", endpoint: `lb.example.com"; ` + touch + `; "`, field: "endpoint"},
		{name: "endpoint with a newline", endpoint: "lb.example.com\n" + touch, field: "endpoint"},
		{name: "endpoint that is an option", endpoint: "--config=x", field: "endpoint"},
		{name: "endpoint with a port", endpoint: "lb.example.com:6443", field: "endpoint"},
		{name: "endpoint with a path", endpoint: "lb.example.com/x", field: "endpoint"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hostile := tt.token + tt.caHash + tt.key + tt.endpoint
			token, caHash, key := testJoinToken, testCAHash, testCertKey
			if tt.token != "" {
				token = tt.token
			}
			if tt.caHash != "" {
				caHash = tt.caHash
			}
			if tt.key != "" {
				key = tt.key
			}
			credentials := token + "\n" + caHash + "\n" + key
			if tt.raw != "" {
				credentials, hostile = tt.raw, tt.raw
			}

			c := newTestCluster(t, !tt.notHA, credentials, joinSucceeds)
			if tt.endpoint != "" {
				c.cp.Environment.Status.Cluster = &v1alpha1.ClusterStatus{LoadBalancerDNS: tt.endpoint}
			}
			output, err := c.provision(t)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.field)
			assert.NotContains(t, err.Error(), hostile)
			assertNoJoinSecrets(t, output+err.Error())
			for _, peer := range c.peers {
				want := []string{"prereq"}
				if tt.endpoint != "" {
					want = []string{}
				}
				assert.Equal(t, want, peer.phases(), "commands on %s", peer.Name)
			}
			if tt.endpoint != "" {
				assert.Empty(t, c.first.phases(), "commands on the first control plane")
			}
		})
	}
}

func assertNoJoinSecrets(t *testing.T, output string) {
	t.Helper()
	for _, secret := range []string{testJoinToken, testCertKey, testInitToken, testInitCertKey} {
		assert.NotContains(t, output, secret)
	}
}

// joinInBash runs the join script in bash with a stub sudo that appends the
// kubeadm arguments to argsFile, repeats them on both streams and exits with
// status. Nothing else on the PATH can change the host.
func joinInBash(t *testing.T, argsFile string, status uint32) sshtest.ExecHandler {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	bin, home := t.TempDir(), t.TempDir()
	sudo := fmt.Sprintf(`#!%s
[ "$1" = kubeadm ] || exit 0
echo "$*" >> %q
echo "kubeadm called with: $*"
printf '\033[31m%%s\033[0m\n' "$5"
echo "invalid argument \"${*: -1}\"" >&2
exit %d
`, bash, argsFile, status)
	require.NoError(t, os.WriteFile(filepath.Join(bin, "sudo"), []byte(sudo), 0o700))            //nolint:gosec // stub must be executable
	require.NoError(t, os.WriteFile(filepath.Join(bin, "sleep"), []byte("#!"+bash+"\n"), 0o700)) //nolint:gosec // stub must be executable
	for _, tool := range []string{"date", "id", "mkdir"} {
		path, err := exec.LookPath(tool)
		require.NoError(t, err)
		require.NoError(t, os.Symlink(path, filepath.Join(bin, tool)))
	}
	return func(command string, stdout, stderr io.Writer) uint32 {
		cmd := exec.Command(bash, "-c", command) //nolint:gosec // test runs holodeck's own script
		cmd.Env = []string{"PATH=" + bin, "HOME=" + home}
		cmd.Stdout, cmd.Stderr = stdout, stderr
		_ = cmd.Run()
		return uint32(cmd.ProcessState.ExitCode()) //nolint:gosec // exit codes are 0 to 255
	}
}

func TestProvisionCluster_KeepsJoinSecretsOutOfItsOutput(t *testing.T) {
	const (
		common  = "kubeadm join 10.0.0.10:6443 --token " + testJoinToken + " --discovery-token-ca-cert-hash sha256:" + testCAHash + " --ignore-preflight-errors=all"
		cpJoin  = common + " --control-plane --certificate-key " + testCertKey + "\n"
		wkrJoin = common + "\n"
	)
	credentials := testJoinToken + "\n" + testCAHash + "\n" + testCertKey

	t.Run("nodes join", func(t *testing.T) {
		args := filepath.Join(t.TempDir(), "args")
		c := newTestCluster(t, true, credentials, joinInBash(t, args, 0))
		output, err := c.provision(t)

		require.NoError(t, err)
		assertNoJoinSecrets(t, output)
		assert.Contains(t, output, "Joining as control-plane node")
		assert.Contains(t, output, "sha256:"+testCAHash, "the CA hash is public")
		assert.Equal(t, []string{"prereq", "init", "credentials", "configure"}, c.first.phases())
		for _, peer := range c.peers {
			assert.Equal(t, []string{"prereq", "join"}, peer.phases())
		}
		got, err := os.ReadFile(args) //nolint:gosec // file in the test's own directory
		require.NoError(t, err)
		assert.Equal(t, cpJoin+wkrJoin, string(got))
	})

	t.Run("nodes join without high availability", func(t *testing.T) {
		args := filepath.Join(t.TempDir(), "args")
		c := newTestCluster(t, false, testJoinToken+"\n"+testCAHash+"\n", joinInBash(t, args, 0))
		c.peers = c.peers[1:]
		output, err := c.provision(t)

		require.NoError(t, err)
		assertNoJoinSecrets(t, output)
		got, err := os.ReadFile(args) //nolint:gosec // file in the test's own directory
		require.NoError(t, err)
		assert.Equal(t, wkrJoin, string(got))
	})

	t.Run("join fails and repeats its arguments", func(t *testing.T) {
		args := filepath.Join(t.TempDir(), "args")
		c := newTestCluster(t, true, credentials, joinInBash(t, args, 23))
		output, err := c.provision(t)

		var exit *ssh.ExitError
		require.ErrorAs(t, err, &exit)
		assert.Equal(t, 23, exit.ExitStatus())
		assertNoJoinSecrets(t, output+err.Error())
		assert.Contains(t, output, "kubeadm called with: kubeadm join")
		assert.Contains(t, output, "invalid argument")
		got, err := os.ReadFile(args) //nolint:gosec // file in the test's own directory
		require.NoError(t, err)
		assert.Equal(t, strings.Repeat(cpJoin, 3), string(got), "three attempts on the first peer")
		assert.Equal(t, []string{"prereq"}, c.peers[1].phases(), "the worker is not joined")
	})
}

// TestProvisionCluster_KeepsRefusedScriptsOutOfErrors uses servers that refuse to
// start a command, for which the SSH client returns an error with the whole command.
func TestProvisionCluster_KeepsRefusedScriptsOutOfErrors(t *testing.T) {
	tests := []struct {
		phase   string
		noPeer  bool   // join the worker only
		node    string // the only one that gets the command
		wantErr string
	}{
		{phase: "prereq", wantErr: "failed to provision base dependencies"},
		{phase: "init", node: "cp-0", wantErr: "failed to run kubeadm init"},
		{phase: "credentials", node: "cp-0", wantErr: "failed to extract join credentials"},
		{phase: "join", node: "cp-1", wantErr: "failed to join control-plane cp-1"},
		{phase: "join", noPeer: true, node: "worker-0", wantErr: "failed to join worker worker-0"},
		{phase: "configure", node: "cp-0", wantErr: "failed to configure nodes"},
	}
	for _, tt := range tests {
		t.Run(strings.TrimSpace(tt.phase+" "+tt.node), func(t *testing.T) {
			var mu sync.Mutex
			var refused []string
			refuse := sshtest.WithExecRefusal(func(command string) bool {
				if clusterPhase(command) != tt.phase {
					return false
				}
				mu.Lock()
				defer mu.Unlock()
				refused = append(refused, command)
				return true
			})
			c := newTestCluster(t, true, testJoinToken+"\n"+testCAHash+"\n"+testCertKey, joinSucceeds, refuse)
			if tt.noPeer {
				c.peers = c.peers[1:]
			}
			output, err := c.provision(t)

			require.ErrorContains(t, err, tt.wantErr)
			require.NotEmpty(t, refused)
			if tt.phase == "join" {
				require.Len(t, refused, 1, "a refused command is not repeated")
				require.Contains(t, refused[0], testJoinToken)
				require.Equal(t, !tt.noPeer, strings.Contains(refused[0], testCertKey))
			}
			assertNoJoinSecrets(t, output+err.Error())
			for _, script := range refused {
				for line := range strings.Lines(script) {
					if line = strings.TrimSpace(line); len(line) > 8 {
						require.NotContains(t, output+err.Error(), line)
					}
				}
			}
			assert.Regexp(t, `the server on 127\.0\.0\.1:\d+ refused to start the command`, err.Error())
			for _, n := range append([]*testNode{c.first}, c.peers...) {
				if n.Name == tt.node {
					assert.Contains(t, err.Error(), "the server on "+n.PublicIP)
				}
			}
		})
	}
}
