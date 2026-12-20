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

package dryrun

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/sshutil/sshtest"
)

// TestDryrunAppliesKnownHostsPolicy runs the dryrun of an ssh-provider
// environment against an in-process SSH server and checks that the connection
// check applies the environment's knownHostsPolicy: it may record a host key
// only when the policy allows it.
func TestDryrunAppliesKnownHostsPolicy(t *testing.T) {
	line := func(addr string, key ssh.PublicKey) string {
		return knownhosts.Line([]string{knownhosts.Normalize(addr)}, key)
	}
	cases := []struct {
		name      string
		policy    string
		pinned    func(addr string, real, other ssh.PublicKey) []string // known_hosts before the run
		wantErr   func(addr string) string                              // "" means the dryrun succeeds
		wantKnown func(addr string, real, other ssh.PublicKey) []string // known_hosts after the run
	}{
		{
			name:   "strict rejects an unknown host key without recording it",
			policy: "strict",
			pinned: func(string, ssh.PublicKey, ssh.PublicKey) []string { return nil },
			wantErr: func(addr string) string {
				return fmt.Sprintf("unknown host %s rejected by strict host-key policy", addr)
			},
			wantKnown: func(string, ssh.PublicKey, ssh.PublicKey) []string { return nil },
		},
		{
			name:      "strict accepts the recorded host key",
			policy:    "strict",
			pinned:    func(addr string, real, _ ssh.PublicKey) []string { return []string{line(addr, real)} },
			wantErr:   func(string) string { return "" },
			wantKnown: func(addr string, real, _ ssh.PublicKey) []string { return []string{line(addr, real)} },
		},
		{
			name:      "off skips host key verification",
			policy:    "off",
			pinned:    func(addr string, _, other ssh.PublicKey) []string { return []string{line(addr, other)} },
			wantErr:   func(string) string { return "" },
			wantKnown: func(addr string, _, other ssh.PublicKey) []string { return []string{line(addr, other)} },
		},
		{
			name:      "without a policy records an unknown host key",
			pinned:    func(string, ssh.PublicKey, ssh.PublicKey) []string { return nil },
			wantErr:   func(string) string { return "" },
			wantKnown: func(addr string, real, _ ssh.PublicKey) []string { return []string{line(addr, real)} },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
			userCache, err := os.UserCacheDir()
			require.NoError(t, err)
			knownHostsPath := filepath.Join(userCache, "holodeck", "known_hosts")

			keyPath, pub := sshtest.GenerateKey(t)
			_, other := sshtest.GenerateKey(t)
			srv := sshtest.NewServer(t, pub)
			addr := srv.Addr()
			if pinned := tc.pinned(addr, srv.HostKey(), other); len(pinned) > 0 {
				require.NoError(t, os.MkdirAll(filepath.Dir(knownHostsPath), 0o700))
				require.NoError(t, os.WriteFile(knownHostsPath, []byte(strings.Join(pinned, "\n")+"\n"), 0o600))
			}

			opts := &options{}
			opts.cfg.Name = "hostkey"
			opts.cfg.Spec.Provider = v1alpha1.ProviderSSH
			opts.cfg.Spec.HostUrl = addr
			opts.cfg.Spec.Username = "tester"
			opts.cfg.Spec.PrivateKey = keyPath
			if tc.policy != "" {
				opts.cfg.Spec.SSHConfig = &v1alpha1.SSHConfig{KnownHostsPolicy: tc.policy}
			}

			err = command{log: logger.NewLogger()}.run(opts)

			if want := tc.wantErr(addr); want != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), want)
			} else {
				require.NoError(t, err)
			}
			var known []string
			if b, err := os.ReadFile(knownHostsPath); err == nil { //nolint:gosec // test fixture path
				for _, l := range strings.Split(string(b), "\n") {
					if l != "" {
						known = append(known, l)
					}
				}
			} else {
				require.ErrorIs(t, err, os.ErrNotExist)
			}
			assert.ElementsMatch(t, tc.wantKnown(addr, srv.HostKey(), other), known)
		})
	}
}
