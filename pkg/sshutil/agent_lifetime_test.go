//go:build linux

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

package sshutil

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/NVIDIA/holodeck/pkg/sshutil/sshtest"
)

// agentBatch is the number of dials between two settled checkpoints.
const agentBatch = 8

// agentReaderFrame identifies the goroutine the agent client starts to read
// replies from its socket; one runs per open agent client connection.
const agentReaderFrame = "golang.org/x/crypto/ssh/agent.(*pipeline).readLoop("

// agentFixture is an in-process ssh-agent on a private Unix socket holding a
// single ed25519 key.
type agentFixture struct {
	path string
	pub  ssh.PublicKey

	ln    net.Listener
	mu    sync.Mutex
	conns []net.Conn
	wg    sync.WaitGroup
}

func newAgentFixture(t *testing.T) *agentFixture {
	t.Helper()
	// os.MkdirTemp keeps the socket path well under the 108-byte sun_path
	// limit; t.TempDir embeds the full test name.
	dir, err := os.MkdirTemp("", "agent")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	keyring := agent.NewKeyring()
	require.NoError(t, keyring.Add(agent.AddedKey{PrivateKey: priv}))
	signer, err := ssh.NewSignerFromSigner(priv)
	require.NoError(t, err)

	f := &agentFixture{path: filepath.Join(dir, "s.sock"), pub: signer.PublicKey()}
	f.ln, err = net.Listen("unix", f.path)
	require.NoError(t, err)

	f.wg.Go(func() {
		for {
			c, err := f.ln.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			f.conns = append(f.conns, c)
			f.mu.Unlock()
			f.wg.Go(func() {
				// ServeAgent returns once the client end closes; the fixture
				// end stays open until then.
				_ = agent.ServeAgent(keyring, c)
				_ = c.Close()
			})
		}
	})
	t.Cleanup(func() {
		_ = f.ln.Close()
		f.mu.Lock()
		for _, c := range f.conns {
			_ = c.Close()
		}
		f.mu.Unlock()
		f.wg.Wait()
	})
	return f
}

// sockets counts this process's open Unix stream sockets on the fixture
// path. Client ends report the fixture path as their peer; fixture ends
// report it as their local name and have a peer. The listener has no peer
// and is in neither count.
func (f *agentFixture) sockets() (client, server int) {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return -1, -1
	}
	for _, e := range entries {
		fd, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		link, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name()))
		if err != nil || !strings.HasPrefix(link, "socket:[") {
			continue
		}
		peer, perr := syscall.Getpeername(fd)
		if perr != nil {
			continue
		}
		if u, ok := peer.(*syscall.SockaddrUnix); ok && u.Name == f.path {
			client++
			continue
		}
		local, lerr := syscall.Getsockname(fd)
		if lerr != nil {
			continue
		}
		if u, ok := local.(*syscall.SockaddrUnix); ok && u.Name == f.path {
			server++
		}
	}
	return client, server
}

// agentReaders counts goroutines whose stack holds the agent client reader.
func agentReaders() int {
	var buf bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&buf, 2); err != nil {
		return -1
	}
	return strings.Count(buf.String(), agentReaderFrame)
}

// checkAgentSettled waits for the client socket, fixture socket and agent
// reader counts to reach the wanted values and logs what it observed. A
// mismatch fails the test but lets it continue, so later checkpoints still
// report their counts.
func checkAgentSettled(t *testing.T, f *agentFixture, checkpoint string, wantClient, wantServer, wantReaders int) {
	t.Helper()
	var client, server, readers int
	deadline := time.Now().Add(5 * time.Second)
	for {
		client, server = f.sockets()
		readers = agentReaders()
		if client == wantClient && server == wantServer && readers == wantReaders {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Logf("%s: client sockets=%d fixture sockets=%d agent readers=%d", checkpoint, client, server, readers)
	if client != wantClient || server != wantServer || readers != wantReaders {
		t.Errorf("%s: want client sockets=%d fixture sockets=%d agent readers=%d, got %d/%d/%d",
			checkpoint, wantClient, wantServer, wantReaders, client, server, readers)
	}
}

// agentDialer returns a Dialer that authenticates only through f.
func agentDialer(f *agentFixture, retry RetryPolicy, handshake time.Duration) *Dialer {
	return &Dialer{
		Auth:     AuthConfig{User: "tester", UseAgent: true, AgentSocket: f.path},
		HostKey:  HostKeyPolicyOff,
		Retry:    retry,
		Timeouts: TimeoutConfig{Handshake: handshake},
	}
}

// cancelingTransport cancels the dial context and fails, so Dial ends in its
// retry delay with a canceled context.
type cancelingTransport struct{ cancel context.CancelFunc }

func (c cancelingTransport) DialContext(context.Context) (net.Conn, error) {
	c.cancel()
	return nil, errors.New("synthetic dial failure")
}
func (cancelingTransport) Target() string { return "synthetic" }
func (cancelingTransport) Close() error   { return nil }

// blackHole accepts TCP connections and never sends an SSH banner.
func blackHole(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var (
		mu    sync.Mutex
		conns []net.Conn
		wg    sync.WaitGroup
	)
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	})
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return ln.Addr().String()
}

