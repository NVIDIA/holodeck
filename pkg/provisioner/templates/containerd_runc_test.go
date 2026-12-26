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
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
)

// SHA-256 digests of the pinned runc release, from its runc.sha256sum file.
const (
	runc161AMD64SHA256 = "6365b6142b042ad76e8bee7e9d2e55713f6ff67e7a764590257fc70b1a63fac8"
	runc161ARM64SHA256 = "ee5749fa3e7478e8579c4c74db8d83f1a3636ce89f9527a83b573b468ab6eca5"
)

func renderContainerdSource(t *testing.T, source v1alpha1.RuntimeSource) string {
	t.Helper()
	cr := v1alpha1.ContainerRuntime{
		Install: true,
		Name:    v1alpha1.ContainerRuntimeContainerd,
		Source:  source,
	}
	if source == v1alpha1.RuntimeSourceGit {
		cr.Git = &v1alpha1.RuntimeGitSpec{Ref: "v2.2.0"}
	}
	env := v1alpha1.Environment{Spec: v1alpha1.EnvironmentSpec{ContainerRuntime: cr}}
	c, err := NewContainerd(env)
	require.NoError(t, err)
	c.SetResolvedCommit("1c4457e0")
	var buf bytes.Buffer
	require.NoError(t, c.Execute(&buf, env))
	return buf.String()
}

func fixtureSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestContainerdSourceTemplates_PinRuncRelease(t *testing.T) {
	const url = "https://github.com/opencontainers/runc/releases/download/v1.6.1/runc."
	// Holodeck v0.2.8 to v0.2.14 installed the latest runc release when
	// they ran, and later versions installed 1.2.3, so every stable release
	// from 1.2.3 on may be at /usr/local/sbin/runc. The digests come from
	// the runc.sha256sum file of each release.
	earlier := []struct{ version, amd64, arm64 string }{
		{"1.2.3", "e6e8c8049b1910fce58fa68c057aaa5f42cee2a73834df5e59e5da7612d2739d", "4ef19ab21ce1ae5a01e1d3fa5b005e45cdf59f5d3ab32541c9e262cb2b2d3451"},
		{"1.2.4", "e83565aa78ec8f52a4d2b4eb6c4ca262b74c5f6770c1f43670c3029c20175502", "285f6c4c3de1d78d9f536a0299ae931219527b2ebd9ad89df5a1072896b7e82a"},
		{"1.2.5", "fbd851fce6a8e0d67a9d184ea544c2abf67c9fd29b80fcc1adf67dfe9eb036a1", "bfc6575f4c601740539553b639ad6f635c23f76695ed484171bd864df6a23f76"},
		{"1.2.6", "0774f49d1b1eebb5849e644db5e4dc6f2b06cee05f13b3d17d5d6ba62d6f2ebc", "12c612e2ebe6ca198de676ce75ed557e79fe6109032209bb8e25166c967fe170"},
		{"1.2.7", "7c6564ab7b562a275778e59dd6bd43404768e5462e31cbac6b15e36e14693ca8", "b540e52e2e2d285b7ac9336d788195eb832292e4aa311dbd936ff7e8514e6cb7"},
		{"1.2.8", "09d2b25f31d3a819c97854c223ff9b36be7fdb0ce57fec709af499e1e19e8e89", "7c463d49d83f2da9f5ba6db395600c8da6c5445fd4597c2de8e8b0f82eb1bebb"},
		{"1.2.9", "b21fda1d5a1510b19c3f6fb43ecb3a92887654a9d0c2b64e84b8b08f24ff0e30", "c155ae4716480be73a1c3bbedfa23df179800ba39ca83eb59f5b1b9b72a7ecbd"},
		{"1.3.0", "028986516ab5646370edce981df2d8e8a8d12188deaf837142a02097000ae2f2", "85c5e4e4f72e442c8c17bac07527cd4f961ee48e4f2b71797f7533c94f4a52b9"},
		{"1.3.1", "53bfce31ca047e537e0767b21c9d529d4b5b3e1cb9c590ca81654f9a5615d80d", "e531c276312ec701be7edf2b998ac4220c858d02d274bef5546945964792d074"},
		{"1.3.2", "e7a8e30bd6d248f494aae9163521ff4eb112a30602ac56ada0871e3531269c2d", "06fbccb4528ecd490f3f333d6dcf22c876bd72a024813a0c0a46312121f4c5fd"},
		{"1.3.3", "8781ab9f71c12f314d21c8e85f13ca1a82d90cf475aa5131a7b543fcc5487543", "3c9a8e9e6dafd00db61f4611692447ebab4a56388bae4f82192aed67b66df712"},
		{"1.3.4", "5966ca40b6187b30e33bfc299c5f1fe72e8c1aa01cf3fefdadf391668f47f103", "d6dcab36d1b6af1b72c7f0662e5fcf446a291271ba6006532b95c4144e19d428"},
		{"1.3.5", "66fa8390be8fb3b23dfbb60c767368bb5b51f1acfa88692bbff1a82953d4d9e9", "bd843d75a788e612c9df286b1fa519a44fcbb7a7b8d01e2268431433cc7c718c"},
		{"1.3.6", "3f3921dbbee7723e9868f97e88e51ffc910206e3ba55646e74d93d24ea76023c", "6be27a061ef89bb14c6cb495405bba80f46cea213b8f79378a6086b1bac6b747"},
		{"1.3.7", "3c8d24628a006cf52d8791cf8c4586f3a0cb7e29bed8ae4264aca3cb1edb972d", "9edac6cba77b34d955bcdbf7001a1193f8964b255f0a7cf06ced3adf11f7cc00"},
		{"1.4.0", "c5d4995c5aec204d7e1827d9d9a6b45042602736f7f415f484252e576dcdac28", "2adbeed4c751d6f2201c642ed06269ff4370fcc4165abd3f323e19c653716c31"},
		{"1.4.1", "b6d50dad89a420cafcdc0eebf4bed132a45b161d5bc1ba4ddd8cc4422d24a983", "80d5757c46152c35151621cf394ee08cec881716169d0fdd40f9ce124d3c85f5"},
		{"1.4.2", "ac8a90f9e225bb9322189937b230cdc5478d5753f0e31e1bda98a5cf06bd9539", "ea54032310588e115633aa2f4bba8bf9500257f657e1deca88df5778775138db"},
		{"1.4.3", "f6ae8efc0fa40079e1475e97cbe9d1bd3f106a28d6af78a11d9f1bd565515e60", "633301e2e32f8a5ad54031aab4901eb00308bec677dd15faa2751e8f9dab5ca4"},
		{"1.4.4", "378e4c545dee19f310bf470fae5b4d1362d740f3f10a5eb6f788ca392c4592de", "c8a884f3d884664feef2ad227d980f28963798b61c9351a1882b7a675393403f"},
		{"1.4.5", "22e59962a5735051866690cbc71ccfd529dbbd35d912078b4f3bc313435f1b41", "f5ff61e55b266cfeff005d3a12878a420a167151cc2303fa29ae1d52e0b3991e"},
		{"1.5.0", "0363e69bebd3a027d1239364ab9b4f4873f6bc4e7a7878e94b4ea59f08551297", "1f6d8c553add066a6aaf838d3172d4c5ed3c6b065b6f7eed2f4a4aa4af261e59"},
		{"1.5.1", "177df879d50c913eb205e898d5c1c05a18f574053c0ce5524c471208eaf06f6f", "ca70e7dbd6616ca782a59b5d3ac86909123fdaa9fa3f89dcf29051c70eee7ce9"},
		{"1.5.2", "599f6f94ff8c5057241eff0d54c3c74f95c34935b6457b33fe545defc61e9488", "d10ecae898361832a059be2089bab92d158aec54661b18ed7346ed79628b46b0"},
		{"1.5.3", "50dcc0b257d724fe07f3852c2dda52340223f038227c7572644eec870741223e", "07b52aee923cc432c38fe4fb6809a08fc6471994efed650af3635350588a20be"},
		{"1.5.4", "cb3340bc6f990d86cb1bd0167f2e74fdf0c035238adac367960f623838f95a1c", "bfe0d025eef4c1da81e025e8cca5cc542063ae166d0c870fa63ebee640ca8124"},
		{"1.6.0", "84da88622bbfa6dcccf52262ef52e81847ff5831190be71fdc7db1358bd199a4", "604f08e0fabd63a58853210cee48f1edd16aa79bbef15a1a7d8f07f9f4fe2f72"},
	}
	var earlierAMD64, earlierARM64 []string
	for _, r := range earlier {
		earlierAMD64 = append(earlierAMD64, r.amd64)
		earlierARM64 = append(earlierARM64, r.arm64)
	}
	arches := []struct {
		machine      string
		wantCode     int
		wantURL      string
		wantSHA256   string
		wantPrevious []string
		wantOutput   string
	}{
		{
			machine:      "x86_64",
			wantURL:      url + "amd64",
			wantSHA256:   runc161AMD64SHA256,
			wantPrevious: earlierAMD64,
		},
		{
			machine:      "aarch64",
			wantURL:      url + "arm64",
			wantSHA256:   runc161ARM64SHA256,
			wantPrevious: earlierARM64,
		},
		{
			machine:    "riscv64",
			wantCode:   2,
			wantOutput: "[ERROR] [containerd] No pinned runc release for riscv64\n",
		},
	}
	for _, source := range []v1alpha1.RuntimeSource{v1alpha1.RuntimeSourceGit, v1alpha1.RuntimeSourceLatest} {
		out := renderContainerdSource(t, source)
		// The release is checked and installed right before containerd.
		assert.Contains(t, out, "\nholodeck_install_pinned_runc\nsudo make install\n", source)
		fn := extractShellFunc(t, out, "holodeck_install_pinned_runc")

		for _, a := range arches {
			t.Run(string(source)+"/"+a.machine, func(t *testing.T) {
				dir := t.TempDir()
				calls := filepath.Join(dir, "calls")
				res := runShell(t, dir, []string{"CALLS=" + calls, "TMPDIR=" + dir}, fn+`
uname() { [[ "$1" == -m ]] && echo `+a.machine+`; }
holodeck_install_runc() {
    printf '%s|%s|%s|%s\n' "$1" "$2" "$3" "$4" >> "$CALLS"
    [[ -d "$5" ]] && printf '%s\n' "$5" >> "$CALLS"
}
COMPONENT=containerd
holodeck_install_pinned_runc
`)
				require.Equal(t, a.wantCode, res.Code, res.Output)
				assert.Equal(t, a.wantOutput, res.Output)
				if a.wantURL == "" {
					_, err := os.Stat(calls)
					assert.True(t, os.IsNotExist(err), "holodeck_install_runc must not run")
					return
				}
				got, err := os.ReadFile(calls) //nolint:gosec // G304: calls is in t.TempDir
				require.NoError(t, err)
				lines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
				require.Len(t, lines, 2, "the call and its existing work directory")
				call := strings.Split(lines[0], "|")
				require.Len(t, call, 4, lines[0])
				assert.Equal(t, a.wantURL, call[0])
				assert.Equal(t, a.wantSHA256, call[1])
				assert.ElementsMatch(t, a.wantPrevious, strings.Fields(call[2]), "earlier release digests")
				// An extra space would let an empty digest match the list.
				assert.Equal(t, strings.Join(strings.Fields(call[2]), " "), call[2],
					"digests separated by single spaces, with none leading or trailing")
				assert.Equal(t, "/usr/local/sbin/runc", call[3])
				assert.True(t, strings.HasPrefix(lines[1], dir+"/"), "work directory %s is under TMPDIR", lines[1])
				_, err = os.Stat(lines[1]) //nolint:gosec // G703: the path is checked to be under t.TempDir above
				assert.True(t, os.IsNotExist(err), "work directory must be removed: %v", err)
			})
		}
	}
}

