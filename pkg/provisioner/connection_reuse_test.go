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

package provisioner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/sshutil"
	"github.com/NVIDIA/holodeck/pkg/sshutil/sshtest"
)

// trackedTransport counts the connections it opens and the ones still open, and
// can break the newest one.
type trackedTransport struct {
	Transport
	refuse  func() error // fails a dial when set
	onClose func()       // runs first in Close when set

	mu     sync.Mutex
	dials  int
	open   int
	closed bool
	newest *trackedConn
}

func (tr *trackedTransport) DialContext(ctx context.Context) (net.Conn, error) {
	if tr.refuse != nil {
		return nil, tr.refuse()
	}
	conn, err := tr.Transport.DialContext(ctx)
	if err != nil {
		return nil, err
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.dials++
	tr.open++
	tr.closed = false
	tr.newest = &trackedConn{Conn: conn, transport: tr, silent: make(chan struct{})}
	return tr.newest, nil
}

func (tr *trackedTransport) Close() error {
	if tr.onClose != nil {
		tr.onClose()
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.closed = true
	return tr.Transport.Close()
}

func (tr *trackedTransport) counts() (dials, open int, closed bool) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.dials, tr.open, tr.closed
}

func (tr *trackedTransport) connection() *trackedConn {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.newest
}

type trackedConn struct {
	net.Conn
	transport *trackedTransport
	silent    chan struct{} // closed to lose what is written without an error
	closeOnce sync.Once
}

func (c *trackedConn) Write(p []byte) (int, error) {
	select {
	case <-c.silent:
		return len(p), nil
	default:
		return c.Conn.Write(p)
	}
}

func (c *trackedConn) Close() error {
	c.closeOnce.Do(func() {
		c.transport.mu.Lock()
		c.transport.open--
		c.transport.mu.Unlock()
	})
	return c.Conn.Close()
}

// track routes each node through a trackedTransport.
func (c *testCluster) track() []*trackedTransport {
	var transports []*trackedTransport
	for _, n := range append([]*testNode{c.first}, c.peers...) {
		tr := &trackedTransport{Transport: sshutil.NewDirectTransport(n.PublicIP)}
		n.Transport = tr
		transports = append(transports, tr)
	}
	return transports
}

// sshGoroutines counts the goroutines of SSH clients and servers.
func sshGoroutines() int {
	var stacks strings.Builder
	_ = pprof.Lookup("goroutine").WriteTo(&stacks, 2)
	n := 0
	for _, stack := range strings.Split(stacks.String(), "\n\n") {
		if strings.Contains(stack, "golang.org/x/crypto/ssh.") || strings.Contains(stack, "sshutil.startKeepalive") {
			n++
		}
	}
	return n
}

// requireReleased checks that every connection and transport is closed, and that
// the goroutines serving them end. The keepalive interval is 30 seconds, so the
// wait also shows that no goroutine lasts until its next tick.
func requireReleased(t *testing.T, transports []*trackedTransport, goroutines int) {
	t.Helper()
	for i, tr := range transports {
		dials, open, closed := tr.counts()
		assert.Zero(t, open, "open connections to node %d", i)
		if dials > 0 {
			assert.True(t, closed, "transport of node %d is closed", i)
		}
	}
	require.Eventually(t, func() bool { return sshGoroutines() <= goroutines }, 20*time.Second, 10*time.Millisecond,
		"goroutines are left behind")
}

const testCredentials = testJoinToken + "\n" + testCAHash + "\n" + testCertKey

func TestProvisionCluster_ReusesOneConnectionPerNode(t *testing.T) {
	tests := []struct {
		name   string
		docker bool
		first  []string // phase@connection
		peers  []string
	}{
		{
			name:  "without base dependencies",
			first: []string{"prereq@1", "init@1", "credentials@1", "configure@1"},
			peers: []string{"prereq@1", "join@1"},
		},
		{
			name:   "with a fresh login after Docker",
			docker: true,
			first:  []string{"docker@1", "prereq@2", "init@2", "credentials@2", "configure@2"},
			peers:  []string{"docker@1", "prereq@2", "join@2"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			goroutines := sshGoroutines()
			c := newTestCluster(t, true, testCredentials, joinSucceeds)
			if tt.docker {
				c.cp.Environment.Spec.ContainerRuntime.Name = "docker"
				c.cp.Environment.Spec.ContainerRuntime.Install = true
			}
			transports := c.track()
			got := make([][]string, len(transports))
			for i, n := range append([]*testNode{c.first}, c.peers...) {
				n.on = map[string]sshtest.ExecHandler{}
				for _, phase := range []string{"docker", "prereq", "init", "credentials", "join", "configure"} {
					n.on[phase] = func(_ string, stdout, _ io.Writer) uint32 {
						dials, _, _ := transports[i].counts()
						n.mu.Lock()
						defer n.mu.Unlock()
						got[i] = append(got[i], fmt.Sprintf("%s@%d", phase, dials))
						if phase == "credentials" {
							_, _ = io.WriteString(stdout, testCredentials)
						}
						return 0
					}
				}
			}

			_, err := c.provision(t)
			require.NoError(t, err)
			assert.Equal(t, [][]string{tt.first, tt.peers, tt.peers}, got)
			requireReleased(t, transports, goroutines)
		})
	}
}

func TestProvisionCluster_ReleasesConnectionsOnFailure(t *testing.T) {
	fail := func(string, io.Writer, io.Writer) uint32 { return 23 }
	tests := []struct {
		name   string
		node   int
		phases []string // on that node; the last one exits with status 23
	}{
		{name: "base dependency", node: 1, phases: []string{"docker"}},
		{name: "prerequisites", node: 2, phases: []string{"docker", "prereq"}},
		{name: "init", node: 0, phases: []string{"docker", "prereq", "init"}},
		{name: "credentials", node: 0, phases: []string{"docker", "prereq", "init", "credentials"}},
		{name: "control-plane join", node: 1, phases: []string{"docker", "prereq", "join"}},
		{name: "worker join", node: 2, phases: []string{"docker", "prereq", "join"}},
		{name: "configuration", node: 0, phases: []string{"docker", "prereq", "init", "credentials", "configure"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			goroutines := sshGoroutines()
			c := newTestCluster(t, true, testCredentials, joinSucceeds)
			c.cp.Environment.Spec.ContainerRuntime.Name = "docker"
			c.cp.Environment.Spec.ContainerRuntime.Install = true
			transports := c.track()
			node := append([]*testNode{c.first}, c.peers...)[tt.node]
			node.on = map[string]sshtest.ExecHandler{tt.phases[len(tt.phases)-1]: fail}

			_, err := c.provision(t)
			var exit *ssh.ExitError
			require.ErrorAs(t, err, &exit)
			assert.Equal(t, 23, exit.ExitStatus())
			assert.Equal(t, tt.phases, node.phases(), "the failed command is the last and is not repeated")
			requireReleased(t, transports, goroutines)
		})
	}

	t.Run("one node refuses the connection", func(t *testing.T) {
		goroutines := sshGoroutines()
		c := newTestCluster(t, true, testCredentials, joinSucceeds)
		transports := c.track()
		transports[2].refuse = func() error { return &knownhosts.RevokedError{} } // not retried
		_, err := c.provision(t)
		require.ErrorContains(t, err, "failed to connect to worker-0")
		requireReleased(t, transports, goroutines)
	})
}

// TestProvisionCluster_ClosesNodesConcurrently has transports whose Close returns
// only when every other one is closing too.
func TestProvisionCluster_ClosesNodesConcurrently(t *testing.T) {
	goroutines := sshGoroutines()
	c := newTestCluster(t, true, testCredentials, joinSucceeds)
	transports := c.track()
	var closing sync.WaitGroup
	closing.Add(len(transports))
	all := make(chan struct{})
	go func() {
		closing.Wait()
		close(all)
	}()
	for i, tr := range transports {
		tr.onClose = func() {
			closing.Done()
			select {
			case <-all:
			case <-time.After(5 * time.Second):
				t.Errorf("node %d is closed before the close of every other node starts", i)
			}
		}
	}

	_, err := c.provision(t)
	require.NoError(t, err)
	requireReleased(t, transports, goroutines)
}

// TestProvisionCluster_ReconnectsBeforeACommand loses the first control plane's
// connection while the worker joins, before the labels are applied.
func TestProvisionCluster_ReconnectsBeforeACommand(t *testing.T) {
	goroutines := sshGoroutines()
	c := newTestCluster(t, true, testCredentials, joinSucceeds)
	transports := c.track()
	c.peers[1].on = map[string]sshtest.ExecHandler{"join": func(string, io.Writer, io.Writer) uint32 {
		_ = transports[0].connection().Conn.Close()
		return 0
	}}

	_, err := c.provision(t)
	require.NoError(t, err)
	assert.Equal(t, []string{"prereq", "init", "credentials", "configure"}, c.first.phases())
	dials, _, _ := transports[0].counts()
	assert.Equal(t, 2, dials)
	requireReleased(t, transports, goroutines)
}

// TestProvisionCluster_ReconnectsBeforeEveryCommand uses servers that accept one
// command on each connection.
func TestProvisionCluster_ReconnectsBeforeEveryCommand(t *testing.T) {
	goroutines := sshGoroutines()
	c := newTestCluster(t, true, testCredentials, joinSucceeds, sshtest.WithSessionLimit(1))
	transports := c.track()

	_, err := c.provision(t)
	require.NoError(t, err)
	for i, n := range append([]*testNode{c.first}, c.peers...) {
		want := []string{"prereq", "join"}
		if n == c.first {
			want = []string{"prereq", "init", "credentials", "configure"}
		}
		assert.Equal(t, want, n.phases())
		dials, _, _ := transports[i].counts()
		assert.Equal(t, len(want), dials)
	}
	requireReleased(t, transports, goroutines)
}

// TestProvisionCluster_NeverRepeatsAStartedCommand loses the connection after the
// node has received kubeadm init.
func TestProvisionCluster_NeverRepeatsAStartedCommand(t *testing.T) {
	const running = "kubeadm init is running\n"
	tests := []struct {
		name    string
		opts    []sshtest.Option
		wait    bool // until the output of the command reaches holodeck
		wantErr string
	}{
		{name: "as it starts", opts: []sshtest.Option{sshtest.WithLateExecReply()}, wantErr: "failed to run kubeadm init: failed to start session"},
		{name: "while it runs", wait: true, wantErr: "failed to run kubeadm init: failed to wait for session"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			goroutines := sshGoroutines()
			c := newTestCluster(t, true, testCredentials, joinSucceeds, tt.opts...)
			transports := c.track()
			c.first.on = map[string]sshtest.ExecHandler{"init": func(_ string, stdout, _ io.Writer) uint32 {
				_, _ = io.WriteString(stdout, running)
				for tt.wait {
					printed, err := os.ReadFile(os.Stdout.Name()) // captured by provision
					if err != nil || strings.Contains(string(printed), running) {
						break
					}
					time.Sleep(time.Millisecond)
				}
				_ = transports[0].connection().Conn.Close()
				return 0
			}}

			_, err := c.provision(t)
			require.ErrorContains(t, err, tt.wantErr)
			assert.Equal(t, []string{"prereq", "init"}, c.first.phases())
			dials, _, _ := transports[0].counts()
			assert.Equal(t, 1, dials)
			requireReleased(t, transports, goroutines)
		})
	}
}

