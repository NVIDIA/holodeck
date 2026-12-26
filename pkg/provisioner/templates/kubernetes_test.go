package templates

import (
	"bytes"
	"strings"
	"testing"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewKubernetes(t *testing.T) {
	tests := []struct {
		name    string
		env     v1alpha1.Environment
		want    *Kubernetes
		wantErr bool
	}{
		{
			name: "default values",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesVersion: "v1.30.0",
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: "containerd",
					},
				},
			},
			want: &Kubernetes{
				Version:               "v1.30.0",
				KubeletReleaseVersion: defaultKubeletReleaseVersion,
				Arch:                  "", // empty = runtime detection
				CniPluginsVersion:     defaultCNIPluginsVersion,
				CalicoVersion:         defaultCalicoVersion,
				CrictlVersion:         defaultCRIVersion,
				UseLegacyInit:         true, // v1.30.0 < v1.32.0
				CriSocket:             "unix:///run/containerd/containerd.sock",
				Source:                "release",

				CalicoOperatorSHA256:        testCalicoOperatorSHA256,
				CalicoCustomResourcesSHA256: testCalicoCustomResourcesSHA256,
			},
			wantErr: false,
		},
		{
			name: "legacy version",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesVersion: "v1.31.0",
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: "containerd",
					},
				},
			},
			want: &Kubernetes{
				Version:               "v1.31.0",
				KubeletReleaseVersion: defaultKubeletReleaseVersion,
				Arch:                  "", // empty = runtime detection
				CniPluginsVersion:     defaultCNIPluginsVersion,
				CalicoVersion:         defaultCalicoVersion,
				CrictlVersion:         defaultCRIVersion,
				UseLegacyInit:         true, // v1.31.0 < v1.32.0
				CriSocket:             "unix:///run/containerd/containerd.sock",
				Source:                "release",

				CalicoOperatorSHA256:        testCalicoOperatorSHA256,
				CalicoCustomResourcesSHA256: testCalicoCustomResourcesSHA256,
			},
			wantErr: false,
		},
		{
			name: "custom values",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesVersion:     "v1.30.0",
						KubeletReleaseVersion: "v0.18.0",
						Arch:                  "arm64",
						CniPluginsVersion:     "v1.7.0",
						CalicoVersion:         "v3.30.0",
						CrictlVersion:         "v1.32.0",
						K8sFeatureGates:       []string{"Feature1=true", "Feature2=false"},

						CalicoOperatorSHA256:        "sha256:4FCDA71515AB358A94C4E81B12963E50899E8C6EAA757A9FB587D17C4799F7AB",
						CalicoCustomResourcesSHA256: "f7cd142773609fc7f830b96d8f29bd1b5f05cdc5293324992d8524b54c09c717",
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: "docker",
					},
				},
			},
			want: &Kubernetes{
				Version:               "v1.30.0",
				KubeletReleaseVersion: "v0.18.0",
				Arch:                  "arm64",
				CniPluginsVersion:     "v1.7.0",
				CalicoVersion:         "v3.30.0",
				CrictlVersion:         "v1.32.0",
				K8sFeatureGates:       "Feature1=true,Feature2=false",
				UseLegacyInit:         true,                           // v1.30.0 < v1.32.0
				CriSocket:             "unix:///run/cri-dockerd.sock", // docker runtime
				Source:                "release",

				CalicoOperatorSHA256:        "4fcda71515ab358a94c4e81b12963e50899e8c6eaa757a9fb587d17c4799f7ab",
				CalicoCustomResourcesSHA256: "f7cd142773609fc7f830b96d8f29bd1b5f05cdc5293324992d8524b54c09c717",
			},
			wantErr: false,
		},
		{
			name: "git source",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						Source: v1alpha1.K8sSourceGit,
						Git: &v1alpha1.K8sGitSpec{
							Repo: "https://github.com/myorg/kubernetes.git",
							Ref:  "feature/my-feature",
						},
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: "containerd",
					},
				},
			},
			want: &Kubernetes{
				KubeletReleaseVersion: defaultKubeletReleaseVersion,
				Arch:                  "", // empty = runtime detection
				CniPluginsVersion:     defaultCNIPluginsVersion,
				CalicoVersion:         defaultCalicoVersion,
				CrictlVersion:         defaultCRIVersion,
				CriSocket:             "unix:///run/containerd/containerd.sock",
				Source:                "git",
				GitRepo:               "https://github.com/myorg/kubernetes.git",
				GitRef:                "feature/my-feature",

				CalicoOperatorSHA256:        testCalicoOperatorSHA256,
				CalicoCustomResourcesSHA256: testCalicoCustomResourcesSHA256,
			},
			wantErr: false,
		},
		{
			name: "git source default repo",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						Source: v1alpha1.K8sSourceGit,
						Git: &v1alpha1.K8sGitSpec{
							Ref: "v1.32.0-alpha.1",
						},
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: "containerd",
					},
				},
			},
			want: &Kubernetes{
				KubeletReleaseVersion: defaultKubeletReleaseVersion,
				Arch:                  "", // empty = runtime detection
				CniPluginsVersion:     defaultCNIPluginsVersion,
				CalicoVersion:         defaultCalicoVersion,
				CrictlVersion:         defaultCRIVersion,
				CriSocket:             "unix:///run/containerd/containerd.sock",
				Source:                "git",
				GitRepo:               "https://github.com/kubernetes/kubernetes.git",
				GitRef:                "v1.32.0-alpha.1",

				CalicoOperatorSHA256:        testCalicoOperatorSHA256,
				CalicoCustomResourcesSHA256: testCalicoCustomResourcesSHA256,
			},
			wantErr: false,
		},
		{
			name: "latest source",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						Source: v1alpha1.K8sSourceLatest,
						Latest: &v1alpha1.K8sLatestSpec{
							Track: "release-1.31",
						},
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: "containerd",
					},
				},
			},
			want: &Kubernetes{
				KubeletReleaseVersion: defaultKubeletReleaseVersion,
				Arch:                  "", // empty = runtime detection
				CniPluginsVersion:     defaultCNIPluginsVersion,
				CalicoVersion:         defaultCalicoVersion,
				CrictlVersion:         defaultCRIVersion,
				CriSocket:             "unix:///run/containerd/containerd.sock",
				Source:                "latest",
				GitRepo:               "https://github.com/kubernetes/kubernetes.git",
				TrackBranch:           "release-1.31",

				CalicoOperatorSHA256:        testCalicoOperatorSHA256,
				CalicoCustomResourcesSHA256: testCalicoCustomResourcesSHA256,
			},
			wantErr: false,
		},
		{
			name: "latest source defaults",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						Source: v1alpha1.K8sSourceLatest,
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: "containerd",
					},
				},
			},
			want: &Kubernetes{
				KubeletReleaseVersion: defaultKubeletReleaseVersion,
				Arch:                  "", // empty = runtime detection
				CniPluginsVersion:     defaultCNIPluginsVersion,
				CalicoVersion:         defaultCalicoVersion,
				CrictlVersion:         defaultCRIVersion,
				CriSocket:             "unix:///run/containerd/containerd.sock",
				Source:                "latest",
				GitRepo:               "https://github.com/kubernetes/kubernetes.git",
				TrackBranch:           "master",

				CalicoOperatorSHA256:        testCalicoOperatorSHA256,
				CalicoCustomResourcesSHA256: testCalicoCustomResourcesSHA256,
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NewKubernetes(tt.env)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestKubernetes_Execute(t *testing.T) {
	tests := []struct {
		name           string
		env            v1alpha1.Environment
		wantErr        bool
		checkTemplate  bool
		expectedString string
		checkSafeExit  bool
	}{
		{
			name: "kubeadm installer",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesVersion:   "v1.30.0",
						KubernetesInstaller: "kubeadm",
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: "containerd",
					},
				},
			},
			wantErr:        false,
			checkTemplate:  true,
			expectedString: "Waiting for Tigera operator",
			checkSafeExit:  true,
		},
		{
			name: "kubeadm installer with endpoint",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesVersion:   "v1.31.0",
						KubernetesInstaller: "kubeadm",
						K8sEndpointHost:     "test-host",
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: "containerd",
					},
				},
			},
			wantErr:        false,
			checkTemplate:  true,
			expectedString: `--control-plane-endpoint="${KUBEADM_NODE_IP}:6443"`,
			checkSafeExit:  true,
		},
		{
			name: "kind installer",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesVersion:   "v1.32.1",
						KubernetesInstaller: "kind",
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: "containerd",
					},
				},
			},
			wantErr:       false,
			checkSafeExit: true,
		},
		{
			name: "microk8s installer",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesVersion:   "v1.32.1",
						KubernetesInstaller: "microk8s",
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: "containerd",
					},
				},
			},
			wantErr:       false,
			checkSafeExit: true,
		},
		{
			name: "invalid installer",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesVersion:   "v1.32.1",
						KubernetesInstaller: "invalid",
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: "containerd",
					},
				},
			},
			wantErr: true,
		},
		{
			name: "kubeadm installer - check CoreDNS wait",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesVersion:   "v1.31.0",
						KubernetesInstaller: "kubeadm",
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: "containerd",
					},
				},
			},
			wantErr:        false,
			checkTemplate:  true,
			expectedString: "Waiting for CoreDNS",
			checkSafeExit:  true,
		},
		{
			name: "kubeadm git source",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesInstaller: "kubeadm",
						Source:              v1alpha1.K8sSourceGit,
						Git: &v1alpha1.K8sGitSpec{
							Ref: "v1.32.0-alpha.1",
						},
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: "containerd",
					},
				},
			},
			wantErr:        false,
			checkTemplate:  true,
			expectedString: "Building Kubernetes binaries",
			checkSafeExit:  true,
		},
		{
			name: "kubeadm latest source",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesInstaller: "kubeadm",
						Source:              v1alpha1.K8sSourceLatest,
						Latest: &v1alpha1.K8sLatestSpec{
							Track: "master",
						},
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: "containerd",
					},
				},
			},
			wantErr:        false,
			checkTemplate:  true,
			expectedString: "Resolving latest commit",
			checkSafeExit:  true,
		},
		{
			name: "kind git source",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesInstaller: "kind",
						Source:              v1alpha1.K8sSourceGit,
						Git: &v1alpha1.K8sGitSpec{
							Ref: "v1.32.0-alpha.1",
						},
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: "containerd",
					},
				},
			},
			wantErr:        false,
			checkTemplate:  true,
			expectedString: "Building KIND node image",
			checkSafeExit:  true,
		},
		{
			name: "kind latest source",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesInstaller: "kind",
						Source:              v1alpha1.K8sSourceLatest,
						Latest: &v1alpha1.K8sLatestSpec{
							Track: "master",
						},
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: "containerd",
					},
				},
			},
			wantErr:        false,
			checkTemplate:  true,
			expectedString: "Resolving latest commit",
			checkSafeExit:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k, err := NewKubernetes(tt.env)
			if err != nil {
				if !tt.wantErr {
					t.Errorf("NewKubernetes() error = %v, wantErr %v", err, tt.wantErr)
				}
				return
			}

			var buf bytes.Buffer
			err = k.Execute(&buf, tt.env)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)

			out := buf.String()
			if tt.checkTemplate {
				assert.Contains(t, out, tt.expectedString)
			}
		})
	}
}