// earlyExitBlock returns the "already installed" check of a rendered
// containerd source template: from its comment to the build dependency step,
// with the provenance file moved to provenance.
func earlyExitBlock(t *testing.T, script, comment, provenance string) string {
	t.Helper()
	start := strings.Index(script, comment)
	require.GreaterOrEqual(t, start, 0, "rendered script has no %q", comment)
	end := strings.Index(script[start:], `holodeck_progress "$COMPONENT" 2 6 "Installing build dependencies"`)
	require.Greater(t, end, 0, "early exit block is not followed by the dependency step")
	return strings.ReplaceAll(script[start:start+end], "/etc/containerd/PROVENANCE.json", provenance)
}

// A host already built from the requested commit must still get the pinned
// runc release, since earlier versions installed an older one.
func TestContainerdSourceTemplates_EarlyExitInstallsRunc(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}
	sources := []struct {
		source  v1alpha1.RuntimeSource
		comment string
		done    string
	}{
		{v1alpha1.RuntimeSourceGit, "# Check if already installed with this commit", "Already installed from commit: 1c4457e0"},
		{v1alpha1.RuntimeSourceLatest, "# Check if already at latest", "Already at latest: 1c4457e0"},
	}
	tests := []struct {
		name       string
		installed  string
		runc       string
		wantCode   int
		wantCalls  string
		wantOutput string
	}{
		{
			name:       "same commit installs runc, then stops",
			installed:  "1c4457e0",
			runc:       ":",
			wantCalls:  "runc\n",
			wantOutput: "[INFO] [containerd] DONE\n",
		},
		{
			name:      "same commit with a failed runc install stops with its error",
			installed: "1c4457e0",
			runc:      "exit 5",
			wantCode:  5,
			wantCalls: "runc\n",
		},
		{
			name:      "other commit continues to the build",
			installed: "0badc0de",
			runc:      ":",
			wantCalls: "build\n",
		},
	}
	for _, src := range sources {
		out := renderContainerdSource(t, src.source)
		for _, tc := range tests {
			t.Run(string(src.source)+"/"+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				bin := filepath.Join(dir, "bin")
				require.NoError(t, os.Mkdir(bin, 0o750))
				require.NoError(t, os.WriteFile(filepath.Join(bin, "containerd"), []byte("#!/bin/sh\n"), 0o755)) //nolint:gosec // G306: an executable fixture
				provenance := filepath.Join(dir, "PROVENANCE.json")
				require.NoError(t, os.WriteFile(provenance, []byte(`{"commit":"`+tc.installed+`"}`), 0o600))
				calls := filepath.Join(dir, "calls")

				script := `
holodeck_verify_containerd() { return 0; }
holodeck_install_pinned_runc() { printf 'runc\n' >> "$CALLS"; ` + tc.runc + `; }
COMPONENT=containerd
GIT_COMMIT=1c4457e0
SHORT_COMMIT=1c4457e0
` + earlyExitBlock(t, out, src.comment, provenance) + `
printf 'build\n' >> "$CALLS"
`
				res := runShell(t, dir, []string{"CALLS=" + calls, "PATH=" + bin + ":" + os.Getenv("PATH")}, script)
				assert.Equal(t, tc.wantCode, res.Code, res.Output)
				assert.Equal(t, strings.ReplaceAll(tc.wantOutput, "DONE", src.done), res.Output)
				got, err := os.ReadFile(calls) //nolint:gosec // G304: calls is in t.TempDir
				require.NoError(t, err)
				assert.Equal(t, tc.wantCalls, string(got))
			})
		}
	}
}

