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
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// WriteKubeconfigFile writes data to path as a regular file, mode 0600,
// owned by the calling user, and replaces whatever path named before.
//
// Symbolic links in the directory part of path are resolved once, and the
// directory they lead to is opened and checked to be the one resolved;
// everything after happens in that directory, whatever is renamed or
// linked at its path meanwhile. The file is created there under a new
// random name, .kubeconfig.<random>, exclusively, written, synced and
// renamed to the last element of path. A symbolic link at path is
// replaced, not followed, so the file it pointed to is left alone. A file
// at path is replaced as well, so its mode does not carry over and another
// hard link to it keeps the old content. A reader of path sees the old
// file or the whole new one.
//
// A path that names a directory, a FIFO, a device or a socket, or a
// symbolic link to one, is refused. When the rename cannot replace path
// because it is a mount point, as a file bind-mounted into a container is,
// or another file system, the file is written in place instead, provided
// it is a regular file with one link.
//
// In /dev itself, in /dev/fd and in the descriptor directory of a process
// or thread in /proc, nothing is created or renamed: path must lead to an
// existing regular file, which is written in place. Their entries are made
// by root or the kernel, so a link there is followed: /dev/stdout and
// /dev/fd/1 lead to the file standard output is redirected to. On macOS
// such a name opens a copy of the descriptor, which reads only if it was
// opened for reading, so GetKubeConfig writes it once and never reads it.
// Other directories under /dev, such as /dev/shm, are written as any
// other.
func WriteKubeconfigFile(path string, data []byte) error {
	d, err := openKubeconfigDir(path)
	if err != nil {
		return err
	}
	defer d.close()
	return d.replace(data)
}

// kubeconfigHooks lets a test act between the steps of a write. The zero
// value does nothing.
type kubeconfigHooks struct {
	// beforeOpenDir runs after the directory is resolved and checked,
	// before it is opened.
	beforeOpenDir func()
	// beforeOpenFile runs after the kubeconfig is checked, before it is
	// opened to be read or written in place.
	beforeOpenFile func()
	// rename, when set, replaces the rename of the new file over the
	// kubeconfig.
	rename func(oldname, newname string) error
	// chmod, when set, replaces the change of a file's mode to 0600.
	chmod func(f *os.File, mode fs.FileMode) error
}

// kubeconfigDir is the directory that holds a kubeconfig, opened once, and
// the kubeconfig's name in it.
type kubeconfigDir struct {
	root *os.Root
	// path is the kubeconfig path the caller gave, for messages.
	path string
	// dir is the directory's path with its symbolic links resolved.
	dir  string
	name string
	// device: dir is a descriptor directory, as descriptorDir tells,
	// where the kubeconfig is read and written only through an existing
	// name.
	device bool
	hooks  kubeconfigHooks
}

// openKubeconfigDir opens the directory that holds path.
func openKubeconfigDir(path string) (*kubeconfigDir, error) {
	return openKubeconfigDirWith(path, kubeconfigHooks{})
}

// openKubeconfigDirWith resolves the symbolic links of the directory that
// holds path, opens the directory they lead to, and fails unless the
// directory opened is the one resolved, by device and inode: a directory
// or a symbolic link swapped in at the resolved path in between fails the
// check, and a FIFO fails the open without waiting for a writer. hooks are
// kept for the steps after the open.
//
// The directory part is resolved as written, not cleaned first: a ".."
// after a symbolic link leads to the parent of the link's target, as it
// does for the kernel, so the kubeconfig is the file a later open of path
// reads. A relative directory part is put after the working directory
// first, so the directory resolved is an absolute path whatever links the
// working directory was reached through.
func openKubeconfigDirWith(path string, hooks kubeconfigHooks) (*kubeconfigDir, error) {
	dir, name := filepath.Split(path)
	if name == "" || name == "." || name == ".." {
		return nil, fmt.Errorf("%q does not name a file", path)
	}
	if !filepath.IsAbs(dir) {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		// Not filepath.Join, which would clean a ".." after a link away.
		dir = strings.TrimSuffix(wd, string(filepath.Separator)) + string(filepath.Separator) + dir
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	resolvedInfo, err := os.Lstat(resolved)
	if err != nil {
		return nil, err
	}
	if !resolvedInfo.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", resolved)
	}
	if hooks.beforeOpenDir != nil {
		hooks.beforeOpenDir()
	}
	root, err := os.OpenRoot(inDir(resolved))
	if errors.Is(err, syscall.ENOTDIR) {
		return nil, fmt.Errorf("%s changed while it was opened", resolved)
	}
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	if !os.SameFile(resolvedInfo, opened) {
		_ = root.Close()
		return nil, fmt.Errorf("%s changed while it was opened", resolved)
	}
	return &kubeconfigDir{
		root: root, path: path, dir: resolved, name: name,
		device: descriptorDir(resolved), hooks: hooks,
	}, nil
}

