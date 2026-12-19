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

package utils

import (
	"crypto/rand"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// WriteKubeconfigFile writes data to path as a new regular file, mode 0600,
// owned by the calling user, and replaces whatever path named before.
//
// The directory that holds path is opened once, and the write fails when
// that directory is a symbolic link; everything after happens in the
// directory that was opened, whatever is renamed or linked at its path
// meanwhile. The file is created there under a new random name,
// exclusively, written, synced and renamed to the last element of path. A
// symbolic link at path is replaced, not followed, so the file it pointed
// to is left alone. A file at path is replaced as well, so its mode does
// not carry over and another hard link to it keeps the old content. A
// reader of path sees the old file or the whole new one.
func WriteKubeconfigFile(path string, data []byte) error {
	d, err := openKubeconfigDir(path)
	if err != nil {
		return err
	}
	defer d.close()
	return d.replace(data, nil)
}

// fileOwner is the owner and group a kubeconfig is given.
type fileOwner struct {
	uid, gid int
}

// kubeconfigDir is the directory that holds a kubeconfig, opened once, and
// the kubeconfig's name in it.
type kubeconfigDir struct {
	root *os.Root
	// path is the kubeconfig path the caller gave, for messages.
	path string
	name string
}

// openKubeconfigDir opens the directory that holds path. It fails when the
// last element of that directory's path is a symbolic link, or when the
// path no longer names the directory it opened.
func openKubeconfigDir(path string) (*kubeconfigDir, error) {
	return openKubeconfigDirWith(path, os.Lstat)
}

// openKubeconfigDirWith is openKubeconfigDir with lstat in place of
// os.Lstat for the check after the open. Tests pass one that swaps the
// directory before it looks.
func openKubeconfigDirWith(path string, lstat func(string) (fs.FileInfo, error)) (*kubeconfigDir, error) {
	clean := filepath.Clean(path)
	dir, name := filepath.Dir(clean), filepath.Base(clean)
	if name == "." || name == ".." || name == string(filepath.Separator) {
		return nil, fmt.Errorf("%q does not name a file", path)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	// OpenRoot follows a link at dir. Checking dir after the open, not
	// before, leaves no window between the check and the use: a link
	// swapped in after the open cannot move the directory root holds.
	opened, err := root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	named, err := lstat(dir)
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	if named.Mode()&os.ModeSymlink != 0 {
		_ = root.Close()
		return nil, fmt.Errorf("%s is a symbolic link", dir)
	}
	if !os.SameFile(opened, named) {
		_ = root.Close()
		return nil, fmt.Errorf("%s changed while it was opened", dir)
	}
	return &kubeconfigDir{root: root, path: path, name: name}, nil
}

// close releases the directory handle.
func (d *kubeconfigDir) close() {
	_ = d.root.Close()
}

// read returns the content of the kubeconfig after checking that it is a
// regular file with one link, and reads the file it checked: a symbolic
// link, a second hard link, or a file swapped in after the check, is not
// read.
func (d *kubeconfigDir) read() ([]byte, error) {
	checked, err := d.root.Lstat(d.name)
	if err != nil {
		return nil, err
	}
	if !checked.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", d.path)
	}
	if n, ok := linkCount(checked); ok && n != 1 {
		return nil, fmt.Errorf("%s has %d links", d.path, n)
	}
	// O_NONBLOCK: a FIFO swapped in after the check opens without
	// waiting for a writer, and then fails the comparison below.
	f, err := d.root.OpenFile(d.name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // read-only
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(checked, opened) {
		return nil, fmt.Errorf("%s changed while it was opened", d.path)
	}
	return io.ReadAll(f)
}

// owner returns the owner and group of the directory, and true, when the
// calling user does not own it. In the GitHub Action container the
// directory is the workspace, which the runner's user owns, while the
// Action runs as root.
func (d *kubeconfigDir) owner() (fileOwner, bool, error) {
	info, err := d.root.Stat(".")
	if err != nil {
		return fileOwner{}, false, err
	}
	owner, ok := otherOwner(info)
	return owner, ok, nil
}

// replace writes data to a new file in the directory, mode 0600, gives it
// to owner when owner is not nil, syncs it and renames it to the
// kubeconfig's name. The new file is removed on any failure, which leaves
// the kubeconfig as it was.
func (d *kubeconfigDir) replace(data []byte, owner *fileOwner) error {
	tmp := ".kubeconfig." + rand.Text()
	f, err := d.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := d.fill(f, data, owner); err != nil {
		_ = f.Close()
		_ = d.root.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = d.root.Remove(tmp)
		return err
	}
	if err := d.root.Rename(tmp, d.name); err != nil {
		_ = d.root.Remove(tmp)
		return err
	}
	return nil
}

// fill writes data to f, the new kubeconfig, sets its mode to 0600 (the
// mode given to the open is subject to the umask), gives it to owner
// through its descriptor when owner is not nil, and syncs it.
func (d *kubeconfigDir) fill(f *os.File, data []byte, owner *fileOwner) error {
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		return err
	}
	if owner != nil {
		if err := f.Chown(owner.uid, owner.gid); err != nil {
			return fmt.Errorf("%w: chown %q to %d:%d: %w", ErrChownFailed, d.path, owner.uid, owner.gid, err)
		}
	}
	return f.Sync()
}
