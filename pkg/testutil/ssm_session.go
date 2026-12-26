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

package testutil

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

var ssmLocalPort = regexp.MustCompile(`"localPortNumber":\["(\d+)"\]`)

// FakeSSMSession puts an executable named aws at the front of PATH that
// stands in for the aws CLI in one `aws ssm start-session` port forwarding
// call. The first connection to the local port the call names is forwarded to
// target, a host:port. The returned function gives the arguments of the call,
// or nil when nothing called aws.
func FakeSSMSession(t *testing.T, target string) func() []string {
	t.Helper()
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" > '" + argsFile + ".tmp' && mv '" + argsFile + ".tmp' '" + argsFile + "'\n" +
		"exec sleep 60\n"
	if err := os.WriteFile(filepath.Join(dir, "aws"), []byte(script), 0o700); err != nil { //nolint:gosec // test executable in a private temp dir
		t.Fatalf("write fake aws: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	args := func() []string {
		raw, err := os.ReadFile(argsFile) //nolint:gosec // file in the test's own directory
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			t.Errorf("read fake aws arguments: %v", err)
			return nil
		}
		return strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := forwardSSMSession(t.Context(), args, target); err != nil && t.Context().Err() == nil {
			t.Errorf("fake ssm session: %v", err)
		}
	}()
	t.Cleanup(func() { <-done }) // the test context ends before cleanups run
	return args
}

// forwardSSMSession waits until args returns the arguments of a session, then
// forwards one connection to its local port to target until either side
// closes or ctx ends.
func forwardSSMSession(ctx context.Context, args func() []string, target string) error {
	var port []string
	for port == nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
			port = ssmLocalPort.FindStringSubmatch(strings.Join(args(), " "))
		}
	}

	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port[1]))
	if err != nil {
		return err
	}
	defer context.AfterFunc(ctx, func() { _ = ln.Close() })()
	local, err := ln.Accept()
	_ = ln.Close()
	if err != nil {
		return err
	}
	remote, err := net.Dial("tcp", target)
	if err != nil {
		_ = local.Close()
		return err
	}
	closeBoth := func() { _ = local.Close(); _ = remote.Close() }
	defer closeBoth()
	defer context.AfterFunc(ctx, closeBoth)()

	go func() {
		_, _ = io.Copy(remote, local)
		closeBoth()
	}()
	_, _ = io.Copy(local, remote)
	return nil
}