// holodeck_install_pinned_runc runs holodeck_install_runc in a subshell. A
// failure there, a tampered download or any failed command, must stop the
// script before containerd is installed or reported as installed.
func TestContainerdSourceTemplates_RuncFailureStopsInstall(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}
	sources := []struct {
		source  v1alpha1.RuntimeSource
		comment string
	}{
		{v1alpha1.RuntimeSourceGit, "# Check if already installed with this commit"},
		{v1alpha1.RuntimeSourceLatest, "# Check if already at latest"},
	}
	failures := []struct {
		name       string
		install    string
		wantCode   int
		wantOutput string
	}{
		{
			name:       "tampered download",
			install:    `holodeck_error 5 "$COMPONENT" "runc download has the wrong sha256"`,
			wantCode:   5,
			wantOutput: "[ERROR] [containerd] runc download has the wrong sha256\n",
		},
		{
			name:     "failed command",
			install:  "false",
			wantCode: 1,
		},
	}
	for _, src := range sources {
		out := renderContainerdSource(t, src.source)
		const build = "\nholodeck_install_pinned_runc\nsudo make install\n"
		require.Contains(t, out, build, src.source)
		fn := extractShellFunc(t, out, "holodeck_install_pinned_runc")

		for _, path := range []string{"build", "existing build"} {
			for _, f := range failures {
				t.Run(string(src.source)+"/"+path+"/"+f.name, func(t *testing.T) {
					dir := t.TempDir()
					bin := filepath.Join(dir, "bin")
					require.NoError(t, os.Mkdir(bin, 0o750))
					require.NoError(t, os.WriteFile(filepath.Join(bin, "containerd"), []byte("#!/bin/sh\n"), 0o755)) //nolint:gosec // G306: an executable fixture
					provenance := filepath.Join(dir, "PROVENANCE.json")
					require.NoError(t, os.WriteFile(provenance, []byte(`{"commit":"1c4457e0"}`), 0o600))
					tmp := filepath.Join(dir, "tmp")
					require.NoError(t, os.Mkdir(tmp, 0o750))
					calls := filepath.Join(dir, "calls")

					body := build
					if path == "existing build" {
						body = earlyExitBlock(t, out, src.comment, provenance) + "sudo make install\n"
					}
					script := fn + `
uname() { [[ "$1" == -m ]] && echo x86_64; }
holodeck_verify_containerd() { return 0; }
holodeck_install_runc() { ` + f.install + `; }
make() { printf 'make %s\n' "$*" >> "$CALLS"; }
COMPONENT=containerd
GIT_COMMIT=1c4457e0
SHORT_COMMIT=1c4457e0
` + body
					res := runShell(t, dir, []string{"CALLS=" + calls, "TMPDIR=" + tmp, "PATH=" + bin + ":" + os.Getenv("PATH")}, script)
					assert.Equal(t, f.wantCode, res.Code, res.Output)
					assert.Equal(t, f.wantOutput, res.Output)
					_, err := os.Stat(calls)
					assert.True(t, os.IsNotExist(err), "make install must not run: %v", err)
					left, err := os.ReadDir(tmp)
					require.NoError(t, err)
					assert.Empty(t, left, "the runc work directory must be removed")
				})
			}
		}
	}
}

// The git and latest templates remove their clone and build tree with an
// EXIT trap set before the runc step. The step must leave that trap in place,
// whether it succeeds or fails.
func TestContainerdSourceTemplates_PinnedRuncKeepsBuildDirTrap(t *testing.T) {
	const trap = "trap 'rm -rf \"$WORK_DIR\"' EXIT\n"
	installs := []struct {
		name     string
		install  string
		wantCode int
	}{
		{name: "installed", install: `[[ -d "$5" ]]`},
		{name: "failed", install: `holodeck_error 5 "$COMPONENT" "runc download has the wrong sha256"`, wantCode: 5},
	}
	for _, source := range []v1alpha1.RuntimeSource{v1alpha1.RuntimeSourceGit, v1alpha1.RuntimeSourceLatest} {
		out := renderContainerdSource(t, source)
		require.Contains(t, out, trap, source)
		require.Less(t, strings.Index(out, trap), strings.Index(out, "\nholodeck_install_pinned_runc\n"),
			"%s sets the trap before the runc step", source)
		fn := extractShellFunc(t, out, "holodeck_install_pinned_runc")

		for _, in := range installs {
			t.Run(string(source)+"/"+in.name, func(t *testing.T) {
				dir := t.TempDir()
				tmp := filepath.Join(dir, "tmp")
				require.NoError(t, os.Mkdir(tmp, 0o750))
				work := filepath.Join(dir, "work")
				require.NoError(t, os.MkdirAll(filepath.Join(work, "src"), 0o750))

				res := runShell(t, dir, []string{"TMPDIR=" + tmp, "BUILD_DIR=" + work}, fn+`
uname() { [[ "$1" == -m ]] && echo x86_64; }
holodeck_install_runc() { `+in.install+`; }
COMPONENT=containerd
WORK_DIR="$BUILD_DIR"
`+trap+`holodeck_install_pinned_runc
`)
				assert.Equal(t, in.wantCode, res.Code, res.Output)
				_, err := os.Stat(work)
				assert.True(t, os.IsNotExist(err), "the build directory must be removed at exit: %v", err)
				left, err := os.ReadDir(tmp)
				require.NoError(t, err)
				assert.Empty(t, left, "the runc work directory must be removed")
			})
		}
	}
}

