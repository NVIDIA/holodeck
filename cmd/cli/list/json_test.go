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

package list_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	cli "github.com/urfave/cli/v3"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/cmd/cli/list"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/provider/envcache"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// TestListJSONRows runs `list -o json` over a cache directory that mixes aws
// and eks environments, a legacy cache named by UUID, eks caches the eks
// provider rejects, a file that is not YAML and files list skips. It pins the
// warnings and every field of every row, in order; only the age, which
// depends on the clock, is checked for its form alone. Mutations: list in
// another order than the file names -> rows out of order; take a row's status
// from another file -> wrong status; drop the eks provider checks -> the two
// rejected caches read "running" and their warnings are gone.
func TestListJSONRows(t *testing.T) {
	dir := t.TempDir()
	day := func(d int) time.Time { return time.Date(2026, time.January, d, 8, 30, 0, 0, time.UTC) }
	labels := func(id, provisioned string) map[string]string {
		return map[string]string{"holodeck-instance-id": id, "holodeck-instance-provisioned": provisioned}
	}
	eksEnv := func(name string, trueType, reason string) *v1alpha1.Environment {
		env := testutil.ValidEKSEnvironment()
		env.Name = name
		env.Status.EKS = &v1alpha1.EKSStatus{Region: "us-west-2", ClusterName: name}
		env.Status.Conditions = envcache.Conditions(trueType, reason, "")
		return env
	}
	write := func(file string, env *v1alpha1.Environment, mtime time.Time) {
		t.Helper()
		path := filepath.Join(dir, file)
		require.NoError(t, envcache.Write(env, path))
		require.NoError(t, os.Chtimes(path, mtime, mtime))
	}

	// File names sort in another order than their modification times.
	awsSingle := testutil.ValidAWSEnvironment()
	awsSingle.Name = "aws-single"
	awsSingle.Labels = labels("0f0f0f0f", "true")
	awsSingle.Status.Conditions = envcache.Conditions(v1alpha1.ConditionAvailable, "v1alpha1.Created", "")
	write("0f0f0f0f.yaml", awsSingle, day(9))

	legacy := eksEnv("legacy-eks", v1alpha1.ConditionAvailable, "v1alpha1.Created")
	legacy.Status.EKS = nil
	write("123e4567-e89b-12d3-a456-426614174000.yaml", legacy, day(8))

	created := eksEnv("eks-created", v1alpha1.ConditionAvailable, "v1alpha1.Created")
	created.Labels = labels("1a2b3c4d", "true")
	write("1a2b3c4d.yaml", created, day(7))

	creating := eksEnv("eks-creating", v1alpha1.ConditionProgressing, "v1alpha1.Creating")
	creating.Labels = labels("2b3c4d5e", "false")
	write("2b3c4d5e.yaml", creating, day(6))

	noSpec := eksEnv("eks-no-spec", v1alpha1.ConditionAvailable, "v1alpha1.Created")
	noSpec.Labels = labels("3c4d5e6f", "false")
	noSpec.Spec.EKS = nil
	write("3c4d5e6f.yaml", noSpec, day(5))

	longRole := eksEnv("eks-long-role", v1alpha1.ConditionAvailable, "v1alpha1.Created")
	longRole.Labels = labels("4d5e6f70", "false")
	longRole.Status.EKS.ClusterName = strings.Repeat("c", 53)
	write("4d5e6f70.yaml", longRole, day(4))

	require.NoError(t, os.WriteFile(filepath.Join(dir, "5e6f7081.yaml"), []byte("metadata: [unclosed\n"), 0o600))

	// No instance label and a name that is not a UUID: list skips it.
	unlabeled := eksEnv("eks-unlabeled", v1alpha1.ConditionAvailable, "v1alpha1.Created")
	write("6f708192.yaml", unlabeled, day(3))

	awsCluster := testutil.ValidAWSEnvironment()
	awsCluster.Name = "aws-cluster"
	awsCluster.Labels = labels("7a8b9c0d", "true")
	awsCluster.Spec.Cluster = &v1alpha1.ClusterSpec{
		Region:           "us-west-2",
		ControlPlane:     v1alpha1.ControlPlaneSpec{Count: 3},
		Workers:          &v1alpha1.WorkerPoolSpec{Count: 2},
		HighAvailability: &v1alpha1.HAConfig{Enabled: true},
	}
	awsCluster.Status.Cluster = &v1alpha1.ClusterStatus{
		TotalNodes: 5, ReadyNodes: 4, ControlPlaneEndpoint: "10.0.0.10",
	}
	awsCluster.Status.Conditions = envcache.Conditions(v1alpha1.ConditionAvailable, "v1alpha1.Created", "")
	write("7a8b9c0d.yaml", awsCluster, day(2))

	require.NoError(t, os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("not a cache\n"), 0o600))

	app := &cli.Command{Commands: []*cli.Command{list.NewCommand(logger.NewLogger())}}
	var err error
	stdout := captureStdout(func() {
		err = app.Run(context.Background(), []string{"holodeck", "list", "--cachepath", dir, "-o", "json"})
	})
	require.NoError(t, err)

	// The logger prints warnings to stdout, before the JSON document: one
	// line each, a colored sign, a tab, then the message.
	before, document, ok := strings.Cut(stdout, "{\n")
	require.True(t, ok, "no JSON document in stdout:\n%s", stdout)
	var warnings []string
	for line := range strings.SplitSeq(strings.TrimSuffix(before, "\n"), "\n") {
		_, message, ok := strings.Cut(line, "\t")
		require.True(t, ok, "stdout line %q is not a warning", line)
		warnings = append(warnings, message)
	}
	require.Equal(t, []string{
		"Failed to create EKS provider for status check: eks provider: spec.eks is required",
		`Failed to create EKS provider for status check: eks provider: IAM role name "` +
			strings.Repeat("c", 53) + `-eks-cluster" is 65 characters; the limit is 64`,
		"Failed to read cache file " + filepath.Join(dir, "5e6f7081.yaml") +
			": error converting YAML to JSON: yaml: line 1: did not find expected ',' or ']'",
	}, warnings)

	var got struct {
		Instances []map[string]any `json:"instances"`
	}
	require.NoError(t, json.Unmarshal([]byte("{\n"+document), &got))
	for _, row := range got.Instances {
		age, ok := row["age"].(string)
		require.True(t, ok, "row %v has no age", row["id"])
		d, err := time.ParseDuration(age)
		require.NoError(t, err)
		require.Positive(t, d)
		delete(row, "age")
		// createdAt is the file's modification time in the local zone.
		createdAt, err := time.Parse(time.RFC3339Nano, row["createdAt"].(string))
		require.NoError(t, err)
		row["createdAt"] = createdAt.UTC().Format(time.RFC3339)
	}
	rows, err := json.Marshal(got.Instances)
	require.NoError(t, err)

	require.JSONEq(t, `[
		{"id": "0f0f0f0f", "name": "aws-single", "provider": "aws", "type": "single", "nodes": "1",
		 "status": "running", "provisioned": true, "createdAt": "2026-01-09T08:30:00Z"},
		{"id": "123e4567-e89b-12d3-a456-426614174000", "name": "legacy-eks", "provider": "eks",
		 "type": "single", "nodes": "1", "status": "running", "provisioned": false,
		 "createdAt": "2026-01-08T08:30:00Z"},
		{"id": "1a2b3c4d", "name": "eks-created", "provider": "eks", "type": "single", "nodes": "1",
		 "status": "running", "provisioned": true, "createdAt": "2026-01-07T08:30:00Z"},
		{"id": "2b3c4d5e", "name": "eks-creating", "provider": "eks", "type": "single", "nodes": "1",
		 "status": "progressing", "provisioned": false, "createdAt": "2026-01-06T08:30:00Z"},
		{"id": "3c4d5e6f", "name": "eks-no-spec", "provider": "eks", "type": "single", "nodes": "1",
		 "status": "unknown", "provisioned": false, "createdAt": "2026-01-05T08:30:00Z"},
		{"id": "4d5e6f70", "name": "eks-long-role", "provider": "eks", "type": "single", "nodes": "1",
		 "status": "unknown", "provisioned": false, "createdAt": "2026-01-04T08:30:00Z"},
		{"id": "7a8b9c0d", "name": "aws-cluster", "provider": "aws", "type": "cluster-ha", "nodes": "4/5",
		 "status": "running", "provisioned": true, "createdAt": "2026-01-02T08:30:00Z",
		 "cluster": {"region": "us-west-2", "controlPlaneCount": 3, "workerCount": 2, "totalNodes": 5,
		             "readyNodes": 4, "controlPlaneEndpoint": "10.0.0.10", "haEnabled": true}}
	]`, string(rows))
}