func TestKubernetes_SetResolvedCommit(t *testing.T) {
	k := &Kubernetes{
		Source:  "git",
		GitRepo: "https://github.com/kubernetes/kubernetes.git",
		GitRef:  "v1.32.0-alpha.1",
	}

	k.SetResolvedCommit("abc12345")
	assert.Equal(t, "abc12345", k.GitCommit)
}

func TestGetCRISocket(t *testing.T) {
	tests := []struct {
		name    string
		runtime string
		want    string
		wantErr bool
	}{
		{
			name:    "docker runtime",
			runtime: "docker",
			want:    "unix:///run/cri-dockerd.sock",
			wantErr: false,
		},
		{
			name:    "containerd runtime",
			runtime: "containerd",
			want:    "unix:///run/containerd/containerd.sock",
			wantErr: false,
		},
		{
			name:    "crio runtime",
			runtime: "crio",
			want:    "unix:///run/crio/crio.sock",
			wantErr: false,
		},
		{
			name:    "invalid runtime",
			runtime: "invalid",
			want:    "",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := GetCRISocket(tt.runtime)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestNewKubeadmConfig(t *testing.T) {
	tests := []struct {
		name    string
		env     v1alpha1.Environment
		wantErr bool
		check   func(*testing.T, *KubeadmConfig)
	}{
		{
			name: "default config with containerd",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesVersion: "v1.30.0",
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: v1alpha1.ContainerRuntimeContainerd,
					},
				},
			},
			wantErr: false,
			check: func(t *testing.T, c *KubeadmConfig) {
				assert.Equal(t, "v1.30.0", c.KubernetesVersion)
				assert.Equal(t, "unix:///run/containerd/containerd.sock", c.CriSocket)
				assert.Equal(t, "holodeck-cluster", c.ClusterName)
				assert.Equal(t, "192.168.0.0/16", c.PodSubnet)
				assert.True(t, c.IsUbuntu)
			},
		},
		{
			name: "config with endpoint host",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesVersion: "v1.31.0",
						K8sEndpointHost:   "my-endpoint.example.com",
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: v1alpha1.ContainerRuntimeContainerd,
					},
				},
			},
			wantErr: false,
			check: func(t *testing.T, c *KubeadmConfig) {
				assert.Equal(t, "my-endpoint.example.com", c.ControlPlaneEndpoint)
			},
		},
		{
			name: "config with feature gates",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesVersion: "v1.30.0",
						K8sFeatureGates:   []string{"Feature1=true", "Feature2=false"},
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: v1alpha1.ContainerRuntimeContainerd,
					},
				},
			},
			wantErr: false,
			check: func(t *testing.T, c *KubeadmConfig) {
				assert.Equal(t, "Feature1=true,Feature2=false", c.FeatureGates)
			},
		},
		{
			name: "config with docker runtime",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesVersion: "v1.30.0",
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: v1alpha1.ContainerRuntimeDocker,
					},
				},
			},
			wantErr: false,
			check: func(t *testing.T, c *KubeadmConfig) {
				assert.Equal(t, "unix:///run/cri-dockerd.sock", c.CriSocket)
			},
		},
		{
			name: "config with crio runtime",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesVersion: "v1.30.0",
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: v1alpha1.ContainerRuntimeCrio,
					},
				},
			},
			wantErr: false,
			check: func(t *testing.T, c *KubeadmConfig) {
				assert.Equal(t, "unix:///run/crio/crio.sock", c.CriSocket)
			},
		},
		{
			name: "config with empty version defaults",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesVersion: "",
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: v1alpha1.ContainerRuntimeContainerd,
					},
				},
			},
			wantErr: false,
			check: func(t *testing.T, c *KubeadmConfig) {
				assert.Equal(t, defaultKubernetesVersion, c.KubernetesVersion)
			},
		},
		{
			name: "config with invalid runtime",
			env: v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesVersion: "v1.30.0",
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: "invalid-runtime",
					},
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NewKubeadmConfig(tt.env)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			if tt.check != nil {
				tt.check(t, got)
			}
		})
	}
}