// rootReadsDest stands in for sudo on a host where only root can read DEST:
// sha256sum run through it reads DEST, while the test user cannot.
const rootReadsDest = `sudo() {
    if [[ "$1" == sha256sum ]]; then
        local rc=0
        chmod u+r "$DEST"
        "$@" || rc=$?
        chmod u-r "$DEST"
        return "$rc"
    fi
    "$@"
}
`

// sudoMisreportsHash stands in for sudo on a host where sha256sum succeeds
// but prints something other than a SHA-256 digest.
const sudoMisreportsHash = `sudo() {
    if [[ "$1" == sha256sum ]]; then
        printf 'e6e8c804  %s\n' "$DEST"
        return 0
    fi
    "$@"
}
`

// sudoHashFails stands in for sudo on a host where sha256sum prints the
// digest PREVIOUS for DEST but exits with an error.
const sudoHashFails = `sudo() {
    if [[ "$1" == sha256sum ]]; then
        printf '%s  %s\n' PREVIOUS "$DEST"
        return 1
    fi
    "$@"
}
`

// rootSearchesBase stands in for sudo on a host where only root can search
// BASE, the directory above DEST's directory: each command run through it
// sees the tree, while the test user's own checks on DEST get EACCES.
const rootSearchesBase = `sudo() {
    local rc=0
    chmod 0700 "$BASE"
    "$@" || rc=$?
    chmod 0000 "$BASE"
    return "$rc"
}
`

// sudoAllows stands in for sudo under a sudoers policy that lists only the
// commands in SUDO_ALLOW. Any other command is refused with status 1, the
// status a false test also returns.
const sudoAllows = `sudo() {
    if [[ " $SUDO_ALLOW " != *" $1 "* ]]; then
        echo "sudo: a terminal is required to read the password" >&2
        return 1
    fi
    "$@"
}
`

// sudoProbeFails stands in for sudo on a host where a sh command whose last
// argument is PROBE prints its output but exits with an error.
const sudoProbeFails = `sudo() {
    if [[ "$1" == sh && "${!#}" == "$PROBE" ]]; then
        "$@"
        return 1
    fi
    "$@"
}
`

// errorWithHint replaces the holodeck_error stub so that the remediation
// prints as a HINT line.
const errorWithHint = `holodeck_error() { holodeck_log "ERROR" "$2" "$3"; if [[ -n "${4:-}" ]]; then holodeck_log "HINT" "$2" "$4"; fi; exit "$1"; }
`

// An existing runc whose digest the provisioning user cannot compute must
// stop the pinned install unchanged. The test runs the template's own
// release list and install function, with the URL, digest and destination
// moved to fixtures.
func TestContainerdSourceTemplates_PinnedRuncKeepsUnreadableRunc(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	const releaseURL = "https://github.com/opencontainers/runc/releases/download/v${version}"
	release := []byte("#!/bin/sh\necho runc 1.6.1 fixture\n")
	foreign := []byte("#!/bin/sh\necho operator runc\n")
	cases := []struct {
		name     string
		sudo     string
		wantLine string
	}{
		{
			name:     "only root can read it",
			sudo:     rootReadsDest,
			wantLine: "[ERROR] [containerd] Unexpected runc at DEST (sha256 " + fixtureSHA256(foreign) + "): not a runc release holodeck recognizes",
		},
		{
			name:     "nobody can read it",
			wantLine: "[ERROR] [containerd] Cannot compute the sha256 of DEST",
		},
	}
	for _, source := range []v1alpha1.RuntimeSource{v1alpha1.RuntimeSourceGit, v1alpha1.RuntimeSourceLatest} {
		out := renderContainerdSource(t, source)
		pinned := extractShellFunc(t, out, "holodeck_install_pinned_runc")
		install := extractShellFunc(t, out, "holodeck_install_runc")
		for _, s := range []string{releaseURL, runc161AMD64SHA256, "/usr/local/sbin/runc"} {
			require.Contains(t, pinned, s, "%s: the fixture replaces it", source)
		}

		for _, tc := range cases {
			t.Run(string(source)+"/"+tc.name, func(t *testing.T) {
				fx := newRuncFixture(t, release)
				dir := t.TempDir()
				tmp := filepath.Join(dir, "tmp")
				require.NoError(t, os.Mkdir(tmp, 0o750))
				dest := filepath.Join(dir, "runc")
				require.NoError(t, os.WriteFile(dest, foreign, 0o311)) //nolint:gosec // G306: an executable fixture its owner cannot read
				require.NoError(t, os.Chmod(dest, 0o311))              //nolint:gosec // G302: an executable fixture its owner cannot read

				fn := strings.ReplaceAll(pinned, releaseURL, strings.TrimSuffix(fx.url, "/runc.amd64"))
				fn = strings.ReplaceAll(fn, runc161AMD64SHA256, fixtureSHA256(release))
				fn = strings.ReplaceAll(fn, "/usr/local/sbin/runc", dest)
				res := runShell(t, dir, []string{fx.caEnv, "TMPDIR=" + tmp, "DEST=" + dest}, install+fn+tc.sudo+`
uname() { [[ "$1" == -m ]] && echo x86_64; }
COMPONENT=containerd
holodeck_install_pinned_runc
`)
				assert.Equal(t, 5, res.Code, res.Output)
				assert.Regexp(t, "(?m)^"+regexp.QuoteMeta(strings.ReplaceAll(tc.wantLine, "DEST", dest))+"$", res.Output)
				assert.NotContains(t, res.Output, "Replacing runc")
				assert.Zero(t, fx.requests.Load(), "requests to the fixture server")

				info, err := os.Lstat(dest)
				require.NoError(t, err)
				assert.Equal(t, os.FileMode(0o311), info.Mode().Perm(), "dest mode")
				require.NoError(t, os.Chmod(dest, 0o600))
				got, err := os.ReadFile(dest) //nolint:gosec // G304: dest is in t.TempDir
				require.NoError(t, err)
				assert.Equal(t, foreign, got, "dest must not be replaced")
			})
		}
	}
}