// inDir returns dir followed by "/.", the name os.OpenRoot is given for
// dir. Resolving it requires dir to be a directory, so a FIFO, or a link to
// one, swapped in for dir fails with ENOTDIR, where opening dir itself
// would open the FIFO and wait for a writer. A directory, or a link to
// one, opens as by its own name.
func inDir(dir string) string {
	sep := string(filepath.Separator)
	return strings.TrimSuffix(dir, sep) + sep + "."
}

// descriptorDir reports whether dir, an absolute path with no symbolic
// link, is /dev, /dev/fd, or the descriptor directory of a process or a
// thread in /proc, /proc/<pid>/fd or /proc/<pid>/task/<tid>/fd, which
// /dev/fd, /proc/self/fd and /proc/thread-self/fd lead to on Linux. Root
// or the kernel makes their entries, and a name there such as stdout or 1
// leads to a file the process holds open. Directories under /dev that
// users write to, such as /dev/shm and /dev/mqueue, are not among them.
func descriptorDir(dir string) bool {
	if dir == "/dev" || dir == "/dev/fd" {
		return true
	}
	rest, ok := strings.CutPrefix(dir, "/proc/")
	if !ok {
		return false
	}
	parts := strings.Split(rest, "/")
	switch len(parts) {
	case 2:
		return isDecimal(parts[0]) && parts[1] == "fd"
	case 4:
		return isDecimal(parts[0]) && parts[1] == "task" && isDecimal(parts[2]) && parts[3] == "fd"
	}
	return false
}

