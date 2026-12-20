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
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
)

const (
	redirectScript = "#!/bin/bash\necho from-redirect-target\n"
	tamperedScript = "#!/bin/bash\necho tampered\n"
)

// countingServer serves body and counts the requests it receives.
type countingServer struct {
	*httptest.Server
	hits atomic.Int32
}

func newCountingServer(t *testing.T, tls bool, body string) *countingServer {
	t.Helper()
	s := &countingServer{}
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s.hits.Add(1)
		_, _ = w.Write([]byte(body))
	})
	if tls {
		s.Server = httptest.NewTLSServer(h)
	} else {
		s.Server = httptest.NewServer(h)
	}
	t.Cleanup(s.Close)
	return s
}

// newRedirector redirects every request to target.
func newRedirector(t *testing.T, tls bool, target string) *httptest.Server {
	t.Helper()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, http.StatusFound)
	})
	var s *httptest.Server
	if tls {
		s = httptest.NewTLSServer(h)
	} else {
		s = httptest.NewServer(h)
	}
	t.Cleanup(s.Close)
	return s
}

func TestFetchURL_HTTPSRedirects(t *testing.T) {
	tests := []struct {
		name       string
		targetTLS  bool
		sameServer bool
		verified   bool
		wantErr    string
	}{
		{
			name:     "HTTPS to HTTP without checksum",
			verified: false,
			wantErr:  "the redirect leaves HTTPS",
		},
		{
			name:     "HTTPS to HTTP with checksum",
			verified: true,
			wantErr:  "the redirect leaves HTTPS",
		},
		{
			name:      "HTTPS to another HTTPS host without checksum",
			targetTLS: true,
			verified:  false,
			wantErr:   "another host, and no checksum to verify the content",
		},
		{
			name:      "HTTPS to another HTTPS host with checksum",
			targetTLS: true,
			verified:  true,
		},
		{
			name:       "HTTPS to another path on the same host without checksum",
			targetTLS:  true,
			sameServer: true,
			verified:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target := newCountingServer(t, tt.targetTLS, redirectScript)
			var start string
			var transport http.RoundTripper
			if tt.sameServer {
				mux := http.NewServeMux()
				mux.HandleFunc("/start", func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, "/script.sh", http.StatusFound)
				})
				mux.HandleFunc("/script.sh", func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte(redirectScript))
				})
				srv := httptest.NewTLSServer(mux)
				t.Cleanup(srv.Close)
				start = srv.URL + "/start"
				transport = srv.Client().Transport
			} else {
				redirector := newRedirector(t, true, target.URL+"/script.sh")
				start = redirector.URL + "/start"
				transport = redirector.Client().Transport
			}

			content, err := fetchURLWith(transport, start, "redirect", tt.verified)
			if tt.wantErr != "" {
				next := target.URL + "/script.sh"
				assert.EqualError(t, err, fmt.Sprintf(
					"custom template %q: failed to fetch %q: Get %q: refusing redirect from %s to %s: %s",
					"redirect", start, next, start, next, tt.wantErr))
				assert.Nil(t, content)
				assert.Equal(t, int32(0), target.hits.Load(), "the redirect target must not be contacted")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, redirectScript, string(content))
		})
	}
}

func TestLoadCustomTemplate_URLRedirectNeedsChecksum(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		checksum string
		wantErr  string
	}{
		{
			name:    "redirect to another host without checksum",
			body:    redirectScript,
			wantErr: "refusing redirect",
		},
		{
			name:     "redirect to another host with matching checksum",
			body:     redirectScript,
			checksum: "sha256:" + sha256Hex([]byte(redirectScript)),
		},
		{
			name:     "redirect to a tampered payload",
			body:     tamperedScript,
			checksum: "sha256:" + sha256Hex([]byte(redirectScript)),
			wantErr: `custom template "redirect": checksum mismatch: expected ` +
				sha256Hex([]byte(redirectScript)) + ", got " + sha256Hex([]byte(tamperedScript)),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target := newCountingServer(t, false, tt.body)
			redirector := newRedirector(t, false, target.URL+"/script.sh")

			content, err := LoadCustomTemplate(v1alpha1.CustomTemplate{
				Name:     "redirect",
				URL:      redirector.URL + "/start",
				Checksum: tt.checksum,
			}, t.TempDir())
			switch tt.wantErr {
			case "":
				require.NoError(t, err)
				assert.Equal(t, redirectScript, string(content))
				return
			case "refusing redirect":
				start, next := redirector.URL+"/start", target.URL+"/script.sh"
				assert.EqualError(t, err, fmt.Sprintf(
					"custom template %q: failed to fetch %q: Get %q: refusing redirect from %s to %s: %s",
					"redirect", start, next, start, next, "another host, and no checksum to verify the content"))
				assert.Equal(t, int32(0), target.hits.Load(), "the redirect target must not be contacted")
			default:
				assert.EqualError(t, err, tt.wantErr)
			}
			assert.Nil(t, content)
		})
	}

	t.Run("no request reaches another host without checksum", func(t *testing.T) {
		target := newCountingServer(t, false, redirectScript)
		redirector := newRedirector(t, false, target.URL+"/script.sh")
		_, err := LoadCustomTemplate(v1alpha1.CustomTemplate{Name: "redirect", URL: redirector.URL}, t.TempDir())
		require.Error(t, err)
		assert.Equal(t, int32(0), target.hits.Load())
	})
}

func TestFetchURL_StopsAfterTenRedirects(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Redirect more than ten times, then serve the script, so a fetch
		// without the limit succeeds instead of failing.
		if hits.Add(1) <= 12 {
			http.Redirect(w, r, "/loop", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte(redirectScript))
	}))
	t.Cleanup(srv.Close)

	start := srv.URL + "/start"
	content, err := fetchURLWith(srv.Client().Transport, start, "loop", false)
	assert.EqualError(t, err, fmt.Sprintf(
		"custom template %q: failed to fetch %q: Get %q: stopped after 10 redirects", "loop", start, "/loop"))
	assert.Nil(t, content)
	assert.Equal(t, int32(10), hits.Load())
}

// TestFetchURL_MultiHopRedirectLeavesHTTPS checks the scheme rule against
// the URL each hop leaves, not the first URL: an HTTP start that redirects
// to HTTPS and then back to HTTP is refused at the second hop.
func TestFetchURL_MultiHopRedirectLeavesHTTPS(t *testing.T) {
	target := newCountingServer(t, false, redirectScript)
	next := target.URL + "/script.sh"
	secure := newRedirector(t, true, next)
	middle := secure.URL + "/middle"
	start := newRedirector(t, false, middle).URL + "/start"

	content, err := fetchURLWith(secure.Client().Transport, start, "multi-hop", true)
	assert.EqualError(t, err, fmt.Sprintf(
		"custom template %q: failed to fetch %q: Get %q: refusing redirect from %s to %s: the redirect leaves HTTPS",
		"multi-hop", start, next, middle, next))
	assert.Nil(t, content)
	assert.Equal(t, int32(0), target.hits.Load(), "the redirect target must not be contacted")
}
