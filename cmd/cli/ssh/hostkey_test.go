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

package ssh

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
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	"github.com/NVIDIA/holodeck/pkg/sshutil/sshtest"
)

const testInstanceID = "0a1b2c3d"

// isolateKnownHosts points the user cache directory at a fresh location and
// returns the holodeck known_hosts path inside it.
func isolateKnownHosts(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	cacheDir, err := os.UserCacheDir()
	require.NoError(t, err)
	return filepath.Join(cacheDir, "holodeck", "known_hosts")
}

// knownHostsLine is the known_hosts entry for key at addr, built with the
// knownhosts package rather than the code under test.
func knownHostsLine(addr string, key ssh.PublicKey) string {
	return knownhosts.Line([]string{knownhosts.Normalize(addr)}, key)
}

func writeKnownHosts(t *testing.T, path string, lines []string) {
	t.Helper()
	if len(lines) == 0 {
		return
	}
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
}

func readKnownHosts(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // test fixture path
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	var lines []string
	for _, l := range strings.Split(string(b), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// writeInstance records an ssh-provider environment for testInstanceID in a
// fresh cache directory and returns that directory.
func writeInstance(t *testing.T, hostURL, keyPath string, cfg *v1alpha1.SSHConfig) string {
	t.Helper()
	var env v1alpha1.Environment
	env.Name = "hostkey"
	env.Spec.Provider = v1alpha1.ProviderSSH
	env.Spec.HostUrl = hostURL
	env.Spec.Username = "tester"
	env.Spec.PrivateKey = keyPath
	env.Spec.SSHConfig = cfg
	data, err := jyaml.MarshalYAML(env)
	require.NoError(t, err)
	cacheDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, testInstanceID+".yaml"), data, 0o600))
	return cacheDir
}

// hosts are the servers of one test route; bastion is nil on a direct route.
type hosts struct {
	target, bastion *sshtest.Server
	other           ssh.PublicKey // a host key neither server presents
}