// newTrackedProvisioner connects to a server that counts the commands it runs.
func newTrackedProvisioner(t *testing.T, commands *atomic.Int32, opts ...sshtest.Option) (*Provisioner, *trackedTransport) {
	t.Helper()
	t.Setenv("HOME", t.TempDir()) // isolate known_hosts
	keyPath, pub := sshtest.GenerateKey(t)
	srv := sshtest.NewServer(t, pub, append(opts, sshtest.WithExec(func(string, io.Writer, io.Writer) uint32 {
		commands.Add(1)
		return 0
	}))...)
	tr := &trackedTransport{Transport: sshutil.NewDirectTransport(srv.Addr())}
	p, err := New(logger.NewLogger(), keyPath, "tester", srv.Addr(), WithTransport(tr))
	require.NoError(t, err)
	return p, tr
}

func TestProvisioner_ReconnectsOnceForACommand(t *testing.T) {
	tests := []struct {
		name     string
		opts     []sshtest.Option
		wantErr  string
		commands int32
		dials    int
	}{
		{name: "live connection", commands: 2, dials: 1},
		{
			name:     "connection that refuses another channel",
			opts:     []sshtest.Option{sshtest.WithSessionLimit(1)},
			commands: 2,
			dials:    2,
		},
		{
			name:    "server that refuses every channel",
			opts:    []sshtest.Option{sshtest.WithSessionLimit(-1)},
			wantErr: "failed to create session",
			dials:   2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			goroutines := sshGoroutines()
			var commands atomic.Int32
			p, tr := newTrackedProvisioner(t, &commands, tt.opts...)

			err := p.runScript("first")
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
				require.NoError(t, p.runScript("second"))
			}
			assert.Equal(t, tt.commands, commands.Load())
			dials, _, _ := tr.counts()
			assert.Equal(t, tt.dials, dials)
			require.NoError(t, p.Close())
			requireReleased(t, []*trackedTransport{tr}, goroutines)
		})
	}
}

