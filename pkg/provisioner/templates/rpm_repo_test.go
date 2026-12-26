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
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
)

// ctkExperimentalRepoFile is the published Toolkit repository file at
// https://nvidia.github.io/libnvidia-container/experimental/rpm/nvidia-container-toolkit.repo
const ctkExperimentalRepoFile = `[nvidia-container-toolkit-experimental]
name=nvidia-container-toolkit-experimental
baseurl=https://nvidia.github.io/libnvidia-container/experimental/rpm/$basearch
repo_gpgcheck=1
gpgcheck=0
enabled=1
gpgkey=https://nvidia.github.io/libnvidia-container/gpgkey

[libnvidia-container-experimental]
name=libnvidia-container-experimental
baseurl=https://nvidia.github.io/libnvidia-container/experimental/rpm/$basearch
repo_gpgcheck=1
gpgcheck=0
enabled=1
gpgkey=https://nvidia.github.io/libnvidia-container/gpgkey
`

// writtenByEarlierVersions is the repository file earlier holodeck versions
// left on the host: the published file after
// sed -i 's/^repo_gpgcheck=1/repo_gpgcheck=0/'.
func writtenByEarlierVersions(published string) string {
	return strings.ReplaceAll(published, "\nrepo_gpgcheck=1\n", "\nrepo_gpgcheck=0\n")
}

// withoutDiffutils returns a PATH entry with every command of the test PATH
// except the diffutils ones. Minimal RPM images, Rocky Linux 9 among them,
// do not install diffutils, so the RPM repository helpers must not need cmp
// or diff.
func withoutDiffutils(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	missing := map[string]bool{"cmp": true, "diff": true, "diff3": true, "sdiff": true}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			link := filepath.Join(bin, e.Name())
			if missing[e.Name()] || e.IsDir() {
				continue
			}
			if _, err := os.Lstat(link); err == nil { //nolint:gosec // G703: link is in t.TempDir
				continue
			}
			require.NoError(t, os.Symlink(filepath.Join(dir, e.Name()), link))
		}
	}
	_, err := exec.LookPath(filepath.Join(bin, "cmp"))
	require.Error(t, err, "cmp must not be reachable")
	return "PATH=" + bin
}

// The provisioning script has no terminal on stdin, so a refresh that has to
// import a repository key must answer the prompt itself.
func TestPkgUpdate_RPMRefreshAcceptsRepositoryKey(t *testing.T) {
	fn := extractShellFunc(t, CommonFunctions, "pkg_update")
	for _, tc := range []struct {
		mgr  string
		want string
	}{
		{mgr: "dnf", want: "dnf -y makecache --refresh\n"},
		{mgr: "yum", want: "yum -y makecache\n"},
	} {
		t.Run(tc.mgr, func(t *testing.T) {
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			res := runShell(t, dir, []string{"CALLS=" + calls}, fn+`
sudo() { printf '%s\n' "$*" >> "$CALLS"; }
HOLODECK_PKG_MGR=`+tc.mgr+`
pkg_update
`)
			require.Equal(t, 0, res.Code, res.Output)
			got, err := os.ReadFile(calls) //nolint:gosec // G304: calls is in t.TempDir
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(got))
		})
	}
}

