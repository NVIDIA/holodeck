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
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
)

const (
	testCTKImageDigest = "sha256:221214735ff4e28551b1f7041af66d0b699d9fc9bf5ef7cef7479b14256229ee"
	testCTKImage       = "ghcr.io/nvidia/container-toolkit@" + testCTKImageDigest
	testCTKCommit      = "13bccdda73173237d5cd72a99f4fab5063401663"
	// testCTKCommitSamePrefix shares its first eight digits with
	// testCTKCommit.
	testCTKCommitSamePrefix = "13bccdda0000000000000000000000000000beef"
)

// testCTKImagePackages lists the package files of the 1.17.5 packaging
// image (commit 13bccdda) under artifacts/packages, for the architectures
// the tests use.
var testCTKImagePackages = []string{
	"centos7/aarch64/libnvidia-container1-1.17.5-1.aarch64.rpm",
	"centos7/aarch64/libnvidia-container1-debuginfo-1.17.5-1.aarch64.rpm",
	"centos7/aarch64/libnvidia-container-devel-1.17.5-1.aarch64.rpm",
	"centos7/aarch64/libnvidia-container-tools-1.17.5-1.aarch64.rpm",
	"centos7/aarch64/nvidia-container-toolkit-1.17.5-1.aarch64.rpm",
	"centos7/aarch64/nvidia-container-toolkit-base-1.17.5-1.aarch64.rpm",
	"centos7/x86_64/libnvidia-container1-1.17.5-1.x86_64.rpm",
	"centos7/x86_64/libnvidia-container1-debuginfo-1.17.5-1.x86_64.rpm",
	"centos7/x86_64/libnvidia-container-devel-1.17.5-1.x86_64.rpm",
	"centos7/x86_64/libnvidia-container-libseccomp2-1.17.5-1.x86_64.rpm",
	"centos7/x86_64/libnvidia-container-static-1.17.5-1.x86_64.rpm",
	"centos7/x86_64/libnvidia-container-tools-1.17.5-1.x86_64.rpm",
	"centos7/x86_64/nvidia-container-toolkit-1.17.5-1.x86_64.rpm",
	"centos7/x86_64/nvidia-container-toolkit-base-1.17.5-1.x86_64.rpm",
	"centos7/x86_64/nvidia-container-toolkit-operator-extensions-1.17.5-1.x86_64.rpm",
	"ubuntu18.04/amd64/libnvidia-container1_1.17.5-1_amd64.deb",
	"ubuntu18.04/amd64/libnvidia-container1-dbg_1.17.5-1_amd64.deb",
	"ubuntu18.04/amd64/libnvidia-container-dev_1.17.5-1_amd64.deb",
	"ubuntu18.04/amd64/libnvidia-container-tools_1.17.5-1_amd64.deb",
	"ubuntu18.04/amd64/nvidia-container-toolkit_1.17.5-1_amd64.deb",
	"ubuntu18.04/amd64/nvidia-container-toolkit-base_1.17.5-1_amd64.deb",
	"ubuntu18.04/amd64/nvidia-container-toolkit-operator-extensions_1.17.5-1_amd64.deb",
	"ubuntu18.04/arm64/libnvidia-container1_1.17.5-1_arm64.deb",
	"ubuntu18.04/arm64/libnvidia-container-tools_1.17.5-1_arm64.deb",
	"ubuntu18.04/arm64/nvidia-container-toolkit_1.17.5-1_arm64.deb",
	"ubuntu18.04/arm64/nvidia-container-toolkit-base_1.17.5-1_arm64.deb",
}

func ctkGitEnv(imageDigest string) v1alpha1.Environment {
	return v1alpha1.Environment{
		Spec: v1alpha1.EnvironmentSpec{
			NVIDIAContainerToolkit: v1alpha1.NVIDIAContainerToolkit{
				Install: true,
				Source:  v1alpha1.CTKSourceGit,
				Git: &v1alpha1.CTKGitSpec{
					Ref:         "v1.17.5",
					ImageDigest: imageDigest,
				},
			},
		},
	}
}