func TestContainerdSourceTemplates_PinServicePathAndRuncHandler(t *testing.T) {
	for _, source := range []v1alpha1.RuntimeSource{v1alpha1.RuntimeSourceGit, v1alpha1.RuntimeSourceLatest} {
		t.Run(string(source), func(t *testing.T) {
			out := renderContainerdSource(t, source)

			assert.Contains(t, out,
				"Environment=PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin\n")
			pin := "holodeck_pin_runc_handler /etc/containerd/config.toml /usr/local/sbin/runc"
			require.Contains(t, out, pin)
			// The handler is pinned after the default config is written and
			// before the service starts.
			assert.Less(t, strings.Index(out, "containerd config default"), strings.Index(out, pin))
			assert.Less(t, strings.Index(out, pin), strings.Index(out, "systemctl enable --now containerd"))
		})
	}
}

// runcFixture serves a stand-in runc binary over HTTPS and counts requests
// to it. /to-http redirects to a plain HTTP server that serves the same
// bytes, so only the transport differs.
type runcFixture struct {
	url          string
	caEnv        string
	requests     *atomic.Int32
	httpRequests *atomic.Int32
}

func newRuncFixture(t *testing.T, served []byte) runcFixture {
	t.Helper()
	var n, plain atomic.Int32
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		plain.Add(1)
		_, _ = w.Write(served)
	}))
	t.Cleanup(httpSrv.Close)
	srv, caEnv := newTLSFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		switch r.URL.Path {
		case "/runc.amd64":
			_, _ = w.Write(served)
		case "/to-http":
			http.Redirect(w, r, httpSrv.URL+"/runc.amd64", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	return runcFixture{url: srv.URL + "/runc.amd64", caEnv: caEnv, requests: &n, httpRequests: &plain}
}

func TestHolodeckInstallRunc(t *testing.T) {
	fn := extractShellFunc(t, renderContainerdSource(t, v1alpha1.RuntimeSourceGit), "holodeck_install_runc")

	release := []byte("#!/bin/sh\necho runc 1.6.1 fixture\n")
	previous := []byte("#!/bin/sh\necho runc 1.2.3 fixture\n")
	previous130 := []byte("#!/bin/sh\necho runc 1.3.0 fixture\n")
	foreign := []byte("#!/bin/sh\necho operator runc\n")
	want := fixtureSHA256(release)
	// The earlier releases, as the template passes them: one argument,
	// digests separated by spaces.
	prev := fixtureSHA256(previous) + " " + fixtureSHA256([]byte("#!/bin/sh\necho runc 1.2.6 fixture\n")) + " " + fixtureSHA256(previous130)

	type setup func(t *testing.T, dest string)
	writeDest := func(content []byte, mode os.FileMode) setup {
		return func(t *testing.T, dest string) {
			require.NoError(t, os.WriteFile(dest, content, mode))
			require.NoError(t, os.Chmod(dest, mode))
		}
	}

	tests := []struct {
		name         string
		served       []byte
		path         string
		existing     setup
		sudo         string // replaces the sudo stub
		unreadable   bool   // the test user cannot read dest
		wantCode     int
		wantOutput   string
		wantDest     []byte // nil: dest must not exist
		wantMode     os.FileMode
		wantRequests int32
	}{
		{
			name:         "fresh host installs the verified release",
			served:       release,
			wantDest:     release,
			wantMode:     0o755,
			wantRequests: 1,
		},
		{
			name:         "tampered download stops before writing dest",
			served:       []byte("#!/bin/sh\necho tampered\n"),
			wantCode:     5,
			wantOutput:   "has sha256 " + fixtureSHA256([]byte("#!/bin/sh\necho tampered\n")) + ", expected " + want,
			wantRequests: 1,
		},
		{
			name:         "failed download stops before writing dest",
			served:       release,
			path:         "/missing",
			wantCode:     3,
			wantOutput:   "Failed to download",
			wantRequests: 1,
		},
		{
			name:         "redirect to plain HTTP is refused",
			served:       release,
			path:         "/to-http",
			wantCode:     3,
			wantOutput:   "Failed to download",
			wantRequests: 1,
		},
		{
			name:         "release installed by an earlier holodeck version is replaced",
			served:       release,
			existing:     writeDest(previous, 0o755),
			wantDest:     release,
			wantMode:     0o755,
			wantRequests: 1,
		},
		{
			name:         "last of the earlier releases is replaced",
			served:       release,
			existing:     writeDest(previous130, 0o755),
			wantDest:     release,
			wantMode:     0o755,
			wantRequests: 1,
		},
		{
			name:         "matching release with expected metadata is kept without a download",
			served:       release,
			existing:     writeDest(release, 0o755),
			wantDest:     release,
			wantMode:     0o755,
			wantRequests: 0,
		},
		{
			name:         "matching release with writable mode is reinstalled",
			served:       release,
			existing:     writeDest(release, 0o777),
			wantDest:     release,
			wantMode:     0o755,
			wantRequests: 1,
		},
		{
			name:     "unknown existing binary stops the install unchanged",
			served:   release,
			existing: writeDest(foreign, 0o755),
			wantCode: 5,
			wantOutput: "[ERROR] [containerd] Unexpected runc at DEST (sha256 " + fixtureSHA256(foreign) + "): not a runc release holodeck recognizes\n" +
				"[HINT] [containerd] Holodeck replaces only the runc release binaries that earlier holodeck versions installed; move DEST aside, then rerun\n",
			wantDest:     foreign,
			wantMode:     0o755,
			wantRequests: 0,
		},
		{
			name:       "binary nobody can read stops the install unchanged",
			served:     release,
			existing:   writeDest(foreign, 0o311),
			unreadable: true,
			wantCode:   5,
			wantOutput: "[ERROR] [containerd] Cannot compute the sha256 of DEST\n" +
				"[HINT] [containerd] Check that root can read DEST, or move it aside, then rerun\n",
			wantDest:     foreign,
			wantMode:     0o311,
			wantRequests: 0,
		},
		{
			name:       "unknown binary only root can read stops the install unchanged",
			served:     release,
			existing:   writeDest(foreign, 0o311),
			sudo:       rootReadsDest,
			unreadable: true,
			wantCode:   5,
			wantOutput: "[ERROR] [containerd] Unexpected runc at DEST (sha256 " + fixtureSHA256(foreign) + "): not a runc release holodeck recognizes\n" +
				"[HINT] [containerd] Holodeck replaces only the runc release binaries that earlier holodeck versions installed; move DEST aside, then rerun\n",
			wantDest:     foreign,
			wantMode:     0o311,
			wantRequests: 0,
		},
		{
			name:     "hash output that is not a sha256 digest stops the install unchanged",
			served:   release,
			existing: writeDest(previous, 0o755),
			sudo:     sudoMisreportsHash,
			wantCode: 5,
			wantOutput: "[ERROR] [containerd] Cannot compute the sha256 of DEST\n" +
				"[HINT] [containerd] Check that root can read DEST, or move it aside, then rerun\n",
			wantDest:     previous,
			wantMode:     0o755,
			wantRequests: 0,
		},
		{
			name:     "hash command that fails stops the install unchanged",
			served:   release,
			existing: writeDest(previous, 0o755),
			sudo:     strings.ReplaceAll(sudoHashFails, "PREVIOUS", fixtureSHA256(previous)),
			wantCode: 5,
			wantOutput: "[ERROR] [containerd] Cannot compute the sha256 of DEST\n" +
				"[HINT] [containerd] Check that root can read DEST, or move it aside, then rerun\n",
			wantDest:     previous,
			wantMode:     0o755,
			wantRequests: 0,
		},
		{
			name:         "earlier release only root can read is replaced",
			served:       release,
			existing:     writeDest(previous, 0o311),
			sudo:         rootReadsDest,
			unreadable:   true,
			wantDest:     release,
			wantMode:     0o755,
			wantRequests: 1,
		},
		{
			name:   "symbolic link at dest stops the install",
			served: release,
			existing: func(t *testing.T, dest string) {
				target := filepath.Join(filepath.Dir(dest), "target")
				require.NoError(t, os.WriteFile(target, previous, 0o755)) //nolint:gosec // G306: an executable fixture
				require.NoError(t, os.Symlink(target, dest))
			},
			wantCode:     5,
			wantOutput:   "exists and is not a regular file",
			wantRequests: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.unreadable && os.Geteuid() == 0 {
				t.Skip("root reads any file")
			}
			fx := newRuncFixture(t, tc.served)
			url := fx.url
			if tc.path != "" {
				url = strings.TrimSuffix(url, "/runc.amd64") + tc.path
			}
			binDir := t.TempDir()
			work := t.TempDir()
			dest := filepath.Join(binDir, "runc")
			if tc.existing != nil {
				tc.existing(t, dest)
			}

			res := runShell(t, work, []string{fx.caEnv, "DEST=" + dest}, fn+tc.sudo+errorWithHint+
				"COMPONENT=containerd\n"+
				"holodeck_install_runc '"+url+"' '"+want+"' '"+prev+"' '"+dest+"' '"+work+"'\n")

			assert.Equal(t, tc.wantCode, res.Code, res.Output)
			if tc.wantOutput != "" {
				assert.Contains(t, res.Output, strings.ReplaceAll(tc.wantOutput, "DEST", dest))
			}
			assert.Equal(t, tc.wantRequests, fx.requests.Load(), "requests to the fixture server")
			assert.Zero(t, fx.httpRequests.Load(), "requests over plain HTTP")

			if tc.wantDest == nil {
				_, err := os.Lstat(dest)
				if tc.existing == nil {
					assert.True(t, os.IsNotExist(err), "dest must not exist: %v", err)
				}
			} else {
				info, err := os.Lstat(dest)
				require.NoError(t, err)
				assert.Equal(t, tc.wantMode, info.Mode().Perm())
				require.NoError(t, os.Chmod(dest, info.Mode().Perm()|0o400))
				got, err := os.ReadFile(dest) //nolint:gosec // G304: dest is in t.TempDir
				require.NoError(t, err)
				assert.Equal(t, tc.wantDest, got)
			}
			entries, err := os.ReadDir(binDir)
			require.NoError(t, err)
			for _, e := range entries {
				assert.NotContains(t, e.Name(), "holodeck-new", "no staged file left next to dest")
			}
		})
	}
}

