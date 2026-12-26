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
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/provider/aws"
	"github.com/NVIDIA/holodeck/pkg/sshutil/sshtest"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// TestRunProvision_PrivateNodeUsesSSM provisions a cluster whose only node
// has no public IP. AWS_REGION decided where create made the node, so the SSM
// session must use the region the provider recorded, not spec.cluster.region.
// The node fails every command, so provisioning ends at the first script it
// runs there.
func TestRunProvision_PrivateNodeUsesSSM(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CACHE_HOME", dir)
	t.Setenv("AWS_REGION", "us-east-2")

	keyPath, pub := sshtest.GenerateKey(t)
	srv := sshtest.NewServer(t, pub, sshtest.WithExec(func(string, io.Writer, io.Writer) uint32 { return 1 }))
	awsArgs := testutil.FakeSSMSession(t, srv.Addr())

	cfg := v1alpha1.Environment{Spec: v1alpha1.EnvironmentSpec{
		Provider:         v1alpha1.ProviderAWS,
		Auth:             v1alpha1.Auth{PrivateKey: keyPath, Username: "tester"},
		ContainerRuntime: v1alpha1.ContainerRuntime{Name: v1alpha1.ContainerRuntimeContainerd},
		Cluster: &v1alpha1.ClusterSpec{
			Region:       "us-west-2",
			ControlPlane: v1alpha1.ControlPlaneSpec{Count: 1},
		},
	}}
	cache := *cfg.DeepCopy()
	cache.Status = v1alpha1.EnvironmentStatus{
		Properties: []v1alpha1.Properties{{Name: aws.RegionName, Value: "us-east-2"}},
		Cluster: &v1alpha1.ClusterStatus{Nodes: []v1alpha1.NodeStatus{{
			Name:       "cp-0",
			Role:       "control-plane",
			InstanceID: "i-0123456789abcdef0",
			PrivateIP:  "10.0.0.10",
		}}},
	}

	err := runProvision(logger.NewLogger(), &options{cfg: cfg, cache: cache, cacheFile: filepath.Join(dir, "cache.yaml")})
	require.ErrorContains(t, err, "failed to run K8s prereq script on cp-0")
	assert.Equal(t, 1, srv.Connections())

	args := strings.Join(awsArgs(), " ")
	assert.Contains(t, args, "ssm start-session --target i-0123456789abcdef0 ")
	assert.Contains(t, args, "--region us-east-2")
}