func TestKubeadmConfig_ParseFeatureGates(t *testing.T) {
	tests := []struct {
		name         string
		featureGates string
		want         map[string]string
	}{
		{
			name:         "empty feature gates",
			featureGates: "",
			want:         map[string]string{},
		},
		{
			name:         "single feature gate",
			featureGates: "Feature1=true",
			want:         map[string]string{"Feature1": "true"},
		},
		{
			name:         "multiple feature gates",
			featureGates: "Feature1=true,Feature2=false,Feature3=true",
			want: map[string]string{
				"Feature1": "true",
				"Feature2": "false",
				"Feature3": "true",
			},
		},
		{
			name:         "malformed feature gate",
			featureGates: "NoEqualsHere",
			want:         map[string]string{},
		},
		{
			name:         "mixed valid and invalid",
			featureGates: "Valid=true,Invalid,Another=false",
			want: map[string]string{
				"Valid":   "true",
				"Another": "false",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &KubeadmConfig{FeatureGates: tt.featureGates}
			got := c.ParseFeatureGates()
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestKubeadmConfig_GenerateKubeadmConfig(t *testing.T) {
	tests := []struct {
		name    string
		config  *KubeadmConfig
		wantErr bool
		check   func(*testing.T, string)
	}{
		{
			name: "generate basic config",
			config: &KubeadmConfig{
				CriSocket:         "unix:///run/containerd/containerd.sock",
				ClusterName:       "test-cluster",
				KubernetesVersion: "v1.30.0",
				PodSubnet:         "192.168.0.0/16",
				FeatureGates:      "",
				IsUbuntu:          true,
				Template:          "apiVersion: test\nclusterName: {{.ClusterName}}\nversion: {{.KubernetesVersion}}",
			},
			wantErr: false,
			check: func(t *testing.T, output string) {
				assert.Contains(t, output, "clusterName: test-cluster")
				assert.Contains(t, output, "version: v1.30.0")
			},
		},
		{
			name: "generate config with feature gates",
			config: &KubeadmConfig{
				CriSocket:         "unix:///run/containerd/containerd.sock",
				ClusterName:       "test-cluster",
				KubernetesVersion: "v1.30.0",
				PodSubnet:         "192.168.0.0/16",
				FeatureGates:      "Feature1=true,Feature2=false",
				IsUbuntu:          true,
				Template:          "{{range $k, $v := .ParsedFeatureGates}}{{$k}}={{$v}}\n{{end}}",
			},
			wantErr: false,
			check: func(t *testing.T, output string) {
				assert.Contains(t, output, "Feature1=true")
				assert.Contains(t, output, "Feature2=false")
			},
		},
		{
			name: "invalid template",
			config: &KubeadmConfig{
				Template: "{{.Invalid",
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output, err := tt.config.GenerateKubeadmConfig()
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			if tt.check != nil {
				tt.check(t, output)
			}
		})
	}
}

func TestIsLegacyKubernetesVersion(t *testing.T) {
	tests := []struct {
		name    string
		version string
		want    bool
	}{
		{
			name:    "v1.30.0 is legacy",
			version: "v1.30.0",
			want:    true,
		},
		{
			name:    "v1.31.0 is legacy",
			version: "v1.31.0",
			want:    true,
		},
		{
			name:    "v1.32.0 is not legacy",
			version: "v1.32.0",
			want:    false,
		},
		{
			name:    "v1.33.0 is not legacy",
			version: "v1.33.0",
			want:    false,
		},
		{
			name:    "1.30.0 without v prefix is legacy",
			version: "1.30.0",
			want:    true,
		},
		{
			name:    "v0.99.0 is legacy",
			version: "v0.99.0",
			want:    true,
		},
		{
			name:    "v2.0.0 is not legacy",
			version: "v2.0.0",
			want:    false,
		},
		{
			name:    "invalid version returns false",
			version: "invalid",
			want:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isLegacyKubernetesVersion(tt.version)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestKubernetes_ArchRuntimeDetection(t *testing.T) {
	tests := []struct {
		name           string
		arch           string
		expectedString string
		notExpected    string
	}{
		{
			name:           "empty arch uses runtime detection",
			arch:           "",
			expectedString: `dpkg --print-architecture`,
			notExpected:    "\nARCH=\"amd64\"\n",
		},
		{
			name:           "explicit arm64 arch",
			arch:           "arm64",
			expectedString: `ARCH="arm64"`,
			notExpected:    `dpkg --print-architecture`,
		},
		{
			name:           "explicit amd64 arch",
			arch:           "amd64",
			expectedString: `ARCH="amd64"`,
			notExpected:    `dpkg --print-architecture`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesVersion:   "v1.30.0",
						KubernetesInstaller: "kubeadm",
						Arch:                tt.arch,
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: "containerd",
					},
				},
			}

			k, err := NewKubernetes(env)
			assert.NoError(t, err)

			var buf bytes.Buffer
			err = k.Execute(&buf, env)
			assert.NoError(t, err)

			out := buf.String()
			assert.Contains(t, out, tt.expectedString,
				"template output should contain %q", tt.expectedString)
			assert.NotContains(t, out, tt.notExpected,
				"template output should not contain %q", tt.notExpected)
		})
	}
}

func TestKubernetes_ArchRuntimeDetection_GitSource(t *testing.T) {
	tests := []struct {
		name           string
		arch           string
		expectedString string
		notExpected    string
	}{
		{
			name:           "git source empty arch uses runtime detection",
			arch:           "",
			expectedString: `dpkg --print-architecture`,
			notExpected:    "\nARCH=\"amd64\"\n",
		},
		{
			name:           "git source explicit arm64 arch",
			arch:           "arm64",
			expectedString: `ARCH="arm64"`,
			notExpected:    `dpkg --print-architecture`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesInstaller: "kubeadm",
						Arch:                tt.arch,
						Source:              v1alpha1.K8sSourceGit,
						Git: &v1alpha1.K8sGitSpec{
							Ref: "v1.32.0-alpha.1",
						},
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: "containerd",
					},
				},
			}

			k, err := NewKubernetes(env)
			assert.NoError(t, err)

			var buf bytes.Buffer
			err = k.Execute(&buf, env)
			assert.NoError(t, err)

			out := buf.String()
			assert.Contains(t, out, tt.expectedString,
				"template output should contain %q", tt.expectedString)
			assert.NotContains(t, out, tt.notExpected,
				"template output should not contain %q", tt.notExpected)
		})
	}
}