// renderContainerToolkit renders env with the commit set the way the
// provisioner sets a resolved ref: the first eight digits as the short SHA
// and fullSHA as the full SHA.
func renderContainerToolkit(t *testing.T, env v1alpha1.Environment, fullSHA string) string {
	t.Helper()
	ctk, err := NewContainerToolkit(env)
	require.NoError(t, err)
	ctk.SetResolvedCommit(fullSHA[:min(8, len(fullSHA))])
	ctk.GitCommitSHA = fullSHA
	var buf bytes.Buffer
	require.NoError(t, ctk.Execute(&buf, env))
	return buf.String()
}

func TestNewContainerToolkit_ImageDigest(t *testing.T) {
	tests := []struct {
		name        string
		imageDigest string
		wantErr     string
	}{
		{name: "digest is kept", imageDigest: testCTKImageDigest},
		{name: "no digest", imageDigest: ""},
		{
			name:        "tag",
			imageDigest: "13bccdda-packaging",
			wantErr:     `nvidia container toolkit: CTK git imageDigest "13bccdda-packaging" is not sha256:<64 lowercase hex digits>`,
		},
		{
			name:        "shell syntax",
			imageDigest: `sha256:"; touch /tmp/x; "`,
			wantErr:     `nvidia container toolkit: CTK git imageDigest "sha256:\"; touch /tmp/x; \"" is not sha256:<64 lowercase hex digits>`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctk, err := NewContainerToolkit(ctkGitEnv(tt.imageDigest))
			if tt.wantErr != "" {
				assert.EqualError(t, err, tt.wantErr)
				assert.Nil(t, ctk)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.imageDigest, ctk.ImageDigest)
		})
	}
}

func TestContainerToolkitTemplates_PullImagesOnlyByDigest(t *testing.T) {
	git := renderContainerToolkit(t, ctkGitEnv(testCTKImageDigest), testCTKCommit)
	assert.Contains(t, git, `IMAGE_DIGEST="`+testCTKImageDigest+`"`)
	assert.Contains(t, git, "\nGIT_COMMIT=\"13bccdda\"\nGIT_COMMIT_SHA=\""+testCTKCommit+"\"\n")
	assert.Contains(t, git,
		`if holodeck_ctk_image_packages "${IMAGE_DIGEST}" "${GIT_COMMIT_SHA}" "${WORK_DIR}" "${CTK_PACKAGE_FORMAT}" "${CTK_PACKAGE_ARCH}"; then`,
		"git template must take packages only from the digest-pinned image")
	assert.NotContains(t, git, "container-toolkit:${", "git template must not pull an image by tag")
	assert.NotContains(t, git, "PKG_PATTERN", "git template must not install every file in the image")
	assert.Contains(t, git, `sudo dpkg -i "${CTK_PACKAGES[@]}"`)
	assert.Contains(t, git, `sudo rpm -Uvh "${CTK_PACKAGES[@]}"`)

	noDigest := renderContainerToolkit(t, ctkGitEnv(""), testCTKCommit)
	assert.Contains(t, noDigest, `IMAGE_DIGEST=""`)

	latestEnv := v1alpha1.Environment{
		Spec: v1alpha1.EnvironmentSpec{
			NVIDIAContainerToolkit: v1alpha1.NVIDIAContainerToolkit{
				Install: true,
				Source:  v1alpha1.CTKSourceLatest,
			},
		},
	}
	latest := renderContainerToolkit(t, latestEnv, "")
	for _, s := range []string{"ghcr.io", "docker pull", "podman pull", "docker create", "podman create"} {
		assert.NotContains(t, latest, s, "latest template must build from source")
	}
	assert.Contains(t, latest, `git clone --depth 1 --branch "${TRACK_BRANCH}" "${GIT_REPO}" "${WORK_DIR}/src"`)
}

// writeCTKImageFixture writes the /artifacts tree of a packaging image to
// dir/artifacts: the given package files and, when commit is not empty, a
// manifest.txt naming that commit.
func writeCTKImageFixture(t *testing.T, dir, commit string, packages []string) {
	t.Helper()
	for _, p := range packages {
		path := filepath.Join(dir, "artifacts", "packages", p)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, []byte(p+"\n"), 0o600))
	}
	if commit != "" {
		manifest := "#IMAGE_EPOCH=1741356063\n#GIT_COMMIT=" + commit + "\n#GIT_COMMIT_SHORT=" + commit[:7] + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "artifacts", "manifest.txt"), []byte(manifest), 0o600))
	}
}