// DEST and its directory sbin are examined as root, and an existing sbin
// keeps its mode. In the locked cases only root can search BASE, the
// directory above sbin, so the test user cannot see DEST at all.
func TestHolodeckInstallRuncDirectoryAccess(t *testing.T) {
	fn := extractShellFunc(t, renderContainerdSource(t, v1alpha1.RuntimeSourceGit), "holodeck_install_runc")

	release := []byte("#!/bin/sh\necho runc 1.6.1 fixture\n")
	previous := []byte("#!/bin/sh\necho runc 1.2.3 fixture\n")
	foreign := []byte("#!/bin/sh\necho operator runc\n")
	want := fixtureSHA256(release)
	notRegular := "[ERROR] [containerd] DEST exists and is not a regular file\n" +
		"[HINT] [containerd] Remove DEST, then rerun the installer\n"
	writeDest := func(content []byte) func(t *testing.T, dest string) {
		return func(t *testing.T, dest string) {
			require.NoError(t, os.WriteFile(dest, content, 0o755)) //nolint:gosec // G306: an executable fixture
			require.NoError(t, os.Chmod(dest, 0o755))              //nolint:gosec // G302: an executable fixture
		}
	}

	tests := []struct {
		name         string
		locked       bool        // only root can search BASE
		sbinMode     os.FileMode // 0: sbin does not exist
		existing     func(t *testing.T, dest string)
		wantCode     int
		wantOutput   string
		wantRequests int32
		wantType     os.FileMode // type bits of DEST afterwards
		wantDest     []byte      // content of a regular DEST afterwards
		wantSbinMode os.FileMode
	}{
		{
			name:     "unknown binary root alone can reach stops the install unchanged",
			locked:   true,
			sbinMode: 0o700,
			existing: writeDest(foreign),
			wantCode: 5,
			wantOutput: "[ERROR] [containerd] Unexpected runc at DEST (sha256 " + fixtureSHA256(foreign) + "): not a runc release holodeck recognizes\n" +
				"[HINT] [containerd] Holodeck replaces only the runc release binaries that earlier holodeck versions installed; move DEST aside, then rerun\n",
			wantDest:     foreign,
			wantSbinMode: 0o700,
		},
		{
			name:         "earlier release root alone can reach is replaced",
			locked:       true,
			sbinMode:     0o700,
			existing:     writeDest(previous),
			wantOutput:   "[INFO] [containerd] Replacing runc at DEST (sha256 " + fixtureSHA256(previous) + ")\n",
			wantRequests: 1,
			wantDest:     release,
			wantSbinMode: 0o700,
		},
		{
			name:         "matching release root alone can reach is kept without a download",
			locked:       true,
			sbinMode:     0o700,
			existing:     writeDest(release),
			wantOutput:   "[INFO] [containerd] runc at DEST matches sha256 " + want + "\n",
			wantDest:     release,
			wantSbinMode: 0o700,
		},
		{
			name:     "symbolic link root alone can reach stops the install",
			locked:   true,
			sbinMode: 0o700,
			existing: func(t *testing.T, dest string) {
				target := filepath.Join(filepath.Dir(dest), "target")
				require.NoError(t, os.WriteFile(target, previous, 0o755)) //nolint:gosec // G306: an executable fixture
				require.NoError(t, os.Symlink(target, dest))
			},
			wantCode:     5,
			wantOutput:   notRegular,
			wantType:     os.ModeSymlink,
			wantSbinMode: 0o700,
		},
		{
			name:     "directory root alone can reach stops the install",
			locked:   true,
			sbinMode: 0o700,
			existing: func(t *testing.T, dest string) {
				require.NoError(t, os.Mkdir(dest, 0o700))
			},
			wantCode:     5,
			wantOutput:   notRegular,
			wantType:     os.ModeDir,
			wantSbinMode: 0o700,
		},
		{
			name:         "fresh install root alone can reach keeps the directory mode",
			locked:       true,
			sbinMode:     0o700,
			wantOutput:   "[INFO] [containerd] Installed runc at DEST (sha256 " + want + ")\n",
			wantRequests: 1,
			wantDest:     release,
			wantSbinMode: 0o700,
		},
		{
			name:         "fresh install keeps the mode of an existing directory",
			sbinMode:     0o700,
			wantOutput:   "[INFO] [containerd] Installed runc at DEST (sha256 " + want + ")\n",
			wantRequests: 1,
			wantDest:     release,
			wantSbinMode: 0o700,
		},
		{
			name:         "fresh install creates a missing directory with mode 0755",
			wantOutput:   "[INFO] [containerd] Installed runc at DEST (sha256 " + want + ")\n",
			wantRequests: 1,
			wantDest:     release,
			wantSbinMode: 0o755,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.locked && os.Geteuid() == 0 {
				t.Skip("root searches any directory")
			}
			fx := newRuncFixture(t, release)
			work := t.TempDir()
			base := t.TempDir()
			sbin := filepath.Join(base, "sbin")
			dest := filepath.Join(sbin, "runc")
			if tc.sbinMode != 0 {
				require.NoError(t, os.Mkdir(sbin, tc.sbinMode))
				require.NoError(t, os.Chmod(sbin, tc.sbinMode))
			}
			if tc.existing != nil {
				tc.existing(t, dest)
			}
			sudo := ""
			if tc.locked {
				sudo = rootSearchesBase
				require.NoError(t, os.Chmod(base, 0))
				t.Cleanup(func() { _ = os.Chmod(base, 0o700) }) //nolint:gosec // G302: t.TempDir removes it
				_, err := os.Lstat(dest)
				require.ErrorIs(t, err, os.ErrPermission, "the test user must not see dest")
			}

			res := runShell(t, work, []string{fx.caEnv, "BASE=" + base, "DEST=" + dest}, fn+sudo+errorWithHint+
				"COMPONENT=containerd\n"+
				"holodeck_install_runc '"+fx.url+"' '"+want+"' '"+fixtureSHA256(previous)+"' '"+dest+"' '"+work+"'\n")
			if tc.locked {
				require.NoError(t, os.Chmod(base, 0o700)) //nolint:gosec // G302: a directory needs its search bit
			}

			assert.Equal(t, tc.wantCode, res.Code, res.Output)
			assert.Contains(t, res.Output, strings.ReplaceAll(tc.wantOutput, "DEST", dest))
			assert.Equal(t, tc.wantRequests, fx.requests.Load(), "requests to the fixture server")

			info, err := os.Lstat(dest)
			require.NoError(t, err)
			assert.Equal(t, tc.wantType, info.Mode().Type(), "dest type")
			if tc.wantDest != nil {
				assert.Equal(t, os.FileMode(0o755), info.Mode().Perm(), "dest mode")
				got, err := os.ReadFile(dest) //nolint:gosec // G304: dest is in t.TempDir
				require.NoError(t, err)
				assert.Equal(t, tc.wantDest, got)
			}
			sbinInfo, err := os.Stat(sbin)
			require.NoError(t, err)
			assert.Equal(t, tc.wantSbinMode, sbinInfo.Mode().Perm(), "mode of the directory that holds dest")
		})
	}
}