func TestKubernetes_ArchRuntimeDetection_LatestSource(t *testing.T) {
	tests := []struct {
		name           string
		arch           string
		expectedString string
		notExpected    string
	}{
		{
			name:           "latest source empty arch uses runtime detection",
			arch:           "",
			expectedString: `dpkg --print-architecture`,
			notExpected:    "\nARCH=\"amd64\"\n",
		},
		{
			name:           "latest source explicit arm64 arch",
			arch:           "arm64",
			expectedString: `ARCH="arm64"`,
			notExpected:    `dpkg --print-architecture`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesInstaller: "kubeadm",
						Arch:                tt.arch,
						Source:              v1alpha1.K8sSourceLatest,
						Latest: &v1alpha1.K8sLatestSpec{
							Track: "master",
						},
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: "containerd",
					},
				},
			}

			k, err := NewKubernetes(env)
			assert.NoError(t, err)

			var buf bytes.Buffer
			err = k.Execute(&buf, env)
			assert.NoError(t, err)

			out := buf.String()
			assert.Contains(t, out, tt.expectedString,
				"template output should contain %q", tt.expectedString)
			assert.NotContains(t, out, tt.notExpected,
				"template output should not contain %q", tt.notExpected)
		})
	}
}

func TestKubernetes_KubeadmGitTemplate_OSFamilyBranching(t *testing.T) {
	env := v1alpha1.Environment{
		Spec: v1alpha1.EnvironmentSpec{
			Kubernetes: v1alpha1.Kubernetes{
				KubernetesInstaller: "kubeadm",
				Source:              v1alpha1.K8sSourceGit,
				Git: &v1alpha1.K8sGitSpec{
					Ref: "v1.32.0-alpha.1",
				},
			},
			ContainerRuntime: v1alpha1.ContainerRuntime{
				Name: "containerd",
			},
		},
	}

	k, err := NewKubernetes(env)
	assert.NoError(t, err)

	var buf bytes.Buffer
	err = k.Execute(&buf, env)
	assert.NoError(t, err)

	out := buf.String()

	// Should have OS-family case statement for build prerequisite packages
	assert.Contains(t, out, `case "${HOLODECK_OS_FAMILY}" in`,
		"kubeadm git template should branch on HOLODECK_OS_FAMILY for package names")
	// Debian branch should have libc6-dev and g++
	assert.Contains(t, out, "libc6-dev",
		"kubeadm git template should install libc6-dev for debian")
	// RPM branch should have glibc-devel and gcc-c++
	assert.Contains(t, out, "glibc-devel",
		"kubeadm git template should install glibc-devel for RPM")
	assert.Contains(t, out, "gcc-c++",
		"kubeadm git template should install gcc-c++ for RPM")
}