const ctkImageHarness = `
COMPONENT=nvidia-container-toolkit
docker() {
    printf 'docker %s\n' "$*" >> "$CALLS"
    case "$1" in
        pull) return "$PULL_RC" ;;
        create) echo carrier1 ;;
        cp) cp -R "$FIXTURE/artifacts" "$3" ;;
        rm) ;;
    esac
}
podman() { printf 'podman %s\n' "$*" >> "$CALLS"; return 1; }
`

const ctkImageCall = `
if holodeck_ctk_image_packages "$DIGEST" "$COMMIT" "$WORK" "$FORMAT" "$ARCH"; then
    for p in "${CTK_PACKAGES[@]}"; do printf 'pkg %s\n' "${p#"$WORK"/}"; done
else
    echo "build from source"
fi
`

func TestHolodeckCTKImagePackages(t *testing.T) {
	script := renderContainerToolkit(t, ctkGitEnv(testCTKImageDigest), testCTKCommit)
	fn := extractShellFunc(t, script, "holodeck_ctk_image_packages")

	const debDir = "artifacts/packages/ubuntu18.04/amd64/"
	const rpmDir = "artifacts/packages/centos7/x86_64/"
	pulled := func(work string) []string {
		return []string{
			"docker pull " + testCTKImage,
			"docker create " + testCTKImage,
			"docker cp carrier1:/artifacts " + work + "/",
			"docker rm carrier1",
		}
	}
	withExtra := func(extra ...string) []string {
		return append(append([]string{}, testCTKImagePackages...), extra...)
	}
	without := func(drop string) []string {
		var out []string
		for _, p := range testCTKImagePackages {
			if p != drop {
				out = append(out, p)
			}
		}
		return out
	}

	tests := []struct {
		name         string
		digest       string
		commit       string
		format       string
		arch         string
		manifest     string
		packages     []string
		pullRC       string
		wantCode     int
		wantPackages []string
		wantMessage  string
		wantCalls    func(work string) []string
	}{
		{
			name:        "no digest never contacts a registry",
			digest:      "",
			commit:      testCTKCommit,
			format:      "deb",
			arch:        "amd64",
			manifest:    testCTKCommit,
			packages:    testCTKImagePackages,
			wantMessage: "[INFO] [nvidia-container-toolkit] No git.imageDigest set; building from source\nbuild from source\n",
			wantCalls:   func(string) []string { return nil },
		},
		{
			name:     "deb packages for the host architecture only",
			digest:   testCTKImageDigest,
			commit:   testCTKCommit,
			format:   "deb",
			arch:     "amd64",
			manifest: testCTKCommit,
			packages: testCTKImagePackages,
			wantPackages: []string{
				debDir + "libnvidia-container-tools_1.17.5-1_amd64.deb",
				debDir + "libnvidia-container1_1.17.5-1_amd64.deb",
				debDir + "nvidia-container-toolkit-base_1.17.5-1_amd64.deb",
				debDir + "nvidia-container-toolkit_1.17.5-1_amd64.deb",
			},
			wantCalls: pulled,
		},
		{
			name:     "rpm packages for the host architecture only",
			digest:   testCTKImageDigest,
			commit:   testCTKCommit,
			format:   "rpm",
			arch:     "x86_64",
			manifest: testCTKCommit,
			packages: testCTKImagePackages,
			wantPackages: []string{
				rpmDir + "libnvidia-container-tools-1.17.5-1.x86_64.rpm",
				rpmDir + "libnvidia-container1-1.17.5-1.x86_64.rpm",
				rpmDir + "nvidia-container-toolkit-1.17.5-1.x86_64.rpm",
				rpmDir + "nvidia-container-toolkit-base-1.17.5-1.x86_64.rpm",
			},
			wantCalls: pulled,
		},
		{
			name:        "image built from another commit",
			digest:      testCTKImageDigest,
			commit:      "6b7ed26f0123456789abcdef0123456789abcdef",
			format:      "deb",
			arch:        "amd64",
			manifest:    testCTKCommit,
			packages:    testCTKImagePackages,
			wantCode:    12,
			wantMessage: "[ERROR] [nvidia-container-toolkit] " + testCTKImage + " was built from commit '" + testCTKCommit + "', expected 6b7ed26f0123456789abcdef0123456789abcdef\n",
			wantCalls:   pulled,
		},
		{
			name:        "image from another commit with the same short SHA",
			digest:      testCTKImageDigest,
			commit:      testCTKCommit,
			format:      "deb",
			arch:        "amd64",
			manifest:    testCTKCommitSamePrefix,
			packages:    testCTKImagePackages,
			wantCode:    12,
			wantMessage: "[ERROR] [nvidia-container-toolkit] " + testCTKImage + " was built from commit '" + testCTKCommitSamePrefix + "', expected " + testCTKCommit + "\n",
			wantCalls:   pulled,
		},
		{
			name:        "image manifest names only the short SHA",
			digest:      testCTKImageDigest,
			commit:      testCTKCommit,
			format:      "deb",
			arch:        "amd64",
			manifest:    "13bccdda",
			packages:    testCTKImagePackages,
			wantCode:    12,
			wantMessage: "[ERROR] [nvidia-container-toolkit] " + testCTKImage + " was built from commit '13bccdda', expected " + testCTKCommit + "\n",
			wantCalls:   pulled,
		},
		{
			name:        "a short expected commit never matches",
			digest:      testCTKImageDigest,
			commit:      "13bccdda",
			format:      "deb",
			arch:        "amd64",
			manifest:    testCTKCommit,
			packages:    testCTKImagePackages,
			wantCode:    12,
			wantMessage: "[ERROR] [nvidia-container-toolkit] " + testCTKImage + " was built from commit '" + testCTKCommit + "', expected 13bccdda\n",
			wantCalls:   pulled,
		},
		{
			name:        "image without a manifest",
			digest:      testCTKImageDigest,
			commit:      testCTKCommit,
			format:      "deb",
			arch:        "amd64",
			manifest:    "",
			packages:    testCTKImagePackages,
			wantCode:    12,
			wantMessage: "[ERROR] [nvidia-container-toolkit] " + testCTKImage + " was built from commit '', expected " + testCTKCommit + "\n",
			wantCalls:   pulled,
		},
		{
			name:        "no resolved commit to compare",
			digest:      testCTKImageDigest,
			commit:      "",
			format:      "deb",
			arch:        "amd64",
			manifest:    testCTKCommit,
			packages:    testCTKImagePackages,
			wantCode:    12,
			wantMessage: "[ERROR] [nvidia-container-toolkit] " + testCTKImage + " was built from commit '" + testCTKCommit + "', expected \n",
			wantCalls:   pulled,
		},
		{
			name:        "two versions of one package",
			digest:      testCTKImageDigest,
			commit:      testCTKCommit,
			format:      "deb",
			arch:        "amd64",
			manifest:    testCTKCommit,
			packages:    withExtra("ubuntu20.04/amd64/nvidia-container-toolkit_1.17.4-1_amd64.deb"),
			wantCode:    12,
			wantMessage: "[ERROR] [nvidia-container-toolkit] Expected one nvidia-container-toolkit_*_amd64.deb in " + testCTKImage + ", found 2\n",
			wantCalls:   pulled,
		},
		{
			name:        "package missing for the host architecture",
			digest:      testCTKImageDigest,
			commit:      testCTKCommit,
			format:      "rpm",
			arch:        "aarch64",
			manifest:    testCTKCommit,
			packages:    without("centos7/aarch64/libnvidia-container1-1.17.5-1.aarch64.rpm"),
			wantCode:    12,
			wantMessage: "[ERROR] [nvidia-container-toolkit] Expected one libnvidia-container1-[0-9]*.aarch64.rpm in " + testCTKImage + ", found 0\n",
			wantCalls:   pulled,
		},
		{
			name:        "pull fails",
			digest:      testCTKImageDigest,
			commit:      testCTKCommit,
			format:      "deb",
			arch:        "amd64",
			manifest:    testCTKCommit,
			packages:    testCTKImagePackages,
			pullRC:      "1",
			wantMessage: "[WARN] [nvidia-container-toolkit] Could not pull " + testCTKImage + "; building from source\nbuild from source\n",
			wantCalls: func(string) []string {
				return []string{"docker pull " + testCTKImage, "podman pull " + testCTKImage}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			fixture := filepath.Join(dir, "image")
			work := filepath.Join(dir, "work")
			require.NoError(t, os.MkdirAll(work, 0o750))
			writeCTKImageFixture(t, fixture, tt.manifest, tt.packages)
			calls := filepath.Join(dir, "calls")
			pullRC := tt.pullRC
			if pullRC == "" {
				pullRC = "0"
			}
			res := runShell(t, dir, []string{
				"CALLS=" + calls, "FIXTURE=" + fixture, "WORK=" + work, "PULL_RC=" + pullRC,
				"DIGEST=" + tt.digest, "COMMIT=" + tt.commit, "FORMAT=" + tt.format, "ARCH=" + tt.arch,
			}, ctkImageHarness+fn+ctkImageCall)

			assert.Equal(t, tt.wantCode, res.Code, res.Output)
			var pkgs []string
			for _, line := range strings.Split(res.Output, "\n") {
				if p, ok := strings.CutPrefix(line, "pkg "); ok {
					pkgs = append(pkgs, p)
				}
			}
			sort.Strings(pkgs)
			assert.Equal(t, tt.wantPackages, pkgs)
			if tt.wantMessage != "" {
				assert.True(t, strings.HasSuffix(res.Output, tt.wantMessage),
					"output %q does not end with %q", res.Output, tt.wantMessage)
			}

			recorded, err := os.ReadFile(calls) //nolint:gosec // path is inside t.TempDir
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			var gotCalls []string
			if len(recorded) > 0 {
				gotCalls = strings.Split(strings.TrimSuffix(string(recorded), "\n"), "\n")
			}
			assert.Equal(t, tt.wantCalls(work), gotCalls)
		})
	}
}

