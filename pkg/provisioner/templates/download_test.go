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
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// downloadVerifiedFuncs returns holodeck_download_verified with the
// holodeck_retry it uses, and a sleep that returns at once so retries do not
// slow the test.
func downloadVerifiedFuncs(t *testing.T) string {
	t.Helper()
	return extractShellFunc(t, CommonFunctions, "holodeck_retry") +
		extractShellFunc(t, CommonFunctions, "holodeck_download_verified") +
		"sleep() { :; }\n"
}

// dropFirst closes the connection of the first request counted by calls
// without a response, as a dropped connection during a large download does,
// and serves payload to later ones.
func dropFirst(w http.ResponseWriter, calls *atomic.Int32, payload []byte) {
	if calls.Add(1) == 1 {
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = conn.Close()
			return
		}
		http.Error(w, "cannot drop the connection", http.StatusInternalServerError)
		return
	}
	_, _ = w.Write(payload)
}

func TestHolodeckDownloadVerified(t *testing.T) {
	fn := downloadVerifiedFuncs(t)

	payload := []byte("#!/bin/sh\necho verified input\n")
	sum := sha256.Sum256(payload)
	want := hex.EncodeToString(sum[:])
	tampered := []byte("#!/bin/sh\necho tampered input\n")
	tamperedSum := sha256.Sum256(tampered)

	var plainRequests atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		plainRequests.Add(1)
		_, _ = w.Write(payload)
	}))
	t.Cleanup(plain.Close)

	var tlsRequests, dropCalls atomic.Int32
	srv, caEnv := newTLSFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tlsRequests.Add(1)
		switch r.URL.Path {
		case "/dropped-once":
			dropFirst(w, &dropCalls, payload)
		case "/input":
			_, _ = w.Write(payload)
		case "/tampered":
			_, _ = w.Write(tampered)
		case "/to-http":
			http.Redirect(w, r, plain.URL+"/input", http.StatusFound)
		case "/to-https":
			http.Redirect(w, r, "/input", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))

	tests := []struct {
		name         string
		url          string
		sha          string
		wantCode     int
		wantOutput   string
		wantFile     bool
		wantRequests int32
	}{
		{name: "verified download", url: srv.URL + "/input", sha: want, wantFile: true, wantRequests: 1},
		{name: "sha256 prefix accepted", url: srv.URL + "/input", sha: "sha256:" + want, wantFile: true, wantRequests: 1},
		{name: "upper-case digest accepted", url: srv.URL + "/input", sha: strings.ToUpper(want), wantFile: true, wantRequests: 1},
		{name: "HTTPS redirect followed", url: srv.URL + "/to-https", sha: want, wantFile: true, wantRequests: 2},
		{name: "dropped connection retried", url: srv.URL + "/dropped-once", sha: want, wantFile: true, wantRequests: 2},
		{
			name: "tampered payload removed", url: srv.URL + "/tampered", sha: want,
			wantCode:     5,
			wantOutput:   srv.URL + "/tampered has sha256 " + hex.EncodeToString(tamperedSum[:]) + ", expected " + want + "\n",
			wantRequests: 1,
		},
		{
			name: "missing file", url: srv.URL + "/missing", sha: want,
			wantCode: 3, wantOutput: "Failed to download " + srv.URL + "/missing\n", wantRequests: 3,
		},
		{
			name: "redirect to plain HTTP refused", url: srv.URL + "/to-http", sha: want,
			wantCode: 3, wantOutput: "Failed to download " + srv.URL + "/to-http\n", wantRequests: 3,
		},
		{
			name: "plain HTTP URL refused", url: plain.URL + "/input", sha: want,
			wantCode: 3, wantOutput: "Failed to download " + plain.URL + "/input\n",
		},
		{
			name: "empty digest refused before download", url: srv.URL + "/input", sha: "",
			wantCode: 2, wantOutput: "Invalid SHA-256 for " + srv.URL + "/input: \n",
		},
		{
			name: "short digest refused before download", url: srv.URL + "/input", sha: "sha256:abc123",
			wantCode: 2, wantOutput: "Invalid SHA-256 for " + srv.URL + "/input: sha256:abc123\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tlsRequests.Store(0)
			plainRequests.Store(0)
			dropCalls.Store(0)
			dir := t.TempDir()
			dest := filepath.Join(dir, "input")
			// A file from an earlier attempt must not survive a failed one.
			require.NoError(t, os.WriteFile(dest, []byte("stale"), 0o600))

			res := runShell(t, dir, []string{caEnv}, fn+
				"COMPONENT=test\n"+
				"holodeck_download_verified '"+tc.url+"' '"+tc.sha+"' '"+dest+"'\n")

			assert.Equal(t, tc.wantCode, res.Code, res.Output)
			if tc.wantOutput != "" {
				assert.True(t, strings.HasSuffix(res.Output, tc.wantOutput), "output %q", res.Output)
			}
			assert.Equal(t, tc.wantRequests, tlsRequests.Load(), "HTTPS requests")
			assert.Zero(t, plainRequests.Load(), "plain HTTP requests")

			got, err := os.ReadFile(dest) //nolint:gosec // G304: dest is in t.TempDir
			if tc.wantFile {
				require.NoError(t, err)
				assert.Equal(t, payload, got)
				return
			}
			assert.True(t, os.IsNotExist(err), "dest must be removed, got %q, %v", got, err)
		})
	}
}