// TestRunCommandAppliesKnownHostsPolicy runs a remote command through the ssh
// command for each knownHostsPolicy on a direct route and through a bastion,
// and checks which host keys are accepted, rejected and recorded.
func TestRunCommandAppliesKnownHostsPolicy(t *testing.T) {
	strict := func(h hosts) *v1alpha1.SSHConfig {
		cfg := &v1alpha1.SSHConfig{KnownHostsPolicy: "strict"}
		if h.bastion != nil {
			cfg.Bastion = &v1alpha1.BastionConfig{Host: h.bastion.Addr()}
		}
		return cfg
	}
	target := func(h hosts) string { return h.target.Addr() }
	bastion := func(h hosts) string { return h.bastion.Addr() }

	cases := []struct {
		name       string
		viaBastion bool
		cfg        func(h hosts) *v1alpha1.SSHConfig
		pinned     func(h hosts) []string // known_hosts before the run
		wantErr    func(h hosts) string   // "" means the command succeeds
		wantKnown  func(h hosts) []string // known_hosts after the run
		// bastionRefusesKey makes the bastion authorize a different client
		// key, a failure that a retry may outlast.
		bastionRefusesKey bool
		// targetDials is the number of connections the target accepts and
		// bastionDials the number the bastion accepts. The CLI makes up to 3
		// attempts and dials the bastion once per attempt until the bastion
		// hop succeeds; later attempts reuse that hop. A rejected host key
		// ends the dial at the first attempt.
		targetDials, bastionDials int
	}{
		{
			name:        "direct strict rejects an unknown host key",
			targetDials: 1,
			cfg:         strict,
			pinned:      func(hosts) []string { return nil },
			wantErr: func(h hosts) string {
				return fmt.Sprintf("unknown host %s rejected by strict host-key policy", target(h))
			},
			wantKnown: func(hosts) []string { return nil },
		},
		{
			name:        "direct strict rejects a changed host key",
			targetDials: 1,
			cfg:         strict,
			pinned:      func(h hosts) []string { return []string{knownHostsLine(target(h), h.other)} },
			wantErr:     func(h hosts) string { return fmt.Sprintf("host key mismatch for %s", target(h)) },
			wantKnown:   func(h hosts) []string { return []string{knownHostsLine(target(h), h.other)} },
		},
		{
			name:        "direct strict accepts the recorded host key",
			targetDials: 1,
			cfg:         strict,
			pinned:      func(h hosts) []string { return []string{knownHostsLine(target(h), h.target.HostKey())} },
			wantErr:     func(hosts) string { return "" },
			wantKnown:   func(h hosts) []string { return []string{knownHostsLine(target(h), h.target.HostKey())} },
		},
		{
			name:        "direct without sshConfig records an unknown host key",
			targetDials: 1,
			cfg:         func(hosts) *v1alpha1.SSHConfig { return nil },
			pinned:      func(hosts) []string { return nil },
			wantErr:     func(hosts) string { return "" },
			wantKnown:   func(h hosts) []string { return []string{knownHostsLine(target(h), h.target.HostKey())} },
		},
		{
			name:        "direct accept-new rejects a changed host key",
			targetDials: 1,
			cfg:         func(hosts) *v1alpha1.SSHConfig { return &v1alpha1.SSHConfig{KnownHostsPolicy: "accept-new"} },
			pinned:      func(h hosts) []string { return []string{knownHostsLine(target(h), h.other)} },
			wantErr:     func(h hosts) string { return fmt.Sprintf("host key mismatch for %s", target(h)) },
			wantKnown:   func(h hosts) []string { return []string{knownHostsLine(target(h), h.other)} },
		},
		{
			name:        "direct off skips host key verification",
			targetDials: 1,
			cfg:         func(hosts) *v1alpha1.SSHConfig { return &v1alpha1.SSHConfig{KnownHostsPolicy: "off"} },
			pinned:      func(h hosts) []string { return []string{knownHostsLine(target(h), h.other)} },
			wantErr:     func(hosts) string { return "" },
			wantKnown:   func(h hosts) []string { return []string{knownHostsLine(target(h), h.other)} },
		},
		{
			name:        "an invalid knownHostsPolicy is refused before dialing",
			targetDials: 0,
			cfg:         func(hosts) *v1alpha1.SSHConfig { return &v1alpha1.SSHConfig{KnownHostsPolicy: "Strict"} },
			pinned:      func(hosts) []string { return nil },
			wantErr:     func(hosts) string { return `invalid knownHostsPolicy "Strict"` },
			wantKnown:   func(hosts) []string { return nil },
		},
		{
			name:         "bastion strict rejects an unknown bastion host key",
			targetDials:  0,
			bastionDials: 1,
			viaBastion:   true,
			cfg:          strict,
			pinned:       func(h hosts) []string { return []string{knownHostsLine(target(h), h.target.HostKey())} },
			wantErr: func(h hosts) string {
				return fmt.Sprintf("unknown host %s rejected by strict host-key policy", bastion(h))
			},
			wantKnown: func(h hosts) []string { return []string{knownHostsLine(target(h), h.target.HostKey())} },
		},
		{
			name:         "bastion strict rejects a changed bastion host key",
			targetDials:  0,
			bastionDials: 1,
			viaBastion:   true,
			cfg:          strict,
			pinned: func(h hosts) []string {
				return []string{knownHostsLine(bastion(h), h.other), knownHostsLine(target(h), h.target.HostKey())}
			},
			wantErr: func(h hosts) string { return fmt.Sprintf("host key mismatch for %s", bastion(h)) },
			wantKnown: func(h hosts) []string {
				return []string{knownHostsLine(bastion(h), h.other), knownHostsLine(target(h), h.target.HostKey())}
			},
		},
		{
			name:         "bastion strict rejects an unknown target host key",
			targetDials:  1,
			bastionDials: 1,
			viaBastion:   true,
			cfg:          strict,
			pinned:       func(h hosts) []string { return []string{knownHostsLine(bastion(h), h.bastion.HostKey())} },
			wantErr: func(h hosts) string {
				return fmt.Sprintf("unknown host %s rejected by strict host-key policy", target(h))
			},
			wantKnown: func(h hosts) []string { return []string{knownHostsLine(bastion(h), h.bastion.HostKey())} },
		},
		{
			name:         "bastion strict rejects a changed target host key",
			targetDials:  1,
			bastionDials: 1,
			viaBastion:   true,
			cfg:          strict,
			pinned: func(h hosts) []string {
				return []string{knownHostsLine(bastion(h), h.bastion.HostKey()), knownHostsLine(target(h), h.other)}
			},
			wantErr: func(h hosts) string { return fmt.Sprintf("host key mismatch for %s", target(h)) },
			wantKnown: func(h hosts) []string {
				return []string{knownHostsLine(bastion(h), h.bastion.HostKey()), knownHostsLine(target(h), h.other)}
			},
		},
		{
			name:         "bastion strict accepts the recorded host keys",
			targetDials:  1,
			bastionDials: 1,
			viaBastion:   true,
			cfg:          strict,
			pinned: func(h hosts) []string {
				return []string{knownHostsLine(bastion(h), h.bastion.HostKey()), knownHostsLine(target(h), h.target.HostKey())}
			},
			wantErr: func(hosts) string { return "" },
			wantKnown: func(h hosts) []string {
				return []string{knownHostsLine(bastion(h), h.bastion.HostKey()), knownHostsLine(target(h), h.target.HostKey())}
			},
		},
		{
			name:         "bastion without a policy records both host keys",
			targetDials:  1,
			bastionDials: 1,
			viaBastion:   true,
			cfg: func(h hosts) *v1alpha1.SSHConfig {
				return &v1alpha1.SSHConfig{Bastion: &v1alpha1.BastionConfig{Host: h.bastion.Addr()}}
			},
			pinned:  func(hosts) []string { return nil },
			wantErr: func(hosts) string { return "" },
			wantKnown: func(h hosts) []string {
				return []string{knownHostsLine(bastion(h), h.bastion.HostKey()), knownHostsLine(target(h), h.target.HostKey())}
			},
		},
		{
			name:         "bastion accept-new records an unknown target host key",
			targetDials:  1,
			bastionDials: 1,
			viaBastion:   true,
			cfg: func(h hosts) *v1alpha1.SSHConfig {
				return &v1alpha1.SSHConfig{KnownHostsPolicy: "accept-new", Bastion: &v1alpha1.BastionConfig{Host: h.bastion.Addr()}}
			},
			pinned:  func(h hosts) []string { return []string{knownHostsLine(bastion(h), h.bastion.HostKey())} },
			wantErr: func(hosts) string { return "" },
			wantKnown: func(h hosts) []string {
				return []string{knownHostsLine(bastion(h), h.bastion.HostKey()), knownHostsLine(target(h), h.target.HostKey())}
			},
		},
		{
			name:         "bastion accept-new rejects a changed bastion host key",
			targetDials:  0,
			bastionDials: 1,
			viaBastion:   true,
			cfg: func(h hosts) *v1alpha1.SSHConfig {
				return &v1alpha1.SSHConfig{KnownHostsPolicy: "accept-new", Bastion: &v1alpha1.BastionConfig{Host: h.bastion.Addr()}}
			},
			pinned:    func(h hosts) []string { return []string{knownHostsLine(bastion(h), h.other)} },
			wantErr:   func(h hosts) string { return fmt.Sprintf("host key mismatch for %s", bastion(h)) },
			wantKnown: func(h hosts) []string { return []string{knownHostsLine(bastion(h), h.other)} },
		},
		{
			name:         "bastion off skips host key verification on both hops",
			targetDials:  1,
			bastionDials: 1,
			viaBastion:   true,
			cfg: func(h hosts) *v1alpha1.SSHConfig {
				return &v1alpha1.SSHConfig{KnownHostsPolicy: "off", Bastion: &v1alpha1.BastionConfig{Host: h.bastion.Addr()}}
			},
			pinned: func(h hosts) []string {
				return []string{knownHostsLine(bastion(h), h.other), knownHostsLine(target(h), h.other)}
			},
			wantErr: func(hosts) string { return "" },
			wantKnown: func(h hosts) []string {
				return []string{knownHostsLine(bastion(h), h.other), knownHostsLine(target(h), h.other)}
			},
		},
		{
			name:              "bastion that refuses the key is dialed once per attempt",
			viaBastion:        true,
			bastionRefusesKey: true,
			targetDials:       0,
			bastionDials:      3,
			cfg: func(h hosts) *v1alpha1.SSHConfig {
				return &v1alpha1.SSHConfig{Bastion: &v1alpha1.BastionConfig{Host: h.bastion.Addr()}}
			},
			pinned:    func(hosts) []string { return nil },
			wantErr:   func(hosts) string { return "unable to authenticate" },
			wantKnown: func(h hosts) []string { return []string{knownHostsLine(bastion(h), h.bastion.HostKey())} },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			knownHostsPath := isolateKnownHosts(t)
			keyPath, pub := sshtest.GenerateKey(t)
			_, other := sshtest.GenerateKey(t)
			h := hosts{target: sshtest.NewServer(t, pub, sshtest.WithExecOutput("hi\n")), other: other}
			if tc.viaBastion {
				authorized := pub
				if tc.bastionRefusesKey {
					authorized = other
				}
				h.bastion = sshtest.NewServer(t, authorized, sshtest.WithForwarding())
			}
			writeKnownHosts(t, knownHostsPath, tc.pinned(h))
			m := command{log: logger.NewLogger(), cachePath: writeInstance(t, h.target.Addr(), keyPath, tc.cfg(h))}

			err := m.run(testInstanceID, []string{"true"})

			if want := tc.wantErr(h); want != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), want)
			} else {
				require.NoError(t, err)
			}
			assert.ElementsMatch(t, tc.wantKnown(h), readKnownHosts(t, knownHostsPath))
			assert.Equal(t, tc.targetDials, h.target.Connections(), "connections the target accepted")
			if h.bastion == nil {
				return
			}
			assert.Equal(t, tc.bastionDials, h.bastion.Connections(), "connections the bastion accepted")
			// Every target connection goes through the bastion.
			assert.Equal(t, tc.targetDials, h.bastion.Forwards(), "target connections the bastion forwarded")
		})
	}
}

