/*
 * Copyright (c) 2024, NVIDIA CORPORATION.  All rights reserved.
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

package common

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/provider/aws"
	"github.com/NVIDIA/holodeck/pkg/provisioner"
	"github.com/NVIDIA/holodeck/pkg/sshutil/sshtest"
)

func TestConnectSSH_Connects(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	keyPath, pub := sshtest.GenerateKey(t)
	srv := sshtest.NewServer(t, pub, sshtest.WithExecOutput("hi\n"))

	client, err := ConnectSSH(logger.NewLogger(), keyPath, "tester", srv.Addr(), nil)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	sess, err := client.NewSession()
	require.NoError(t, err)
	out, err := sess.Output("noop")
	require.NoError(t, err)
	assert.Equal(t, "hi\n", string(out))
}

func TestConnectSSH_FailsBoundedOnDeadPort(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	keyPath, _ := sshtest.GenerateKey(t)
	start := time.Now()
	_, err := ConnectSSH(logger.NewLogger(), keyPath, "tester", "127.0.0.1:1", nil)
	require.Error(t, err)
	assert.Less(t, time.Since(start), 15*time.Second, "3x2s envelope must not hang")
}

// TestConnectSSH_RejectsChangedHostKey guards TOFU parity in the CLI dial
// path: ConnectSSH must route through the Dialer's knownhosts-backed
// AcceptNew verification, not silently trust an already-known-but-changed
// host key. The test pre-seeds known_hosts with a key that does NOT match
// the sshtest server's real host key (simulating a host key that changed
// since the recorded first contact / a MITM), then asserts ConnectSSH fails
// with the exact knownhosts mismatch discriminator tofu.go produces
// ("host key mismatch", see verifyOrRecord). If ConnectSSH's Dialer ever
// switches HostKey to HostKeyPolicyOff, host key verification is skipped
// entirely and this test goes red (connection succeeds).
func TestConnectSSH_RejectsChangedHostKey(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	keyPath, pub := sshtest.GenerateKey(t)
	srv := sshtest.NewServer(t, pub, sshtest.WithExecOutput("hi\n"))
	addr := srv.Addr()

	// Seed known_hosts with an unrelated host key for this address BEFORE
	// dialing, simulating a previously-recorded pin that no longer matches
	// the server's actual host key.
	_, wrongPub := sshtest.GenerateKey(t)
	cacheDir, err := os.UserCacheDir()
	require.NoError(t, err)
	knownHostsPath := filepath.Join(cacheDir, "holodeck", "known_hosts")
	require.NoError(t, os.MkdirAll(filepath.Dir(knownHostsPath), 0700))
	line := knownhosts.Line([]string{knownhosts.Normalize(addr)}, wrongPub)
	require.NoError(t, os.WriteFile(knownHostsPath, []byte(line+"\n"), 0600))

	_, err = ConnectSSH(logger.NewLogger(), keyPath, "tester", addr, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "host key mismatch")
}

func TestGetHostURL_AWS_SingleNode(t *testing.T) {
	env := &v1alpha1.Environment{
		Spec: v1alpha1.EnvironmentSpec{
			Provider: v1alpha1.ProviderAWS,
		},
		Status: v1alpha1.EnvironmentStatus{
			Properties: []v1alpha1.Properties{
				{Name: aws.PublicDnsName, Value: "ec2-1-2-3-4.compute.amazonaws.com"},
			},
		},
	}

	url, err := GetHostURL(env, "", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if url != "ec2-1-2-3-4.compute.amazonaws.com" {
		t.Errorf("expected DNS name, got %s", url)
	}
}

func TestGetHostURL_SSH(t *testing.T) {
	env := &v1alpha1.Environment{
		Spec: v1alpha1.EnvironmentSpec{
			Provider: v1alpha1.ProviderSSH,
			Instance: v1alpha1.Instance{
				HostUrl: "192.168.1.100",
			},
		},
	}

	url, err := GetHostURL(env, "", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if url != "192.168.1.100" {
		t.Errorf("expected 192.168.1.100, got %s", url)
	}
}

// TestGetHostURL_EKS checks that an eks environment has no SSH host, even
// when its cache carries an aws host property. Mutation: drop GetHostURL's
// eks case -> "unable to determine host URL".
func TestGetHostURL_EKS(t *testing.T) {
	env := &v1alpha1.Environment{
		Spec: v1alpha1.EnvironmentSpec{
			Provider: v1alpha1.ProviderEKS,
		},
		Status: v1alpha1.EnvironmentStatus{
			Properties: []v1alpha1.Properties{{Name: aws.PublicDnsName, Value: "ec2-1-2-3-4.compute.amazonaws.com"}},
		},
	}

	url, err := GetHostURL(env, "", false)
	require.EqualError(t, err, "provider eks has no SSH host")
	require.Empty(t, url)
}

func TestGetHostURL_NoProperties(t *testing.T) {
	env := &v1alpha1.Environment{
		Spec: v1alpha1.EnvironmentSpec{
			Provider: v1alpha1.ProviderAWS,
		},
		Status: v1alpha1.EnvironmentStatus{
			Properties: []v1alpha1.Properties{},
		},
	}

	_, err := GetHostURL(env, "", false)
	if err == nil {
		t.Error("expected error for missing properties")
	}
}

func TestGetHostURL_Cluster_PreferControlPlane(t *testing.T) {
	env := &v1alpha1.Environment{
		Spec: v1alpha1.EnvironmentSpec{
			Provider: v1alpha1.ProviderAWS,
			Cluster:  &v1alpha1.ClusterSpec{},
		},
		Status: v1alpha1.EnvironmentStatus{
			Cluster: &v1alpha1.ClusterStatus{
				Nodes: []v1alpha1.NodeStatus{
					{Name: "worker-0", Role: "worker", PublicIP: "10.0.0.1"},
					{Name: "cp-0", Role: "control-plane", PublicIP: "10.0.0.2"},
				},
			},
		},
	}

	url, err := GetHostURL(env, "", true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if url != "10.0.0.2" {
		t.Errorf("expected control-plane IP 10.0.0.2, got %s", url)
	}
}

func TestGetHostURL_Cluster_FallbackToFirstNode(t *testing.T) {
	env := &v1alpha1.Environment{
		Spec: v1alpha1.EnvironmentSpec{
			Provider: v1alpha1.ProviderAWS,
			Cluster:  &v1alpha1.ClusterSpec{},
		},
		Status: v1alpha1.EnvironmentStatus{
			Cluster: &v1alpha1.ClusterStatus{
				Nodes: []v1alpha1.NodeStatus{
					{Name: "worker-0", Role: "worker", PublicIP: "10.0.0.1"},
					{Name: "worker-1", Role: "worker", PublicIP: "10.0.0.2"},
				},
			},
		},
	}

	url, err := GetHostURL(env, "", true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if url != "10.0.0.1" {
		t.Errorf("expected first node IP 10.0.0.1, got %s", url)
	}
}

func TestGetHostURL_Cluster_SpecificNode(t *testing.T) {
	env := &v1alpha1.Environment{
		Spec: v1alpha1.EnvironmentSpec{
			Provider: v1alpha1.ProviderAWS,
			Cluster:  &v1alpha1.ClusterSpec{},
		},
		Status: v1alpha1.EnvironmentStatus{
			Cluster: &v1alpha1.ClusterStatus{
				Nodes: []v1alpha1.NodeStatus{
					{Name: "cp-0", Role: "control-plane", PublicIP: "10.0.0.1"},
					{Name: "worker-0", Role: "worker", PublicIP: "10.0.0.2"},
				},
			},
		},
	}

	url, err := GetHostURL(env, "worker-0", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if url != "10.0.0.2" {
		t.Errorf("expected worker IP 10.0.0.2, got %s", url)
	}
}

func TestGetHostURL_Cluster_NodeNotFound(t *testing.T) {
	env := &v1alpha1.Environment{
		Spec: v1alpha1.EnvironmentSpec{
			Provider: v1alpha1.ProviderAWS,
			Cluster:  &v1alpha1.ClusterSpec{},
		},
		Status: v1alpha1.EnvironmentStatus{
			Cluster: &v1alpha1.ClusterStatus{
				Nodes: []v1alpha1.NodeStatus{
					{Name: "cp-0", Role: "control-plane", PublicIP: "10.0.0.1"},
				},
			},
		},
	}

	_, err := GetHostURL(env, "nonexistent", false)
	if err == nil {
		t.Error("expected error for nonexistent node")
	}
}

// TestClusterNodes checks each field of the node list, and that only a node
// with an instance ID and no public IP goes through SSM.
func TestClusterNodes(t *testing.T) {
	t.Setenv("AWS_REGION", "")
	env := &v1alpha1.Environment{
		Spec: v1alpha1.EnvironmentSpec{Cluster: &v1alpha1.ClusterSpec{Region: "us-west-2"}},
		Status: v1alpha1.EnvironmentStatus{Cluster: &v1alpha1.ClusterStatus{Nodes: []v1alpha1.NodeStatus{
			{Name: "cp-0", Role: "control-plane", InstanceID: "i-cp0", PublicIP: "203.0.113.4", PrivateIP: "10.0.1.10", SSHUsername: "ubuntu"},
			{Name: "worker-0", Role: "worker", InstanceID: "i-w0", PrivateIP: "10.0.2.20", SSHUsername: "ec2-user"},
			{Name: "worker-1", Role: "worker", PrivateIP: "10.0.2.21"},
		}}},
	}

	assert.Equal(t, []provisioner.NodeInfo{
		{Name: "cp-0", Role: "control-plane", InstanceID: "i-cp0", PublicIP: "203.0.113.4", PrivateIP: "10.0.1.10", SSHUsername: "ubuntu"},
		{Name: "worker-0", Role: "worker", InstanceID: "i-w0", PrivateIP: "10.0.2.20", SSHUsername: "ec2-user",
			Transport: &provisioner.SSMTransport{InstanceID: "i-w0", Region: "us-west-2"}},
		{Name: "worker-1", Role: "worker", PrivateIP: "10.0.2.21"},
	}, ClusterNodes(env))
}

func TestClusterNodes_NoClusterStatus(t *testing.T) {
	assert.Empty(t, ClusterNodes(&v1alpha1.Environment{}))
}

// TestClusterNodes_Region checks the region of the SSM session against the
// one the provider acts in: the recorded region first, then AWS_REGION, then
// the spec.
func TestClusterNodes_Region(t *testing.T) {
	tests := []struct {
		name      string
		recorded  string
		awsRegion string
		want      string
	}{
		{name: "recorded region wins over AWS_REGION and the spec", recorded: "us-east-2", awsRegion: "eu-west-1", want: "us-east-2"},
		{name: "AWS_REGION when the cache file records no region", awsRegion: "eu-west-1", want: "eu-west-1"},
		{name: "spec.cluster.region when nothing else is set", want: "us-west-2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AWS_REGION", tt.awsRegion)
			env := &v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{Cluster: &v1alpha1.ClusterSpec{Region: "us-west-2"}},
				Status: v1alpha1.EnvironmentStatus{
					Properties: []v1alpha1.Properties{{Name: aws.RegionName, Value: tt.recorded}},
					Cluster: &v1alpha1.ClusterStatus{Nodes: []v1alpha1.NodeStatus{
						{Name: "cp-0", Role: "control-plane", InstanceID: "i-cp0", PrivateIP: "10.0.1.10"},
					}},
				},
			}
			nodes := ClusterNodes(env)
			require.Len(t, nodes, 1)
			assert.Equal(t, &provisioner.SSMTransport{InstanceID: "i-cp0", Region: tt.want}, nodes[0].Transport)
		})
	}
}
