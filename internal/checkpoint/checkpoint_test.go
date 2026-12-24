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

package checkpoint

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// handle is a valid handle the tests reuse.
const handle = "0123456789abcdef0123456789abcdef"

// binding returns a complete binding for handle.
func binding() Binding {
	return Binding{
		Repository: "NVIDIA/holodeck",
		RunID:      "4242",
		RunAttempt: "1",
		Job:        "e2e",
		Invocation: handle,
		Provider:   "eks",
		Name:       "ci1-01234567-abcdefgh",
		Account:    "123456789012",
		Region:     "us-west-2",
	}
}

// newStore returns a store on a new temp base whose path has no symbolic
// link (t.TempDir can sit under one, as /var on macOS).
func newStore(t *testing.T) (Store, string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return NewStore(base), base
}

// dirOf is the directory of handle's checkpoint under base.
func dirOf(base, h string) string { return filepath.Join(base, StoreDir, h) }

func TestNewHandle(t *testing.T) {
	a, err := NewHandle()
	require.NoError(t, err)
	b, err := NewHandle()
	require.NoError(t, err)
	require.Regexp(t, regexp.MustCompile(`^[0-9a-f]{32}$`), a)
	require.NotEqual(t, a, b)
	require.NoError(t, CheckHandle(a))
}

func TestCheckHandleRejects(t *testing.T) {
	for _, h := range []string{
		"", "..", "../" + handle[3:], handle[:31], handle + "0",
		"0123456789ABCDEF0123456789abcdef", "0123456789abcdef/123456789abcdef",
	} {
		t.Run(h, func(t *testing.T) {
			require.EqualError(t, CheckHandle(h), `checkpoint handle "`+h+`" is not 32 lowercase hex digits`)
		})
	}
}

func TestRunFromEnv(t *testing.T) {
	env := map[string]string{
		"GITHUB_REPOSITORY":  "NVIDIA/holodeck",
		"GITHUB_RUN_ID":      "4242",
		"GITHUB_RUN_ATTEMPT": "2",
		"GITHUB_JOB":         "e2e",
	}
	got, err := RunFromEnv(func(k string) string { return env[k] })
	require.NoError(t, err)
	require.Equal(t, Binding{Repository: "NVIDIA/holodeck", RunID: "4242", RunAttempt: "2", Job: "e2e"}, got)

	for _, k := range []string{"GITHUB_REPOSITORY", "GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT", "GITHUB_JOB"} {
		t.Run("without "+k, func(t *testing.T) {
			_, err := RunFromEnv(func(name string) string {
				if name == k {
					return ""
				}
				return env[name]
			})
			require.EqualError(t, err, k+" is not set")
		})
	}
}

func TestBindingCheck(t *testing.T) {
	require.NoError(t, binding().Check(binding()))

	tests := []struct {
		field  string
		change func(b *Binding)
		value  string
	}{
		{"repository", func(b *Binding) { b.Repository = "other/repo" }, "other/repo"},
		{"run ID", func(b *Binding) { b.RunID = "4243" }, "4243"},
		{"run attempt", func(b *Binding) { b.RunAttempt = "2" }, "2"},
		{"job", func(b *Binding) { b.Job = "other" }, "other"},
		{"invocation", func(b *Binding) { b.Invocation = "f" + handle[1:] }, "f" + handle[1:]},
		{"provider", func(b *Binding) { b.Provider = "aws" }, "aws"},
		{"name", func(b *Binding) { b.Name = "ci1-other" }, "ci1-other"},
		{"account", func(b *Binding) { b.Account = "210987654321" }, "210987654321"},
		{"region", func(b *Binding) { b.Region = "us-east-1" }, "us-east-1"},
	}
	for _, tc := range tests {
		t.Run(tc.field, func(t *testing.T) {
			current := binding()
			tc.change(&current)

			err := binding().Check(current)

			var mismatch *MismatchError
			require.ErrorAs(t, err, &mismatch)
			require.Equal(t, tc.field, mismatch.Field)
			require.Equal(t, tc.value, mismatch.Current)
		})
	}
}

func TestCreateOpenRoundTrip(t *testing.T) {
	s, base := newStore(t)

	c, err := s.Create(binding())
	require.NoError(t, err)
	require.Equal(t, dirOf(base, handle), c.Dir())
	require.Equal(t, filepath.Join(dirOf(base, handle), EnvironmentFile), c.Path(EnvironmentFile))
	require.NoError(t, c.Close())

	for _, dir := range []string{filepath.Join(base, StoreDir), dirOf(base, handle)} {
		info, err := os.Lstat(dir)
		require.NoError(t, err)
		require.True(t, info.IsDir())
		require.Equal(t, os.FileMode(0o700), info.Mode().Perm(), dir)
	}
	info, err := os.Lstat(filepath.Join(dirOf(base, handle), RecordFile))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	o, err := s.Open(handle)
	require.NoError(t, err)
	defer o.Close() //nolint:errcheck
	require.Equal(t, binding(), o.Binding())
	require.False(t, o.Deleted())
}