func TestHolodeckInstallRPMRepo(t *testing.T) {
	fn := extractShellFunc(t, CommonFunctions, "holodeck_install_rpm_repo")
	operatorCopy := writtenByEarlierVersions(ctkRepoFile) + "proxy=http://proxy.invalid:3128\n"

	tests := []struct {
		name       string
		published  string
		setup      func(t *testing.T, file string)
		wantBody   string
		wantLink   bool
		wantOutput string
	}{
		{
			name:      "absent file is installed",
			published: ctkRepoFile,
			setup:     func(*testing.T, string) {},
			wantBody:  ctkRepoFile,
		},
		{
			name:      "stable copy written by earlier versions is replaced",
			published: ctkRepoFile,
			setup: func(t *testing.T, file string) {
				require.NoError(t, os.WriteFile(file, []byte(writtenByEarlierVersions(ctkRepoFile)), 0o600))
			},
			wantBody:   ctkRepoFile,
			wantOutput: "[INFO] [test] Replaced FILE, written by an earlier holodeck version with repo_gpgcheck=0\n",
		},
		{
			name:      "experimental copy written by earlier versions is replaced",
			published: ctkExperimentalRepoFile,
			setup: func(t *testing.T, file string) {
				require.NoError(t, os.WriteFile(file, []byte(writtenByEarlierVersions(ctkExperimentalRepoFile)), 0o600))
			},
			wantBody:   ctkExperimentalRepoFile,
			wantOutput: "[INFO] [test] Replaced FILE, written by an earlier holodeck version with repo_gpgcheck=0\n",
		},
		{
			name:      "copy with other content is kept",
			published: ctkRepoFile,
			setup: func(t *testing.T, file string) {
				require.NoError(t, os.WriteFile(file, []byte(operatorCopy), 0o600))
			},
			wantBody:   operatorCopy,
			wantOutput: "[WARN] [test] Keeping FILE: it differs from the file earlier holodeck versions wrote\n",
		},
		{
			name:      "copy of another channel is kept",
			published: ctkExperimentalRepoFile,
			setup: func(t *testing.T, file string) {
				require.NoError(t, os.WriteFile(file, []byte(writtenByEarlierVersions(ctkRepoFile)), 0o600))
			},
			wantBody:   writtenByEarlierVersions(ctkRepoFile),
			wantOutput: "[WARN] [test] Keeping FILE: it differs from the file earlier holodeck versions wrote\n",
		},
		{
			name:      "symbolic link is kept",
			published: ctkRepoFile,
			setup: func(t *testing.T, file string) {
				target := filepath.Join(filepath.Dir(file), "operator.repo")
				require.NoError(t, os.WriteFile(target, []byte(writtenByEarlierVersions(ctkRepoFile)), 0o600))
				require.NoError(t, os.Symlink(target, file))
			},
			wantBody:   writtenByEarlierVersions(ctkRepoFile),
			wantLink:   true,
			wantOutput: "[WARN] [test] Keeping FILE: it differs from the file earlier holodeck versions wrote\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			staged := filepath.Join(dir, "staged.repo")
			require.NoError(t, os.WriteFile(staged, []byte(tc.published), 0o600))
			file := filepath.Join(dir, "nvidia-container-toolkit.repo")
			tc.setup(t, file)

			res := runShell(t, dir, []string{withoutDiffutils(t)}, fn+"COMPONENT=test\nholodeck_install_rpm_repo '"+staged+"' '"+file+"'\n")
			require.Equal(t, 0, res.Code, res.Output)
			assert.Equal(t, strings.ReplaceAll(tc.wantOutput, "FILE", file), res.Output)

			info, err := os.Lstat(file)
			require.NoError(t, err)
			assert.Equal(t, tc.wantLink, info.Mode()&os.ModeSymlink != 0)
			got, err := os.ReadFile(file) //nolint:gosec // G304: file is in t.TempDir
			require.NoError(t, err)
			assert.Equal(t, tc.wantBody, string(got))
		})
	}
}

// rpmRepoStubs stand in for the network and the package manager: curl
// records its URL and serves $PUBLISHED, pkg_update records that it ran.
const rpmRepoStubs = `
holodeck_retry() { shift 2; "$@"; }
pkg_update() { printf 'pkg_update\n' >> "$CALLS"; }
curl() {
    local out="" url=""
    while [[ $# -gt 0 ]]; do
        case "$1" in
            -o|--proto|--proto-redir) [[ "$1" == -o ]] && out="$2"; shift 2 ;;
            -*) shift ;;
            *) url="$1"; shift ;;
        esac
    done
    printf 'curl %s\n' "$url" >> "$CALLS"
    cp "$PUBLISHED" "$out"
}
`

