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

package templates

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
)

// SHA-256 digests of manifests/tigera-operator.yaml and
// manifests/custom-resources.yaml at projectcalico/calico v3.31.5, computed
// from https://raw.githubusercontent.com/projectcalico/calico/v3.31.5/manifests/.
const (
	testCalicoOperatorSHA256        = "02e1d5fe06735a8cb6bd2e4716e10186ff4f7ead10390a72fdf44af5694a9b42"
	testCalicoCustomResourcesSHA256 = "4fb598a7fce1ad1f8bbfb9004f5efcdb835082e92e06323cb7b8ce60260ed891"
)

func TestNewKubernetes_CalicoManifestDigests(t *testing.T) {
	const (
		v3300Operator  = "4fcda71515ab358a94c4e81b12963e50899e8c6eaa757a9fb587d17c4799f7ab"
		v3300Resources = "f7cd142773609fc7f830b96d8f29bd1b5f05cdc5293324992d8524b54c09c717"
	)
	tests := []struct {
		name          string
		k8s           v1alpha1.Kubernetes
		wantOperator  string
		wantResources string
		wantErr       string
	}{
		{
			name:          "built-in release uses compiled digests",
			k8s:           v1alpha1.Kubernetes{},
			wantOperator:  testCalicoOperatorSHA256,
			wantResources: testCalicoCustomResourcesSHA256,
		},
		{
			name:          "built-in release named explicitly",
			k8s:           v1alpha1.Kubernetes{CalicoVersion: "v3.31.5"},
			wantOperator:  testCalicoOperatorSHA256,
			wantResources: testCalicoCustomResourcesSHA256,
		},
		{
			name: "custom release with digests",
			k8s: v1alpha1.Kubernetes{
				CalicoVersion:               "v3.30.0",
				CalicoOperatorSHA256:        "sha256:" + strings.ToUpper(v3300Operator),
				CalicoCustomResourcesSHA256: v3300Resources,
			},
			wantOperator:  v3300Operator,
			wantResources: v3300Resources,
		},
		{
			name:    "custom release without digests",
			k8s:     v1alpha1.Kubernetes{CalicoVersion: "v3.30.0"},
			wantErr: "kubernetes CalicoVersion v3.30.0 requires CalicoOperatorSHA256 and CalicoCustomResourcesSHA256",
		},
		{
			name: "custom release with one digest",
			k8s: v1alpha1.Kubernetes{
				CalicoVersion:        "v3.30.0",
				CalicoOperatorSHA256: v3300Operator,
			},
			wantErr: "kubernetes CalicoOperatorSHA256 and CalicoCustomResourcesSHA256 must be set together",
		},
		{
			name: "malformed digest",
			k8s: v1alpha1.Kubernetes{
				CalicoVersion:               "v3.30.0",
				CalicoOperatorSHA256:        v3300Operator,
				CalicoCustomResourcesSHA256: `"; touch /tmp/x; "`,
			},
			wantErr: `kubernetes CalicoCustomResourcesSHA256 "\"; touch /tmp/x; \"" is not a SHA-256 digest (64 hex digits)`,
		},
		{
			name: "kind does not install Calico manifests",
			k8s: v1alpha1.Kubernetes{
				KubernetesInstaller: "kind",
				CalicoVersion:       "v3.30.0",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := v1alpha1.Environment{Spec: v1alpha1.EnvironmentSpec{
				Kubernetes:       tt.k8s,
				ContainerRuntime: v1alpha1.ContainerRuntime{Name: "containerd"},
			}}
			k, err := NewKubernetes(env)
			if tt.wantErr != "" {
				assert.EqualError(t, err, tt.wantErr)
				assert.Nil(t, k)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantOperator, k.CalicoOperatorSHA256)
			assert.Equal(t, tt.wantResources, k.CalicoCustomResourcesSHA256)
		})
	}
}

// calicoTemplates renders every template that installs the Calico
// manifests, for env.
func calicoTemplates(t *testing.T, env v1alpha1.Environment) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, source := range []v1alpha1.K8sSource{"", v1alpha1.K8sSourceGit, v1alpha1.K8sSourceLatest} {
		e := env
		e.Spec.Kubernetes.Source = source
		if source == v1alpha1.K8sSourceGit {
			e.Spec.Kubernetes.Git = &v1alpha1.K8sGitSpec{Ref: "v1.36.5"}
		}
		k, err := NewKubernetes(e)
		require.NoError(t, err)
		var buf bytes.Buffer
		require.NoError(t, k.Execute(&buf, e))
		out["kubeadm "+string(source)] = buf.String()
	}
	initCfg := KubeadmInitConfig{Environment: &env, ControlPlaneEndpoint: "10.0.0.10"}
	var buf bytes.Buffer
	require.NoError(t, initCfg.Execute(&buf))
	out["cluster init"] = buf.String()
	return out
}

