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
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/sshutil/sshtest"
)

func TestRedactingWriter(t *testing.T) {
	tests := []struct {
		name    string
		secrets []string
		in      string
		want    string
	}{
		{
			name: "kubeadm init output",
			in:   kubeadmInitOutput,
			want: `[upload-certs] Storing the certificates in Secret "kubeadm-certs" in the "kube-system" Namespace
[upload-certs] Using certificate key:
[REDACTED]
[bootstrap-token] Using token: [REDACTED]

You can now join any number of control-plane nodes running the following command on each as root:

  kubeadm join 10.0.0.10:6443 --token [REDACTED] \
	--discovery-token-ca-cert-hash sha256:` + testCAHash + ` \
	--control-plane --certificate-key [REDACTED]
`,
		},
		{
			name:    "known values without a label, and no newline at the end",
			secrets: []string{testJoinToken, "", testCertKey},
			in:      `x` + testJoinToken + `x: invalid value "` + testCertKey + `"`,
			want:    `x[REDACTED]x: invalid value "[REDACTED]"`,
		},
		{
			name: "traced assignments",
			in:   "+ TOKEN=" + testInitToken + "\n+ CERTIFICATE_KEY=" + testInitCertKey + "\n",
			want: "+ TOKEN=[REDACTED]\n+ CERTIFICATE_KEY=[REDACTED]\n",
		},
		{
			name: "checksums and names stay",
			in: "calico.yaml has sha256 " + testCAHash + ", expected " + testCertKey + "\n" +
				"github.com/containerd docker.service\r 10%\r100%\n",
			want: "calico.yaml has sha256 " + testCAHash + ", expected " + testCertKey + "\n" +
				"github.com/containerd docker.service\r 10%\r100%\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for split := range len(tt.in) + 1 {
				var out bytes.Buffer
				w := &redactingWriter{out: &out, secrets: tt.secrets}
				for _, part := range []string{tt.in[:split], tt.in[split:]} {
					n, err := io.WriteString(w, part)
					require.NoError(t, err)
					require.Equal(t, len(part), n)
				}
				w.flush()
				require.Equal(t, tt.want, out.String(), "split at byte %d", split)
			}
		})
	}
}

// passedOn returns how much of a line without an end reaches the output as soon as
// 64 KiB and one byte of it have arrived.
func passedOn(t *testing.T, secrets []string) int {
	t.Helper()
	var out bytes.Buffer
	w := &redactingWriter{out: &out, secrets: secrets}
	_, err := io.WriteString(w, strings.Repeat("x", 64<<10+1))
	require.NoError(t, err)
	require.Positive(t, out.Len(), "nothing of a long line is passed on")
	return out.Len()
}

