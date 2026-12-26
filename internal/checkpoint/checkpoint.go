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

// Package checkpoint keeps the lifecycle state of one Holodeck Action
// invocation in an owner-only directory on storage the runner controls, and
// binds that state to what it may act on: the repository, run, attempt and
// job, the invocation, the provider, the generated environment name, the AWS
// account and the region.
//
// A checkpoint lives in <base>/.holodeck-action/<handle>, where base is a
// directory the runner keeps between the Action's main and post containers
// (the container's HOME) and handle is a random per-invocation value that
// the runner passes from main to post (GITHUB_STATE). Both directories are
// mode 0700 and every file in them mode 0600, all owned by the effective
// user; Open rejects anything else, a symbolic link at any level, a file with
// a second hard link, and a record that does not parse or does not name its
// own handle.
//
// Trust boundary: a checkpoint defends the teardown against a writer of the
// job workspace. An actor that can already write the runner's own storage as
// the Action's user, or that can assume the cloud role, is outside that
// boundary; the checks here do not try to defend against it.
package checkpoint

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	// StoreDir is the directory under the base that holds one directory per
	// invocation.
	StoreDir = ".holodeck-action"
	// RecordFile is the file in a checkpoint directory that holds the
	// binding and the state.
	RecordFile = "checkpoint.json"
	// EnvironmentFile is the name of the provider's cache file in a
	// checkpoint directory.
	EnvironmentFile = "environment.yaml"

	// version is the record format this package writes and reads.
	version = 1
	// handleBytes is the number of random bytes in a handle.
	handleBytes = 16

	stateActive  = "active"
	stateDeleted = "deleted"
)

