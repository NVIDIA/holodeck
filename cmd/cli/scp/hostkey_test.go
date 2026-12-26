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

package scp

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	"github.com/NVIDIA/holodeck/pkg/sshutil/sshtest"
)

const hostKeyInstanceID = "0a1b2c3d"

// TestCopyAppliesKnownHostsPolicy uploads a file through the scp command and
// checks that the connection applies the knownHostsPolicy of the environment
// on a direct route and through a bastion.
func TestCopyAppliesKnownHostsPolicy(t *testing.T) {
	cases := []struct {
		name       string
		viaBastion bool
		policy     string
		pinTarget  bool // record the target's real host key before the copy
		pinBastion bool // record the bastion's real host key before the copy
		wantErr    func(target, bastion string) string
		// targetDials and bastionDials are the numbers of connections the
		// target and the bastion accept. A rejected host key ends the dial at
		// the first of the CLI's 3 attempts.
		targetDials, bastionDials int
	}{
		{
			name:        "direct strict rejects an unknown host key",
			policy:      "strict",
			targetDials: 1,
			wantErr: func(target, _ string) string {
				return fmt.Sprintf("unknown host %s rejected by strict host-key policy", target)
			},
		},
		{
			name:        "direct strict accepts the recorded host key",
			policy:      "strict",
			pinTarget:   true,
			targetDials: 1,
		},
		{
			name:        "direct without a policy accepts an unknown host key",
			targetDials: 1,
		},
		{
			name:    "an invalid knownHostsPolicy is refused before dialing",
			policy:  "Strict",
			wantErr: func(string, string) string { return `invalid knownHostsPolicy "Strict"` },
		},
		{
			name:         "bastion strict rejects an unknown bastion host key",
			viaBastion:   true,
			policy:       "strict",
			pinTarget:    true,
			bastionDials: 1,
			wantErr: func(_, bastion string) string {
				return fmt.Sprintf("unknown host %s rejected by strict host-key policy", bastion)
			},
		},
		{
			name:         "bastion strict accepts the recorded host keys",
			viaBastion:   true,
			policy:       "strict",
			pinTarget:    true,
			pinBastion:   true,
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
			target := sshtest.NewServer(t, pub, sshtest.WithSFTP())
			cfg := &v1alpha1.SSHConfig{KnownHostsPolicy: tc.policy}
			var bastion *sshtest.Server
			bastionAddr := ""
			if tc.viaBastion {
				bastion = sshtest.NewServer(t, pub, sshtest.WithForwarding())
				bastionAddr = bastion.Addr()
				cfg.Bastion = &v1alpha1.BastionConfig{Host: bastionAddr}
			}

			var pinned string
			if tc.pinTarget {
				pinned += knownhosts.Line([]string{knownhosts.Normalize(target.Addr())}, target.HostKey()) + "\n"
			}
			if tc.pinBastion {
				pinned += knownhosts.Line([]string{knownhosts.Normalize(bastionAddr)}, bastion.HostKey()) + "\n"
			}
			if pinned != "" {
				require.NoError(t, os.MkdirAll(filepath.Dir(knownHostsPath), 0o700))
				require.NoError(t, os.WriteFile(knownHostsPath, []byte(pinned), 0o600))
			}

			var env v1alpha1.Environment
			env.Spec.Provider = v1alpha1.ProviderSSH
			env.Spec.HostUrl = target.Addr()
			env.Spec.Username = "tester"
			env.Spec.PrivateKey = keyPath
			env.Spec.SSHConfig = cfg
			data, err := jyaml.MarshalYAML(env)
			require.NoError(t, err)
			cacheDir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(cacheDir, hostKeyInstanceID+".yaml"), data, 0o600))

			work := t.TempDir()
			src := filepath.Join(work, "src.txt")
			require.NoError(t, os.WriteFile(src, []byte("host-key-payload"), 0o600))
			dst := filepath.Join(work, "remote", "dst.txt")

			m := command{log: logger.NewLogger(), cachePath: cacheDir}
			err = m.run(src, hostKeyInstanceID+":"+dst)

			assert.Equal(t, tc.targetDials, target.Connections(), "connections the target accepted")
			if bastion != nil {
				assert.Equal(t, tc.bastionDials, bastion.Connections(), "connections the bastion accepted")
				assert.Equal(t, tc.targetDials, bastion.Forwards(), "target connections the bastion forwarded")
			}
			if tc.wantErr != nil {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr(target.Addr(), bastionAddr))
				assert.NoFileExists(t, dst, "nothing may be copied to a rejected host")
				return
			}
			require.NoError(t, err)
			got, err := os.ReadFile(dst) //nolint:gosec // test fixture path
			require.NoError(t, err)
			assert.Equal(t, "host-key-payload", string(got))
		})
	}
}