// TestInteractiveSSHAppliesKnownHostsPolicy checks the host-key options and
// the bastion route the interactive session passes to the system ssh client.
// A stub ssh on PATH records its arguments.
func TestInteractiveSSHAppliesKnownHostsPolicy(t *testing.T) {
	cases := []struct {
		name    string
		cfg     *v1alpha1.SSHConfig
		want    string // StrictHostKeyChecking value; "" means ssh must not run
		devNull bool   // whether UserKnownHostsFile is /dev/null instead of holodeck's file
		// proxy is the ProxyCommand ssh must receive, given holodeck's
		// known_hosts path; nil means none.
		proxy   func(knownHosts string) string
		wantErr string
		// cacheHome replaces the default XDG_CACHE_HOME, /home/tester/.cache.
		cacheHome string
		// knownHosts, when set, is the UserKnownHostsFile value ssh must
		// receive instead of the plain path.
		knownHosts string
		// keyPath replaces the target key, /keys/id_test.
		keyPath string
		// identity, when set, is the arguments that must pass the target key
		// to ssh instead of -i and the key path.
		identity []string
	}{
		{name: "without sshConfig", cfg: nil, want: "accept-new"},
		{name: "accept-new", cfg: &v1alpha1.SSHConfig{KnownHostsPolicy: "accept-new"}, want: "accept-new"},
		{name: "strict", cfg: &v1alpha1.SSHConfig{KnownHostsPolicy: "strict"}, want: "yes"},
		{name: "off", cfg: &v1alpha1.SSHConfig{KnownHostsPolicy: "off"}, want: "no", devNull: true},
		{name: "invalid", cfg: &v1alpha1.SSHConfig{KnownHostsPolicy: "Strict"}, wantErr: `invalid knownHostsPolicy "Strict"`},
		{
			name: "bastion with the target's user and key",
			cfg:  &v1alpha1.SSHConfig{KnownHostsPolicy: "strict", Bastion: &v1alpha1.BastionConfig{Host: "203.0.113.9"}},
			want: "yes",
			proxy: func(kh string) string {
				return "ssh -i /keys/id_test -p 22 -l tester -o StrictHostKeyChecking=yes -o UserKnownHostsFile=" + kh +
					" -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9"
			},
		},
		{
			name: "bastion with its own user, key and port",
			cfg: &v1alpha1.SSHConfig{Bastion: &v1alpha1.BastionConfig{
				Host: "203.0.113.9:2222", Username: "jump", PrivateKey: "/keys/id_jump",
			}},
			want: "accept-new",
			proxy: func(kh string) string {
				return "ssh -i /keys/id_jump -p 2222 -l jump -o StrictHostKeyChecking=accept-new -o UserKnownHostsFile=" + kh +
					" -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9"
			},
		},
		{
			name:    "bastion under off skips verification on both hops",
			cfg:     &v1alpha1.SSHConfig{KnownHostsPolicy: "off", Bastion: &v1alpha1.BastionConfig{Host: "203.0.113.9"}},
			want:    "no",
			devNull: true,
			proxy: func(string) string {
				return "ssh -i /keys/id_test -p 22 -l tester -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null" +
					" -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9"
			},
		},
		{
			name: "bastion values are quoted for the shell",
			cfg: &v1alpha1.SSHConfig{Bastion: &v1alpha1.BastionConfig{
				Host: "[2001:db8::9]:2200", Username: "o'brien", PrivateKey: "/keys/jump key;touch pwned",
			}},
			want: "accept-new",
			proxy: func(kh string) string {
				return `ssh -i '/keys/jump key;touch pwned' -p 2200 -l 'o'\''brien' -o StrictHostKeyChecking=accept-new` +
					" -o UserKnownHostsFile=" + kh + " -o LogLevel=ERROR -W '[%h]:%p' -- 2001:db8::9"
			},
		},
		{
			// OpenSSH splits a UserKnownHostsFile value on whitespace and
			// expands %-tokens in it.
			name:       "a cache path with a space and a percent sign reaches ssh as one file",
			cacheHome:  "/home/tester/My 50% Cache",
			cfg:        &v1alpha1.SSHConfig{KnownHostsPolicy: "strict"},
			want:       "yes",
			knownHosts: `"/home/tester/My 50%% Cache/holodeck/known_hosts"`,
		},
		{
			// The outer ssh expands %-tokens in the ProxyCommand, then the
			// bastion hop expands them in its UserKnownHostsFile.
			name:       "the bastion hop gets the cache path escaped for both expansions",
			cacheHome:  "/home/tester/My 50% Cache",
			cfg:        &v1alpha1.SSHConfig{KnownHostsPolicy: "strict", Bastion: &v1alpha1.BastionConfig{Host: "203.0.113.9"}},
			want:       "yes",
			knownHosts: `"/home/tester/My 50%% Cache/holodeck/known_hosts"`,
			proxy: func(string) string {
				return `ssh -i /keys/id_test -p 22 -l tester -o StrictHostKeyChecking=yes` +
					` -o 'UserKnownHostsFile="/home/tester/My 50%%%% Cache/holodeck/known_hosts"'` +
					` -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9`
			},
		},
		{
			name: "percent signs in bastion values survive the ProxyCommand expansion",
			cfg: &v1alpha1.SSHConfig{Bastion: &v1alpha1.BastionConfig{
				Host: "[fe80::1%eth0]:2200", Username: "ops%1",
			}},
			want: "accept-new",
			proxy: func(kh string) string {
				return "ssh -i /keys/id_test -p 2200 -l 'ops%%1' -o StrictHostKeyChecking=accept-new -o UserKnownHostsFile=" + kh +
					" -o LogLevel=ERROR -W '[%h]:%p' -- 'fe80::1%%eth0'"
			},
		},
		{
			// The bastion hop expands %-tokens in an identity file, and -i
			// would drop a path with doubled percent signs.
			name: "a percent sign in the bastion key survives both expansions",
			cfg: &v1alpha1.SSHConfig{Bastion: &v1alpha1.BastionConfig{
				Host: "203.0.113.9", PrivateKey: "/keys/My 50% Key",
			}},
			want: "accept-new",
			proxy: func(kh string) string {
				return `ssh -o 'IdentityFile="/keys/My 50%%%% Key"' -p 22 -l tester -o StrictHostKeyChecking=accept-new` +
					" -o UserKnownHostsFile=" + kh + " -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9"
			},
		},
		{
			// ssh expands a key path without a %-token or ${NAME} to itself,
			// and -i takes it as it is.
			name: "a bastion key without a percent sign goes to -i as it is",
			cfg: &v1alpha1.SSHConfig{Bastion: &v1alpha1.BastionConfig{
				Host: "203.0.113.9", PrivateKey: `/keys/ops "prod".pem`,
			}},
			want: "accept-new",
			proxy: func(kh string) string {
				return `ssh -i '/keys/ops "prod".pem' -p 22 -l tester -o StrictHostKeyChecking=accept-new` +
					" -o UserKnownHostsFile=" + kh + " -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9"
			},
		},
		{
			name: "a bastion key with a percent sign ssh cannot read back is refused",
			cfg: &v1alpha1.SSHConfig{Bastion: &v1alpha1.BastionConfig{
				Host: "203.0.113.9", PrivateKey: `/keys/50% "prod".pem`,
			}},
			wantErr: `cannot pass the bastion key path "/keys/50% \"prod\".pem" to ssh: it contains "\""`,
		},
		{
			// Inside double quotes a final backslash would escape the
			// closing quote.
			name: "a bastion key with a percent sign and a final backslash in quotes is refused",
			cfg: &v1alpha1.SSHConfig{Bastion: &v1alpha1.BastionConfig{
				Host: "203.0.113.9", PrivateKey: `/keys/my 50% key\`,
			}},
			wantErr: `cannot pass the bastion key path "/keys/my 50% key\\" to ssh: it ends in "\\"`,
		},
		{
			// OpenSSH before 8.7 splits an option value on "=" unless it
			// is quoted; -i takes it as it is.
			name: "an equals sign in the bastion key goes to -i",
			cfg: &v1alpha1.SSHConfig{Bastion: &v1alpha1.BastionConfig{
				Host: "203.0.113.9", PrivateKey: "/keys/a=b",
			}},
			want: "accept-new",
			proxy: func(kh string) string {
				return "ssh -i /keys/a=b -p 22 -l tester -o StrictHostKeyChecking=accept-new -o UserKnownHostsFile=" + kh +
					" -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9"
			},
		},
		{
			// OpenSSH 8.7 and later read \' as an escape inside single
			// quotes when they check the ProxyCommand, so a backslash run
			// that would end a quoted run goes outside the quotes.
			name: "a final backslash in the bastion key goes outside the quotes",
			cfg: &v1alpha1.SSHConfig{Bastion: &v1alpha1.BastionConfig{
				Host: "203.0.113.9", PrivateKey: `/keys/jump\`,
			}},
			want: "accept-new",
			proxy: func(kh string) string {
				return `ssh -i '/keys/jump'\\ -p 22 -l tester -o StrictHostKeyChecking=accept-new` +
					" -o UserKnownHostsFile=" + kh + " -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9"
			},
		},
		{
			name: "a backslash before a single quote in the bastion key goes outside the quotes",
			cfg: &v1alpha1.SSHConfig{Bastion: &v1alpha1.BastionConfig{
				Host: "203.0.113.9", PrivateKey: `/keys/a\'b`,
			}},
			want: "accept-new",
			proxy: func(kh string) string {
				return `ssh -i '/keys/a'\\\''b' -p 22 -l tester -o StrictHostKeyChecking=accept-new` +
					" -o UserKnownHostsFile=" + kh + " -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9"
			},
		},
		{
			name: "every backslash of a run before a single quote goes outside the quotes",
			cfg: &v1alpha1.SSHConfig{Bastion: &v1alpha1.BastionConfig{
				Host: "203.0.113.9", PrivateKey: `/keys/a\\'b`,
			}},
			want: "accept-new",
			proxy: func(kh string) string {
				return `ssh -i '/keys/a'\\\\\''b' -p 22 -l tester -o StrictHostKeyChecking=accept-new` +
					" -o UserKnownHostsFile=" + kh + " -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9"
			},
		},
		{
			name: "a final backslash in the bastion user goes outside the quotes",
			cfg: &v1alpha1.SSHConfig{Bastion: &v1alpha1.BastionConfig{
				Host: "203.0.113.9", Username: `ops\`,
			}},
			want: "accept-new",
			proxy: func(kh string) string {
				return `ssh -i /keys/id_test -p 22 -l 'ops'\\ -o StrictHostKeyChecking=accept-new` +
					" -o UserKnownHostsFile=" + kh + " -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9"
			},
		},
		{
			// The target hop gets the key as its own argument, with no
			// quotes to balance.
			name:    "a final backslash in the target key goes outside the quotes only on the bastion hop",
			keyPath: `/keys/jump\`,
			cfg:     &v1alpha1.SSHConfig{Bastion: &v1alpha1.BastionConfig{Host: "203.0.113.9"}},
			want:    "accept-new",
			proxy: func(kh string) string {
				return `ssh -i '/keys/jump'\\ -p 22 -l tester -o StrictHostKeyChecking=accept-new` +
					" -o UserKnownHostsFile=" + kh + " -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9"
			},
		},
		{
			name:    "a backslash before a single quote in the target key goes outside the quotes only on the bastion hop",
			keyPath: `/keys/a\'b`,
			cfg:     &v1alpha1.SSHConfig{Bastion: &v1alpha1.BastionConfig{Host: "203.0.113.9"}},
			want:    "accept-new",
			proxy: func(kh string) string {
				return `ssh -i '/keys/a'\\\''b' -p 22 -l tester -o StrictHostKeyChecking=accept-new` +
					" -o UserKnownHostsFile=" + kh + " -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9"
			},
		},
		{
			// ssh expands %-tokens in every identity file, -i included.
			name:     "a percent sign in the key survives ssh's expansion",
			keyPath:  "/keys/My 50% Key",
			want:     "accept-new",
			identity: []string{"-o", `IdentityFile="/keys/My 50%% Key"`},
		},
		{
			name:     "the bastion hop gets the target key escaped for both expansions",
			keyPath:  "/keys/My 50% Key",
			cfg:      &v1alpha1.SSHConfig{KnownHostsPolicy: "strict", Bastion: &v1alpha1.BastionConfig{Host: "203.0.113.9"}},
			want:     "yes",
			identity: []string{"-o", `IdentityFile="/keys/My 50%% Key"`},
			proxy: func(kh string) string {
				return `ssh -o 'IdentityFile="/keys/My 50%%%% Key"' -p 22 -l tester -o StrictHostKeyChecking=yes` +
					" -o UserKnownHostsFile=" + kh + " -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9"
			},
		},
		{
			name:    "a key without a percent sign goes to -i on both hops as it is",
			keyPath: `/keys/ops "prod".pem`,
			cfg:     &v1alpha1.SSHConfig{Bastion: &v1alpha1.BastionConfig{Host: "203.0.113.9"}},
			want:    "accept-new",
			proxy: func(kh string) string {
				return `ssh -i '/keys/ops "prod".pem' -p 22 -l tester -o StrictHostKeyChecking=accept-new` +
					" -o UserKnownHostsFile=" + kh + " -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9"
			},
		},
		{
			name:     "an equals sign in a key with a percent sign is quoted on both hops",
			keyPath:  "/keys/a=50%",
			cfg:      &v1alpha1.SSHConfig{Bastion: &v1alpha1.BastionConfig{Host: "203.0.113.9"}},
			want:     "accept-new",
			identity: []string{"-o", `IdentityFile="/keys/a=50%%"`},
			proxy: func(kh string) string {
				return `ssh -o 'IdentityFile="/keys/a=50%%%%"' -p 22 -l tester -o StrictHostKeyChecking=accept-new` +
					" -o UserKnownHostsFile=" + kh + " -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9"
			},
		},
		{
			// A key with a percent sign is quoted, and inside quotes a final
			// backslash would escape the closing quote.
			name:    "a key with a percent sign and a final backslash is refused",
			keyPath: `/keys/id%1\`,
			wantErr: `cannot pass the key path "/keys/id%1\\" to ssh: it ends in "\\"`,
		},
		{
			name:    "a key with a percent sign ssh cannot read back is refused",
			keyPath: `/keys/50% "prod".pem`,
			wantErr: `cannot pass the key path "/keys/50% \"prod\".pem" to ssh: it contains "\""`,
		},
		{
			// ssh expands ${NAME} in every identity file, -i included.
			name:    "an environment reference in the key is refused",
			keyPath: "/keys/${X}",
			wantErr: `cannot pass the key path "/keys/${X}" to ssh: it contains "${"`,
		},
		{
			name:       "an equals sign in the cache path is quoted",
			cacheHome:  "/home/tester/a=b",
			cfg:        &v1alpha1.SSHConfig{KnownHostsPolicy: "strict"},
			want:       "yes",
			knownHosts: `"/home/tester/a=b/holodeck/known_hosts"`,
		},
		{
			name:       "the bastion hop gets a cache path with an equals sign quoted",
			cacheHome:  "/home/tester/a=b",
			cfg:        &v1alpha1.SSHConfig{KnownHostsPolicy: "strict", Bastion: &v1alpha1.BastionConfig{Host: "203.0.113.9"}},
			want:       "yes",
			knownHosts: `"/home/tester/a=b/holodeck/known_hosts"`,
			proxy: func(string) string {
				return `ssh -i /keys/id_test -p 22 -l tester -o StrictHostKeyChecking=yes` +
					` -o 'UserKnownHostsFile="/home/tester/a=b/holodeck/known_hosts"'` +
					` -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9`
			},
		},
		{
			// OpenSSH keeps a backslash that does not start one of its
			// escapes, quoted or not, so the path goes unchanged.
			name:       "a backslash ssh keeps reaches ssh unchanged",
			cacheHome:  `/home/tester/a\b`,
			cfg:        &v1alpha1.SSHConfig{KnownHostsPolicy: "strict"},
			want:       "yes",
			knownHosts: `/home/tester/a\b/holodeck/known_hosts`,
		},
		{
			name:       "the bastion hop gets a backslash path unchanged",
			cacheHome:  `/home/tester/a\b`,
			cfg:        &v1alpha1.SSHConfig{KnownHostsPolicy: "strict", Bastion: &v1alpha1.BastionConfig{Host: "203.0.113.9"}},
			want:       "yes",
			knownHosts: `/home/tester/a\b/holodeck/known_hosts`,
			proxy: func(string) string {
				return `ssh -i /keys/id_test -p 22 -l tester -o StrictHostKeyChecking=yes` +
					` -o 'UserKnownHostsFile=/home/tester/a\b/holodeck/known_hosts'` +
					` -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9`
			},
		},
		{
			name:      "off does not use the cache path",
			cacheHome: `/home/tester/a"b`,
			cfg:       &v1alpha1.SSHConfig{KnownHostsPolicy: "off"},
			want:      "no",
			devNull:   true,
		},
		{
			name:      "a double quote in the cache path is refused",
			cacheHome: `/home/tester/a"b`,
			wantErr:   `cannot pass holodeck's known_hosts path "/home/tester/a\"b/holodeck/known_hosts" to ssh: it contains "\""`,
		},
		{
			// OpenSSH 8.7 and later read \\, \', \" and "\ " as escapes; older
			// releases read them literally, so no escaping is read the same
			// by both.
			name:      "an escaped backslash in the cache path is refused",
			cacheHome: `/home/tester/a\\b`,
			wantErr:   `cannot pass holodeck's known_hosts path "/home/tester/a\\\\b/holodeck/known_hosts" to ssh: it contains "\\\\"`,
		},
		{
			name:      "an escaped double quote in the cache path is refused",
			cacheHome: `/home/tester/a\"b`,
			wantErr:   `cannot pass holodeck's known_hosts path "/home/tester/a\\\"b/holodeck/known_hosts" to ssh: it contains "\""`,
		},
		{
			name:      "an escaped single quote in the cache path is refused",
			cacheHome: `/home/tester/a\'b`,
			wantErr:   `cannot pass holodeck's known_hosts path "/home/tester/a\\'b/holodeck/known_hosts" to ssh: it contains "\\'"`,
		},
		{
			name:      "an escaped space in the cache path is refused",
			cacheHome: `/home/tester/a\ b`,
			wantErr:   `cannot pass holodeck's known_hosts path "/home/tester/a\\ b/holodeck/known_hosts" to ssh: it contains "\\ "`,
		},
		{
			// OpenSSH expands ${NAME} from the environment and has no escape
			// for it.
			name:      "an environment reference in the cache path is refused",
			cacheHome: "/home/tester/${X}",
			wantErr:   `cannot pass holodeck's known_hosts path "/home/tester/${X}/holodeck/known_hosts" to ssh: it contains "${"`,
		},
		{
			name:      "a line break in the cache path is refused",
			cacheHome: "/home/tester/a\nb",
			wantErr:   `cannot pass holodeck's known_hosts path "/home/tester/a\nb/holodeck/known_hosts" to ssh: it contains "\n"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// A fixed cache location keeps the expected arguments literal;
			// the interactive session only names the file.
			cacheHome := "/home/tester/.cache"
			if tc.cacheHome != "" {
				cacheHome = tc.cacheHome
			}
			t.Setenv("HOME", "/home/tester")
			t.Setenv("XDG_CACHE_HOME", cacheHome)
			cacheDir, err := os.UserCacheDir()
			require.NoError(t, err)
			knownHostsPath := filepath.Join(cacheDir, "holodeck", "known_hosts")
			bin := t.TempDir()
			argsFile := filepath.Join(t.TempDir(), "args")
			stub := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$SSH_STUB_ARGS\"\n"
			require.NoError(t, os.WriteFile(filepath.Join(bin, "ssh"), []byte(stub), 0o700)) //nolint:gosec // executable test stub
			t.Setenv("PATH", bin)
			t.Setenv("SSH_STUB_ARGS", argsFile)
			keyPath := "/keys/id_test"
			if tc.keyPath != "" {
				keyPath = tc.keyPath
			}
			m := command{log: logger.NewLogger(), cachePath: writeInstance(t, "198.51.100.7", keyPath, tc.cfg)}

			err = m.run(testInstanceID, nil)

			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.NoFileExists(t, argsFile, "ssh must not run with options it would misread")
				return
			}
			require.NoError(t, err)
			got, err := os.ReadFile(argsFile) //nolint:gosec // test fixture path
			require.NoError(t, err)
			knownHostsFile := knownHostsPath
			if tc.knownHosts != "" {
				knownHostsFile = tc.knownHosts
			}
			if tc.devNull {
				knownHostsFile = "/dev/null"
			}
			want := []string{"-i", keyPath}
			if tc.identity != nil {
				want = append([]string(nil), tc.identity...)
			}
			want = append(want,
				"-o", "StrictHostKeyChecking="+tc.want,
				"-o", "UserKnownHostsFile="+knownHostsFile,
			)
			if tc.proxy != nil {
				want = append(want, "-o", "ProxyCommand="+tc.proxy(knownHostsPath))
			}
			want = append(want, "-o", "LogLevel=ERROR", "tester@198.51.100.7")
			assert.Equal(t, want, strings.Split(strings.TrimSuffix(string(got), "\n"), "\n"))
		})
	}
}