// holdingServer authenticates pub, then hands each server connection to the
// test so the test decides when the server side drops it.
func holdingServer(t *testing.T, pub ssh.PublicKey) (string, <-chan *ssh.ServerConn) {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	hostSigner, err := ssh.NewSignerFromSigner(hostPriv)
	require.NoError(t, err)
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(key.Marshal(), pub.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized key")
		},
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	out := make(chan *ssh.ServerConn, 1)
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			sc, chans, reqs, err := ssh.NewServerConn(nc, cfg)
			if err != nil {
				_ = nc.Close()
				continue
			}
			go ssh.DiscardRequests(reqs)
			go func() {
				for ch := range chans {
					_ = ch.Reject(ssh.Prohibited, "no channels")
				}
			}()
			select {
			case out <- sc:
			case <-done:
				_ = sc.Close()
				return
			}
		}
	})
	t.Cleanup(func() {
		close(done)
		_ = ln.Close()
		wg.Wait()
	})
	return ln.Addr().String(), out
}

// TestDialer_AgentReleasedOnFailedDial checks that a Dial using the agent
// leaves no agent socket or agent reader behind on each unsuccessful path.
func TestDialer_AgentReleasedOnFailedDial(t *testing.T) {
	tests := []struct {
		name string
		// dial performs one Dial that must fail and asserts its error.
		dial func(t *testing.T, f *agentFixture, target string)
		// target returns the address Dial is pointed at.
		target func(t *testing.T, f *agentFixture) string
	}{
		{
			name: "context canceled before the first attempt",
			target: func(t *testing.T, f *agentFixture) string {
				return sshtest.NewServer(t, f.pub).Addr()
			},
			dial: func(t *testing.T, f *agentFixture, target string) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				d := agentDialer(f, RetryPolicy{MaxAttempts: 1}, time.Second)
				client, err := d.Dial(ctx, target, nil)
				assert.Nil(t, client)
				require.ErrorIs(t, err, context.Canceled)
			},
		},
		{
			name: "context canceled during the retry delay",
			target: func(*testing.T, *agentFixture) string {
				return "synthetic"
			},
			dial: func(t *testing.T, f *agentFixture, target string) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				d := agentDialer(f, RetryPolicy{MaxAttempts: 3, Delay: time.Minute}, time.Second)
				client, err := d.Dial(ctx, target, cancelingTransport{cancel: cancel})
				assert.Nil(t, client)
				require.ErrorIs(t, err, context.Canceled)
			},
		},
		{
			name:   "handshake timeout on every attempt",
			target: func(t *testing.T, _ *agentFixture) string { return blackHole(t) },
			dial: func(t *testing.T, f *agentFixture, target string) {
				d := agentDialer(f, RetryPolicy{MaxAttempts: 2, Delay: time.Millisecond}, 20*time.Millisecond)
				client, err := d.Dial(context.Background(), target, nil)
				assert.Nil(t, client)
				require.ErrorContains(t, err, "after 2 attempts")
				require.ErrorIs(t, err, os.ErrDeadlineExceeded)
			},
		},
		{
			name: "server rejects the agent key",
			target: func(t *testing.T, _ *agentFixture) string {
				_, otherPub := sshtest.GenerateKey(t)
				return sshtest.NewServer(t, otherPub).Addr()
			},
			dial: func(t *testing.T, f *agentFixture, target string) {
				d := agentDialer(f, RetryPolicy{MaxAttempts: 1}, 5*time.Second)
				client, err := d.Dial(context.Background(), target, nil)
				assert.Nil(t, client)
				// "publickey" in the attempted methods shows the agent
				// signers were consulted during the handshake.
				require.ErrorContains(t, err, "unable to authenticate, attempted methods [none publickey]")
			},
		},
		{
			// Dial returns at the first rejected host key instead of
			// running out of attempts.
			name: "policy rejects the host key",
			target: func(t *testing.T, f *agentFixture) string {
				home := t.TempDir() // empty known_hosts: every host is unknown
				t.Setenv("HOME", home)
				t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
				return sshtest.NewServer(t, f.pub).Addr()
			},
			dial: func(t *testing.T, f *agentFixture, target string) {
				d := agentDialer(f, RetryPolicy{MaxAttempts: 3, Delay: time.Minute}, 5*time.Second)
				d.HostKey = HostKeyPolicyStrict
				client, err := d.Dial(context.Background(), target, nil)
				assert.Nil(t, client)
				require.ErrorContains(t, err, "rejected by strict host-key policy")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newAgentFixture(t)
			target := tt.target(t, f)
			checkAgentSettled(t, f, "before dials", 0, 0, 0)
			for batch := 1; batch <= 2; batch++ {
				for range agentBatch {
					tt.dial(t, f, target)
				}
				checkAgentSettled(t, f, "after batch "+strconv.Itoa(batch), 0, 0, 0)
			}
		})
	}
}

