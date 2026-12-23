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

// dryrunHosts are the servers of one dryrun route; bastion is nil on a direct
// route.
type dryrunHosts struct {
	target, bastion *sshtest.Server
	other           ssh.PublicKey // a host key neither server presents
}

// TestDryrunAppliesKnownHostsPolicy runs the dryrun of an ssh-provider
// environment against in-process SSH servers, directly and through a bastion,
// and checks that the connection check takes the route create takes and
// applies the environment's knownHostsPolicy on every hop: it may record a
// host key only when the policy allows it.
func TestDryrunAppliesKnownHostsPolicy(t *testing.T) {
	line := func(addr string, key ssh.PublicKey) string {
		return knownhosts.Line([]string{knownhosts.Normalize(addr)}, key)
	}
	targetLine := func(h dryrunHosts) string { return line(h.target.Addr(), h.target.HostKey()) }
	bastionLine := func(h dryrunHosts) string { return line(h.bastion.Addr(), h.bastion.HostKey()) }
	none := func(dryrunHosts) []string { return nil }
	cases := []struct {
		name       string
		policy     string
		viaBastion bool
		pinned     func(h dryrunHosts) []string // known_hosts before the run
		wantErr    func(h dryrunHosts) string   // "" means the dryrun succeeds
		wantKnown  func(h dryrunHosts) []string // known_hosts after the run
		// targetDials and bastionDials are the numbers of connections the
		// target and the bastion accept. A rejected host key ends the check
		// at the first of its 20 attempts.
		targetDials, bastionDials int
	}{
		{
			name:   "strict rejects an unknown host key without recording it",
			policy: "strict",
			pinned: none,
			wantErr: func(h dryrunHosts) string {
				return fmt.Sprintf("unknown host %s rejected by strict host-key policy", h.target.Addr())
			},
			wantKnown:   none,
			targetDials: 1,
		},
		{
			name:        "strict accepts the recorded host key",
			policy:      "strict",
			pinned:      func(h dryrunHosts) []string { return []string{targetLine(h)} },
			wantErr:     func(dryrunHosts) string { return "" },
			wantKnown:   func(h dryrunHosts) []string { return []string{targetLine(h)} },
			targetDials: 1,
		},
		{
			name:        "off skips host key verification",
			policy:      "off",
			pinned:      func(h dryrunHosts) []string { return []string{line(h.target.Addr(), h.other)} },
			wantErr:     func(dryrunHosts) string { return "" },
			wantKnown:   func(h dryrunHosts) []string { return []string{line(h.target.Addr(), h.other)} },
			targetDials: 1,
		},
		{
			name:        "without a policy records an unknown host key",
			pinned:      none,
			wantErr:     func(dryrunHosts) string { return "" },
			wantKnown:   func(h dryrunHosts) []string { return []string{targetLine(h)} },
			targetDials: 1,
		},
		{
			name:         "bastion without a policy reaches the target through the bastion",
			viaBastion:   true,
			pinned:       none,
			wantErr:      func(dryrunHosts) string { return "" },
			wantKnown:    func(h dryrunHosts) []string { return []string{bastionLine(h), targetLine(h)} },
			targetDials:  1,
			bastionDials: 1,
		},
		{
			name:       "bastion strict rejects an unknown bastion host key",
			policy:     "strict",
			viaBastion: true,
			pinned:     func(h dryrunHosts) []string { return []string{targetLine(h)} },
			wantErr: func(h dryrunHosts) string {
				return fmt.Sprintf("unknown host %s rejected by strict host-key policy", h.bastion.Addr())
			},
			wantKnown:    func(h dryrunHosts) []string { return []string{targetLine(h)} },
			targetDials:  0,
			bastionDials: 1,
		},
		{
			name:         "bastion strict accepts the recorded host keys",
			policy:       "strict",
			viaBastion:   true,
			pinned:       func(h dryrunHosts) []string { return []string{bastionLine(h), targetLine(h)} },
			wantErr:      func(dryrunHosts) string { return "" },
			wantKnown:    func(h dryrunHosts) []string { return []string{bastionLine(h), targetLine(h)} },
			targetDials:  1,
			bastionDials: 1,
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
			h := dryrunHosts{target: sshtest.NewServer(t, pub), other: other}
			if tc.viaBastion {
				h.bastion = sshtest.NewServer(t, pub, sshtest.WithForwarding())
			}
			if pinned := tc.pinned(h); len(pinned) > 0 {
				require.NoError(t, os.MkdirAll(filepath.Dir(knownHostsPath), 0o700))
				require.NoError(t, os.WriteFile(knownHostsPath, []byte(strings.Join(pinned, "\n")+"\n"), 0o600))
			}

			opts := &options{}
			opts.cfg.Name = "hostkey"
			opts.cfg.Spec.Provider = v1alpha1.ProviderSSH
			opts.cfg.Spec.HostUrl = h.target.Addr()
			opts.cfg.Spec.Username = "tester"
			opts.cfg.Spec.PrivateKey = keyPath
			if tc.policy != "" || tc.viaBastion {
				opts.cfg.Spec.SSHConfig = &v1alpha1.SSHConfig{KnownHostsPolicy: tc.policy}
			}
			if tc.viaBastion {
				opts.cfg.Spec.SSHConfig.Bastion = &v1alpha1.BastionConfig{Host: h.bastion.Addr()}
			}

			err = command{log: logger.NewLogger()}.run(opts)

			if want := tc.wantErr(h); want != "" {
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
			assert.ElementsMatch(t, tc.wantKnown(h), known)
			assert.Equal(t, tc.targetDials, h.target.Connections(), "connections the target accepted")
			if h.bastion != nil {
				assert.Equal(t, tc.bastionDials, h.bastion.Connections(), "connections the bastion accepted")
				assert.Equal(t, tc.targetDials, h.bastion.Forwards(), "target connections the bastion forwarded")
			}
		})
	}
}
