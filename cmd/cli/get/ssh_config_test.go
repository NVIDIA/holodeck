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

package get

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
)

const sshConfigInstanceID = "0a1b2c3d"

// captureStdout runs fn with os.Stdout redirected to a file and returns what
// fn wrote.
func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stdout")
	require.NoError(t, err)
	saved := os.Stdout
	os.Stdout = f
	runErr := fn()
	os.Stdout = saved
	require.NoError(t, f.Close())
	out, err := os.ReadFile(f.Name())
	require.NoError(t, err)
	return string(out), runErr
}

// TestSSHConfigAppliesKnownHostsPolicy checks that the Host blocks printed by
// get ssh-config carry the host-key options and the bastion route of the
// environment's sshConfig, so the system ssh client that reads them checks
// host keys as holodeck does.
func TestSSHConfigAppliesKnownHostsPolicy(t *testing.T) {
	// block is the Host block for the single node, with the IdentityFile
	// argument identity.
	block := func(identity, kh, strict, proxy string) string {
		out := "# Holodeck instance: 0a1b2c3d\n" +
			"Host holodeck-0a1b2c3d\n" +
			"    HostName 198.51.100.7\n" +
			"    User tester\n" +
			"    IdentityFile " + identity + "\n" +
			"    StrictHostKeyChecking " + strict + "\n" +
			"    UserKnownHostsFile " + kh + "\n"
		if proxy != "" {
			out += "    ProxyCommand " + proxy + "\n"
		}
		return out + "\n"
	}
	single := func(kh, strict, proxy string) string { return block("/keys/id_test", kh, strict, proxy) }
	cases := []struct {
		name    string
		cfg     *v1alpha1.SSHConfig
		cluster bool
		// want is the expected output given holodeck's known_hosts path.
		want    func(kh string) string
		wantErr string
		// cacheHome replaces the default XDG_CACHE_HOME, /home/tester/.cache.
		cacheHome string
		// keyPath replaces the target key, /keys/id_test.
		keyPath string
	}{
		{
			name: "without sshConfig",
			want: func(kh string) string { return single(kh, "accept-new", "") },
		},
		{
			name: "strict",
			cfg:  &v1alpha1.SSHConfig{KnownHostsPolicy: "strict"},
			want: func(kh string) string { return single(kh, "yes", "") },
		},
		{
			name: "off keeps verification disabled",
			cfg:  &v1alpha1.SSHConfig{KnownHostsPolicy: "off"},
			want: func(string) string { return single("/dev/null", "no", "") },
		},
		{
			name:    "an invalid knownHostsPolicy is refused",
			cfg:     &v1alpha1.SSHConfig{KnownHostsPolicy: "Strict"},
			wantErr: `invalid knownHostsPolicy "Strict"`,
		},
		{
			name: "bastion adds a ProxyCommand that checks the bastion host key",
			cfg: &v1alpha1.SSHConfig{KnownHostsPolicy: "strict", Bastion: &v1alpha1.BastionConfig{
				Host: "203.0.113.9:2222", Username: "jump", PrivateKey: "/keys/id_jump",
			}},
			want: func(kh string) string {
				return single(kh, "yes", "ssh -i /keys/id_jump -p 2222 -l jump -o StrictHostKeyChecking=yes"+
					" -o UserKnownHostsFile="+kh+" -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9")
			},
		},
		{
			name:    "cluster nodes",
			cluster: true,
			want: func(kh string) string {
				return "# Holodeck cluster: 0a1b2c3d\n" +
					"Host holodeck-0a1b2c3d-cp-0\n" +
					"    HostName 198.51.100.10\n" +
					"    User tester\n" +
					"    IdentityFile /keys/id_test\n" +
					"    StrictHostKeyChecking accept-new\n" +
					"    UserKnownHostsFile " + kh + "\n" +
					"\n" +
					"Host holodeck-0a1b2c3d-worker-0\n" +
					"    HostName 198.51.100.11\n" +
					"    User tester\n" +
					"    IdentityFile /keys/id_test\n" +
					"    StrictHostKeyChecking accept-new\n" +
					"    UserKnownHostsFile " + kh + "\n" +
					"\n"
			},
		},
		{
			// ssh_config splits an argument on whitespace and expands
			// %-tokens in UserKnownHostsFile.
			name:      "a cache path with a space and a percent sign is one quoted argument",
			cacheHome: "/home/tester/My 50% Cache",
			cfg:       &v1alpha1.SSHConfig{KnownHostsPolicy: "strict"},
			want: func(string) string {
				return single(`"/home/tester/My 50%% Cache/holodeck/known_hosts"`, "yes", "")
			},
		},
		{
			// ssh expands %-tokens in the ProxyCommand, then the bastion hop
			// expands them in its UserKnownHostsFile.
			name:      "the ProxyCommand escapes the cache path for both expansions",
			cacheHome: "/home/tester/My 50% Cache",
			cfg: &v1alpha1.SSHConfig{KnownHostsPolicy: "strict", Bastion: &v1alpha1.BastionConfig{
				Host: "203.0.113.9:2222", Username: "jump", PrivateKey: "/keys/id_jump",
			}},
			want: func(string) string {
				return single(`"/home/tester/My 50%% Cache/holodeck/known_hosts"`, "yes",
					`ssh -i /keys/id_jump -p 2222 -l jump -o StrictHostKeyChecking=yes`+
						` -o 'UserKnownHostsFile="/home/tester/My 50%%%% Cache/holodeck/known_hosts"'`+
						` -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9`)
			},
		},
		{
			// The bastion hop expands %-tokens in an identity file too.
			name: "a percent sign in the bastion key survives both expansions",
			cfg: &v1alpha1.SSHConfig{KnownHostsPolicy: "strict", Bastion: &v1alpha1.BastionConfig{
				Host: "203.0.113.9:2222", Username: "jump", PrivateKey: "/keys/My 50% Key",
			}},
			want: func(kh string) string {
				return single(kh, "yes", `ssh -o 'IdentityFile="/keys/My 50%%%% Key"' -p 2222 -l jump -o StrictHostKeyChecking=yes`+
					" -o UserKnownHostsFile="+kh+" -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9")
			},
		},
		{
			// ssh_config keeps a backslash that does not start one of its
			// escapes.
			name:      "a backslash ssh keeps is printed unchanged",
			cacheHome: `/home/tester/a\b`,
			cfg:       &v1alpha1.SSHConfig{KnownHostsPolicy: "strict"},
			want: func(string) string {
				return single(`/home/tester/a\b/holodeck/known_hosts`, "yes", "")
			},
		},
		{
			name:      "a backslash escape in the cache path is refused",
			cacheHome: `/home/tester/a\\b`,
			wantErr:   `cannot pass holodeck's known_hosts path "/home/tester/a\\\\b/holodeck/known_hosts" to ssh: it contains "\\\\"`,
		},
		{
			name:      "a cache path ssh cannot read back is refused",
			cacheHome: `/home/tester/a"b`,
			wantErr:   `cannot pass holodeck's known_hosts path "/home/tester/a\"b/holodeck/known_hosts" to ssh: it contains "\""`,
		},
		{
			// ssh_config expands %-tokens in IdentityFile and splits it on
			// whitespace.
			name:    "a percent sign in the key survives ssh's expansion",
			keyPath: "/keys/My 50% Key",
			want: func(kh string) string {
				return block(`"/keys/My 50%% Key"`, kh, "accept-new", "")
			},
		},
		{
			name:    "the bastion hop gets the target key escaped for both expansions",
			keyPath: "/keys/My 50% Key",
			cfg:     &v1alpha1.SSHConfig{KnownHostsPolicy: "strict", Bastion: &v1alpha1.BastionConfig{Host: "203.0.113.9:2222"}},
			want: func(kh string) string {
				return block(`"/keys/My 50%% Key"`, kh, "yes",
					`ssh -o 'IdentityFile="/keys/My 50%%%% Key"' -p 2222 -l tester -o StrictHostKeyChecking=yes`+
						" -o UserKnownHostsFile="+kh+" -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9")
			},
		},
		{
			name:    "a key path with a space is one quoted argument",
			keyPath: "/keys/my key",
			want: func(kh string) string {
				return block(`"/keys/my key"`, kh, "accept-new", "")
			},
		},
		{
			// OpenSSH before 8.7 splits an ssh_config argument on "=" unless
			// it is quoted.
			name:    "an equals sign in the key is quoted",
			keyPath: "/keys/a=b",
			want: func(kh string) string {
				return block(`"/keys/a=b"`, kh, "accept-new", "")
			},
		},
		{
			name:      "an equals sign in the cache path is quoted",
			cacheHome: "/home/tester/a=b",
			want: func(string) string {
				return single(`"/home/tester/a=b/holodeck/known_hosts"`, "accept-new", "")
			},
		},
		{
			// Outside quotes ssh_config keeps a final backslash.
			name:    "a final backslash in a key that needs no quotes is printed unchanged",
			keyPath: `/keys/id\`,
			want: func(kh string) string {
				return block(`/keys/id\`, kh, "accept-new", "")
			},
		},
		{
			// OpenSSH 8.7 and later read \' as an escape inside single
			// quotes when they check the ProxyCommand, so a backslash run
			// that would end a quoted run goes outside the quotes.
			name:    "a final backslash in the target key goes outside the quotes only in the ProxyCommand",
			keyPath: `/keys/jump\`,
			cfg:     &v1alpha1.SSHConfig{Bastion: &v1alpha1.BastionConfig{Host: "203.0.113.9:2222"}},
			want: func(kh string) string {
				return block(`/keys/jump\`, kh, "accept-new",
					`ssh -i '/keys/jump'\\ -p 2222 -l tester -o StrictHostKeyChecking=accept-new`+
						" -o UserKnownHostsFile="+kh+" -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9")
			},
		},
		{
			name: "a final backslash in the bastion key goes outside the quotes",
			cfg: &v1alpha1.SSHConfig{KnownHostsPolicy: "strict", Bastion: &v1alpha1.BastionConfig{
				Host: "203.0.113.9:2222", Username: "jump", PrivateKey: `/keys/jump\`,
			}},
			want: func(kh string) string {
				return single(kh, "yes", `ssh -i '/keys/jump'\\ -p 2222 -l jump -o StrictHostKeyChecking=yes`+
					" -o UserKnownHostsFile="+kh+" -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9")
			},
		},
		{
			name: "a backslash before a single quote in the bastion key goes outside the quotes",
			cfg: &v1alpha1.SSHConfig{KnownHostsPolicy: "strict", Bastion: &v1alpha1.BastionConfig{
				Host: "203.0.113.9:2222", Username: "jump", PrivateKey: `/keys/a\'b`,
			}},
			want: func(kh string) string {
				return single(kh, "yes", `ssh -i '/keys/a'\\\''b' -p 2222 -l jump -o StrictHostKeyChecking=yes`+
					" -o UserKnownHostsFile="+kh+" -o LogLevel=ERROR -W '[%h]:%p' -- 203.0.113.9")
			},
		},
		{
			// The IdentityFile line refuses it before the ProxyCommand is
			// printed: OpenSSH 8.7 and later read \' as an escape there.
			name:    "a backslash before a single quote in the target key is refused",
			keyPath: `/keys/a\'b`,
			cfg:     &v1alpha1.SSHConfig{Bastion: &v1alpha1.BastionConfig{Host: "203.0.113.9:2222"}},
			wantErr: `cannot pass the key path "/keys/a\\'b" to ssh: it contains "\\'"`,
		},
		{
			name:    "a key path ssh cannot read back is refused",
			keyPath: `/keys/ops "prod".pem`,
			wantErr: `cannot pass the key path "/keys/ops \"prod\".pem" to ssh: it contains "\""`,
		},
		{
			name:    "cluster nodes get the escaped key",
			cluster: true,
			keyPath: "/keys/My 50% Key",
			want: func(kh string) string {
				return "# Holodeck cluster: 0a1b2c3d\n" +
					"Host holodeck-0a1b2c3d-cp-0\n" +
					"    HostName 198.51.100.10\n" +
					"    User tester\n" +
					`    IdentityFile "/keys/My 50%% Key"` + "\n" +
					"    StrictHostKeyChecking accept-new\n" +
					"    UserKnownHostsFile " + kh + "\n" +
					"\n" +
					"Host holodeck-0a1b2c3d-worker-0\n" +
					"    HostName 198.51.100.11\n" +
					"    User tester\n" +
					`    IdentityFile "/keys/My 50%% Key"` + "\n" +
					"    StrictHostKeyChecking accept-new\n" +
					"    UserKnownHostsFile " + kh + "\n" +
					"\n"
			},
		},
		{
			name:      "cluster nodes get the escaped cache path",
			cluster:   true,
			cacheHome: "/home/tester/My 50% Cache",
			want: func(string) string {
				return "# Holodeck cluster: 0a1b2c3d\n" +
					"Host holodeck-0a1b2c3d-cp-0\n" +
					"    HostName 198.51.100.10\n" +
					"    User tester\n" +
					"    IdentityFile /keys/id_test\n" +
					"    StrictHostKeyChecking accept-new\n" +
					`    UserKnownHostsFile "/home/tester/My 50%% Cache/holodeck/known_hosts"` + "\n" +
					"\n" +
					"Host holodeck-0a1b2c3d-worker-0\n" +
					"    HostName 198.51.100.11\n" +
					"    User tester\n" +
					"    IdentityFile /keys/id_test\n" +
					"    StrictHostKeyChecking accept-new\n" +
					`    UserKnownHostsFile "/home/tester/My 50%% Cache/holodeck/known_hosts"` + "\n" +
					"\n"
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// A fixed cache location keeps the expected output literal;
			// get ssh-config only names the file.
			cacheHome := "/home/tester/.cache"
			if tc.cacheHome != "" {
				cacheHome = tc.cacheHome
			}
			t.Setenv("HOME", "/home/tester")
			t.Setenv("XDG_CACHE_HOME", cacheHome)
			cacheDir, err := os.UserCacheDir()
			require.NoError(t, err)
			knownHostsPath := filepath.Join(cacheDir, "holodeck", "known_hosts")

			var env v1alpha1.Environment
			env.Name = "ssh-config"
			env.Spec.Provider = v1alpha1.ProviderSSH
			env.Spec.HostUrl = "198.51.100.7"
			env.Spec.Username = "tester"
			env.Spec.PrivateKey = "/keys/id_test"
			if tc.keyPath != "" {
				env.Spec.PrivateKey = tc.keyPath
			}
			env.Spec.SSHConfig = tc.cfg
			if tc.cluster {
				env.Spec.Cluster = &v1alpha1.ClusterSpec{}
				env.Status.Cluster = &v1alpha1.ClusterStatus{Nodes: []v1alpha1.NodeStatus{
					{Name: "cp-0", Role: "control-plane", PublicIP: "198.51.100.10"},
					{Name: "worker-0", Role: "worker", PublicIP: "198.51.100.11"},
				}}
			}
			data, err := jyaml.MarshalYAML(env)
			require.NoError(t, err)
			instances := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(instances, sshConfigInstanceID+".yaml"), data, 0o600))
			m := command{log: logger.NewLogger(), cachePath: instances}

			out, err := captureStdout(t, func() error { return m.runSSHConfig(sshConfigInstanceID) })

			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.Empty(t, out, "no Host block may be printed with options ssh would misread")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want(knownHostsPath), out)
		})
	}
}