// TestProvisioner_ReplacesASilentConnection loses the traffic of a kept connection
// without an error, as a dropped NAT mapping does.
func TestProvisioner_ReplacesASilentConnection(t *testing.T) {
	goroutines := sshGoroutines()
	var commands atomic.Int32
	p, tr := newTrackedProvisioner(t, &commands)
	silent := tr.connection()
	close(silent.silent)
	p.dialer.Timeouts.Handshake = time.Second // also bounds opening a channel

	require.NoError(t, p.runScript("command"))
	assert.Equal(t, int32(1), commands.Load())
	assert.NotSame(t, silent, tr.connection())
	require.NoError(t, p.Close())
	requireReleased(t, []*trackedTransport{tr}, goroutines)
}

// TestProvisioner_ReconnectStopsWhenCanceled cancels the context during the first
// attempt to replace a lost connection.
func TestProvisioner_ReconnectStopsWhenCanceled(t *testing.T) {
	goroutines := sshGoroutines()
	var commands atomic.Int32
	p, tr := newTrackedProvisioner(t, &commands)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	attempts := 0
	tr.refuse = func() error {
		attempts++
		cancel()
		return errors.New("synthetic dial failure")
	}
	require.NoError(t, tr.connection().Conn.Close())

	_, err := p.newSession(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, attempts)
	assert.Zero(t, commands.Load())
	require.NoError(t, p.Close())
	requireReleased(t, []*trackedTransport{tr}, goroutines)
}