// ctkHostStubs stand in for a GPU host. nvidia-ctk prints $CTK_VERSION, so
// an empty CTK_VERSION is a host without a working Toolkit; installing the
// package sets it. Package installs and the installed mark are recorded.
const ctkHostStubs = `
lspci() { printf '00:1e.0 3D controller: NVIDIA Corporation GA102GL [A10G]\n'; }
nvidia-ctk() {
    if [[ "$1" == --version ]]; then
        printf '%s\n' "$CTK_VERSION"
    fi
}
nvidia-container-runtime() { :; }
systemctl() { :; }
install_packages_with_retry() {
    printf 'install %s\n' "$*" >> "$CALLS"
    CTK_VERSION="NVIDIA Container Toolkit CLI version 1.17.8"
}
holodeck_mark_installed() { printf 'mark_installed %s\n' "$1" >> "$CALLS"; }
`

// The package-mode Toolkit script must leave every enabled NVIDIA RPM
// repository with signed metadata, including on a host where an earlier
// holodeck version installed the Toolkit and the script ends early.
func TestContainerToolkitPackage_RPMRepoSetup(t *testing.T) {
	env := v1alpha1.Environment{Spec: v1alpha1.EnvironmentSpec{
		ContainerRuntime:       v1alpha1.ContainerRuntime{Install: true, Name: v1alpha1.ContainerRuntimeDocker},
		NVIDIAContainerToolkit: v1alpha1.NVIDIAContainerToolkit{Install: true, Source: v1alpha1.CTKSourcePackage},
	}}
	ctk, err := NewContainerToolkit(env)
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, ctk.Execute(&buf, env))
	var fns string
	for _, name := range []string{"holodeck_verify_toolkit", "holodeck_rpm_repo_requires_signed_metadata", "holodeck_install_rpm_repo"} {
		fns += extractShellFunc(t, CommonFunctions, name)
	}

	const (
		url       = "https://nvidia.github.io/libnvidia-container/stable/rpm/nvidia-container-toolkit.repo"
		installed = "NVIDIA Container Toolkit CLI version 1.17.8"
		gpu       = "[INFO] [nvidia-container-toolkit] Checking for NVIDIA GPU hardware...\n" +
			"[INFO] [nvidia-container-toolkit] NVIDIA GPU detected, proceeding with toolkit installation\n"
		alreadyInstalled = "[INFO] [nvidia-container-toolkit] Already installed: " + installed + "\n"
		newlyInstalled   = "[INFO] [nvidia-container-toolkit] Successfully installed from package: " + installed + "\n"
		replaced         = "[INFO] [nvidia-container-toolkit] Replaced REPO, written by an earlier holodeck version with repo_gpgcheck=0\n"
		kept             = "[WARN] [nvidia-container-toolkit] Keeping REPO: it differs from the file earlier holodeck versions wrote\n"
		unsignedRepo     = "[ERROR] [nvidia-container-toolkit] REPO enables repositories without signed metadata: nvidia-container-toolkit\n"
	)
	operatorSigned := ctkRepoFile + "proxy=http://proxy.invalid:3128\n"
	operatorUnsigned := writtenByEarlierVersions(ctkRepoFile) + "proxy=http://proxy.invalid:3128\n"
	installCalls := "install nvidia-container-toolkit\nmark_installed nvidia-container-toolkit\n"

	tests := []struct {
		name       string
		ctkVersion string
		published  string
		existing   string
		wantCode   int
		wantBody   string
		wantCalls  string
		wantOutput string
	}{
		{
			name:       "fresh host installs the published file",
			published:  ctkRepoFile,
			wantBody:   ctkRepoFile,
			wantCalls:  "curl " + url + "\npkg_update\n" + installCalls,
			wantOutput: gpu + newlyInstalled,
		},
		{
			name:       "copy written by earlier versions is replaced before the refresh",
			published:  ctkRepoFile,
			existing:   writtenByEarlierVersions(ctkRepoFile),
			wantBody:   ctkRepoFile,
			wantCalls:  "curl " + url + "\npkg_update\n" + installCalls,
			wantOutput: gpu + replaced + newlyInstalled,
		},
		{
			name:       "signed file of the operator is kept without a download",
			published:  ctkRepoFile,
			existing:   operatorSigned,
			wantBody:   operatorSigned,
			wantCalls:  "pkg_update\n" + installCalls,
			wantOutput: gpu + newlyInstalled,
		},
		{
			name:       "unsigned published file is not installed",
			published:  writtenByEarlierVersions(ctkRepoFile),
			wantCode:   5,
			wantCalls:  "curl " + url + "\n",
			wantOutput: gpu + "[ERROR] [nvidia-container-toolkit] STAGED enables repositories without signed metadata: nvidia-container-toolkit\n",
		},
		{
			name:       "unsigned file of the operator stops before the refresh",
			published:  ctkRepoFile,
			existing:   operatorUnsigned,
			wantCode:   5,
			wantBody:   operatorUnsigned,
			wantCalls:  "curl " + url + "\n",
			wantOutput: gpu + kept + unsignedRepo,
		},
		{
			name:       "installed Toolkit with the copy written by earlier versions gets the published file",
			ctkVersion: installed,
			published:  ctkRepoFile,
			existing:   writtenByEarlierVersions(ctkRepoFile),
			wantBody:   ctkRepoFile,
			wantCalls:  "curl " + url + "\nmark_installed nvidia-container-toolkit\n",
			wantOutput: gpu + replaced + alreadyInstalled,
		},
		{
			name:       "installed Toolkit with an unsigned file of the operator stops",
			ctkVersion: installed,
			published:  ctkRepoFile,
			existing:   operatorUnsigned,
			wantCode:   5,
			wantBody:   operatorUnsigned,
			wantCalls:  "curl " + url + "\n",
			wantOutput: gpu + kept + unsignedRepo,
		},
		{
			name:       "installed Toolkit with a signed file of the operator keeps it",
			ctkVersion: installed,
			published:  ctkRepoFile,
			existing:   operatorSigned,
			wantBody:   operatorSigned,
			wantCalls:  "mark_installed nvidia-container-toolkit\n",
			wantOutput: gpu + alreadyInstalled,
		},
		{
			name:       "installed Toolkit without a repository file gets none",
			ctkVersion: installed,
			published:  ctkRepoFile,
			wantCalls:  "mark_installed nvidia-container-toolkit\n",
			wantOutput: gpu + alreadyInstalled,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			root := filepath.Join(dir, "root")
			repos := filepath.Join(root, "etc", "yum.repos.d")
			require.NoError(t, os.MkdirAll(repos, 0o750))
			published := filepath.Join(dir, "published.repo")
			require.NoError(t, os.WriteFile(published, []byte(tc.published), 0o600))
			repo := filepath.Join(repos, "nvidia-container-toolkit.repo")
			if tc.existing != "" {
				require.NoError(t, os.WriteFile(repo, []byte(tc.existing), 0o600))
			}
			calls := filepath.Join(dir, "calls")

			// The whole rendered script runs, with every /etc path under root.
			script := fns + rpmRepoStubs + ctkHostStubs + "HOLODECK_OS_FAMILY=rhel\n" +
				strings.ReplaceAll(buf.String(), "/etc/", root+"/etc/")
			res := runShell(t, dir, []string{
				"CALLS=" + calls, "PUBLISHED=" + published, "TMPDIR=" + dir,
				"CTK_VERSION=" + tc.ctkVersion, withoutDiffutils(t),
			}, script)
			assert.Equal(t, tc.wantCode, res.Code, res.Output)
			// The staged file has a mktemp name.
			want := regexp.QuoteMeta(strings.ReplaceAll(tc.wantOutput, "REPO", repo))
			want = strings.ReplaceAll(want, "STAGED", regexp.QuoteMeta(dir)+`/tmp\.[A-Za-z0-9]+`)
			assert.Regexp(t, "^"+want+"$", res.Output)

			got, err := os.ReadFile(repo) //nolint:gosec // G304: repo is in t.TempDir
			if tc.wantBody == "" {
				assert.True(t, os.IsNotExist(err), "repository file must not be installed: %v", err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.wantBody, string(got))
			}
			gotCalls, err := os.ReadFile(calls) //nolint:gosec // G304: calls is in t.TempDir
			require.NoError(t, err)
			assert.Equal(t, tc.wantCalls, string(gotCalls))
		})
	}
}
