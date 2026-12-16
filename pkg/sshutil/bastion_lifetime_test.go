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
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/NVIDIA/holodeck/pkg/sshutil/sshtest"
)

// socketsTo counts this process's sockets whose peer is the TCP address addr.
func socketsTo(t *testing.T, addr string) int {
	t.Helper()
	host, portStr, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)
	ip := net.ParseIP(host).To4()
	require.NotNil(t, ip, "fixture address %s must be IPv4", addr)

	entries, err := os.ReadDir("/proc/self/fd")
	require.NoError(t, err)
	n := 0
	for _, e := range entries {
		fd, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		link, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name()))
		if err != nil || !strings.HasPrefix(link, "socket:[") {
			continue
		}
		peer, err := syscall.Getpeername(fd)
		if err != nil {
			continue
		}
		if in4, ok := peer.(*syscall.SockaddrInet4); ok && in4.Port == port && net.IP(in4.Addr[:]).Equal(ip) {
			n++
		}
	}
	return n
}

// checkSocketsSettled waits for the socket counts to the bastion and to the
// target to reach the wanted values and logs what it observed.
func checkSocketsSettled(t *testing.T, checkpoint, bastion, target string, wantBastion, wantTarget int) {
	t.Helper()
	var gotBastion, gotTarget int
	deadline := time.Now().Add(5 * time.Second)
	for {
		gotBastion, gotTarget = socketsTo(t, bastion), socketsTo(t, target)
		if (gotBastion == wantBastion && gotTarget == wantTarget) || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Logf("%s: sockets to bastion=%d to target=%d", checkpoint, gotBastion, gotTarget)
	if gotBastion != wantBastion || gotTarget != wantTarget {
		t.Errorf("%s: want sockets to bastion=%d to target=%d, got %d/%d",
			checkpoint, wantBastion, wantTarget, gotBastion, gotTarget)
	}
}

// TestBastionTransport_FailedHopLifetime checks what a failed two-hop dial
// leaves open. Hop 1 is kept for reuse across attempts until the transport
// closes; nothing else survives the failed dial. Sockets to the target are
// the bastion fixture's forwarding connections.
func TestBastionTransport_FailedHopLifetime(t *testing.T) {
	keyPath, pub := sshtest.GenerateKey(t)
	_, otherPub := sshtest.GenerateKey(t)

	tests := []struct {
		name string
		// bastionPub and targetPub are the client keys each fixture accepts.
		bastionPub, targetPub ssh.PublicKey
		forwarding            bool
		wantErr               string
		// wantHop1 is the number of hop-1 connections open after the failed
		// dial and before the transport closes.
		wantHop1 int
	}{
		{
			name:       "bastion rejects the client key",
			bastionPub: otherPub, targetPub: pub, forwarding: true,
			wantErr:  "bastion hop-1 dial",
			wantHop1: 0,
		},
		{
			name:       "bastion refuses to forward",
			bastionPub: pub, targetPub: pub, forwarding: false,
			wantErr:  "bastion hop-2 dial",
			wantHop1: 1,
		},
		{
			name:       "target rejects the client key",
			bastionPub: pub, targetPub: otherPub, forwarding: true,
			wantErr:  "unable to authenticate",
			wantHop1: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var bastionOpts []sshtest.Option
			if tt.forwarding {
				bastionOpts = append(bastionOpts, sshtest.WithForwarding())
			}
			bastion := sshtest.NewServer(t, tt.bastionPub, bastionOpts...)
			target := sshtest.NewServer(t, tt.targetPub)
			hopDialer := func(attempts int) *Dialer {
				return &Dialer{
					Auth:    AuthConfig{User: "tester", KeyPath: keyPath},
					HostKey: HostKeyPolicyOff,
					Retry:   RetryPolicy{MaxAttempts: attempts, Delay: time.Millisecond},
				}
			}
			tr := &BastionTransport{Bastion: bastion.Addr(), TargetHost: target.Addr(), Dialer: hopDialer(2)}

			client, err := hopDialer(3).Dial(context.Background(), target.Addr(), tr)
			assert.Nil(t, client)
			require.ErrorContains(t, err, "after 3 attempts")
			require.ErrorContains(t, err, tt.wantErr)
			checkSocketsSettled(t, "after failed dial", bastion.Addr(), target.Addr(), tt.wantHop1, 0)

			require.NoError(t, tr.Close())
			checkSocketsSettled(t, "after transport close", bastion.Addr(), target.Addr(), 0, 0)
			require.NoError(t, tr.Close())
			checkSocketsSettled(t, "after second transport close", bastion.Addr(), target.Addr(), 0, 0)
		})
	}
}
