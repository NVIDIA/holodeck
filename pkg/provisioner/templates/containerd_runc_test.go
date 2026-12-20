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
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
)

// SHA-256 digests from the runc.sha256sum file of each release. Earlier
// holodeck versions installed 1.2.3, 1.2.6 or 1.3.0 at /usr/local/sbin/runc.
const (
	runc161AMD64SHA256 = "6365b6142b042ad76e8bee7e9d2e55713f6ff67e7a764590257fc70b1a63fac8"
	runc161ARM64SHA256 = "ee5749fa3e7478e8579c4c74db8d83f1a3636ce89f9527a83b573b468ab6eca5"
	runc123AMD64SHA256 = "e6e8c8049b1910fce58fa68c057aaa5f42cee2a73834df5e59e5da7612d2739d"
	runc123ARM64SHA256 = "4ef19ab21ce1ae5a01e1d3fa5b005e45cdf59f5d3ab32541c9e262cb2b2d3451"
	runc126AMD64SHA256 = "0774f49d1b1eebb5849e644db5e4dc6f2b06cee05f13b3d17d5d6ba62d6f2ebc"
	runc126ARM64SHA256 = "12c612e2ebe6ca198de676ce75ed557e79fe6109032209bb8e25166c967fe170"
	runc130AMD64SHA256 = "028986516ab5646370edce981df2d8e8a8d12188deaf837142a02097000ae2f2"
	runc130ARM64SHA256 = "85c5e4e4f72e442c8c17bac07527cd4f961ee48e4f2b71797f7533c94f4a52b9"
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
	arches := []struct {
		machine    string
		wantCode   int
		wantCall   string
		wantOutput string
	}{
		{
			machine: "x86_64",
			wantCall: url + "amd64|" + runc161AMD64SHA256 + "|" +
				runc123AMD64SHA256 + " " + runc126AMD64SHA256 + " " + runc130AMD64SHA256 + "|/usr/local/sbin/runc",
		},
		{
			machine: "aarch64",
			wantCall: url + "arm64|" + runc161ARM64SHA256 + "|" +
				runc123ARM64SHA256 + " " + runc126ARM64SHA256 + " " + runc130ARM64SHA256 + "|/usr/local/sbin/runc",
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
				if a.wantCall == "" {
					_, err := os.Stat(calls)
					assert.True(t, os.IsNotExist(err), "holodeck_install_runc must not run")
					return
				}
				got, err := os.ReadFile(calls) //nolint:gosec // G304: calls is in t.TempDir
				require.NoError(t, err)
				lines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
				require.Len(t, lines, 2, "the call and its existing work directory")
				assert.Equal(t, a.wantCall, lines[0])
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
			name:         "unknown existing binary stops the install unchanged",
			served:       release,
			existing:     writeDest(foreign, 0o755),
			wantCode:     5,
			wantOutput:   "[ERROR] [containerd] Unexpected runc at DEST (sha256 " + fixtureSHA256(foreign) + "): not a runc release holodeck recognizes\n",
			wantDest:     foreign,
			wantMode:     0o755,
			wantRequests: 0,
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

			res := runShell(t, work, []string{fx.caEnv}, fn+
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
				got, err := os.ReadFile(dest) //nolint:gosec // G304: dest is in t.TempDir
				require.NoError(t, err)
				assert.Equal(t, tc.wantDest, got)
				info, err := os.Lstat(dest)
				require.NoError(t, err)
				assert.Equal(t, tc.wantMode, info.Mode().Perm())
			}
			entries, err := os.ReadDir(binDir)
			require.NoError(t, err)
			for _, e := range entries {
				assert.NotContains(t, e.Name(), "holodeck-new", "no staged file left next to dest")
			}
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