// NewHandle returns a new random handle: 32 lowercase hex digits.
func NewHandle() (string, error) {
	b := make([]byte, handleBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate checkpoint handle: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// CheckHandle returns an error unless h has the form NewHandle returns, so
// it is a single path component.
func CheckHandle(h string) error {
	if len(h) != 2*handleBytes || strings.Trim(h, "0123456789abcdef") != "" {
		return fmt.Errorf("checkpoint handle %q is not %d lowercase hex digits", h, 2*handleBytes)
	}
	return nil
}

// Binding identifies what a checkpoint may act on. Every field is required
// in a checkpoint.
type Binding struct {
	// Repository, RunID, RunAttempt and Job are GITHUB_REPOSITORY,
	// GITHUB_RUN_ID, GITHUB_RUN_ATTEMPT and GITHUB_JOB of the invocation.
	Repository string `json:"repository"`
	RunID      string `json:"runId"`
	RunAttempt string `json:"runAttempt"`
	Job        string `json:"job"`
	// Invocation is the checkpoint's handle. It tells apart several
	// Holodeck steps of one job.
	Invocation string `json:"invocation"`
	// Provider is the environment's spec.provider.
	Provider string `json:"provider"`
	// Name is the environment name generated for the invocation. Resources
	// the provider creates carry it as their Name tag.
	Name string `json:"name"`
	// Account is the AWS account ID of the credentials that created the
	// environment, and Region the region they created it in.
	Account string `json:"account"`
	Region  string `json:"region"`
}

// fields returns the binding's fields in order, by their names in errors.
func (b Binding) fields() []struct{ name, value string } {
	return []struct{ name, value string }{
		{"repository", b.Repository},
		{"run ID", b.RunID},
		{"run attempt", b.RunAttempt},
		{"job", b.Job},
		{"invocation", b.Invocation},
		{"provider", b.Provider},
		{"name", b.Name},
		{"account", b.Account},
		{"region", b.Region},
	}
}

// complete returns an error naming the first empty field.
func (b Binding) complete() error {
	for _, f := range b.fields() {
		if f.value == "" {
			return fmt.Errorf("checkpoint binding has no %s", f.name)
		}
	}
	return nil
}

// MismatchError reports the first field in which a recorded binding differs
// from the current one.
type MismatchError struct {
	Field    string
	Recorded string
	Current  string
}

func (e *MismatchError) Error() string {
	return fmt.Sprintf("checkpoint was recorded for %s %q, the current %s is %q", e.Field, e.Recorded, e.Field, e.Current)
}

// Check returns a *MismatchError for the first field in which b, the
// recorded binding, differs from current, or nil when they are equal.
func (b Binding) Check(current Binding) error {
	cur := current.fields()
	for i, f := range b.fields() {
		if f.value != cur[i].value {
			return &MismatchError{Field: f.name, Recorded: f.value, Current: cur[i].value}
		}
	}
	return nil
}

// RunFromEnv returns a binding with Repository, RunID, RunAttempt and Job
// read through getenv from GITHUB_REPOSITORY, GITHUB_RUN_ID,
// GITHUB_RUN_ATTEMPT and GITHUB_JOB, and an error naming the first one that
// is empty.
func RunFromEnv(getenv func(string) string) (Binding, error) {
	var b Binding
	for _, v := range []struct {
		key string
		dst *string
	}{
		{"GITHUB_REPOSITORY", &b.Repository},
		{"GITHUB_RUN_ID", &b.RunID},
		{"GITHUB_RUN_ATTEMPT", &b.RunAttempt},
		{"GITHUB_JOB", &b.Job},
	} {
		*v.dst = getenv(v.key)
		if *v.dst == "" {
			return Binding{}, fmt.Errorf("%s is not set", v.key)
		}
	}
	return b, nil
}

// record is the content of RecordFile.
type record struct {
	Version int     `json:"version"`
	State   string  `json:"state"`
	Binding Binding `json:"binding"`
	// Kubeconfig is set once the invocation installed a kubeconfig in the
	// workspace.
	Kubeconfig bool `json:"kubeconfig,omitempty"`
}

// Store creates and opens checkpoints under a base directory.
type Store struct {
	base string
	// uid is the owner every checkpoint directory and file must have.
	uid int
	// beforeOpen, when set, runs after the checkpoint directory or file
	// name passed its checks and before it is opened. Tests use it to
	// change what was checked.
	beforeOpen func(name string)
}

// NewStore returns a store under base, an absolute directory the runner
// keeps between the Action's phases. Checkpoints must belong to the
// effective user.
func NewStore(base string) Store {
	return Store{base: base, uid: os.Geteuid()}
}

// Create makes the directory of a new checkpoint for b, whose Invocation is
// its handle, and writes b to it as active. It fails with fs.ErrExist when
// the handle's directory exists.
func (s Store) Create(b Binding) (*Checkpoint, error) {
	if err := CheckHandle(b.Invocation); err != nil {
		return nil, err
	}
	if err := b.complete(); err != nil {
		return nil, err
	}
	store, err := s.openStore(true)
	if err != nil {
		return nil, err
	}
	defer store.Close() //nolint:errcheck // read-only handle

	if err := store.Mkdir(b.Invocation, 0o700); err != nil {
		return nil, fmt.Errorf("create checkpoint directory %s: %w", b.Invocation, err)
	}
	c, err := s.openCheckpoint(store, b.Invocation)
	if err != nil {
		return nil, err
	}
	c.rec = record{Version: version, State: stateActive, Binding: b}
	if err := c.writeRecord(); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// Open validates and opens the checkpoint of handle. It fails with an error
// that wraps fs.ErrNotExist when the checkpoint does not exist, and with
// another error when anything in its path, its modes, its owner or its
// record is not as Create left it.
func (s Store) Open(handle string) (*Checkpoint, error) {
	if err := CheckHandle(handle); err != nil {
		return nil, err
	}
	store, err := s.openStore(false)
	if err != nil {
		return nil, err
	}
	defer store.Close() //nolint:errcheck // read-only handle

	c, err := s.openCheckpoint(store, handle)
	if err != nil {
		return nil, err
	}
	if err := c.readRecord(handle); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// openStore checks the base path, then opens StoreDir under it, creating it
// first when create is set, and checks it.
func (s Store) openStore(create bool) (*os.Root, error) {
	if err := checkBase(s.base); err != nil {
		return nil, err
	}
	base, err := os.OpenRoot(s.base)
	if err != nil {
		return nil, fmt.Errorf("open checkpoint base: %w", err)
	}
	defer base.Close() //nolint:errcheck // read-only handle

	if create {
		if err := base.Mkdir(StoreDir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("create checkpoint directory %s: %w", StoreDir, err)
		}
	}
	return s.openDir(base, StoreDir)
}

// openCheckpoint opens and checks the directory of handle in store.
func (s Store) openCheckpoint(store *os.Root, handle string) (*Checkpoint, error) {
	root, err := s.openDir(store, handle)
	if err != nil {
		return nil, err
	}
	return &Checkpoint{
		dir:        filepath.Join(s.base, StoreDir, handle),
		root:       root,
		uid:        s.uid,
		beforeOpen: s.beforeOpen,
	}, nil
}

// openDir opens name in parent as a root after checking that it is a
// directory, not a symbolic link, owned by s.uid with mode 0700, and that
// the directory opened is the one checked and still passes those checks.
func (s Store) openDir(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, fmt.Errorf("checkpoint directory %s: %w", name, err)
	}
	if err := checkOwned("checkpoint directory "+name, info, s.uid, true); err != nil {
		return nil, err
	}
	if s.beforeOpen != nil {
		s.beforeOpen(name)
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, fmt.Errorf("open checkpoint directory %s: %w", name, err)
	}
	opened, err := root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("checkpoint directory %s: %w", name, err)
	}
	if !openedIsChecked(info, opened, s.uid, true) {
		_ = root.Close()
		return nil, fmt.Errorf("checkpoint directory %s changed while it was opened", name)
	}
	return root, nil
}

// openedIsChecked reports whether opened, the file or directory an open
// returned, is checked, the one that passed checkOwned with uid and dir
// before the open, and still passes it. The device and inode alone do not
// tell: a file system may give a removed file's inode number to the next
// file it creates, such as a FIFO made in its place, and the file checked
// may be given a second link or another mode after the check.
func openedIsChecked(checked, opened fs.FileInfo, uid int, dir bool) bool {
	if checkOwned("opened file", opened, uid, dir) != nil {
		return false
	}
	return os.SameFile(checked, opened)
}

// checkBase returns an error unless base is an absolute, clean path whose
// every component is a directory and none a symbolic link.
func checkBase(base string) error {
	if !filepath.IsAbs(base) || filepath.Clean(base) != base {
		return fmt.Errorf("checkpoint base %q is not an absolute, clean path", base)
	}
	path := string(filepath.Separator)
	for part := range strings.SplitSeq(strings.TrimPrefix(base, path), string(filepath.Separator)) {
		if part == "" {
			continue
		}
		path = filepath.Join(path, part)
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("checkpoint base: %w", err)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("checkpoint base path %s is a symbolic link", path)
		}
		if !info.IsDir() {
			return fmt.Errorf("checkpoint base path %s is not a directory", path)
		}
	}
	return nil
}

// Checkpoint is an open, validated checkpoint directory.
type Checkpoint struct {
	dir  string
	root *os.Root
	uid  int
	rec  record
	// beforeOpen is the store's beforeOpen.
	beforeOpen func(name string)
}

// Binding returns the binding the checkpoint records.
func (c *Checkpoint) Binding() Binding { return c.rec.Binding }

// Deleted reports whether the checkpoint records that its environment was
// deleted.
func (c *Checkpoint) Deleted() bool { return c.rec.State == stateDeleted }

// Dir returns the checkpoint's directory.
func (c *Checkpoint) Dir() string { return c.dir }

// Path returns the path of the file name in the checkpoint's directory.
func (c *Checkpoint) Path(name string) string { return filepath.Join(c.dir, name) }

// WriteFile creates name in the checkpoint's directory, mode 0600, with
// data. It fails with fs.ErrExist when name exists.
func (c *Checkpoint) WriteFile(name string, data []byte) error {
	if err := checkName(name); err != nil {
		return err
	}
	f, err := c.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create checkpoint file %s: %w", name, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write checkpoint file %s: %w", name, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close checkpoint file %s: %w", name, err)
	}
	return c.CheckFile(name)
}