func TestKubernetes_KubeadmLatestTemplate_OSFamilyBranching(t *testing.T) {
	env := v1alpha1.Environment{
		Spec: v1alpha1.EnvironmentSpec{
			Kubernetes: v1alpha1.Kubernetes{
				KubernetesInstaller: "kubeadm",
				Source:              v1alpha1.K8sSourceLatest,
				Latest: &v1alpha1.K8sLatestSpec{
					Track: "master",
				},
			},
			ContainerRuntime: v1alpha1.ContainerRuntime{
				Name: "containerd",
			},
		},
	}

	k, err := NewKubernetes(env)
	assert.NoError(t, err)

	var buf bytes.Buffer
	err = k.Execute(&buf, env)
	assert.NoError(t, err)

	out := buf.String()

	// Should have OS-family case statement for build prerequisite packages
	assert.Contains(t, out, `case "${HOLODECK_OS_FAMILY}" in`,
		"kubeadm latest template should branch on HOLODECK_OS_FAMILY for package names")
	// Debian branch
	assert.Contains(t, out, "libc6-dev",
		"kubeadm latest template should install libc6-dev for debian")
	// RPM branch
	assert.Contains(t, out, "glibc-devel",
		"kubeadm latest template should install glibc-devel for RPM")
	assert.Contains(t, out, "gcc-c++",
		"kubeadm latest template should install gcc-c++ for RPM")
}