// calicoSection returns the lines of a rendered script that install Calico:
// from the progress line before the tigera-operator namespace check through
// the wait for calico-kube-controllers, plus the CALICO_* settings from the
// script header.
func calicoSection(t *testing.T, script string) string {
	t.Helper()
	lines := strings.Split(script, "\n")
	start, end := -1, -1
	for i, l := range lines {
		if strings.HasPrefix(l, "holodeck_progress ") {
			start = i
		}
		if strings.Contains(l, "get namespace tigera-operator") {
			end = i
			break
		}
	}
	require.GreaterOrEqual(t, start, 0, "no progress line before the Calico install")
	require.Greater(t, end, start, "no tigera-operator namespace check")
	var header []string
	for _, l := range lines[:start] {
		if strings.HasPrefix(l, "CALICO_") {
			header = append(header, l)
		}
	}
	for end < len(lines) && !strings.Contains(lines[end], "k8s-app=calico-kube-controllers") {
		end++
	}
	require.Less(t, end, len(lines), "no wait for calico-kube-controllers")
	return strings.Join(header, "\n") + "\n" + strings.Join(lines[start:end+1], "\n") + "\n"
}

// calicoHarness stubs the commands the Calico section calls. kubectl
// records every create and apply with the SHA-256 of the manifest it
// would submit; a URL is fetched to compute it. curl is the real curl with
// raw.githubusercontent.com rewritten to the test server.
const calicoHarness = `
COMPONENT=kubernetes
KUBECONFIG=/dev/null
holodeck_retry() { shift 2; "$@"; }
hostname() { echo "10.0.0.10"; }
curl() {
    local a args=()
    for a in "$@"; do args+=("${a/#https:\/\/raw.githubusercontent.com/$CALICO_SERVER}"); done
    command curl "${args[@]}"
}
kubectl() {
    local args=("$@") i verb="" f="" kind sum
    for ((i = 0; i < ${#args[@]}; i++)); do
        case "${args[i]}" in
            --kubeconfig) i=$((i + 1)) ;;
            *) verb="${args[i]}"; break ;;
        esac
    done
    case "$verb" in
        get) return 1 ;;
        create|apply)
            for ((i = 0; i < ${#args[@]}; i++)); do
                if [[ "${args[i]}" == "-f" ]]; then f="${args[i + 1]}"; fi
            done
            if [[ "$f" == https://* ]]; then
                kind=url
                sum=$(curl -fsSL "$f" | sha256sum)
            else
                kind=file
                sum=$(sha256sum < "$f")
            fi
            printf '%s %s %s %s\n' "$verb" "$kind" "${f##*/}" "${sum%% *}" >> "$CALLS"
            ;;
    esac
    return 0
}
`