// ctkGitImageSection returns the commit and digest assignments and the
// image call of the rendered git template, with a body that lists the
// packages the call selected or reports a source build.
func ctkGitImageSection(t *testing.T, script string) string {
	t.Helper()
	var b strings.Builder
	call := ""
	for _, line := range strings.Split(script, "\n") {
		switch {
		case strings.HasPrefix(line, "GIT_COMMIT="), strings.HasPrefix(line, "GIT_COMMIT_SHA="),
			strings.HasPrefix(line, "IMAGE_DIGEST="):
			b.WriteString(line + "\n")
		case strings.HasPrefix(line, "if holodeck_ctk_image_packages "):
			call = line
		}
	}
	require.NotEmpty(t, call, "rendered git template has no holodeck_ctk_image_packages call")
	b.WriteString(extractShellFunc(t, script, "holodeck_ctk_image_packages"))
	b.WriteString(call + `
    for p in "${CTK_PACKAGES[@]}"; do printf 'pkg %s\n' "${p#"$WORK_DIR"/}"; done
else
    echo "build from source"
fi
`)
	return b.String()
}

// TestContainerToolkitGitTemplate_ImageMatchesFullCommit runs the rendered
// git template's image step against images whose manifest names the
// resolved commit or another commit with the same short SHA.
func TestContainerToolkitGitTemplate_ImageMatchesFullCommit(t *testing.T) {
	section := ctkGitImageSection(t, renderContainerToolkit(t, ctkGitEnv(testCTKImageDigest), testCTKCommit))

	tests := []struct {
		name         string
		manifest     string
		wantCode     int
		wantPackages []string
		wantMessage  string
	}{
		{
			name:     "image built from the resolved commit",
			manifest: testCTKCommit,
			wantPackages: []string{
				"artifacts/packages/ubuntu18.04/amd64/libnvidia-container-tools_1.17.5-1_amd64.deb",
				"artifacts/packages/ubuntu18.04/amd64/libnvidia-container1_1.17.5-1_amd64.deb",
				"artifacts/packages/ubuntu18.04/amd64/nvidia-container-toolkit-base_1.17.5-1_amd64.deb",
				"artifacts/packages/ubuntu18.04/amd64/nvidia-container-toolkit_1.17.5-1_amd64.deb",
			},
		},
		{
			name:        "image built from another commit with the same short SHA",
			manifest:    testCTKCommitSamePrefix,
			wantCode:    12,
			wantMessage: "[ERROR] [nvidia-container-toolkit] " + testCTKImage + " was built from commit '" + testCTKCommitSamePrefix + "', expected " + testCTKCommit + "\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			fixture := filepath.Join(dir, "image")
			work := filepath.Join(dir, "work")
			require.NoError(t, os.MkdirAll(work, 0o750))
			writeCTKImageFixture(t, fixture, tt.manifest, testCTKImagePackages)
			res := runShell(t, dir, []string{
				"CALLS=" + filepath.Join(dir, "calls"), "FIXTURE=" + fixture, "PULL_RC=0",
				"WORK_DIR=" + work, "CTK_PACKAGE_FORMAT=deb", "CTK_PACKAGE_ARCH=amd64",
			}, ctkImageHarness+section)

			assert.Equal(t, tt.wantCode, res.Code, res.Output)
			var pkgs []string
			for _, line := range strings.Split(res.Output, "\n") {
				if p, ok := strings.CutPrefix(line, "pkg "); ok {
					pkgs = append(pkgs, p)
				}
			}
			sort.Strings(pkgs)
			assert.Equal(t, tt.wantPackages, pkgs)
			if tt.wantMessage != "" {
				assert.True(t, strings.HasSuffix(res.Output, tt.wantMessage),
					"output %q does not end with %q", res.Output, tt.wantMessage)
			}
		})
	}
}

