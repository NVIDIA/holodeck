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

package create

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/instances"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	"github.com/NVIDIA/holodeck/pkg/sshutil/sshtest"
)

// Synthetic join data in the formats kubeadm and openssl print.
const (
	testJoinToken = "abcdef.0123456789abcdef"
	testCAHash    = "1111111111111111111111111111111111111111111111111111111111111111"
	testCertKey   = "2222222222222222222222222222222222222222222222222222222222222222"
)

// failStatus is the exit status of the remote script that fails.
const failStatus = 23

func isJoin(command string) bool {
	return strings.Contains(command, `COMPONENT="kubernetes-kubeadm-join"`)
}

// clusterOptions returns options for a cluster of two control planes, served by
// local SSH servers on which every script succeeds but the join.
func clusterOptions(t *testing.T, serverOpts ...sshtest.Option) *options {
	t.Helper()
	keyPath, pub := sshtest.GenerateKey(t)
	exec := sshtest.WithExec(func(command string, stdout, _ io.Writer) uint32 {
		switch {
		case strings.Contains(command, "kubeadm token create"):
			_, _ = io.WriteString(stdout, testJoinToken+"\n"+testCAHash+"\n"+testCertKey)
		case isJoin(command):
			return failStatus
		}
		return 0
	})
	node := func(name, privateIP string) v1alpha1.NodeStatus {
		srv := sshtest.NewServer(t, pub, append(serverOpts, exec)...)
		return v1alpha1.NodeStatus{Name: name, Role: "control-plane", PublicIP: srv.Addr(), PrivateIP: privateIP}
	}

	opts := testOptions(t, v1alpha1.EnvironmentSpec{
		Provider:         v1alpha1.ProviderAWS,
		Auth:             v1alpha1.Auth{PrivateKey: keyPath, Username: "tester"},
		ContainerRuntime: v1alpha1.ContainerRuntime{Name: "containerd"},
		Kubernetes:       v1alpha1.Kubernetes{Install: true, KubernetesVersion: "v1.31.0"},
		Cluster:          &v1alpha1.ClusterSpec{HighAvailability: &v1alpha1.HAConfig{Enabled: true}},
	})
	opts.cache.Status.Cluster = &v1alpha1.ClusterStatus{
		Nodes: []v1alpha1.NodeStatus{node("cp-0", "10.0.0.10"), node("cp-1", "10.0.0.11")},
	}
	return opts
}

// singleNodeOptions returns options for a host on which every script fails.
func singleNodeOptions(t *testing.T) *options {
	t.Helper()
	keyPath, pub := sshtest.GenerateKey(t)
	srv := sshtest.NewServer(t, pub, sshtest.WithExec(func(string, io.Writer, io.Writer) uint32 { return failStatus }))
	return testOptions(t, v1alpha1.EnvironmentSpec{
		Provider:         v1alpha1.ProviderSSH,
		Auth:             v1alpha1.Auth{PrivateKey: keyPath, Username: "tester"},
		Instance:         v1alpha1.Instance{HostUrl: srv.Addr()},
		ContainerRuntime: v1alpha1.ContainerRuntime{Install: true, Name: "containerd"},
	})
}

func testOptions(t *testing.T, spec v1alpha1.EnvironmentSpec) *options {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir) // isolate known_hosts
	t.Setenv("XDG_CACHE_HOME", dir)
	return &options{
		cacheFile: filepath.Join(dir, "cache.yaml"),
		cfg: v1alpha1.Environment{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{instances.InstanceProvisionedLabelKey: "false"},
			},
			Spec: spec,
		},
	}
}

func provisionQuietly(opts *options) error {
	log := logger.NewLogger()
	log.Out = io.Discard
	return runProvision(log, opts)
}

// requireDegraded reads the cache file and returns the message of its only
// condition, which must be Degraded.
func requireDegraded(t *testing.T, opts *options) string {
	t.Helper()
	cached, err := jyaml.UnmarshalFromFile[v1alpha1.Environment](opts.cacheFile)
	require.NoError(t, err)
	require.Len(t, cached.Status.Conditions, 1)
	condition := cached.Status.Conditions[0]
	assert.Equal(t, v1alpha1.ConditionDegraded, condition.Type)
	assert.Equal(t, metav1.ConditionTrue, condition.Status)
	assert.Equal(t, "ProvisioningFailed", condition.Reason)
	assert.Equal(t, "false", cached.Labels[instances.InstanceProvisionedLabelKey])
	return condition.Message
}

func TestRunProvision_KeepsTheCause(t *testing.T) {
	tests := []struct {
		name    string
		options func(t *testing.T) *options
		want    string
		message string
	}{
		{
			name:    "multinode",
			options: func(t *testing.T) *options { return clusterOptions(t) },
			want:    "failed to provision multinode cluster: failed to join control-plane cp-1: ",
			message: "Failed to provision multinode cluster: failed to join control-plane cp-1: ",
		},
		{
			name:    "single node",
			options: singleNodeOptions,
			want:    "failed to run provisioner: failed to provision: ",
			message: "Failed to provision environment: failed to provision: ",
		},
	}
	for _, tt := range tests {
		requireCause := func(t *testing.T, err error) {
			t.Helper()
			var exit *ssh.ExitError
			require.ErrorAs(t, err, &exit)
			assert.Equal(t, failStatus, exit.ExitStatus())
			assert.Contains(t, err.Error(), tt.want)
			assert.NotContains(t, err.Error(), "%!w")
		}

		t.Run(tt.name, func(t *testing.T) {
			opts := tt.options(t)
			err := provisionQuietly(opts)

			requireCause(t, err)
			message := requireDegraded(t, opts)
			assert.Contains(t, message, tt.message)
			assert.Contains(t, message, "status 23")
		})

		t.Run(tt.name+" without a cache file", func(t *testing.T) {
			opts := tt.options(t)
			opts.cacheFile = filepath.Join(t.TempDir(), "missing", "cache.yaml")
			err := provisionQuietly(opts)

			requireCause(t, err)
			require.ErrorIs(t, err, fs.ErrNotExist)
			assert.Contains(t, err.Error(), "failed to update cache file with provisioning status")
		})
	}
}

// TestRunProvision_KeepsJoinSecretsOutOfTheCause uses a node that refuses to
// start the join script, for which the SSH client returns an error with the whole
// script, and so with the join token and the certificate key.
func TestRunProvision_KeepsJoinSecretsOutOfTheCause(t *testing.T) {
	var mu sync.Mutex
	var refused []string
	opts := clusterOptions(t, sshtest.WithExecRefusal(func(command string) bool {
		if !isJoin(command) {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		refused = append(refused, command)
		return true
	}))
	err := provisionQuietly(opts)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, refused, 1)
	require.Contains(t, refused[0], testJoinToken)
	require.Contains(t, refused[0], testCertKey)

	require.Error(t, err)
	cached, readErr := os.ReadFile(opts.cacheFile)
	require.NoError(t, readErr)
	for _, secret := range []string{testJoinToken, testCertKey} {
		assert.NotContains(t, err.Error(), secret)
		assert.NotContains(t, string(cached), secret)
	}
	assert.ErrorContains(t, err, "refused to start the command")
	assert.Contains(t, requireDegraded(t, opts), "refused to start the command")
}