// TestDialer_AgentLivesWithClient checks that a successful agent dial keeps
// the agent connection open for the life of the SSH connection and releases
// it when that connection ends from either side.
func TestDialer_AgentLivesWithClient(t *testing.T) {
	t.Run("client closes the connection", func(t *testing.T) {
		f := newAgentFixture(t)
		srv := sshtest.NewServer(t, f.pub, sshtest.WithExecOutput("pong\n"))
		d := agentDialer(f, RetryPolicy{MaxAttempts: 1}, 5*time.Second)

		for batch := 1; batch <= 2; batch++ {
			clients := make([]*ssh.Client, 0, agentBatch)
			for range agentBatch {
				client, err := d.Dial(context.Background(), srv.Addr(), nil)
				require.NoError(t, err)
				clients = append(clients, client)
			}
			checkAgentSettled(t, f, "batch "+strconv.Itoa(batch)+" open", agentBatch, agentBatch, agentBatch)

			for _, client := range clients {
				sess, err := client.NewSession()
				require.NoError(t, err)
				out, err := sess.Output("noop")
				require.NoError(t, err)
				assert.Equal(t, "pong\n", string(out))
			}
			// The agent connections stay open while the SSH connections do.
			checkAgentSettled(t, f, "batch "+strconv.Itoa(batch)+" after exec", agentBatch, agentBatch, agentBatch)

			for _, client := range clients {
				require.NoError(t, client.Close())
				// A second Close must leave every count unchanged.
				_ = client.Close()
			}
			checkAgentSettled(t, f, "batch "+strconv.Itoa(batch)+" closed", 0, 0, 0)
		}
	})

	t.Run("server drops the connection", func(t *testing.T) {
		f := newAgentFixture(t)
		addr, serverConns := holdingServer(t, f.pub)
		d := agentDialer(f, RetryPolicy{MaxAttempts: 1}, 5*time.Second)

		client, err := d.Dial(context.Background(), addr, nil)
		require.NoError(t, err)
		sc := <-serverConns
		checkAgentSettled(t, f, "connection open", 1, 1, 1)

		require.NoError(t, sc.Close())
		// The client has not called Close; the end of the connection alone
		// releases the agent.
		checkAgentSettled(t, f, "server closed", 0, 0, 0)
		_ = client.Close()
		checkAgentSettled(t, f, "client closed", 0, 0, 0)
	})
}