func TestKubernetes_MicroK8s_OSGuard(t *testing.T) {
	env := v1alpha1.Environment{
		Spec: v1alpha1.EnvironmentSpec{
			Kubernetes: v1alpha1.Kubernetes{
				KubernetesVersion:   "v1.32.1",
				KubernetesInstaller: "microk8s",
			},
			ContainerRuntime: v1alpha1.ContainerRuntime{
				Name: "containerd",
			},
		},
	}

	k, err := NewKubernetes(env)
	assert.NoError(t, err)

	var buf bytes.Buffer
	err = k.Execute(&buf, env)
	assert.NoError(t, err)

	out := buf.String()

	// MicroK8s should check OS family and reject non-Debian
	assert.Contains(t, out, "HOLODECK_OS_FAMILY",
		"microk8s template should check HOLODECK_OS_FAMILY")
	assert.Contains(t, out, "holodeck_error",
		"microk8s template should error on unsupported OS")
	// Should not have bare apt-get update without OS guard
	assert.NotContains(t, out, "sudo apt-get update",
		"microk8s template should not use bare apt-get update")
}

func TestNewKubeadmConfig_IsUbuntu_DynamicDetection(t *testing.T) {
	tests := []struct {
		name     string
		os       string
		expected bool
	}{
		{
			name:     "empty OS defaults to true (backward compatible)",
			os:       "",
			expected: true,
		},
		{
			name:     "ubuntu-22.04 is Ubuntu",
			os:       "ubuntu-22.04",
			expected: true,
		},
		{
			name:     "ubuntu-24.04 is Ubuntu",
			os:       "ubuntu-24.04",
			expected: true,
		},
		{
			name:     "rocky-9 is not Ubuntu",
			os:       "rocky-9",
			expected: false,
		},
		{
			name:     "amazon-linux-2023 is not Ubuntu",
			os:       "amazon-linux-2023",
			expected: false,
		},
		{
			name:     "debian-12 is not Ubuntu but Debian-family",
			os:       "debian-12",
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := v1alpha1.Environment{
				Spec: v1alpha1.EnvironmentSpec{
					Instance: v1alpha1.Instance{
						OS: tt.os,
					},
					Kubernetes: v1alpha1.Kubernetes{
						KubernetesVersion: "v1.33.0",
					},
					ContainerRuntime: v1alpha1.ContainerRuntime{
						Name: "containerd",
					},
				},
			}

			config, err := NewKubeadmConfig(env)
			assert.NoError(t, err)
			assert.Equal(t, tt.expected, config.IsUbuntu,
				"IsUbuntu should be %v for OS=%q", tt.expected, tt.os)
		})
	}
}