// sudo exits 1 when it refuses a command, as a false test does. A check of
// DEST or of its directory sbin that sudo does not complete must stop the
// install, leaving DEST and sbin as they were.
func TestHolodeckInstallRuncSudoFailure(t *testing.T) {
	fn := extractShellFunc(t, renderContainerdSource(t, v1alpha1.RuntimeSourceGit), "holodeck_install_runc")

	release := []byte("#!/bin/sh\necho runc 1.6.1 fixture\n")
	previous := []byte("#!/bin/sh\necho runc 1.2.3 fixture\n")
	foreign := []byte("#!/bin/sh\necho operator runc\n")
	want := fixtureSHA256(release)
	cannotExamine := func(path string) string {
		return "[ERROR] [containerd] Cannot examine " + path + " as root\n" +
			"[HINT] [containerd] Check that the provisioning user can run sh with sudo, then rerun\n"
	}

	tests := []struct {
		name         string
		sudo         string // the sudo stub
		env          string // its setting, with SBIN and DEST expanded
		sbinFile     bool   // sbin is a regular file, not a directory
		sbinLink     bool   // sbin is a symbolic link to a missing path
		existing     []byte // content of DEST before the run; nil: no DEST
		wantCode     int
		wantOutput   string
		wantRequests int32
	}{
		{
			name:     "policy without test stops an unknown binary",
			sudo:     sudoAllows,
			env:      "SUDO_ALLOW=sh install mv sha256sum stat id",
			existing: foreign,
			wantCode: 5,
			wantOutput: "[ERROR] [containerd] Unexpected runc at DEST (sha256 " + fixtureSHA256(foreign) + "): not a runc release holodeck recognizes\n" +
				"[HINT] [containerd] Holodeck replaces only the runc release binaries that earlier holodeck versions installed; move DEST aside, then rerun\n",
		},
		{
			name:       "policy that lists only install and mv stops an unknown binary",
			sudo:       sudoAllows,
			env:        "SUDO_ALLOW=install mv",
			existing:   foreign,
			wantCode:   5,
			wantOutput: cannotExamine("DEST"),
		},
		{
			name:       "policy that lists only install and mv stops a fresh install",
			sudo:       sudoAllows,
			env:        "SUDO_ALLOW=install mv",
			wantCode:   5,
			wantOutput: cannotExamine("DEST"),
		},
		{
			name:       "check of DEST that prints a result but fails stops the install",
			sudo:       sudoProbeFails,
			env:        "PROBE=DEST",
			existing:   previous,
			wantCode:   5,
			wantOutput: cannotExamine("DEST"),
		},
		{
			name:         "check of sbin that prints a result but fails stops the install",
			sudo:         sudoProbeFails,
			env:          "PROBE=SBIN",
			wantCode:     5,
			wantOutput:   cannotExamine("SBIN"),
			wantRequests: 1,
		},
		{
			name:     "sbin that is a regular file stops the install",
			sbinFile: true,
			wantCode: 5,
			wantOutput: "[ERROR] [containerd] SBIN exists and is not a directory\n" +
				"[HINT] [containerd] Move SBIN aside, then rerun the installer\n",
			wantRequests: 1,
		},
		{
			name:     "sbin that is a dangling symbolic link stops the install",
			sbinLink: true,
			wantCode: 5,
			wantOutput: "[ERROR] [containerd] SBIN exists and is not a directory\n" +
				"[HINT] [containerd] Move SBIN aside, then rerun the installer\n",
			wantRequests: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fx := newRuncFixture(t, release)
			work := t.TempDir()
			sbin := filepath.Join(t.TempDir(), "sbin")
			dest := filepath.Join(sbin, "runc")
			target := filepath.Join(filepath.Dir(sbin), "target")
			expand := func(s string) string {
				return strings.ReplaceAll(strings.ReplaceAll(s, "DEST", dest), "SBIN", sbin)
			}
			switch {
			case tc.sbinFile:
				require.NoError(t, os.WriteFile(sbin, foreign, 0o600))
			case tc.sbinLink:
				require.NoError(t, os.Symlink(target, sbin))
			default:
				require.NoError(t, os.Mkdir(sbin, 0o750))
				require.NoError(t, os.Chmod(sbin, 0o750)) //nolint:gosec // G302: a directory needs its search bit
			}
			if tc.existing != nil {
				require.NoError(t, os.WriteFile(dest, tc.existing, 0o755)) //nolint:gosec // G306: an executable fixture
				require.NoError(t, os.Chmod(dest, 0o755))                  //nolint:gosec // G302: an executable fixture
			}

			res := runShell(t, work, []string{fx.caEnv, expand(tc.env)}, fn+tc.sudo+errorWithHint+
				"COMPONENT=containerd\n"+
				"holodeck_install_runc '"+fx.url+"' '"+want+"' '"+fixtureSHA256(previous)+"' '"+dest+"' '"+work+"'\n")

			assert.Equal(t, tc.wantCode, res.Code, res.Output)
			assert.Contains(t, res.Output, expand(tc.wantOutput))
			assert.Equal(t, tc.wantRequests, fx.requests.Load(), "requests to the fixture server")

			if tc.sbinFile {
				got, err := os.ReadFile(sbin) //nolint:gosec // G304: sbin is in t.TempDir
				require.NoError(t, err)
				assert.Equal(t, foreign, got, "sbin content")
				return
			}
			if tc.sbinLink {
				got, err := os.Readlink(sbin)
				require.NoError(t, err)
				assert.Equal(t, target, got, "sbin link target")
				_, err = os.Lstat(target)
				assert.True(t, os.IsNotExist(err), "nothing is created through the link: %v", err)
				return
			}
			info, err := os.Stat(sbin)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o750), info.Mode().Perm(), "mode of the directory that holds dest")
			var names []string
			entries, err := os.ReadDir(sbin)
			require.NoError(t, err)
			for _, e := range entries {
				names = append(names, e.Name())
			}
			if tc.existing == nil {
				assert.Empty(t, names, "files in sbin")
				return
			}
			assert.Equal(t, []string{"runc"}, names, "files in sbin")
			info, err = os.Lstat(dest)
			require.NoError(t, err)
			assert.True(t, info.Mode().IsRegular(), "dest type %v", info.Mode().Type())
			assert.Equal(t, os.FileMode(0o755), info.Mode().Perm(), "dest mode")
			got, err := os.ReadFile(dest) //nolint:gosec // G304: dest is in t.TempDir
			require.NoError(t, err)
			assert.Equal(t, tc.existing, got, "dest content")
		})
	}
}

