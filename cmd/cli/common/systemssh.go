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
	"unicode"
	"unicode/utf8"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/pkg/provisioner"
	"github.com/NVIDIA/holodeck/pkg/sshutil"
)

// SystemSSHOptions are the OpenSSH client options under which the system ssh
// client checks host keys and reaches the target as holodeck's own client does
// for an environment's sshConfig.
type SystemSSHOptions struct {
	// IdentityArgs are the command-line arguments that pass the target's key
	// to ssh (see identityArgs).
	IdentityArgs []string
	// StrictHostKeyChecking is the OpenSSH value for the knownHostsPolicy.
	StrictHostKeyChecking string
	// UserKnownHostsFile is holodeck's known_hosts file, or /dev/null under
	// off, so that the system client neither reads nor records keys there.
	// It is written as one OpenSSH option argument (see sshConfigArg).
	UserKnownHostsFile string
	// ProxyCommand reaches the target through the bastion the sshConfig
	// names, checking the bastion's host key with the same options. It is
	// empty without a bastion.
	ProxyCommand string
}

// NewSystemSSHOptions returns the system ssh options for cfg, which may be
// nil. keyPath and userName are the target's credentials; the bastion hop
// falls back to them, as create does. An invalid cfg, or a key path ssh
// cannot read back, is an error.
func NewSystemSSHOptions(keyPath, userName string, cfg *v1alpha1.SSHConfig) (SystemSSHOptions, error) {
	if err := cfg.Validate(); err != nil {
		return SystemSSHOptions{}, fmt.Errorf("invalid sshConfig: %w", err)
	}
	identity, err := identityArgs(keyPath, func(s string) string { return s })
	if err != nil {
		return SystemSSHOptions{}, fmt.Errorf("cannot pass the key path %q to ssh: %w", keyPath, err)
	}
	policy := provisioner.HostKeyPolicy(cfg)
	opts := SystemSSHOptions{
		IdentityArgs:          identity,
		StrictHostKeyChecking: strictHostKeyChecking(policy),
		UserKnownHostsFile:    os.DevNull,
	}
	if policy != sshutil.HostKeyPolicyOff {
		cacheDir, err := os.UserCacheDir()
		if err != nil {
			return SystemSSHOptions{}, fmt.Errorf("cannot locate holodeck's known_hosts: %w", err)
		}
		path := filepath.Join(cacheDir, "holodeck", "known_hosts")
		arg, err := sshConfigArg(path)
		if err != nil {
			return SystemSSHOptions{}, fmt.Errorf("cannot pass holodeck's known_hosts path %q to ssh: %w", path, err)
		}
		opts.UserKnownHostsFile = arg
	}
	if cfg != nil && cfg.Bastion != nil {
		proxy, err := bastionProxyCommand(keyPath, userName, cfg.Bastion, opts)
		if err != nil {
			return SystemSSHOptions{}, err
		}
		opts.ProxyCommand = proxy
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

// SSHConfigIdentityFile returns keyPath as the argument of an ssh_config
// IdentityFile line, written as sshConfigArg does. A key path sshConfigArg
// refuses is an error.
func SSHConfigIdentityFile(keyPath string) (string, error) {
	arg, err := sshConfigArg(keyPath)
	if err != nil {
		return "", fmt.Errorf("cannot pass the key path %q to ssh: %w", keyPath, err)
	}
	return arg, nil
}

// identityArgs returns the ssh command-line arguments that name key as an
// identity file, each passed through quote. ssh expands %-tokens and ${NAME}
// in every identity file path, -i included, after -i has checked the path as
// given. A path with neither expands to itself, so it goes to -i, which takes
// it as it is on every OpenSSH release. Any other path is an IdentityFile
// option written as sshConfigArg does, and a path sshConfigArg refuses is an
// error.
func identityArgs(key string, quote func(string) string) ([]string, error) {
	if !strings.Contains(key, "%") && !strings.Contains(key, "${") {
		return []string{"-i", quote(key)}, nil
	}
	arg, err := sshConfigArg(key)
	if err != nil {
		return nil, err
	}
	return []string{"-o", quote("IdentityFile=" + arg)}, nil
}

// sshConfigArg returns path as one argument of an OpenSSH option that names a
// file, such as UserKnownHostsFile or IdentityFile, in a form OpenSSH reads
// back as path. OpenSSH splits such a value on whitespace and quotes, and
// releases before 8.7 split it on "=" too, so a path with "=" or with a
// character shellQuote would quote, other than a backslash, goes in double
// quotes. OpenSSH expands %-tokens in it, so each % is doubled.
//
// Some paths have no such form, and are an error. OpenSSH expands ${NAME},
// which has no escape. OpenSSH 8.7 and later read a backslash before another
// backslash, a quote or a space as an escape, and older releases read it
// literally, so a backslash followed by one of those characters, or by the
// closing quote, would name a different file on one of them. Any other
// backslash, a final one outside quotes included, is read literally by both,
// and stays as it is. A double quote would need such an escape, and a
// control character would end the option.
func sshConfigArg(path string) (string, error) {
	if i := strings.IndexFunc(path, unicode.IsControl); i >= 0 {
		r, _ := utf8.DecodeRuneInString(path[i:])
		return "", fmt.Errorf("it contains %q", string(r))
	}
	for _, bad := range []string{`"`, "${"} {
		if strings.Contains(path, bad) {
			return "", fmt.Errorf("it contains %q", bad)
		}
	}
	quoted := strings.IndexFunc(path, func(r rune) bool { return r == '=' || (!shellSafe(r) && r != '\\') }) >= 0
	for i := 0; i < len(path); i++ {
		switch {
		case path[i] != '\\':
		case i == len(path)-1:
			if quoted {
				return "", fmt.Errorf("it ends in %q", `\`)
			}
		case strings.IndexByte(`\' `, path[i+1]) >= 0:
			return "", fmt.Errorf("it contains %q", path[i:i+2])
		}
	}
	arg := strings.ReplaceAll(path, "%", "%%")
	if quoted {
		arg = `"` + arg + `"`
	}
	return arg, nil
}

// bastionProxyCommand returns a ProxyCommand that opens a stdio channel to the
// target through bastion, as OpenSSH's own ProxyJump does with -W, while the
// bastion hop applies the host-key options of opts. Unlike ProxyJump, it
// carries the bastion's own key and the holodeck known_hosts file. OpenSSH
// expands %-tokens in the command and then runs it with the user's shell, so
// every value from the sshConfig is quoted and has its percent signs doubled;
// only the -W argument keeps its tokens. The bastion hop expands %-tokens in
// its identity file again, so the key goes as identityArgs writes it, like
// the known_hosts file when it is an IdentityFile option. A key path
// identityArgs refuses is an error.
func bastionProxyCommand(keyPath, userName string, bastion *v1alpha1.BastionConfig, opts SystemSSHOptions) (string, error) {
	user := bastion.Username
	if user == "" {
		user = userName
	}
	key := bastion.PrivateKey
	if key == "" {
		key = keyPath
	}
	arg := func(s string) string { return strings.ReplaceAll(shellQuote(s), "%", "%%") }
	identity, err := identityArgs(key, arg)
	if err != nil {
		return "", fmt.Errorf("cannot pass the bastion key path %q to ssh: %w", key, err)
	}
	host, port := bastion.Host, "22"
	if h, p, err := net.SplitHostPort(bastion.Host); err == nil {
		host, port = h, p
	}
	args := append([]string{"ssh"}, identity...)
	args = append(args,
		"-p", arg(port),
		"-l", arg(user),
		"-o", arg("StrictHostKeyChecking="+opts.StrictHostKeyChecking),
		"-o", arg("UserKnownHostsFile="+opts.UserKnownHostsFile),
		"-o", "LogLevel=ERROR",
		"-W", "'[%h]:%p'",
		"--", arg(host),
	)
	return strings.Join(args, " "), nil
}

// shellQuote returns s as one POSIX shell word: unchanged when every character
// is safe, else in single quotes, where an embedded single quote closes the
// quoted run, appears escaped and reopens it. The backslashes that would end
// a quoted run, before an embedded single quote or at the end of s, go after
// it with each one escaped: OpenSSH 8.7 and later check the quotes of a
// ProxyCommand with a splitter that reads \' as an escape even inside single
// quotes, while the shell reads \\ outside them as one backslash.
func shellQuote(s string) string {
	unsafe := func(r rune) bool { return !shellSafe(r) }
	if s != "" && strings.IndexFunc(s, unsafe) < 0 {
		return s
	}
	runs := strings.Split(s, "'")
	for i, run := range runs {
		body := strings.TrimRight(run, `\`)
		runs[i] = "'" + body + "'" + strings.Repeat(`\\`, len(run)-len(body))
	}
	return strings.Join(runs, `\'`)
}

// shellSafe reports whether r stands for itself in a POSIX shell word.
func shellSafe(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("@+=:,./_-", r)
}