func TestCreateRefusesAnExistingHandle(t *testing.T) {
	s, _ := newStore(t)
	c, err := s.Create(binding())
	require.NoError(t, err)
	require.NoError(t, c.Close())

	_, err = s.Create(binding())
	require.ErrorIs(t, err, fs.ErrExist)
}

func TestCreateRefusesAnIncompleteBinding(t *testing.T) {
	s, base := newStore(t)
	b := binding()
	b.Account = ""

	_, err := s.Create(b)

	require.EqualError(t, err, "checkpoint binding has no account")
	require.NoDirExists(t, dirOf(base, handle))
}

func TestOpenAbsent(t *testing.T) {
	s, base := newStore(t)

	_, err := s.Open(handle)
	require.ErrorIs(t, err, fs.ErrNotExist)

	require.NoError(t, os.Mkdir(filepath.Join(base, StoreDir), 0o700))
	_, err = s.Open(handle)
	require.ErrorIs(t, err, fs.ErrNotExist)
}

func TestMarkDeletedAndRemove(t *testing.T) {
	s, base := newStore(t)
	c, err := s.Create(binding())
	require.NoError(t, err)

	require.NoError(t, c.MarkDeleted())
	require.True(t, c.Deleted())
	o, err := s.Open(handle)
	require.NoError(t, err)
	require.True(t, o.Deleted())
	require.NoError(t, o.Close())

	require.NoError(t, c.Remove())
	require.NoDirExists(t, dirOf(base, handle))
	_, err = s.Open(handle)
	require.ErrorIs(t, err, fs.ErrNotExist)
}

// TestMarkKubeconfigInstalled: a checkpoint records whether its invocation
// installed a kubeconfig in the workspace, and the record keeps it through
// Open and MarkDeleted.
// Mutation: leave the field out of the record -> Open reports false -> RED.
func TestMarkKubeconfigInstalled(t *testing.T) {
	s, _ := newStore(t)
	c, err := s.Create(binding())
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck // closes the directory handle
	require.False(t, c.KubeconfigInstalled())

	require.NoError(t, c.MarkKubeconfigInstalled())
	require.True(t, c.KubeconfigInstalled())
	o, err := s.Open(handle)
	require.NoError(t, err)
	require.True(t, o.KubeconfigInstalled())
	require.False(t, o.Deleted())
	require.Equal(t, binding(), o.Binding())

	require.NoError(t, o.MarkDeleted())
	require.NoError(t, o.Close())
	o, err = s.Open(handle)
	require.NoError(t, err)
	require.True(t, o.KubeconfigInstalled())
	require.True(t, o.Deleted())
	require.NoError(t, o.Close())
}

// TestReadFileReturnsOnlyTheCheckedFile: ReadFile returns the content of a
// file that passed CheckFile, and of no other. A writer keeps renaming an
// owner-only file and a 0644 file over the name while ReadFile runs; no
// read may return the 0644 file's content.
// Mutation: compare the opened file with a second Lstat that is not
// checked -> some reads return the 0644 file -> RED.
func TestReadFileReturnsOnlyTheCheckedFile(t *testing.T) {
	s, base := newStore(t)
	c, err := s.Create(binding())
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck // closes the directory handle
	dir := dirOf(base, handle)
	const checked, unchecked = "owner-only\n", "readable by all\n"

	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			data, mode := checked, os.FileMode(0o600)
			if i%2 == 1 {
				data, mode = unchecked, 0o644
			}
			tmp := filepath.Join(dir, ".next")
			if err := os.WriteFile(tmp, []byte(data), mode); err != nil {
				done <- err
				return
			}
			if err := os.Chmod(tmp, mode); err != nil {
				done <- err
				return
			}
			if err := os.Rename(tmp, filepath.Join(dir, EnvironmentFile)); err != nil {
				done <- err
				return
			}
		}
	}()
	var good, bad, refused int
	for deadline := time.Now().Add(3 * time.Second); good+bad+refused < 20000 && bad == 0 && time.Now().Before(deadline); {
		data, err := c.ReadFile(EnvironmentFile)
		switch {
		case err != nil:
			refused++
		case string(data) == checked:
			good++
		default:
			bad++
		}
	}
	close(stop)
	require.NoError(t, <-done)

	require.Zero(t, bad, "reads that returned the 0644 file (good=%d refused=%d)", good, refused)
	require.NotZero(t, good, "no read returned the owner-only file (refused=%d)", refused)
}

