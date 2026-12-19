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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
)

// aptOverrideByEarlierVersions is the exact file content earlier holodeck
// versions wrote with: echo "APT::Get::AllowUnauthenticated 1;" | tee FILE
const aptOverrideByEarlierVersions = "APT::Get::AllowUnauthenticated 1;\n"

func TestCommonFunctions_DoesNotEnableUnauthenticatedAPT(t *testing.T) {
	assert.NotContains(t, CommonFunctions, "tee /etc/apt/apt.conf.d/99allow-unauthenticated")

	// The migration runs unconditionally at the top level of the script, after
	// the logging helpers it uses are defined.
	call := "\n}\n\nholodeck_remove_apt_unauthenticated_override /etc/apt/apt.conf.d/99allow-unauthenticated\n\n"
	require.Contains(t, CommonFunctions, call)
	assert.Less(t, strings.Index(CommonFunctions, "holodeck_log() {"), strings.Index(CommonFunctions, call))
}

func TestHolodeckRemoveAPTUnauthenticatedOverride(t *testing.T) {
	fn := extractShellFunc(t, CommonFunctions, "holodeck_remove_apt_unauthenticated_override")
	operatorContent := aptOverrideByEarlierVersions + "Acquire::http::Proxy \"http://proxy.invalid:3128\";\n"

	tests := []struct {
		name       string
		setup      func(t *testing.T, file string)
		wantExists bool
		wantBody   string
		wantOutput string
	}{
		{
			name: "file written by earlier versions is removed",
			setup: func(t *testing.T, file string) {
				require.NoError(t, os.WriteFile(file, []byte(aptOverrideByEarlierVersions), 0o600))
			},
			wantExists: false,
			wantOutput: "Removed " + "FILE",
		},
		{
			name: "file with other content is kept",
			setup: func(t *testing.T, file string) {
				require.NoError(t, os.WriteFile(file, []byte(operatorContent), 0o600))
			},
			wantExists: true,
			wantBody:   operatorContent,
			wantOutput: "[WARN] [apt] Keeping FILE",
		},
		{
			name: "symbolic link is kept",
			setup: func(t *testing.T, file string) {
				target := filepath.Join(filepath.Dir(file), "operator.conf")
				require.NoError(t, os.WriteFile(target, []byte(aptOverrideByEarlierVersions), 0o600))
				require.NoError(t, os.Symlink(target, file))
			},
			wantExists: true,
			wantBody:   aptOverrideByEarlierVersions,
			wantOutput: "[WARN] [apt] Keeping FILE",
		},
		{
			name:       "absent file is left absent",
			setup:      func(*testing.T, string) {},
			wantExists: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, "99allow-unauthenticated")
			tc.setup(t, file)

			res := runShell(t, dir, nil, fn+"holodeck_remove_apt_unauthenticated_override '"+file+"'\n")
			require.Equal(t, 0, res.Code, res.Output)
			if tc.wantOutput != "" {
				assert.Contains(t, res.Output, strings.ReplaceAll(tc.wantOutput, "FILE", file))
			} else {
				assert.Empty(t, res.Output)
			}

			_, err := os.Lstat(file)
			if !tc.wantExists {
				assert.True(t, os.IsNotExist(err), "file must be gone: %v", err)
				return
			}
			require.NoError(t, err)
			got, err := os.ReadFile(file) //nolint:gosec // G304: file is in t.TempDir
			require.NoError(t, err)
			assert.Equal(t, tc.wantBody, string(got))
		})
	}
}

func TestPkgFunctions_APTCallsRequireAuthentication(t *testing.T) {
	var fns string
	for _, name := range []string{"pkg_update", "pkg_install", "pkg_install_version"} {
		fns += extractShellFunc(t, CommonFunctions, name)
	}
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")

	res := runShell(t, dir, []string{"CALLS=" + calls}, fns+`
sudo() { printf '%s\n' "$*" >> "$CALLS"; }
HOLODECK_PKG_MGR=apt
pkg_update
pkg_install pkg-a pkg-b
pkg_install_version pkg-c 1.0-1
`)
	require.Equal(t, 0, res.Code, res.Output)

	got, err := os.ReadFile(calls) //nolint:gosec // G304: calls is in t.TempDir
	require.NoError(t, err)
	assert.Equal(t, []string{
		"apt-get -o Acquire::Retries=3 -o APT::Update::Error-Mode=any update",
		"DEBIAN_FRONTEND=noninteractive apt-get -o APT::Get::AllowUnauthenticated=false install -y --no-install-recommends pkg-a pkg-b",
		"DEBIAN_FRONTEND=noninteractive apt-get -o APT::Get::AllowUnauthenticated=false install -y --no-install-recommends pkg-c=1.0-1",
	}, strings.Split(strings.TrimSpace(string(got)), "\n"))
}

func TestSourceBuildTemplates_RefreshThroughPkgUpdate(t *testing.T) {
	render := map[string]func(t *testing.T) string{
		"containerd git": func(t *testing.T) string {
			c := &Containerd{Source: "git", GitRepo: "https://github.com/containerd/containerd.git", GitRef: "v2.2.0", GitCommit: "1c4457e0"}
			var buf bytes.Buffer
			require.NoError(t, c.Execute(&buf, v1alpha1.Environment{}))
			return buf.String()
		},
		"containerd latest": func(t *testing.T) string {
			c := &Containerd{Source: "latest", GitRepo: "https://github.com/containerd/containerd.git", TrackBranch: "main"}
			var buf bytes.Buffer
			require.NoError(t, c.Execute(&buf, v1alpha1.Environment{}))
			return buf.String()
		},
		"docker git": func(t *testing.T) string {
			d := &Docker{Source: "git", GitRepo: "https://github.com/moby/moby.git", GitRef: "v24.0.0", GitCommit: "abc12345"}
			var buf bytes.Buffer
			require.NoError(t, d.Execute(&buf, v1alpha1.Environment{}))
			return buf.String()
		},
	}
	for name, fn := range render {
		t.Run(name, func(t *testing.T) {
			out := fn(t)
			assert.NotContains(t, out, "sudo apt-get update")
			assert.Contains(t, out, `holodeck_retry 3 "$COMPONENT" pkg_update`)
		})
	}
}