// CheckFile returns an error unless name in the checkpoint's directory is a
// regular file with one link, owned by the checkpoint's owner, mode 0600.
// The error wraps fs.ErrNotExist when name does not exist.
func (c *Checkpoint) CheckFile(name string) error {
	_, err := c.checkFile(name)
	return err
}

// checkFile is CheckFile, returning the information it checked.
func (c *Checkpoint) checkFile(name string) (fs.FileInfo, error) {
	if err := checkName(name); err != nil {
		return nil, err
	}
	info, err := c.root.Lstat(name)
	if err != nil {
		return nil, fmt.Errorf("checkpoint file %s: %w", name, err)
	}
	if err := checkOwned("checkpoint file "+name, info, c.uid, false); err != nil {
		return nil, err
	}
	return info, nil
}

// ReadFile returns the content of name in the checkpoint's directory after
// CheckFile, reading the file it checked: it fails when the file it opens
// is not the one that passed the checks or no longer passes them.
func (c *Checkpoint) ReadFile(name string) ([]byte, error) {
	checked, err := c.checkFile(name)
	if err != nil {
		return nil, err
	}
	if c.beforeOpen != nil {
		c.beforeOpen(name)
	}
	// O_NONBLOCK: a FIFO put in the file's place after the check opens
	// without waiting for a writer, and then fails the comparison.
	f, err := c.root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open checkpoint file %s: %w", name, err)
	}
	defer f.Close() //nolint:errcheck // read-only
	opened, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("checkpoint file %s: %w", name, err)
	}
	if !openedIsChecked(checked, opened, c.uid, false) {
		return nil, fmt.Errorf("checkpoint file %s changed while it was opened", name)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("read checkpoint file %s: %w", name, err)
	}
	return data, nil
}