func TestCalicoTemplates_VerifyBothManifestsBeforeApplying(t *testing.T) {
	operator := []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: tigera-operator\n")
	resources := []byte("apiVersion: operator.tigera.io/v1\nkind: Installation\nmetadata:\n  name: default\n")
	tampered := []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: something-else\n")
	digest := func(b []byte) string {
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:])
	}

	env := v1alpha1.Environment{Spec: v1alpha1.EnvironmentSpec{
		Kubernetes: v1alpha1.Kubernetes{
			CalicoVersion:               "v3.99.0",
			CalicoOperatorSHA256:        digest(operator),
			CalicoCustomResourcesSHA256: digest(resources),
		},
		ContainerRuntime: v1alpha1.ContainerRuntime{Name: "containerd"},
	}}
	scripts := calicoTemplates(t, env)
	require.Len(t, scripts, 4)

	download := ""
	if strings.Contains(CommonFunctions, "holodeck_download_verified() {") {
		download = extractShellFunc(t, CommonFunctions, "holodeck_download_verified")
	}

	const base = "https://raw.githubusercontent.com/projectcalico/calico/v3.99.0/manifests/"
	tests := []struct {
		name        string
		served      map[string][]byte
		wantCode    int
		wantCalls   []string
		wantMessage string
	}{
		{
			name: "both manifests verified",
			served: map[string][]byte{
				"tigera-operator.yaml":  operator,
				"custom-resources.yaml": resources,
			},
			wantCalls: []string{
				"create file tigera-operator.yaml " + digest(operator),
				"apply file custom-resources.yaml " + digest(resources),
			},
		},
		{
			name: "tampered operator manifest",
			served: map[string][]byte{
				"tigera-operator.yaml":  tampered,
				"custom-resources.yaml": resources,
			},
			wantCode:    5,
			wantMessage: base + "tigera-operator.yaml has sha256 " + digest(tampered) + ", expected " + digest(operator) + "\n",
		},
		{
			name: "tampered custom resources manifest",
			served: map[string][]byte{
				"tigera-operator.yaml":  operator,
				"custom-resources.yaml": tampered,
			},
			wantCode:    5,
			wantMessage: base + "custom-resources.yaml has sha256 " + digest(tampered) + ", expected " + digest(resources) + "\n",
		},
		{
			name: "custom resources manifest missing",
			served: map[string][]byte{
				"tigera-operator.yaml": operator,
			},
			wantCode:    3,
			wantMessage: "Failed to download " + base + "custom-resources.yaml\n",
		},
	}

	for name, script := range scripts {
		section := calicoSection(t, script)
		for _, tt := range tests {
			t.Run(name+"/"+tt.name, func(t *testing.T) {
				srv, caEnv := newTLSFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, ok := tt.served[strings.TrimPrefix(r.URL.Path, "/projectcalico/calico/v3.99.0/manifests/")]
					if !ok {
						http.NotFound(w, r)
						return
					}
					_, _ = w.Write(body)
				}))
				dir := t.TempDir()
				calls := filepath.Join(dir, "calls")
				res := runShell(t, dir, []string{caEnv, "CALLS=" + calls, "CALICO_SERVER=" + srv.URL, "TMPDIR=" + dir},
					calicoHarness+download+section)

				assert.Equal(t, tt.wantCode, res.Code, res.Output)
				recorded, err := os.ReadFile(calls) //nolint:gosec // path is inside t.TempDir
				if err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				var got []string
				if len(recorded) > 0 {
					got = strings.Split(strings.TrimSuffix(string(recorded), "\n"), "\n")
				}
				assert.Equal(t, tt.wantCalls, got, "Calico submissions")
				if tt.wantMessage != "" {
					assert.True(t, strings.HasSuffix(res.Output, tt.wantMessage),
						"output %q does not end with %q", res.Output, tt.wantMessage)
				}
			})
		}
	}
}

func TestCalicoTemplates_RenderManifestDigests(t *testing.T) {
	env := v1alpha1.Environment{Spec: v1alpha1.EnvironmentSpec{
		ContainerRuntime: v1alpha1.ContainerRuntime{Name: "containerd"},
	}}
	for name, script := range calicoTemplates(t, env) {
		t.Run(name, func(t *testing.T) {
			assert.Contains(t, script, `CALICO_OPERATOR_SHA256="`+testCalicoOperatorSHA256+`"`)
			assert.Contains(t, script, `CALICO_CUSTOM_RESOURCES_SHA256="`+testCalicoCustomResourcesSHA256+`"`)
			assert.NotContains(t, script, `-f \`+"\n"+`        "https://raw.githubusercontent.com/projectcalico`,
				"Calico manifests must be submitted from the verified local copies")
		})
	}
}

