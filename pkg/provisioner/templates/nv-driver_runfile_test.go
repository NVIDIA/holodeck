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
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
)

const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func runfileEnv(url, checksum string) v1alpha1.Environment {
	return v1alpha1.Environment{Spec: v1alpha1.EnvironmentSpec{
		NVIDIADriver: v1alpha1.NVIDIADriver{
			Install: true,
			Source:  v1alpha1.DriverSourceRunfile,
			Runfile: &v1alpha1.DriverRunfileSpec{URL: url, Checksum: checksum},
		},
	}}
}

func TestNewNvDriver_RunfileRequiresHTTPSAndSHA256(t *testing.T) {
	tests := []struct {
		name     string
		url      string
		checksum string
		wantErr  string
	}{
		{
			name:    "missing checksum",
			url:     "https://download.nvidia.com/driver.run",
			wantErr: "nvidia driver: driver runfile source requires 'checksum' (sha256:<64 hex digits>)",
		},
		{
			name:     "malformed checksum",
			url:      "https://download.nvidia.com/driver.run",
			checksum: "sha256:abc123",
			wantErr:  `nvidia driver: driver runfile checksum "sha256:abc123" is not sha256:<64 hex digits>`,
		},
		{
			name:     "plain HTTP URL",
			url:      "http://download.nvidia.com/driver.run",
			checksum: "sha256:" + emptySHA256,
			wantErr:  `nvidia driver: driver runfile url "http://download.nvidia.com/driver.run" must be an https URL with a host`,
		},
		{
			name:     "URL that breaks out of the shell string",
			url:      `https://download.nvidia.com/driver.run"; touch /tmp/x; "`,
			checksum: "sha256:" + emptySHA256,
			wantErr:  `nvidia driver: driver runfile url "https://download.nvidia.com/driver.run\"; touch /tmp/x; \"" contains a quote, backslash, dollar sign, backquote or whitespace`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewNvDriver(runfileEnv(tc.url, tc.checksum))
			require.Error(t, err)
			assert.Equal(t, tc.wantErr, err.Error())
		})
	}
}

func TestNewNvDriver_RunfileChecksumNormalized(t *testing.T) {
	upper := strings.ToUpper(emptySHA256)
	for _, checksum := range []string{emptySHA256, upper, "sha256:" + upper, "SHA256:" + upper} {
		t.Run(checksum, func(t *testing.T) {
			env := runfileEnv("https://download.nvidia.com/driver.run", checksum)
			nvd, err := NewNvDriver(env)
			require.NoError(t, err)
			var buf bytes.Buffer
			require.NoError(t, nvd.Execute(&buf, env))
			assert.Contains(t, buf.String(), "\nRUNFILE_CHECKSUM=\"sha256:"+emptySHA256+"\"\n")
		})
	}
}

// runfileSection returns the RUNFILE_URL and RUNFILE_CHECKSUM assignments of
// a rendered runfile template, followed by its download and install steps:
// from the work directory setup to the verification step.
func runfileSection(t *testing.T, script string) string {
	t.Helper()
	var assigns []string
	for _, line := range strings.Split(script, "\n") {
		if strings.HasPrefix(line, "RUNFILE_URL=") || strings.HasPrefix(line, "RUNFILE_CHECKSUM=") {
			assigns = append(assigns, line)
		}
	}
	require.Len(t, assigns, 2, "rendered script assigns RUNFILE_URL and RUNFILE_CHECKSUM once each")
	start := strings.Index(script, "WORK_DIR=$(mktemp -d)")
	end := strings.Index(script, `holodeck_progress "$COMPONENT" 5 5 "Verifying installation"`)
	require.GreaterOrEqual(t, start, 0, "rendered script has no work directory setup")
	require.Greater(t, end, start, "rendered script has no verification step after the download")
	return strings.Join(assigns, "\n") + "\n" + script[start:end]
}

// TestNvDriver_RunfileSectionVerifiesBeforeInstall runs the rendered download
// and install steps against a local HTTPS server. The installer is a script
// that records its arguments, so a run that must not happen is visible.
func TestNvDriver_RunfileSectionVerifiesBeforeInstall(t *testing.T) {
	installer := []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" > \"$MARK\"\n")
	tampered := []byte("#!/bin/sh\nprintf 'tampered\\n' > \"$MARK\"\n")
	sum := sha256.Sum256(installer)
	checksum := "sha256:" + hex.EncodeToString(sum[:])

	var requests, dropCalls atomic.Int32
	srv, caEnv := newTLSFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.Path {
		case "/driver.run":
			_, _ = w.Write(installer)
		case "/tampered.run":
			_, _ = w.Write(tampered)
		case "/dropped-once.run":
			dropFirst(w, &dropCalls, installer)
		default:
			http.NotFound(w, r)
		}
	}))
	fns := downloadVerifiedFuncs(t)

	tests := []struct {
		name         string
		path         string
		wantCode     int
		wantMark     string // empty: the installer must not run
		wantRequests int32
	}{
		{name: "verified runfile is installed", path: "/driver.run", wantMark: "--silent --dkms\n", wantRequests: 1},
		{name: "dropped connection is retried", path: "/dropped-once.run", wantMark: "--silent --dkms\n", wantRequests: 2},
		{name: "tampered runfile is not run", path: "/tampered.run", wantCode: 5, wantRequests: 1},
		{name: "missing runfile is not run", path: "/missing.run", wantCode: 3, wantRequests: 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			requests.Store(0)
			dropCalls.Store(0)
			env := runfileEnv(srv.URL+tc.path, checksum)
			nvd, err := NewNvDriver(env)
			require.NoError(t, err)
			var buf bytes.Buffer
			require.NoError(t, nvd.Execute(&buf, env))

			dir := t.TempDir()
			mark := filepath.Join(dir, "installer-ran")
			res := runShell(t, dir, []string{caEnv, "MARK=" + mark, "TMPDIR=" + dir},
				fns+"COMPONENT=nvidia-driver\n"+runfileSection(t, buf.String()))

			assert.Equal(t, tc.wantCode, res.Code, res.Output)
			assert.Equal(t, tc.wantRequests, requests.Load(), "requests to the fixture server")
			got, err := os.ReadFile(mark) //nolint:gosec // G304: mark is in t.TempDir
			if tc.wantMark == "" {
				assert.True(t, os.IsNotExist(err), "installer must not run, it wrote %q", got)
				return
			}
			require.NoError(t, err, res.Output)
			assert.Equal(t, tc.wantMark, string(got))
		})
	}
}