func TestWriteFileAndCheckFile(t *testing.T) {
	s, base := newStore(t)
	c, err := s.Create(binding())
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck

	require.ErrorIs(t, c.CheckFile("ssh-key"), fs.ErrNotExist)
	require.NoError(t, c.WriteFile("ssh-key", []byte("key")))
	require.NoError(t, c.CheckFile("ssh-key"))
	data, err := os.ReadFile(filepath.Join(dirOf(base, handle), "ssh-key"))
	require.NoError(t, err)
	require.Equal(t, "key", string(data))
	info, err := os.Lstat(filepath.Join(dirOf(base, handle), "ssh-key"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	require.ErrorIs(t, c.WriteFile("ssh-key", []byte("other")), fs.ErrExist)
	for _, name := range []string{"", "../x", "a/b", "/abs"} {
		require.EqualError(t, c.WriteFile(name, nil), `checkpoint file name "`+name+`" is not a plain file name`, name)
	}
}

// TestRemoveFile: RemoveFile removes one plain file name from the
// checkpoint, a symbolic link itself and not the file it names, takes a
// missing file as done, refuses a name that is not plain, and leaves the
// record and the other files alone.
// Mutations: drop the name check -> the refusals carry the os.Root error
// instead -> RED; return the ErrNotExist error -> the second call fails ->
// RED; remove nothing -> RED.
func TestRemoveFile(t *testing.T) {
	s, base := newStore(t)
	c, err := s.Create(binding())
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck // closes the directory handle
	dir := dirOf(base, handle)
	require.NoError(t, c.WriteFile("ssh-key", []byte("key")))
	require.NoError(t, c.WriteFile(EnvironmentFile, []byte("env")))
	outside := filepath.Join(base, StoreDir, "x")
	require.NoError(t, os.WriteFile(outside, []byte("outside"), 0o600))
	target := filepath.Join(t.TempDir(), "target")
	require.NoError(t, os.WriteFile(target, []byte("target"), 0o600))
	require.NoError(t, os.Symlink(target, filepath.Join(dir, "link")))

	require.NoError(t, c.RemoveFile("ssh-key"))
	require.NoError(t, c.RemoveFile("ssh-key"))
	require.NoError(t, c.RemoveFile("link"))
	for _, name := range []string{"", ".", "..", "../x", "a/b"} {
		require.EqualError(t, c.RemoveFile(name), `checkpoint file name "`+name+`" is not a plain file name`, name)
	}

	require.NoFileExists(t, filepath.Join(dir, "ssh-key"))
	require.NoFileExists(t, filepath.Join(dir, "link"))
	require.FileExists(t, target)
	require.FileExists(t, outside)
	data, err := c.ReadFile(EnvironmentFile)
	require.NoError(t, err)
	require.Equal(t, "env", string(data))
	o, err := s.Open(handle)
	require.NoError(t, err)
	require.Equal(t, binding(), o.Binding())
	require.NoError(t, o.Close())
}

// TestOpenRejectsTamperedState covers each way a checkpoint can be replaced
// or corrupted after Create. Each row must fail Open.
func TestOpenRejectsTamperedState(t *testing.T) {
	tests := []struct {
		name   string
		tamper func(t *testing.T, s *Store, base string)
		// want is Open's error, given the store after tamper.
		want func(s Store) string
	}{
		{
			name: "handle directory readable by others",
			tamper: func(t *testing.T, _ *Store, base string) {
				require.NoError(t, os.Chmod(dirOf(base, handle), 0o755)) //nolint:gosec // G302: the tampering under test
			},
			want: is("checkpoint directory " + handle + " has mode 0755, want 0700"),
		},
		{
			name: "store directory readable by others",
			tamper: func(t *testing.T, _ *Store, base string) {
				require.NoError(t, os.Chmod(filepath.Join(base, StoreDir), 0o711)) //nolint:gosec // G302: the tampering under test
			},
			want: is("checkpoint directory " + StoreDir + " has mode 0711, want 0700"),
		},
		{
			name: "record readable by others",
			tamper: func(t *testing.T, _ *Store, base string) {
				require.NoError(t, os.Chmod(filepath.Join(dirOf(base, handle), RecordFile), 0o644)) //nolint:gosec // G302: the tampering under test
			},
			want: is("checkpoint file " + RecordFile + " has mode 0644, want 0600"),
		},
		{
			name: "handle directory replaced by a symbolic link",
			tamper: func(t *testing.T, _ *Store, base string) {
				moved := filepath.Join(base, "moved")
				require.NoError(t, os.Rename(dirOf(base, handle), moved))
				require.NoError(t, os.Symlink(moved, dirOf(base, handle)))
			},
			want: is("checkpoint directory " + handle + " is a symbolic link"),
		},
		{
			name: "record replaced by a symbolic link",
			tamper: func(t *testing.T, _ *Store, base string) {
				record := filepath.Join(dirOf(base, handle), RecordFile)
				moved := filepath.Join(dirOf(base, handle), "moved.json")
				require.NoError(t, os.Rename(record, moved))
				require.NoError(t, os.Symlink("moved.json", record))
			},
			want: is("checkpoint file " + RecordFile + " is a symbolic link"),
		},
		{
			name: "record with a second hard link",
			tamper: func(t *testing.T, _ *Store, base string) {
				record := filepath.Join(dirOf(base, handle), RecordFile)
				require.NoError(t, os.Link(record, filepath.Join(base, "copy.json")))
			},
			want: is("checkpoint file " + RecordFile + " has 2 links, want 1"),
		},
		{
			name: "files of another user",
			tamper: func(_ *testing.T, s *Store, _ string) {
				s.uid = os.Geteuid() + 1
			},
			want: is("checkpoint directory " + StoreDir + " is owned by uid " + uidString(os.Geteuid()) +
				", want " + uidString(os.Geteuid()+1)),
		},
		{
			name: "base path through a symbolic link",
			tamper: func(t *testing.T, s *Store, base string) {
				link := filepath.Join(filepath.Dir(base), filepath.Base(base)+"-link")
				require.NoError(t, os.Symlink(base, link))
				t.Cleanup(func() { _ = os.Remove(link) })
				s.base = link
			},
			want: func(s Store) string { return "checkpoint base path " + s.base + " is a symbolic link" },
		},
		{
			name: "record that is not JSON",
			tamper: func(t *testing.T, _ *Store, base string) {
				writeRecord(t, base, "not json")
			},
			want: is("decode checkpoint record: invalid character 'o' in literal null (expecting 'u')"),
		},
		{
			name: "record with an unknown field",
			tamper: func(t *testing.T, _ *Store, base string) {
				writeRecord(t, base, `{"version":1,"state":"active","binding":{},"extra":true}`)
			},
			want: is(`decode checkpoint record: json: unknown field "extra"`),
		},
		{
			name: "record of another version",
			tamper: func(t *testing.T, _ *Store, base string) {
				writeRecord(t, base, `{"version":2,"state":"active","binding":{}}`)
			},
			want: is("checkpoint record has version 2, want 1"),
		},
		{
			name: "record in an unknown state",
			tamper: func(t *testing.T, _ *Store, base string) {
				writeRecord(t, base, recordJSON(t, binding(), "paused"))
			},
			want: is(`checkpoint record has state "paused"`),
		},
		{
			name: "record without an account",
			tamper: func(t *testing.T, _ *Store, base string) {
				b := binding()
				b.Account = ""
				writeRecord(t, base, recordJSON(t, b, "active"))
			},
			want: is("checkpoint binding has no account"),
		},
		{
			name: "record of another invocation",
			tamper: func(t *testing.T, _ *Store, base string) {
				b := binding()
				b.Invocation = "f" + handle[1:]
				writeRecord(t, base, recordJSON(t, b, "active"))
			},
			want: is("checkpoint " + handle + " records invocation f" + handle[1:]),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, base := newStore(t)
			c, err := s.Create(binding())
			require.NoError(t, err)
			require.NoError(t, c.Close())
			tc.tamper(t, &s, base)

			_, err = s.Open(handle)

			require.EqualError(t, err, tc.want(s))
			require.False(t, errors.Is(err, fs.ErrNotExist))
		})
	}
}

// is returns a want function for the constant error s.
func is(s string) func(Store) string { return func(Store) string { return s } }

func uidString(uid int) string { return strconv.Itoa(uid) }

// recordJSON is the record file content for b in state.
func recordJSON(t *testing.T, b Binding, state string) string {
	t.Helper()
	data, err := json.Marshal(record{Version: 1, State: state, Binding: b})
	require.NoError(t, err)
	return string(data)
}

// writeRecord overwrites the record of handle's checkpoint under base in
// place, keeping its mode and owner.
func writeRecord(t *testing.T, base, data string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dirOf(base, handle), RecordFile), []byte(data), 0o600))
}