// TestContainerToolkitExecute_ChecksResolvedFullCommit checks that the git
// template is rendered only with a full lowercase SHA for the image check.
func TestContainerToolkitExecute_ChecksResolvedFullCommit(t *testing.T) {
	tests := []struct {
		name        string
		imageDigest string
		fullSHA     string
		wantErr     string
	}{
		{name: "digest and full SHA", imageDigest: testCTKImageDigest, fullSHA: testCTKCommit},
		{name: "no digest and no full SHA", imageDigest: "", fullSHA: ""},
		{name: "no digest and full SHA", imageDigest: "", fullSHA: testCTKCommit},
		{
			name:        "digest without full SHA",
			imageDigest: testCTKImageDigest,
			fullSHA:     "",
			wantErr:     `nvidia container toolkit: resolved commit "" is not a 40-digit lowercase hex SHA`,
		},
		{
			name:        "digest with short SHA",
			imageDigest: testCTKImageDigest,
			fullSHA:     "13bccdda",
			wantErr:     `nvidia container toolkit: resolved commit "13bccdda" is not a 40-digit lowercase hex SHA`,
		},
		{
			name:        "digest with upper-case SHA",
			imageDigest: testCTKImageDigest,
			fullSHA:     strings.ToUpper(testCTKCommit),
			wantErr:     `nvidia container toolkit: resolved commit "13BCCDDA73173237D5CD72A99F4FAB5063401663" is not a 40-digit lowercase hex SHA`,
		},
		{
			name:        "shell syntax without digest",
			imageDigest: "",
			fullSHA:     `13bccdda"; touch /tmp/x; "`,
			wantErr:     `nvidia container toolkit: resolved commit "13bccdda\"; touch /tmp/x; \"" is not a 40-digit lowercase hex SHA`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := ctkGitEnv(tt.imageDigest)
			ctk, err := NewContainerToolkit(env)
			require.NoError(t, err)
			ctk.SetResolvedCommit("13bccdda")
			ctk.GitCommitSHA = tt.fullSHA
			var buf bytes.Buffer
			err = ctk.Execute(&buf, env)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				assert.Empty(t, buf.String())
				return
			}
			require.NoError(t, err)
			assert.Contains(t, buf.String(), "\nGIT_COMMIT_SHA=\""+tt.fullSHA+"\"\n")
		})
	}
}