// isDecimal reports whether s is a non-empty string of decimal digits.
func isDecimal(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// close releases the directory handle.
func (d *kubeconfigDir) close() {
	_ = d.root.Close()
}

// read returns the content of the kubeconfig after checking that it is a
// regular file with one link, and reads the file it checked: a symbolic
// link, a second hard link, or a file swapped in after the check, is not
// read. In a descriptor directory it reads the regular file the name
// leads to; on macOS that fails unless the descriptor the name copies was
// opened for reading.
func (d *kubeconfigDir) read() ([]byte, error) {
	open := d.openChecked
	if d.device {
		open = d.openThrough
	}
	f, err := open(os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // read-only
	return io.ReadAll(f)
}

// openChecked opens the kubeconfig with flag after checking that it is a
// regular file with one link, and fails unless the file opened is the one
// checked and still a regular file with one link.
func (d *kubeconfigDir) openChecked(flag int) (*os.File, error) {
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
	if d.hooks.beforeOpenFile != nil {
		d.hooks.beforeOpenFile()
	}
	// os.Root follows a symbolic link that stays in the directory, so the
	// comparison below is what keeps a link swapped in after the check
	// out. O_NONBLOCK: a FIFO swapped in opens without waiting for the
	// other end, and then fails the comparison.
	f, err := d.root.OpenFile(d.name, flag|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	opened, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !openedIsChecked(checked, opened) {
		_ = f.Close()
		return nil, fmt.Errorf("%s changed while it was opened", d.path)
	}
	return f, nil
}

// openedIsChecked reports whether opened, the file an open of the
// kubeconfig returned, is checked, the file that passed the checks before
// the open, and still passes them: a regular file with one link. The
// device and inode alone do not tell: a file system may give a removed
// file's inode number to the next file it creates, such as a FIFO made in
// its place, and a second link may be made to the file after the check.
// The change time is not compared: a write by another process changes it
// too, and a regular file with one link that took the inode number is a
// new file with no other name, as one put there before the check would be.
func openedIsChecked(checked, opened fs.FileInfo) bool {
	if !opened.Mode().IsRegular() {
		return false
	}
	if n, ok := linkCount(opened); ok && n != 1 {
		return false
	}
	return os.SameFile(checked, opened)
}

// openThrough opens the file the kubeconfig's name leads to, following
// links, with flag, and fails unless it is a regular file. It creates
// nothing. O_NONBLOCK and O_NOCTTY: a FIFO opens without waiting for the
// other end and a terminal is not made the controlling one; both are
// then refused.
func (d *kubeconfigDir) openThrough(flag int) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(d.dir, d.name), flag|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("%s exists and is not a regular file", d.path)
	}
	return f, nil
}

// checkOutput fails when the kubeconfig's name holds something a write
// must not replace: a directory, a FIFO, a device or a socket, or a
// symbolic link to one, such as /dev/stdout or a shell's /dev/fd/63. A
// missing name, a regular file, and a link to a regular file or to nothing
// pass.
func (d *kubeconfigDir) checkOutput() error {
	info, err := d.root.Lstat(d.name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode().Type() == fs.ModeSymlink {
		// Only a look at what the link names: nothing is written through
		// it.
		info, err = os.Stat(filepath.Join(d.dir, d.name))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s exists and is not a regular file", d.path)
	}
	return nil
}

// replace writes data to a new file in the directory, mode 0600, syncs it
// and renames it to the kubeconfig's name. The new file is removed on any
// failure, which leaves the kubeconfig as it was. When the rename fails
// because the kubeconfig is a mount point or on another file system,
// replace writes the kubeconfig in place instead. In a descriptor
// directory it only writes, in place, the regular file the name leads to.
func (d *kubeconfigDir) replace(data []byte) error {
	if err := d.checkOutput(); err != nil {
		return err
	}
	if d.device {
		return d.writeThrough(data)
	}
	tmp := ".kubeconfig." + rand.Text()
	f, err := d.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := d.fill(f, data); err != nil {
		_ = f.Close()
		_ = d.root.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = d.root.Remove(tmp)
		return err
	}
	rename := d.root.Rename
	if d.hooks.rename != nil {
		rename = d.hooks.rename
	}
	if err := rename(tmp, d.name); err != nil {
		_ = d.root.Remove(tmp)
		if errors.Is(err, syscall.EBUSY) || errors.Is(err, syscall.EXDEV) {
			return d.overwrite(data)
		}
		return err
	}
	return nil
}

// overwrite writes data over the kubeconfig in place, for a kubeconfig a
// rename cannot replace. The kubeconfig must be a regular file with one
// link, and the file opened is checked to be that file before it is
// rewritten.
func (d *kubeconfigDir) overwrite(data []byte) error {
	f, err := d.openChecked(os.O_WRONLY)
	if err != nil {
		return err
	}
	if err := d.rewrite(f, data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// writeThrough writes data in place to the regular file the kubeconfig's
// name leads to, for a kubeconfig in a descriptor directory.
func (d *kubeconfigDir) writeThrough(data []byte) error {
	f, err := d.openThrough(os.O_WRONLY)
	if err != nil {
		return err
	}
	if err := d.rewrite(f, data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// rewrite gives f, an existing file open for writing, mode 0600, and only
// then truncates it, writes data and syncs it: a file the caller may write
// but not change the mode of, one of another user, is left as it was.
func (d *kubeconfigDir) rewrite(f *os.File, data []byte) error {
	if err := d.chmod(f); err != nil {
		return err
	}
	if err := f.Truncate(0); err != nil {
		return err
	}
	return writeSync(f, data)
}

// fill sets the mode of f, the new kubeconfig, to 0600 (the mode given to
// the open is subject to the umask), then writes data and syncs it. The
// owner stays the calling user.
func (d *kubeconfigDir) fill(f *os.File, data []byte) error {
	if err := d.chmod(f); err != nil {
		return err
	}
	return writeSync(f, data)
}

// chmod gives f mode 0600.
func (d *kubeconfigDir) chmod(f *os.File) error {
	if d.hooks.chmod != nil {
		return d.hooks.chmod(f, 0o600)
	}
	return f.Chmod(0o600)
}

// writeSync writes data to f and syncs it.
func writeSync(f *os.File, data []byte) error {
	if _, err := f.Write(data); err != nil {
		return err
	}
	return f.Sync()
}