// RemoveFile removes name from the checkpoint's directory, whatever it is;
// a missing file is not an error.
func (c *Checkpoint) RemoveFile(name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	if err := c.root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove checkpoint file %s: %w", name, err)
	}
	return nil
}

// MarkKubeconfigInstalled records that the invocation installed a
// kubeconfig in the workspace, so that the phase that deletes the
// environment removes it, and does not remove one it did not install.
func (c *Checkpoint) MarkKubeconfigInstalled() error {
	c.rec.Kubeconfig = true
	return c.writeRecord()
}

// KubeconfigInstalled reports whether the checkpoint records that its
// invocation installed a kubeconfig in the workspace.
func (c *Checkpoint) KubeconfigInstalled() bool { return c.rec.Kubeconfig }

// MarkDeleted records that the checkpoint's environment was deleted, so a
// later Open sees Deleted and acts on nothing.
func (c *Checkpoint) MarkDeleted() error {
	c.rec.State = stateDeleted
	return c.writeRecord()
}

// Remove deletes the files in the checkpoint's directory through its open
// handle, closes the checkpoint, then removes the empty directory.
func (c *Checkpoint) Remove() error {
	dir, err := c.root.Open(".")
	if err != nil {
		return fmt.Errorf("remove checkpoint %s: %w", c.rec.Binding.Invocation, err)
	}
	names, err := dir.Readdirnames(-1)
	_ = dir.Close()
	if err != nil {
		return fmt.Errorf("remove checkpoint %s: %w", c.rec.Binding.Invocation, err)
	}
	for _, name := range names {
		if err := c.root.RemoveAll(name); err != nil {
			return fmt.Errorf("remove checkpoint %s: %w", c.rec.Binding.Invocation, err)
		}
	}
	if err := c.Close(); err != nil {
		return err
	}
	if err := os.Remove(c.dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove checkpoint %s: %w", c.rec.Binding.Invocation, err)
	}
	return nil
}

// Close releases the checkpoint's directory handle.
func (c *Checkpoint) Close() error {
	if err := c.root.Close(); err != nil {
		return fmt.Errorf("close checkpoint: %w", err)
	}
	return nil
}

// writeRecord replaces RecordFile with c.rec through a new temp file, so a
// reader finds the previous record or the new one.
func (c *Checkpoint) writeRecord() error {
	data, err := json.Marshal(c.rec)
	if err != nil {
		return fmt.Errorf("encode checkpoint record: %w", err)
	}
	tmp := "." + RecordFile + ".tmp"
	_ = c.root.Remove(tmp)
	if err := c.WriteFile(tmp, data); err != nil {
		return err
	}
	if err := c.root.Rename(tmp, RecordFile); err != nil {
		_ = c.root.Remove(tmp)
		return fmt.Errorf("replace checkpoint record: %w", err)
	}
	return nil
}

// readRecord reads, decodes and checks RecordFile into c.rec.
func (c *Checkpoint) readRecord(handle string) error {
	data, err := c.ReadFile(RecordFile)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var rec record
	if err := dec.Decode(&rec); err != nil {
		return fmt.Errorf("decode checkpoint record: %w", err)
	}
	if rec.Version != version {
		return fmt.Errorf("checkpoint record has version %d, want %d", rec.Version, version)
	}
	if rec.State != stateActive && rec.State != stateDeleted {
		return fmt.Errorf("checkpoint record has state %q", rec.State)
	}
	if err := rec.Binding.complete(); err != nil {
		return err
	}
	if rec.Binding.Invocation != handle {
		return fmt.Errorf("checkpoint %s records invocation %s", handle, rec.Binding.Invocation)
	}
	c.rec = rec
	return nil
}

// checkName returns an error unless name is a single, plain file name.
func checkName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, filepath.Separator) {
		return fmt.Errorf("checkpoint file name %q is not a plain file name", name)
	}
	return nil
}