// TestRedactingWriter_SplitsLongLines moves a value across the place where a line
// without an end is split. The output must not depend on that place.
func TestRedactingWriter_SplitsLongLines(t *testing.T) {
	known := []string{testJoinToken, testCertKey}
	tests := []struct {
		name    string
		secrets []string
		fill    string // the line before the value
		value   string
		want    string
		after   string
	}{
		{name: "known token inside a word", secrets: known, fill: "x", value: testJoinToken, want: redacted, after: "x"},
		{name: "known certificate key inside a word", secrets: known, fill: "x", value: testCertKey, want: redacted, after: "x"},
		{name: "known values side by side", secrets: known, fill: "x", value: testJoinToken + testCertKey, want: redacted + redacted, after: "x"},
		{name: "known value longer than the pattern allows", secrets: []string{strings.Repeat("s3", 500)}, fill: "x", value: strings.Repeat("s3", 500), want: redacted, after: "x"},
		{name: "printed token", fill: "-", value: testInitToken, want: redacted, after: " "},
		{name: "printed certificate key", fill: "-", value: "--certificate-key " + testInitCertKey, want: "--certificate-key " + redacted, after: " "},
		{name: "printed certificate key next to a known value", secrets: known, fill: "-", value: "--certificate-key " + testInitCertKey + testJoinToken, want: "--certificate-key " + redacted + redacted, after: "x"},
		{name: "wide characters after the label", fill: "-", value: "Certificate Key" + strings.Repeat("\U0001F511", 8) + testInitCertKey, want: "Certificate Key" + strings.Repeat("\U0001F511", 8) + redacted, after: " "},
		{name: "certificate key after blanks only", fill: " ", value: testInitCertKey, want: redacted, after: " "},

		{name: "digest that does not start the line", fill: "-", value: testCAHash, want: testCAHash, after: " "},
		{name: "digest after a word and blanks", fill: "- ", value: testCAHash, want: testCAHash, after: " "},
		{name: "name that ends like a token", fill: "x", value: testInitToken, want: testInitToken, after: " "},
		{name: "name that starts like a token", fill: "-", value: testInitToken, want: testInitToken, after: "x"},
		{name: "label before a longer digest", fill: "-", value: "certificate-key " + testInitCertKey + "33", want: "certificate-key " + testInitCertKey + "33", after: "3"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			split := passedOn(t, tt.secrets)
			step := max(1, len(tt.value)/40)
			for offset := -2; offset <= len(tt.value)+2; offset += step {
				before := strings.Repeat(tt.fill, split+2)[:split-offset]
				after := strings.Repeat(tt.after, 1<<10)
				line := before + tt.value + after
				var out bytes.Buffer
				w := &redactingWriter{out: &out, secrets: tt.secrets}
				for _, part := range []string{line[:64<<10], line[64<<10 : 64<<10+1], line[64<<10+1:]} {
					_, err := io.WriteString(w, part)
					require.NoError(t, err)
				}
				w.flush()
				if want := before + tt.want + after; want != out.String() {
					require.Failf(t, "wrong output", "offset %d: %q", offset, strings.Trim(out.String(), tt.fill+tt.after))
				}
			}
		})
	}
}

func TestRedactingWriter_PassesOnALineWithoutAnEnd(t *testing.T) {
	var out bytes.Buffer
	w := &redactingWriter{out: &out, secrets: []string{testJoinToken, testCertKey}}
	part := strings.Repeat("x", 1000)
	written := 0
	for range 1000 {
		n, err := io.WriteString(w, part)
		require.NoError(t, err)
		written += n
		require.LessOrEqual(t, len(w.pending), 64<<10)
		require.LessOrEqual(t, written-out.Len(), 64<<10, "output held back")
	}
	w.flush()
	require.Equal(t, strings.Repeat(part, 1000), out.String())
}

func TestProvision_PrintsUnterminatedLastLines(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // isolate known_hosts
	keyPath, pub := sshtest.GenerateKey(t)
	srv := sshtest.NewServer(t, pub, sshtest.WithExec(func(_ string, stdout, stderr io.Writer) uint32 {
		_, _ = io.WriteString(stdout, "last line of stdout")
		_, _ = io.WriteString(stderr, "last line of stderr")
		return 23
	}))
	p, err := New(logger.NewLogger(), keyPath, "tester", srv.Addr())
	require.NoError(t, err)
	defer func() { _ = p.Close() }()

	output := captureStdout(t, func() { err = p.provision() })
	require.ErrorContains(t, err, "failed to wait for session: Process exited with status 23")
	assert.Contains(t, output, "last line of stdout")
	assert.Contains(t, output, "last line of stderr")
}

// TestProvision_ReturnsWhenStdoutFails sends more output than an SSH channel
// window holds and ends it without a newline. Both would block the script or the
// last write if provision stopped reading when its own stdout fails.
func TestProvision_ReturnsWhenStdoutFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // isolate known_hosts
	keyPath, pub := sshtest.GenerateKey(t)
	srv := sshtest.NewServer(t, pub, sshtest.WithExec(func(_ string, stdout, _ io.Writer) uint32 {
		line := strings.Repeat("x", 1023) + "\n"
		_, _ = io.WriteString(stdout, strings.Repeat(line, 3*1024)+"last line")
		return 0
	}))
	p, err := New(logger.NewLogger(), keyPath, "tester", srv.Addr())
	require.NoError(t, err)
	defer func() { _ = p.Close() }()

	closed, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	require.NoError(t, err)
	require.NoError(t, closed.Close())
	stdout := os.Stdout
	os.Stdout = closed
	defer func() { os.Stdout = stdout }()

	err = p.provision()
	require.ErrorIs(t, err, os.ErrClosed)
	assert.ErrorContains(t, err, "failed to copy from reader")
}
