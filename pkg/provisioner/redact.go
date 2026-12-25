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
	"cmp"
	"io"
	"regexp"
	"slices"
)

const redacted = "[REDACTED]"

// joinSecretPattern matches the credentials kubeadm init generates and prints
// before holodeck knows their values: a bootstrap token, and a certificate key
// after its label or at the start of a line. Other SHA-256 digests, such as the
// checksums the scripts report, do not match.
var joinSecretPattern = regexp.MustCompile(
	`\b[a-z0-9]{6}\.[a-z0-9]{16}\b|(?m)(^[ \t]*|(?i:certificate[-_ ]?key)[^0-9A-Za-z\n]{1,8})[0-9a-fA-F]{64}\b`)

const (
	// maxPending is how much of a line without an end redactingWriter holds.
	maxPending = 64 << 10
	// maxMatch is longer than any match of joinSecretPattern, not counting the
	// blanks at the start of a line.
	maxMatch = 256
)

// redactingWriter replaces join credentials in a remote script's output. It
// passes on complete lines, so that a value split between two writes is still
// found, and a line longer than maxPending in parts that do not cut through a
// value. flush passes on the rest.
type redactingWriter struct {
	out     io.Writer
	secrets []string // values to replace wherever they appear
	pending []byte   // has no line end between two writes
	// before stands in for the part of the line that was passed on already, so
	// that ^ and \b do not match where the line was split. It is empty when
	// that part has only blanks, which leaves pending at the start of a line.
	before string
}

// match is a credential in the pending output. Its label, if it has one, starts
// at from; the value to replace is between start and end.
type match struct{ from, start, end int }

func (w *redactingWriter) Write(p []byte) (int, error) {
	// Progress meters end a line with a carriage return.
	end := bytes.LastIndexAny(p, "\r\n") + 1
	if end > 0 {
		end += len(w.pending)
	}
	w.pending = append(w.pending, p...)
	if err := w.pass(end, w.find(w.pending[:end])); err != nil {
		return len(p), err
	}
	if len(w.pending) <= maxPending {
		return len(p), nil
	}
	matches := w.find(w.pending)
	return len(p), w.pass(w.split(matches), matches)
}

func (w *redactingWriter) flush() {
	_ = w.pass(len(w.pending), w.find(w.pending))
}

// split returns how much of a line without an end can be passed on. The rest is
// longer than a credential with its label, so one that has not arrived in full
// is kept whole, and so is one that the split would cut.
func (w *redactingWriter) split(matches []match) int {
	keep := maxMatch
	for _, secret := range w.secrets {
		keep = max(keep, len(secret))
	}
	n := max(0, len(w.pending)-keep)
	for _, m := range slices.Backward(matches) {
		if m.from < n && n < m.end {
			n = m.from
		}
	}
	return n
}

// pass writes the first n bytes of the pending output with the matches in them
// replaced, and removes them from it.
func (w *redactingWriter) pass(n int, matches []match) error {
	if n == 0 {
		return nil
	}
	var output []byte
	done := 0
	for _, m := range matches {
		if m.start >= n {
			break
		}
		if m.start >= done {
			output = append(append(output, w.pending[done:m.start]...), redacted...)
		}
		done = max(done, m.end)
	}
	output = append(output, w.pending[done:n]...)

	switch last := output[len(output)-1]; {
	case last == '\n' || last == '\r':
		w.before = ""
	case w.before == "" && len(bytes.Trim(output, " \t")) == 0:
		// Still at the start of the line.
	case last == '_' || '0' <= last && last <= '9' || 'A' <= last && last <= 'Z' || 'a' <= last && last <= 'z':
		w.before = "Z" // a word character that is in no credential
	default:
		w.before = "-"
	}
	w.pending = w.pending[:copy(w.pending, w.pending[n:])]
	_, err := w.out.Write(output)
	return err
}

// find returns the credentials in output, the start of the pending output, in
// the order of their values.
func (w *redactingWriter) find(output []byte) []match {
	var matches []match
	line := append([]byte(w.before), output...)
	inOutput := line[len(w.before):]
	for _, secret := range w.secrets {
		if secret == "" {
			continue
		}
		for at := 0; ; {
			i := bytes.Index(output[at:], []byte(secret))
			if i < 0 {
				break
			}
			start := at + i
			at = start + len(secret)
			matches = append(matches, match{start, start, at})
			// A value next to this one starts or ends there, as it does next to
			// the replacement.
			copy(inOutput[start:at], bytes.Repeat([]byte("["), len(secret)))
		}
	}
	for _, loc := range joinSecretPattern.FindAllSubmatchIndex(line, -1) {
		m := match{loc[0], loc[0], loc[1]}
		if loc[3] >= 0 {
			m.start = loc[3] // after the label or the blanks
			if len(bytes.Trim(line[loc[2]:loc[3]], " \t")) == 0 {
				m.from = m.start
			}
		}
		matches = append(matches, match{m.from - len(w.before), m.start - len(w.before), m.end - len(w.before)})
	}
	slices.SortFunc(matches, func(a, b match) int { return cmp.Compare(a.start, b.start) })
	return matches
}
