/*
 * Copyright (c) 2023, NVIDIA CORPORATION.  All rights reserved.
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

package provisioner

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/aws/aws-sdk-go-v2/service/ssm"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/provisioner/templates"
	"github.com/NVIDIA/holodeck/pkg/sshutil"
)

const Shebang = `#! /usr/bin/env bash
set -xe
`

const remoteKindConfig = "/etc/kubernetes/kind.yaml"

var (
	shebangTmpl     = template.Must(template.New("shebang").Parse(Shebang))
	commonFuncsTmpl = template.Must(template.New("common-functions").Parse(templates.CommonFunctions))
)

// The SSH dial envelope (20 attempts x 1s, 15s handshake, 30s keepalive) now
// lives in pkg/sshutil as the Dialer defaults; see dialerFromSSHConfig.

type Provisioner struct {
	Client         *ssh.Client
	SessionManager *ssm.Client

	HostUrl   string
	UserName  string
	KeyPath   string
	tpl       bytes.Buffer
	transport Transport
	dialer    *sshutil.Dialer
	sshConfig *v1alpha1.SSHConfig
	secrets   []string // replaced in the output of runScript

	log *logger.FunLogger
}

func New(log *logger.FunLogger, keyPath, userName, hostUrl string, opts ...Option) (*Provisioner, error) {
	p := &Provisioner{
		HostUrl:  hostUrl,
		UserName: userName,
		KeyPath:  keyPath,
		tpl:      bytes.Buffer{},
		log:      log,
	}

	// Apply functional options
	for _, opt := range opts {
		opt(p)
	}

	// Fail fast on a malformed sshConfig before building the transport/dialer or
	// dialing: an invalid knownHostsPolicy would otherwise silently degrade to
	// accept-new, discarding the operator's security intent (B1). This is the
	// single choke point every production New call site passes through; Validate
	// is nil-safe, so the common (no sshConfig) path is a no-op.
	if err := p.sshConfig.Validate(); err != nil {
		return nil, fmt.Errorf("invalid sshConfig: %w", err)
	}

	// Default the transport (bastion when configured, else direct) and the
	// dialer (sshutil owns the dial envelope) before the heal-connect.
	if p.transport == nil {
		p.transport = transportFromSSHConfig(hostUrl, keyPath, userName, p.sshConfig, log)
	}
	if p.dialer == nil {
		p.dialer = dialerFromSSHConfig(keyPath, userName, p.sshConfig, log)
	}

	//nolint:contextcheck // New has no ctx parameter (follow-up); Background is the adoption boundary.
	if err := p.ensureClient(context.Background()); err != nil {
		// Error path: close the transport so a failed SSM/bastion dial does not
		// leak the aws process or the hop-1 SSH client (T3-critic carry-forward).
		_ = p.transport.Close()
		return nil, fmt.Errorf("failed to connect to %s: %w", hostUrl, err)
	}

	return p, nil
}

// ensureClient guarantees p.Client is a live SSH connection. A live client is
// reused (cheap NewSession liveness probe); a dead one is closed and re-dialed
// through p.transport. This is the reuse-with-heal primitive shared by New,
// newSession, and waitForNodeReboot.
func (p *Provisioner) ensureClient(ctx context.Context) error {
	if p.Client != nil {
		if sess, err := p.Client.NewSession(); err == nil {
			_ = sess.Close()
			return nil
		}
		_ = p.Client.Close()
		p.Client = nil
	}
	client, err := p.dialer.Dial(ctx, p.HostUrl, p.transport)
	if err != nil {
		return fmt.Errorf("failed to connect to %s: %w", p.HostUrl, err)
	}
	p.Client = client
	return nil
}

// newSession opens the channel for one command. If that fails on a connection kept
// from an earlier command, it reconnects once. No command has started by then, so
// none can run twice.
func (p *Provisioner) newSession(ctx context.Context) (*ssh.Session, error) {
	if client := p.Client; client != nil {
		// On a connection that went silent, NewSession would block until TCP
		// gives up. Closing the client ends it on a direct connection. Through a
		// bastion it does not: that close waits for an answer from the bastion,
		// so NewSession still blocks when the path to the bastion is silent.
		timeout := p.dialer.Timeouts.Handshake
		if timeout <= 0 {
			timeout = sshutil.DefaultHandshakeTimeout
		}
		timer := time.AfterFunc(timeout, func() { _ = client.Close() })
		session, err := client.NewSession()
		if timer.Stop() && err == nil {
			return session, nil
		}
		_ = client.Close()
		p.Client = nil
	}
	if err := p.ensureClient(ctx); err != nil {
		return nil, err
	}
	session, err := p.Client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("failed to create session: %w", err)
	}
	return session, nil
}

// Close tears down the resources the provisioner owns: the SSH client and the
// transport (which for SSM/bastion holds an OS process or a hop-1 SSH client).
// It is idempotent and safe on a partially-constructed Provisioner. The Dialer
// never closes the transport — that lifecycle belongs to the caller, i.e. here.
func (p *Provisioner) Close() error {
	var err error
	if p.Client != nil {
		if cerr := p.Client.Close(); cerr != nil {
			err = cerr
		}
		p.Client = nil
	}
	if p.transport != nil {
		if terr := p.transport.Close(); terr != nil && err == nil {
			err = terr
		}
		p.transport = nil
	}
	return err
}

// waitForNodeReboot waits for the node to reboot and come back online after a kernel version change
func (p *Provisioner) waitForNodeReboot() error {
	p.log.Info("Kernel version change detected, waiting for node to reboot...")

	// Check if the connection is still active before closing
	if p.Client != nil {
		// Try to create a new session to check if connection is alive
		session, err := p.Client.NewSession()
		if err == nil {
			_ = session.Close()
			// Connection is alive, close it
			if err := p.Client.Close(); err != nil {
				return fmt.Errorf("failed to close ssh client: %w", err)
			}
		}
		// If we get here, either the connection was already closed or we couldn't create a session
		p.Client = nil
	}

	// Wait for the node to come back up
	maxRetries := 10
	retryInterval := 30 * time.Second

	for i := 0; i < maxRetries; i++ {
		p.log.Info("Waiting for node to come back online...")
		time.Sleep(retryInterval)

		// p.Client is nil here, so ensureClient re-dials the rebooted node.
		//nolint:contextcheck // Run/waitForNodeReboot have no ctx parameter (follow-up); Background is the adoption boundary.
		if err := p.ensureClient(context.Background()); err == nil {
			p.log.Info("Node is back online, continuing with provisioning...")
			return nil
		}

		if i == maxRetries-1 {
			return fmt.Errorf("node did not come back online after %d attempts", maxRetries)
		}
	}

	return nil
}

// Run provisions the environment and returns component provenance status.
// The returned ComponentsStatus captures source/version/commit information
// for each installed component.
func (p *Provisioner) Run(env v1alpha1.Environment) (*v1alpha1.ComponentsStatus, error) {
	// Validate all user-supplied inputs that will be interpolated into shell scripts
	if err := templates.ValidateTemplateInputs(env); err != nil {
		return nil, fmt.Errorf("template input validation failed: %w", err)
	}

	dependencies := NewDependencies(&env)

	// Create kubeadm config file if required installer is kubeadm and not using legacy mode
	if env.Spec.Kubernetes.KubernetesInstaller == "kubeadm" {
		// Set the k8s endpoint host to the host url
		env.Spec.Kubernetes.K8sEndpointHost = p.HostUrl

		// Check if we need to use legacy mode
		kubernetes, err := templates.NewKubernetes(env)
		if err != nil {
			return nil, fmt.Errorf("failed to create kubernetes template: %w", err)
		}

		// Only create kubeadm config file if not using legacy mode
		if !kubernetes.UseLegacyInit {
			if err := p.createKubeAdmConfig(env); err != nil {
				return nil, fmt.Errorf("failed to create kubeadm config file: %w", err)
			}
		}
	}

	// kind-config
	// Create kind config file if it is provided
	if env.Spec.Kubernetes.KubernetesInstaller == "kind" && env.Spec.Kubernetes.KindConfig != "" {
		if err := p.createKindConfig(env); err != nil {
			return nil, fmt.Errorf("failed to create kind config file: %w", err)
		}
	}

	for _, node := range dependencies.Resolve() {
		// Add script header and common functions to the script
		if err := addScriptHeader(&p.tpl); err != nil {
			return nil, fmt.Errorf("failed to add shebang to the script: %w", err)
		}
		// Execute the template for the dependency
		if err := node(&p.tpl, env); err != nil {
			return nil, fmt.Errorf("failed to execute template: %w", err)
		}
		// Provision the instance
		if err := p.provision(); err != nil {
			return nil, fmt.Errorf("failed to provision: %w", err)
		}

		// If kernel version is specified, wait for the node to reboot
		if env.Spec.Kernel.Version != "" {
			if err := p.waitForNodeReboot(); err != nil {
				return nil, err
			}
		} else {
			// Reset the connection, this step is needed to make sure some configuration changes take effect
			// e.g after installing docker, the user needs to be added to the docker group
			if err := p.resetConnection(); err != nil {
				return nil, fmt.Errorf("failed to reset connection: %w", err)
			}
		}

		// Clear the template buffer
		p.tpl.Reset()
	}

	// Build component provenance status from spec
	return BuildComponentsStatus(env), nil
}

// resetConnection is the deliberate force-refresh between dependencies: it
// closes and nils p.Client so the NEXT ensureClient re-dials from scratch. This
// is the one place a fresh connection is mandatory (e.g. so a just-added docker
// group membership takes effect on the new login session); it must NOT reuse.
// The transport is left intact — it is reused by the subsequent re-dial.
func (p *Provisioner) resetConnection() error {
	// Check if the connection is still active before closing
	if p.Client != nil {
		// Try to create a new session to check if connection is alive
		session, err := p.Client.NewSession()
		if err == nil {
			_ = session.Close()
			// Connection is alive, close it
			if err := p.Client.Close(); err != nil {
				return fmt.Errorf("failed to close ssh client: %w", err)
			}
		}
		// If we get here, either the connection was already closed or we couldn't create a session
		p.Client = nil
	}

	return nil
}

// startError keeps the command out of an error from Start, Output or
// CombinedOutput. When the server refuses to start a command, that error repeats
// all of it, and a script can hold credentials.
func (p *Provisioner) startError(command string, err error) error {
	if command != "" && strings.Contains(err.Error(), command) {
		return fmt.Errorf("the server on %s refused to start the command", p.HostUrl)
	}
	return err
}

func (p *Provisioner) provision() error {
	return p.runScript(p.tpl.String())
}

// runScript runs script on the node and copies its output to stdout.
func (p *Provisioner) runScript(script string) error {
	// Reuse a live connection, heal a dropped one (resetConnection between
	// dependencies force-refreshes by nil-ing p.Client, which makes this re-dial).
	session, err := p.newSession(context.Background())
	if err != nil {
		return err
	}
	defer func() { _ = session.Close() }()

	// Each stream has its own redactor: a line that arrives in pieces is not
	// mixed with the other stream before the credentials in it are replaced.
	reader, writer := io.Pipe()
	stdout := &redactingWriter{out: writer, secrets: p.secrets}
	stderr := &redactingWriter{out: writer, secrets: p.secrets}
	session.Stdout = stdout
	session.Stderr = stderr

	var wg sync.WaitGroup
	copyErrCh := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, err := io.Copy(os.Stdout, reader); err != nil {
			copyErrCh <- fmt.Errorf("failed to copy from reader: %w", err)
			_, _ = io.Copy(io.Discard, reader) // the script must not block on its output
		}
	}()

	// run the script
	if err = session.Start(script); err != nil {
		_ = writer.Close() // unblock io.Copy goroutine
		wg.Wait()
		return fmt.Errorf("failed to start session: %w", p.startError(script, err))
	}
	err = session.Wait()
	stdout.flush()
	stderr.flush()
	_ = writer.Close()
	wg.Wait()
	if err != nil {
		return fmt.Errorf("failed to wait for session: %w", err)
	}
	_ = reader.Close()

	select {
	case copyErr := <-copyErrCh:
		return copyErr
	default:
	}

	return nil
}

func (p *Provisioner) createKindConfig(env v1alpha1.Environment) error {
	remoteFilePath := remoteKindConfig

	// Session 1: create remote directory
	session1, err := p.Client.NewSession()
	if err != nil {
		return fmt.Errorf("failed to create session: %w", err)
	}
	if err := session1.Run("sudo mkdir -p /etc/kubernetes"); err != nil {
		_ = session1.Close()
		return fmt.Errorf("failed to create remote directory /etc/kubernetes: %w", err)
	}
	_ = session1.Close()

	// Session 2: write file to remote
	session2, err := p.Client.NewSession()
	if err != nil {
		return fmt.Errorf("failed to create session: %w", err)
	}
	defer func() { _ = session2.Close() }()

	remoteFile, err := session2.StdinPipe()
	if err != nil {
		return fmt.Errorf("failed to open remote file %s: %w", remoteFilePath, err)
	}
	if err := session2.Start("cat > " + remoteFilePath); err != nil {
		return fmt.Errorf("failed to start session: %w", err)
	}

	// Resolve local file path
	kindConfigPath := env.Spec.Kubernetes.KindConfig
	if !filepath.IsAbs(kindConfigPath) {
		cwd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("failed to get current working directory: %w", err)
		}
		kindConfigPath = filepath.Join(cwd, strings.TrimPrefix(kindConfigPath, "./"))
	}

	localFile, err := os.Open(kindConfigPath) //nolint:gosec // path from user-provided config
	if err != nil {
		return fmt.Errorf("failed to open local file %s: %w", kindConfigPath, err)
	}
	defer func() { _ = localFile.Close() }()

	if _, err := io.Copy(remoteFile, localFile); err != nil {
		return fmt.Errorf("failed to copy local file %s to remote file %s: %w", kindConfigPath, remoteFilePath, err)
	}

	_ = remoteFile.Close()
	if err := session2.Wait(); err != nil {
		return fmt.Errorf("failed to wait for command to complete: %w", err)
	}

	return nil
}

// kubeadmConfigLocalPath returns the local cache path for a kubeadm config file.
// Each environment gets a unique file to prevent race conditions when multiple
// holodeck processes run concurrently.
func kubeadmConfigLocalPath(envName string) string {
	cachePath := filepath.Join(os.Getenv("HOME"), ".cache", "holodeck")
	return filepath.Join(cachePath, fmt.Sprintf("kubeadm-config-%s.yaml", envName))
}

// createKubeAdmConfig creates a kubeadm config file on the remote machine
// at /etc/kubernetes/kubeadm-config.yaml
func (p *Provisioner) createKubeAdmConfig(env v1alpha1.Environment) error {
	localFilePath := kubeadmConfigLocalPath(env.Name)
	cachePath := filepath.Dir(localFilePath)
	remoteFilePath := "/etc/kubernetes/kubeadm-config.yaml"
	tempRemotePath := "/tmp/kubeadm-config.yaml" // Temporary upload path

	// Ensure local directory exists
	//nolint:gosec // G703: cachePath built from filepath.Join(HOME, ".cache", "holodeck")
	if err := os.MkdirAll(cachePath, 0750); err != nil {
		return fmt.Errorf("failed to create local cache directory: %w", err)
	}

	// Create kubeadm config file locally
	var kubeadmConfigContent string

	kConfig, err := templates.NewKubeadmConfig(env)
	if err != nil {
		return fmt.Errorf("failed to create kubeadm config: %w", err)
	}

	kubeadmConfigContent, err = kConfig.GenerateKubeadmConfig()
	if err != nil {
		return fmt.Errorf("failed to generate kubeadm config: %w", err)
	}

	// Write kubeadm config to local file
	//nolint:gosec // G703: path derived from HOME/.cache/holodeck
	if err := os.WriteFile(localFilePath, []byte(kubeadmConfigContent), 0600); err != nil {
		return fmt.Errorf("failed to write kubeadm config to local file: %w", err)
	}

	// Copy the local file to the remote machine using SFTP
	if err := p.copyFileToRemoteSFTP(localFilePath, tempRemotePath); err != nil {
		return fmt.Errorf("failed to copy kubeadm config to remote host: %w", err)
	}

	// Move the temporary file to the final destination
	session, err := p.Client.NewSession()
	if err != nil {
		return fmt.Errorf("failed to create session: %w", err)
	}
	if err := session.Run("sudo mkdir -p /etc/kubernetes"); err != nil {
		_ = session.Close()
		return fmt.Errorf("failed to create directory on remote host: %w", err)
	}
	_ = session.Close()

	// Move the temporary file to the final destination
	session, err = p.Client.NewSession()
	if err != nil {
		return fmt.Errorf("failed to create session: %w", err)
	}
	if err := session.Run(fmt.Sprintf("sudo mv %s %s", tempRemotePath, remoteFilePath)); err != nil {
		_ = session.Close()
		return fmt.Errorf("failed to move kubeadm config to final destination: %w", err)
	}
	_ = session.Close()

	return nil
}

// copyFileToRemoteSFTP copies a file from local to a remote server using SFTP.
func (p *Provisioner) copyFileToRemoteSFTP(localPath, remotePath string) error {
	// Open an SSH session
	client, err := sftp.NewClient(p.Client)
	if err != nil {
		return fmt.Errorf("failed to start SFTP session: %w", err)
	}
	defer func() { _ = client.Close() }()

	// Open local file
	localFile, err := os.Open(localPath) // nolint:gosec
	if err != nil {
		return fmt.Errorf("failed to open local file: %w", err)
	}
	defer func() { _ = localFile.Close() }()

	// Open remote file for writing
	remoteFile, err := client.Create(remotePath)
	if err != nil {
		return fmt.Errorf("failed to create remote file: %w", err)
	}
	defer func() { _ = remoteFile.Close() }()

	// Copy local file to remote file
	if _, err := remoteFile.ReadFrom(localFile); err != nil {
		return fmt.Errorf("failed to copy file content: %w", err)
	}

	return nil
}

func addScriptHeader(tpl *bytes.Buffer) error {
	if err := shebangTmpl.Execute(tpl, nil); err != nil {
		return fmt.Errorf("failed to add shebang to the script: %w", err)
	}
	if err := commonFuncsTmpl.Execute(tpl, nil); err != nil {
		return fmt.Errorf("failed to add common functions to the script: %w", err)
	}
	return nil
}

// WithSSHConfig supplies advanced SSH settings (bastion hop, agent auth,
// host-key policy, timeouts, retries). A nil cfg preserves the historical
// direct-dial envelope: 20 attempts x 1s, 15s handshake, 30s keepalive.
func WithSSHConfig(cfg *v1alpha1.SSHConfig) Option {
	return func(p *Provisioner) {
		p.sshConfig = cfg
	}
}

// dialerFromSSHConfig builds the sshutil.Dialer for the target hop. A nil cfg
// leaves the retry/timeout fields zero so sshutil applies its defaults, which
// are exactly the legacy provisioner envelope (20x1s handshake=15s keepalive=30s).
func dialerFromSSHConfig(keyPath, userName string, cfg *v1alpha1.SSHConfig, log *logger.FunLogger) *sshutil.Dialer {
	d := &sshutil.Dialer{
		Auth:    sshutil.AuthConfig{User: userName, KeyPath: keyPath},
		HostKey: HostKeyPolicy(cfg),
		Log:     log,
	}
	if cfg == nil {
		return d
	}
	d.Auth.UseAgent = cfg.UseAgent
	d.Auth.AgentSocket = cfg.AgentSocket
	if cfg.MaxRetries > 0 {
		d.Retry.MaxAttempts = cfg.MaxRetries
	}
	d.Timeouts.Handshake = cfg.HandshakeTimeout.Duration
	d.Timeouts.Keepalive = cfg.KeepaliveInterval.Duration
	return d
}

// transportFromSSHConfig selects the transport for hostUrl. A bastion in cfg
// yields a two-hop BastionTransport whose hop-1 Dialer carries the bastion's own
// credentials (falling back to the target's when unset) and the configured
// host-key policy; hop-2 targets hostUrl. Otherwise a plain DirectTransport.
func transportFromSSHConfig(hostUrl, keyPath, userName string, cfg *v1alpha1.SSHConfig, log *logger.FunLogger) Transport {
	if bt := NewBastionTransport(hostUrl, keyPath, userName, cfg, log); bt != nil {
		return bt
	}
	// N1: connectTimeout bounds the TCP dial phase. A zero/unset value keeps
	// the legacy DefaultDirectDialTimeout (10s) exactly.
	if cfg != nil && cfg.ConnectTimeout.Duration > 0 {
		return sshutil.NewDirectTransportTimeout(hostUrl, cfg.ConnectTimeout.Duration)
	}
	return sshutil.NewDirectTransport(hostUrl)
}

// HostKeyPolicy returns the host-key policy cfg requests: accept-new when cfg
// or its knownHostsPolicy is unset. Callers validate cfg before using it, so an
// unknown value never reaches the dialer.
func HostKeyPolicy(cfg *v1alpha1.SSHConfig) sshutil.HostKeyPolicy {
	if cfg == nil || cfg.KnownHostsPolicy == "" {
		return sshutil.HostKeyPolicyAcceptNew
	}
	return sshutil.HostKeyPolicy(cfg.KnownHostsPolicy)
}

// NewBastionTransport returns the two-hop transport to hostUrl through the
// bastion cfg names, or nil when cfg names none. The hop-1 Dialer carries the
// bastion's own credentials, falling back to the target's userName and keyPath,
// and the host-key policy cfg requests. Its retry and timeout fields are zero,
// which selects the sshutil defaults; callers may set them.
func NewBastionTransport(hostUrl, keyPath, userName string, cfg *v1alpha1.SSHConfig, log *logger.FunLogger) *sshutil.BastionTransport {
	if cfg == nil || cfg.Bastion == nil {
		return nil
	}
	bastionUser := cfg.Bastion.Username
	if bastionUser == "" {
		bastionUser = userName
	}
	bastionKey := cfg.Bastion.PrivateKey
	if bastionKey == "" {
		bastionKey = keyPath
	}
	return &sshutil.BastionTransport{
		Bastion:    cfg.Bastion.Host,
		TargetHost: hostUrl,
		Dialer: &sshutil.Dialer{
			Auth:    sshutil.AuthConfig{User: bastionUser, KeyPath: bastionKey},
			HostKey: HostKeyPolicy(cfg),
			Log:     log,
		},
	}
}