func TestHolodeckPinRuncHandler(t *testing.T) {
	fn := extractShellFunc(t, renderContainerdSource(t, v1alpha1.RuntimeSourceGit), "holodeck_pin_runc_handler")

	for _, name := range []string{
		"containerd-1.7.24-config-default.toml",
		"containerd-2.2.0-config-default.toml",
	} {
		t.Run(name, func(t *testing.T) {
			orig, err := os.ReadFile(filepath.Join("testdata", name)) //nolint:gosec // G304: fixed testdata names
			require.NoError(t, err)
			work := t.TempDir()
			config := filepath.Join(work, "config.toml")
			require.NoError(t, os.WriteFile(config, orig, 0o600)) //nolint:gosec // G703: config is in t.TempDir

			res := runShell(t, work, nil, fn+
				"COMPONENT=containerd\n"+
				"holodeck_pin_runc_handler '"+config+"' /usr/local/sbin/runc\n")
			require.Equal(t, 0, res.Code, res.Output)

			got, err := os.ReadFile(config) //nolint:gosec // G304: config is in t.TempDir
			require.NoError(t, err)
			before := strings.Split(string(orig), "\n")
			after := strings.Split(string(got), "\n")
			require.Len(t, after, len(before))
			changed := 0
			for i := range before {
				if before[i] == after[i] {
					continue
				}
				changed++
				assert.Equal(t, `            BinaryName = "/usr/local/sbin/runc"`, after[i])
				// The changed line is the first key of the runc options table.
				assert.True(t, strings.HasSuffix(strings.TrimSpace(after[i-1]), "containerd.runtimes.runc.options]"),
					"line %d follows %q", i+1, after[i-1])
			}
			assert.Equal(t, 1, changed, "exactly one line changes")
		})
	}

	t.Run("config without a runc options table is rejected", func(t *testing.T) {
		work := t.TempDir()
		config := filepath.Join(work, "config.toml")
		require.NoError(t, os.WriteFile(config, []byte("version = 2\n"), 0o600))
		res := runShell(t, work, nil, fn+
			"COMPONENT=containerd\n"+
			"holodeck_pin_runc_handler '"+config+"' /usr/local/sbin/runc\n")
		assert.Equal(t, 5, res.Code, res.Output)
		assert.Contains(t, res.Output, "Could not point the default runc handler at /usr/local/sbin/runc")
	})
}
