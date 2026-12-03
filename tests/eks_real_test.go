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

package e2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/cleanup"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	"github.com/NVIDIA/holodeck/pkg/provider/eks"
	"github.com/NVIDIA/holodeck/pkg/provider/envcache"
	"github.com/NVIDIA/holodeck/tests/common"
)

// realEKSEnabled reports whether the paid real-eks specs may run: only with
// both the explicit opt-in HOLODECK_REAL_EKS=1 and AWS_ACCESS_KEY_ID set, so
// a developer's AWS credentials alone never start a run.
func realEKSEnabled(getenv func(string) string) bool {
	return getenv("HOLODECK_REAL_EKS") == "1" && getenv("AWS_ACCESS_KEY_ID") != ""
}

// kubectl runs kubectl against kubeconfig with args, bounded by timeout, and
// returns its stdout. A failure fails the spec with kubectl's stderr.
func kubectl(ctx context.Context, kubeconfig string, timeout time.Duration, args ...string) string {
	GinkgoHelper()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	//nolint:gosec // kubectl with the spec's own kubeconfig and literal arguments
	cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--kubeconfig", kubeconfig}, args...)...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	Expect(cmd.Run()).To(Succeed(), "kubectl %s: %s", strings.Join(args, " "), stderr.String())
	return stdout.String()
}

// EKS Real E2E creates an EKS environment in the CI account, checks it with
// kubectl and tears it down. It is paid, so it skips unless realEKSEnabled.
// .github/workflows/e2e-eks.yaml selects it with 'real-eks && !eks-gpu' or
// 'real-eks && eks-gpu'. It carries no real-aws label, so the real-aws
// filters (the smoke run's 'real-aws && default && !rpm') never select it.
var _ = Describe("EKS Real E2E", Label("real-eks"), func() {
	DescribeTable("creates an EKS environment, checks its node and tears it down",
		func(ctx SpecContext, cfgFile string, gpu bool) {
			if !realEKSEnabled(os.Getenv) {
				Skip("real-eks is paid: set HOLODECK_REAL_EKS=1 and AWS_ACCESS_KEY_ID to run it")
			}

			log := logger.NewLogger()
			log.Out = GinkgoWriter

			cfgPath := filepath.Join(packagePath, "data", cfgFile)
			cfg, err := jyaml.UnmarshalFromFile[v1alpha1.Environment](cfgPath)
			Expect(err).NotTo(HaveOccurred(), "failed to read config %s", cfgPath)
			cfg.Name += "-" + common.GenerateUID()

			// TempDir registers its removal now, so it runs after the
			// teardown below (cleanups run last in, first out) and Delete
			// can still read the cache.
			dir := GinkgoT().TempDir()
			cacheFile := filepath.Join(dir, "cache.yaml")
			kubeconfig := filepath.Join(dir, "kubeconfig")

			p, err := eks.New(log, cfg, cacheFile, eks.WithKubeconfigPath(kubeconfig))
			Expect(err).NotTo(HaveOccurred(), "failed to build the eks provider")

			// Registered before Create, so a failed Create still tears down.
			DeferCleanup(func(ctx SpecContext) {
				By("Deleting the EKS environment")
				deleteErr := p.Delete()

				By("Checking that nothing of the environment is left")
				env, err := envcache.Read(cacheFile)
				Expect(err).NotTo(HaveOccurred(), "failed to read the cache (delete: %v)", deleteErr)
				st := env.Status.EKS
				Expect(st).NotTo(BeNil(), "the cache records no status.eks (delete: %v)", deleteErr)
				// A fresh cleaner with its own clients from the AWS config,
				// not the provider's.
				c, err := cleanup.New(log, st.Region)
				Expect(err).NotTo(HaveOccurred(), "failed to build the cleaner (delete: %v)", deleteErr)
				verifyErr := c.VerifyEKSTeardown(ctx, st)

				Expect(deleteErr).NotTo(HaveOccurred(), "failed to delete the EKS environment")
				Expect(verifyErr).NotTo(HaveOccurred(), "the EKS environment leaked after delete")
			}, NodeTimeout(75*time.Minute))

			By("Creating the EKS environment")
			Expect(p.Create()).To(Succeed(), "failed to create the EKS environment")

			By("Listing the cluster's nodes")
			out := kubectl(ctx, kubeconfig, time.Minute, "get", "nodes", "-o", "name")
			nodes := strings.Split(strings.TrimSpace(out), "\n")
			Expect(nodes).To(HaveExactElements(HavePrefix("node/")),
				"want exactly one node/ line, kubectl printed %q", out)

			if !gpu {
				return
			}

			By("Running nvidia-smi on the GPU node")
			pod := filepath.Join(packagePath, "data", "eks-nvidia-smi-pod.yaml")
			kubectl(ctx, kubeconfig, time.Minute, "apply", "-f", pod)
			kubectl(ctx, kubeconfig, 6*time.Minute,
				"wait", "--for=jsonpath={.status.phase}=Succeeded", "pod/nvidia-smi", "--timeout=5m")
			logs := kubectl(ctx, kubeconfig, time.Minute, "logs", "pod/nvidia-smi")
			Expect(logs).To(ContainSubstring("NVIDIA-SMI"), "nvidia-smi printed no NVIDIA-SMI banner")
		},
		Entry("CPU: one t3.medium node", "test_eks.yml", false),
		Entry("GPU: one g4dn.xlarge node runs nvidia-smi", "test_eks_gpu.yml", true, Label("eks-gpu")),
	)
})

// TestRealEKSEnabled pins the opt-in of the paid real-eks specs: they run
// only with both HOLODECK_REAL_EKS=1 and AWS_ACCESS_KEY_ID set, so a
// developer's AWS credentials alone never start a run. It is a plain Go test,
// not a Ginkgo spec, so it runs under every --label-filter.
// Mutations: run when either variable is set (|| for &&) -> "credentials
// without opt-in" and "opt-in without credentials" RED; accept any non-empty
// HOLODECK_REAL_EKS -> "opt-in other than 1" RED.
func TestRealEKSEnabled(t *testing.T) {
	t.Parallel()
	const key = "test-access-key-id"
	tests := []struct {
		name string
		env  map[string]string
		want bool
	}{
		{name: "neither set", env: map[string]string{}, want: false},
		{name: "credentials without opt-in", env: map[string]string{"AWS_ACCESS_KEY_ID": key}, want: false},
		{name: "opt-in without credentials", env: map[string]string{"HOLODECK_REAL_EKS": "1"}, want: false},
		{name: "opt-in with an empty key", env: map[string]string{"HOLODECK_REAL_EKS": "1", "AWS_ACCESS_KEY_ID": ""}, want: false},
		{name: "opt-in other than 1", env: map[string]string{"HOLODECK_REAL_EKS": "true", "AWS_ACCESS_KEY_ID": key}, want: false},
		{name: "opt-in and credentials", env: map[string]string{"HOLODECK_REAL_EKS": "1", "AWS_ACCESS_KEY_ID": key}, want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			getenv := func(name string) string { return tc.env[name] }
			require.Equal(t, tc.want, realEKSEnabled(getenv))
		})
	}
}