// Cluster init installs Calico with kubeadm whatever the single-node
// installer is, so it must check the manifests for every installer.
func TestKubeadmInitConfig_CalicoDigestsForEveryInstaller(t *testing.T) {
	operator := []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: tigera-operator\n")
	resources := []byte("apiVersion: operator.tigera.io/v1\nkind: Installation\nmetadata:\n  name: default\n")
	digest := func(b []byte) string {
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:])
	}
	srv, caEnv := newTLSFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/projectcalico/calico/v3.99.0/manifests/") {
		case "tigera-operator.yaml":
			_, _ = w.Write(operator)
		case "custom-resources.yaml":
			_, _ = w.Write(resources)
		default:
			http.NotFound(w, r)
		}
	}))
	download := extractShellFunc(t, CommonFunctions, "holodeck_download_verified")

	for _, installer := range []string{"", "kubeadm", "kind", "microk8s"} {
		t.Run("installer "+installer, func(t *testing.T) {
			env := v1alpha1.Environment{Spec: v1alpha1.EnvironmentSpec{
				Kubernetes: v1alpha1.Kubernetes{
					KubernetesInstaller:         installer,
					CalicoVersion:               "v3.99.0",
					CalicoOperatorSHA256:        digest(operator),
					CalicoCustomResourcesSHA256: digest(resources),
				},
				ContainerRuntime: v1alpha1.ContainerRuntime{Name: "containerd"},
				Cluster:          &v1alpha1.ClusterSpec{},
			}}
			initCfg := KubeadmInitConfig{Environment: &env, ControlPlaneEndpoint: "10.0.0.10"}
			var buf bytes.Buffer
			require.NoError(t, initCfg.Execute(&buf))

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			res := runShell(t, dir, []string{caEnv, "CALLS=" + calls, "CALICO_SERVER=" + srv.URL, "TMPDIR=" + dir},
				calicoHarness+download+calicoSection(t, buf.String()))
			require.Equal(t, 0, res.Code, res.Output)
			got, err := os.ReadFile(calls) //nolint:gosec // path is inside t.TempDir
			require.NoError(t, err)
			assert.Equal(t, "create file tigera-operator.yaml "+digest(operator)+"\n"+
				"apply file custom-resources.yaml "+digest(resources)+"\n", string(got))
		})
		t.Run("installer "+installer+" built-in release", func(t *testing.T) {
			env := v1alpha1.Environment{Spec: v1alpha1.EnvironmentSpec{
				Kubernetes:       v1alpha1.Kubernetes{KubernetesInstaller: installer},
				ContainerRuntime: v1alpha1.ContainerRuntime{Name: "containerd"},
				Cluster:          &v1alpha1.ClusterSpec{},
			}}
			initCfg := KubeadmInitConfig{Environment: &env, ControlPlaneEndpoint: "10.0.0.10"}
			var buf bytes.Buffer
			require.NoError(t, initCfg.Execute(&buf))
			assert.Contains(t, buf.String(), "\nCALICO_OPERATOR_SHA256=\""+testCalicoOperatorSHA256+"\"\n")
			assert.Contains(t, buf.String(), "\nCALICO_CUSTOM_RESOURCES_SHA256=\""+testCalicoCustomResourcesSHA256+"\"\n")
		})
		t.Run("installer "+installer+" custom release without digests", func(t *testing.T) {
			env := v1alpha1.Environment{Spec: v1alpha1.EnvironmentSpec{
				Kubernetes:       v1alpha1.Kubernetes{KubernetesInstaller: installer, CalicoVersion: "v3.99.0"},
				ContainerRuntime: v1alpha1.ContainerRuntime{Name: "containerd"},
				Cluster:          &v1alpha1.ClusterSpec{},
			}}
			initCfg := KubeadmInitConfig{Environment: &env, ControlPlaneEndpoint: "10.0.0.10"}
			var buf bytes.Buffer
			assert.EqualError(t, initCfg.Execute(&buf), "failed to create kubernetes config: "+
				"kubernetes CalicoVersion v3.99.0 requires CalicoOperatorSHA256 and CalicoCustomResourcesSHA256")
		})
	}
}

func TestValidateCalicoManifests(t *testing.T) {
	const custom = "kubernetes CalicoVersion v3.99.0 requires CalicoOperatorSHA256 and CalicoCustomResourcesSHA256"
	cluster := &v1alpha1.ClusterSpec{}
	tests := []struct {
		name    string
		spec    v1alpha1.EnvironmentSpec
		wantErr string
	}{
		{
			name: "single node built-in release",
			spec: v1alpha1.EnvironmentSpec{Kubernetes: v1alpha1.Kubernetes{Install: true}},
		},
		{
			name:    "single node kubeadm custom release without digests",
			spec:    v1alpha1.EnvironmentSpec{Kubernetes: v1alpha1.Kubernetes{Install: true, CalicoVersion: "v3.99.0"}},
			wantErr: custom,
		},
		{
			name: "single node kubeadm custom release with digests",
			spec: v1alpha1.EnvironmentSpec{Kubernetes: v1alpha1.Kubernetes{
				Install: true, CalicoVersion: "v3.99.0",
				CalicoOperatorSHA256: testCalicoOperatorSHA256, CalicoCustomResourcesSHA256: testCalicoCustomResourcesSHA256,
			}},
		},
		{
			name: "single node kind does not install Calico",
			spec: v1alpha1.EnvironmentSpec{Kubernetes: v1alpha1.Kubernetes{
				Install: true, KubernetesInstaller: "kind", CalicoVersion: "v3.99.0",
			}},
		},
		{
			name: "single node without Kubernetes",
			spec: v1alpha1.EnvironmentSpec{Kubernetes: v1alpha1.Kubernetes{CalicoVersion: "v3.99.0"}},
		},
		{
			name: "cluster with the kind installer custom release without digests",
			spec: v1alpha1.EnvironmentSpec{
				Kubernetes: v1alpha1.Kubernetes{KubernetesInstaller: "kind", CalicoVersion: "v3.99.0"},
				Cluster:    cluster,
			},
			wantErr: custom,
		},
		{
			name: "cluster with one digest only",
			spec: v1alpha1.EnvironmentSpec{
				Kubernetes: v1alpha1.Kubernetes{CalicoOperatorSHA256: testCalicoOperatorSHA256},
				Cluster:    cluster,
			},
			wantErr: "kubernetes CalicoOperatorSHA256 and CalicoCustomResourcesSHA256 must be set together",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateCalicoManifests(v1alpha1.Environment{Spec: tc.spec})
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tc.wantErr)
		})
	}
}
