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

package common

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/pkg/provisioner"
	"github.com/NVIDIA/holodeck/pkg/sshutil"
)

// SystemSSHOptions are the OpenSSH client options under which the system ssh
// client checks host keys and reaches the target as holodeck's own client does
// for an environment's sshConfig.
type SystemSSHOptions struct {
	// StrictHostKeyChecking is the OpenSSH value for the knownHostsPolicy.
	StrictHostKeyChecking string
	// UserKnownHostsFile is holodeck's known_hosts file, or /dev/null under
	// off, so that the system client neither reads nor records keys there.
	UserKnownHostsFile string
	// ProxyCommand reaches the target through the bastion the sshConfig
	// names, checking the bastion's host key with the same options. It is
	// empty without a bastion.
	ProxyCommand string
}

// NewSystemSSHOptions returns the system ssh options for cfg, which may be
// nil. keyPath and userName are the target's credentials; the bastion hop
// falls back to them, as create does. An invalid cfg is an error.
func NewSystemSSHOptions(keyPath, userName string, cfg *v1alpha1.SSHConfig) (SystemSSHOptions, error) {
	if err := cfg.Validate(); err != nil {
		return SystemSSHOptions{}, fmt.Errorf("invalid sshConfig: %w", err)
	}
	policy := provisioner.HostKeyPolicy(cfg)
	opts := SystemSSHOptions{
		StrictHostKeyChecking: strictHostKeyChecking(policy),
		UserKnownHostsFile:    os.DevNull,
	}
	if policy != sshutil.HostKeyPolicyOff {
		cacheDir, err := os.UserCacheDir()
		if err != nil {
			return SystemSSHOptions{}, fmt.Errorf("cannot locate holodeck's known_hosts: %w", err)
		}
		opts.UserKnownHostsFile = filepath.Join(cacheDir, "holodeck", "known_hosts")
	}
	if cfg != nil && cfg.Bastion != nil {
		opts.ProxyCommand = bastionProxyCommand(keyPath, userName, cfg.Bastion, opts)
	}
	return opts, nil
}

// strictHostKeyChecking returns the OpenSSH StrictHostKeyChecking value for a
// knownHostsPolicy. OpenSSH has no value that skips the check, so off maps to
// "no", which accepts unknown and changed keys; NewSystemSSHOptions pairs it
// with an empty known_hosts file.
func strictHostKeyChecking(policy sshutil.HostKeyPolicy) string {
	switch policy {
	case sshutil.HostKeyPolicyStrict:
		return "yes"
	case sshutil.HostKeyPolicyOff:
		return "no"
	default:
		return "accept-new"
	}
}

// bastionProxyCommand returns a ProxyCommand that opens a stdio channel to the
// target through bastion, as OpenSSH's own ProxyJump does with -W, while the
// bastion hop applies the host-key options of opts. Unlike ProxyJump, it
// carries the bastion's own key and the holodeck known_hosts file. OpenSSH runs
// the command with the user's shell, so every value from the sshConfig is
// quoted.
func bastionProxyCommand(keyPath, userName string, bastion *v1alpha1.BastionConfig, opts SystemSSHOptions) string {
	user := bastion.Username
	if user == "" {
		user = userName
	}
	key := bastion.PrivateKey
	if key == "" {
		key = keyPath
	}
	host, port := bastion.Host, "22"
	if h, p, err := net.SplitHostPort(bastion.Host); err == nil {
		host, port = h, p
	}
	return strings.Join([]string{
		"ssh",
		"-i", shellQuote(key),
		"-p", shellQuote(port),
		"-l", shellQuote(user),
		"-o", shellQuote("StrictHostKeyChecking=" + opts.StrictHostKeyChecking),
		"-o", shellQuote("UserKnownHostsFile=" + opts.UserKnownHostsFile),
		"-o", "LogLevel=ERROR",
		"-W", "'[%h]:%p'",
		"--", shellQuote(host),
	}, " ")
}

// shellQuote returns s as one POSIX shell word: unchanged when every character
// is safe, else in single quotes, where an embedded single quote closes the
// quoted run, appears escaped and reopens it.
func shellQuote(s string) string {
	unsafe := func(r rune) bool { return !shellSafe(r) }
	if s != "" && strings.IndexFunc(s, unsafe) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// shellSafe reports whether r stands for itself in a POSIX shell word.
func shellSafe(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("@+=:,./_-", r)
}