func TestKubernetes_Execute_SwapDisable_ZramHandling(t *testing.T) {
	// Fedora 42 (and other modern RHEL-family distros) use zram swap managed
	// by systemd-zram-generator. Plain `swapoff -a` is insufficient because
	// systemd can re-enable it. Templates must also mask the zram service.
	env := v1alpha1.Environment{
		Spec: v1alpha1.EnvironmentSpec{
			Kubernetes: v1alpha1.Kubernetes{
				KubernetesVersion: "v1.33.0",
			},
			ContainerRuntime: v1alpha1.ContainerRuntime{
				Name: "containerd",
			},
		},
	}
	k, err := NewKubernetes(env)
	assert.NoError(t, err)

	var buf bytes.Buffer
	err = k.Execute(&buf, env)
	assert.NoError(t, err)

	out := buf.String()

	assert.Contains(t, out, "swapoff -a",
		"Template must disable swap")
	assert.Contains(t, out, "zram",
		"Template must handle zram swap (Fedora/RHEL-family)")
	assert.Contains(t, out, "systemctl",
		"Template must use systemctl to mask zram service")
}

func TestKubernetes_DefaultConstants(t *testing.T) {
	assert.NotEmpty(t, defaultKubernetesVersion, "defaultKubernetesVersion must be set")
	assert.NotEmpty(t, defaultKubeletReleaseVersion, "defaultKubeletReleaseVersion must be set")
	assert.NotEmpty(t, defaultCNIPluginsVersion, "defaultCNIPluginsVersion must be set")
	assert.NotEmpty(t, defaultCRIVersion, "defaultCRIVersion must be set")
	assert.NotEmpty(t, defaultCalicoVersion, "defaultCalicoVersion must be set")
}