// TestDialer_AgentThroughBastion checks the agent connection of a target dial
// that runs through a bastion. The bastion hop authenticates with a key file,
// so each target dial opens exactly one agent connection.
func TestDialer_AgentThroughBastion(t *testing.T) {
	keyPath, keyPub := sshtest.GenerateKey(t)
	_, otherPub := sshtest.GenerateKey(t)
	bastionTo := func(bastion, target string) *BastionTransport {
		return &BastionTransport{
			Bastion:    bastion,
			TargetHost: target,
			Dialer: &Dialer{
				Auth:    AuthConfig{User: "tester", KeyPath: keyPath},
				HostKey: HostKeyPolicyOff,
				Retry:   RetryPolicy{MaxAttempts: 1},
			},
		}
	}

	failures := []struct {
		name string
		// bastionPub is the client key the bastion accepts.
		bastionPub ssh.PublicKey
		wantErr    string
	}{
		{name: "bastion hop fails", bastionPub: otherPub, wantErr: "bastion hop-1 dial"},
		{name: "target rejects the agent key", bastionPub: keyPub, wantErr: "after 1 attempts: ssh: handshake failed: ssh: unable to authenticate, attempted methods [none publickey]"},
	}
	for _, tt := range failures {
		t.Run(tt.name, func(t *testing.T) {
			f := newAgentFixture(t)
			bastion := sshtest.NewServer(t, tt.bastionPub, sshtest.WithForwarding())
			target := sshtest.NewServer(t, otherPub)
			for batch := 1; batch <= 2; batch++ {
				for range agentBatch {
					tr := bastionTo(bastion.Addr(), target.Addr())
					client, err := agentDialer(f, RetryPolicy{MaxAttempts: 1}, 5*time.Second).Dial(context.Background(), target.Addr(), tr)
					assert.Nil(t, client)
					require.ErrorContains(t, err, tt.wantErr)
					require.NoError(t, tr.Close())
				}
				checkAgentSettled(t, f, "after batch "+strconv.Itoa(batch), 0, 0, 0)
			}
		})
	}

	closers := []struct {
		name  string
		close func(client *ssh.Client, tr *BastionTransport) error
	}{
		{name: "client closes", close: func(client *ssh.Client, _ *BastionTransport) error { return client.Close() }},
		{name: "bastion connection closes", close: func(_ *ssh.Client, tr *BastionTransport) error { return tr.Close() }},
	}
	for _, tt := range closers {
		t.Run(tt.name, func(t *testing.T) {
			f := newAgentFixture(t)
			bastion := sshtest.NewServer(t, keyPub, sshtest.WithForwarding())
			target := sshtest.NewServer(t, f.pub)
			tr := bastionTo(bastion.Addr(), target.Addr())
			defer func() { _ = tr.Close() }()

			client, err := agentDialer(f, RetryPolicy{MaxAttempts: 1}, 5*time.Second).Dial(context.Background(), target.Addr(), tr)
			require.NoError(t, err)
			defer func() { _ = client.Close() }()
			require.Equal(t, 1, bastion.Forwards(), "the target dial must run through the bastion")
			checkAgentSettled(t, f, "connection open", 1, 1, 1)

			require.NoError(t, tt.close(client, tr))
			checkAgentSettled(t, f, "connection closed", 0, 0, 0)
		})
	}
}

// TestDialer_AgentLifetimeControls validates the counters: key-only dials
// never touch the agent, and an agent client the test closes itself is
// counted while open and gone once closed.
func TestDialer_AgentLifetimeControls(t *testing.T) {
	t.Run("key authentication opens no agent connection", func(t *testing.T) {
		f := newAgentFixture(t)
		keyPath, pub := sshtest.GenerateKey(t)
		srv := sshtest.NewServer(t, pub, sshtest.WithExecOutput("pong\n"))
		d := &Dialer{
			Auth:    AuthConfig{User: "tester", KeyPath: keyPath, AgentSocket: f.path},
			HostKey: HostKeyPolicyOff,
			Retry:   RetryPolicy{MaxAttempts: 1},
		}

		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		for range agentBatch {
			_, err := d.Dial(canceled, srv.Addr(), nil)
			require.ErrorIs(t, err, context.Canceled)
		}
		checkAgentSettled(t, f, "after canceled key dials", 0, 0, 0)

		client, err := d.Dial(context.Background(), srv.Addr(), nil)
		require.NoError(t, err)
		checkAgentSettled(t, f, "key client open", 0, 0, 0)
		require.NoError(t, client.Close())
		checkAgentSettled(t, f, "key client closed", 0, 0, 0)
	})

	t.Run("explicitly closed agent client is counted then released", func(t *testing.T) {
		f := newAgentFixture(t)
		conn, err := net.Dial("unix", f.path)
		require.NoError(t, err)
		keys, err := agent.NewClient(conn).List()
		require.NoError(t, err)
		require.Len(t, keys, 1)
		assert.Equal(t, f.pub.Marshal(), keys[0].Marshal())
		checkAgentSettled(t, f, "agent client open", 1, 1, 1)

		require.NoError(t, conn.Close())
		checkAgentSettled(t, f, "agent client closed", 0, 0, 0)
	})
}