func TestKernelTemplate_APTInstallRequiresAuthentication(t *testing.T) {
	env := v1alpha1.Environment{Spec: v1alpha1.EnvironmentSpec{Kernel: v1alpha1.Kernel{Version: "6.8.0-1021-aws"}}}
	buf, err := NewKernelTemplate(env)
	require.NoError(t, err)
	assert.Contains(t, buf.String(),
		`holodeck_retry 3 "$COMPONENT" sudo apt-get install --allow-downgrades -o APT::Get::AllowUnauthenticated=false -y \`)
}

func TestContainerToolkitPackage_KeepsRPMMetadataSignatureCheck(t *testing.T) {
	env := v1alpha1.Environment{Spec: v1alpha1.EnvironmentSpec{
		NVIDIAContainerToolkit: v1alpha1.NVIDIAContainerToolkit{Install: true, Source: v1alpha1.CTKSourcePackage},
	}}
	ctk, err := NewContainerToolkit(env)
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, ctk.Execute(&buf, env))
	out := buf.String()

	assert.NotContains(t, out, "repo_gpgcheck=0")
	// The downloaded file is checked before it is installed, and the
	// installed file is checked before DNF refreshes.
	checkStaged := `holodeck_rpm_repo_requires_signed_metadata "${CTK_REPO_STAGED}"`
	install := `sudo install -m 0644 "${CTK_REPO_STAGED}" "${CTK_REPO_FILE}"`
	checkInstalled := `holodeck_rpm_repo_requires_signed_metadata "${CTK_REPO_FILE}"`
	require.Contains(t, out, checkStaged)
	require.Contains(t, out, install)
	require.Contains(t, out, checkInstalled)
	assert.Less(t, strings.Index(out, checkStaged), strings.Index(out, install))
	assert.Less(t, strings.Index(out, install), strings.Index(out, checkInstalled))
}

// ctkRepoFile is the published Toolkit repository file at
// https://nvidia.github.io/libnvidia-container/stable/rpm/nvidia-container-toolkit.repo
const ctkRepoFile = `[nvidia-container-toolkit]
name=nvidia-container-toolkit
baseurl=https://nvidia.github.io/libnvidia-container/stable/rpm/$basearch
repo_gpgcheck=1
gpgcheck=0
enabled=1
gpgkey=https://nvidia.github.io/libnvidia-container/gpgkey

[nvidia-container-toolkit-experimental]
name=nvidia-container-toolkit-experimental
baseurl=https://nvidia.github.io/libnvidia-container/experimental/rpm/$basearch
repo_gpgcheck=1
gpgcheck=0
enabled=0
gpgkey=https://nvidia.github.io/libnvidia-container/gpgkey
`

func TestHolodeckRPMRepoRequiresSignedMetadata(t *testing.T) {
	fn := extractShellFunc(t, CommonFunctions, "holodeck_rpm_repo_requires_signed_metadata")

	tests := []struct {
		name       string
		content    string
		wantCode   int
		wantOutput string
	}{
		{name: "published toolkit file", content: ctkRepoFile},
		{
			name:       "file earlier versions wrote",
			content:    strings.ReplaceAll(ctkRepoFile, "repo_gpgcheck=1", "repo_gpgcheck=0"),
			wantCode:   5,
			wantOutput: "without signed metadata: nvidia-container-toolkit\n",
		},
		{
			name:       "experimental section enabled with metadata checks off",
			content:    strings.Replace(ctkRepoFile, "repo_gpgcheck=1\ngpgcheck=0\nenabled=0", "repo_gpgcheck=0\ngpgcheck=0\nenabled=1", 1),
			wantCode:   5,
			wantOutput: "without signed metadata: nvidia-container-toolkit-experimental\n",
		},
		{
			name:       "enabled section without the setting",
			content:    "[extra]\nbaseurl=https://example.invalid/rpm\ngpgcheck=1\n",
			wantCode:   5,
			wantOutput: "without signed metadata: extra\n",
		},
		{
			name:     "only the disabled section turns checks off",
			content:  strings.Replace(ctkRepoFile, "repo_gpgcheck=1\ngpgcheck=0\nenabled=0", "repo_gpgcheck=0\ngpgcheck=0\nenabled=0", 1),
			wantCode: 0,
		},
		{
			name:     "boolean spellings and spacing",
			content:  "[a]\nenabled = True\nrepo_gpgcheck = yes\n[b]\nenabled=false\n[c]\nrepo_gpgcheck=On\n",
			wantCode: 0,
		},
		{
			name:       "enabled section switched on with metadata checks off",
			content:    "[a]\nenabled=1\nrepo_gpgcheck=1\n[b]\nenabled=yes\nrepo_gpgcheck=False\n",
			wantCode:   5,
			wantOutput: "without signed metadata: b\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, "test.repo")
			require.NoError(t, os.WriteFile(file, []byte(tc.content), 0o600))

			res := runShell(t, dir, nil, fn+"COMPONENT=test\nholodeck_rpm_repo_requires_signed_metadata '"+file+"'\n")
			assert.Equal(t, tc.wantCode, res.Code, res.Output)
			if tc.wantOutput != "" {
				assert.Contains(t, res.Output, tc.wantOutput)
			}
		})
	}
}