func TestKubeadmInit_HA_VerifiesLocalIPBeforeNLBSwitch(t *testing.T) {
	// HA clusters use an NLB endpoint. After kubeadm init, the API server must
	// be verified against the local private IP BEFORE switching admin.conf to
	// the NLB endpoint. Otherwise kubectl version hits the NLB which hasn't
	// passed health checks yet, exhausting all retry attempts.
	env := v1alpha1.Environment{
		Spec: v1alpha1.EnvironmentSpec{
			Kubernetes: v1alpha1.Kubernetes{
				KubernetesVersion: "v1.33.0",
			},
			ContainerRuntime: v1alpha1.ContainerRuntime{
				Name: "containerd",
			},
		},
	}

	cfg := &KubeadmInitConfig{
		Environment:          &env,
		ControlPlaneEndpoint: "my-nlb-1234567890.us-west-2.elb.amazonaws.com",
		IsHA:                 true,
	}

	var buf bytes.Buffer
	err := cfg.Execute(&buf)
	require.NoError(t, err)

	out := buf.String()

	// The template must contain a local IP verification step
	localVerifyMarker := `--server="https://${NODE_PRIVATE_IP}:6443" version`
	nlbSwitchMarker := "Updating cluster config to use NLB endpoint"

	assert.Contains(t, out, localVerifyMarker,
		"HA init template must verify API server against local private IP")
	assert.Contains(t, out, nlbSwitchMarker,
		"HA init template must update cluster config to use NLB endpoint")

	// Critical ordering: local verification MUST happen BEFORE the NLB switch
	localVerifyPos := strings.Index(out, localVerifyMarker)
	nlbSwitchPos := strings.Index(out, nlbSwitchMarker)
	calicoInstallMarker := "Installing Calico"
	calicoInstallPos := strings.Index(out, calicoInstallMarker)

	assert.Greater(t, nlbSwitchPos, localVerifyPos,
		"Local IP verification (pos %d) must happen BEFORE NLB endpoint switch (pos %d)",
		localVerifyPos, nlbSwitchPos)

	// Calico must be installed BEFORE the NLB switch — NLB health checks
	// require a working CNI to pass.
	assert.Greater(t, calicoInstallPos, 0,
		"Template must contain Calico installation")
	assert.Greater(t, nlbSwitchPos, calicoInstallPos,
		"Calico installation (pos %d) must happen BEFORE NLB endpoint switch (pos %d)",
		calicoInstallPos, nlbSwitchPos)
}
