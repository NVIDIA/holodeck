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

package scp

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/internal/logger"
)

// outsideMarker is the content of every fixture file outside the selected
// roots. It must never reach the peer or be replaced.
const outsideMarker = "outside-marker-4b1d"

// remotePayload is what the synthetic peers serve for every remote file.
const remotePayload = "remote-payload-9e27"

func recursiveCommand() command {
	return command{log: logger.NewLogger(), recursive: true}
}

// fsPeer returns a client for an in-process SFTP server that serves the real
// filesystem; relative remote paths resolve against workDir.
func fsPeer(t *testing.T, workDir string) *sftp.Client {
	t.Helper()
	clientEnd, serverEnd := net.Pipe()
	srv, err := sftp.NewServer(serverEnd, sftp.WithServerWorkingDirectory(workDir))
	require.NoError(t, err)
	go func() { _ = srv.Serve() }()
	client, err := sftp.NewClientPipe(clientEnd, clientEnd)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = client.Close()
		_ = srv.Close()
	})
	return client
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o750))
	require.NoError(t, os.Symlink(target, link))
}

// newOutsideTree creates base/outside with a file and a directory that hold
// outsideMarker, and returns its path.
func newOutsideTree(t *testing.T, base string) string {
	t.Helper()
	outside := filepath.Join(base, "outside")
	writeFile(t, filepath.Join(outside, "secret.txt"), outsideMarker)
	writeFile(t, filepath.Join(outside, "dir", "inner.txt"), outsideMarker)
	return outside
}

// treeDigest describes every entry under dir without following links: its
// type, a symlink's target, and the SHA-256 of a regular file. The directory
// skipDir, when not empty, is left out.
func treeDigest(t *testing.T, dir, skipDir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if skipDir != "" && p == skipDir {
			return filepath.SkipDir
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			out[rel] = "link:" + target
		case d.IsDir():
			out[rel] = "dir"
		default:
			b, err := os.ReadFile(p) //nolint:gosec // test fixture path
			if err != nil {
				return err
			}
			sum := sha256.Sum256(b)
			out[rel] = "file:" + hex.EncodeToString(sum[:])
		}
		return nil
	})
	require.NoError(t, err)
	return out
}

// treeContents maps each entry under dir, slash-separated, to the content of a
// regular file, "dir" for a directory, or "link:<target>" for a symlink.
func treeContents(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dir {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			out[rel] = "link:" + target
		case d.IsDir():
			out[rel] = "dir"
		default:
			b, err := os.ReadFile(p) //nolint:gosec // test fixture path
			if err != nil {
				return err
			}
			out[rel] = string(b)
		}
		return nil
	})
	require.NoError(t, err)
	return out
}

func assertNoMarker(t *testing.T, dir string) {
	t.Helper()
	for rel, content := range treeContents(t, dir) {
		assert.NotContains(t, content, outsideMarker, "%s holds bytes from outside the local root", rel)
	}
}

// TestRecursiveCopyRoundTrip checks that a normal tree, including symlinks
// that resolve inside the source root, uploads and downloads with its content
// intact. Remote paths are relative to the peer's working directory.
func TestRecursiveCopyRoundTrip(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	src := filepath.Join(base, "src")
	writeFile(t, filepath.Join(src, "a.txt"), "alpha")
	writeFile(t, filepath.Join(src, "nested", "b.txt"), "bravo")
	writeFile(t, filepath.Join(src, "nested", "deeper", "c.txt"), "charlie")
	require.NoError(t, os.MkdirAll(filepath.Join(src, "empty"), 0o750))
	symlink(t, "a.txt", filepath.Join(src, "alias.txt"))
	symlink(t, filepath.Join("..", "a.txt"), filepath.Join(src, "nested", "up.txt"))

	remote := filepath.Join(base, "remote")
	require.NoError(t, os.MkdirAll(remote, 0o750))
	client := fsPeer(t, remote)

	want := map[string]string{
		"a.txt":               "alpha",
		"alias.txt":           "alpha",
		"empty":               "dir",
		"nested":              "dir",
		"nested/b.txt":        "bravo",
		"nested/deeper":       "dir",
		"nested/deeper/c.txt": "charlie",
		"nested/up.txt":       "alpha",
	}

	require.NoError(t, recursiveCommand().copyToRemote(client, src, "dst"))
	assert.Equal(t, want, treeContents(t, filepath.Join(remote, "dst")))

	back := filepath.Join(base, "back")
	require.NoError(t, recursiveCommand().copyFromRemote(client, "dst", back))
	assert.Equal(t, want, treeContents(t, back))
}

// TestCopyDirToRemoteStaysInsideLocalRoot plants links in the source tree that
// lead outside it. The upload must fail without sending any outside bytes and
// without changing the outside tree.
func TestCopyDirToRemoteStaysInsideLocalRoot(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		entry string // the planted entry, relative to the source root
		plant func(t *testing.T, src, outside string)
	}{
		{
			name:  "absolute symlink to a file outside the root",
			entry: "leak.txt",
			plant: func(t *testing.T, src, outside string) {
				symlink(t, filepath.Join(outside, "secret.txt"), filepath.Join(src, "leak.txt"))
			},
		},
		{
			name:  "relative symlink that climbs out of the root",
			entry: "leak.txt",
			plant: func(t *testing.T, src, _ string) {
				symlink(t, filepath.Join("..", "outside", "secret.txt"), filepath.Join(src, "leak.txt"))
			},
		},
		{
			name:  "symlink below a real directory that climbs out of the root",
			entry: "nested/leak.txt",
			plant: func(t *testing.T, src, _ string) {
				symlink(t, filepath.Join("..", "..", "outside", "secret.txt"), filepath.Join(src, "nested", "leak.txt"))
			},
		},
		{
			name:  "linked parent directory outside the root",
			entry: "sub",
			plant: func(t *testing.T, src, outside string) {
				symlink(t, filepath.Join(outside, "dir"), filepath.Join(src, "sub"))
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			outside := newOutsideTree(t, base)
			src := filepath.Join(base, "src")
			writeFile(t, filepath.Join(src, "keep.txt"), "keep")
			tc.plant(t, src, outside)
			remote := filepath.Join(base, "remote")
			require.NoError(t, os.MkdirAll(remote, 0o750))
			before := treeDigest(t, outside, "")

			err := recursiveCommand().copyToRemote(fsPeer(t, remote), src, filepath.Join(remote, "dst"))

			assert.Equal(t, before, treeDigest(t, outside, ""), "outside tree changed")
			assertNoMarker(t, remote)
			require.Error(t, err, "an entry that leaves the source root must stop the upload")
			assert.ErrorContains(t, err, filepath.FromSlash(tc.entry))
		})
	}
}

// TestCopyDirFromRemoteStaysInsideLocalRoot pre-creates links in the
// destination that lead outside it. The download must fail and leave the
// outside tree unchanged.
func TestCopyDirFromRemoteStaysInsideLocalRoot(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		plant func(t *testing.T, dst, outside string)
	}{
		{
			name: "absolute symlink at a destination file",
			plant: func(t *testing.T, dst, outside string) {
				symlink(t, filepath.Join(outside, "secret.txt"), filepath.Join(dst, "file.txt"))
			},
		},
		{
			name: "relative symlink at a destination file that climbs out",
			plant: func(t *testing.T, dst, _ string) {
				symlink(t, filepath.Join("..", "outside", "secret.txt"), filepath.Join(dst, "file.txt"))
			},
		},
		{
			name: "linked parent directory outside the root",
			plant: func(t *testing.T, dst, outside string) {
				symlink(t, filepath.Join(outside, "dir"), filepath.Join(dst, "sub"))
			},
		},
		{
			name: "linked parent below a real directory",
			plant: func(t *testing.T, dst, _ string) {
				symlink(t, filepath.Join("..", "..", "outside", "dir"), filepath.Join(dst, "nested", "sub"))
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			outside := newOutsideTree(t, base)
			remote := filepath.Join(base, "remote")
			writeFile(t, filepath.Join(remote, "src", "file.txt"), remotePayload)
			writeFile(t, filepath.Join(remote, "src", "sub", "inner.txt"), remotePayload)
			writeFile(t, filepath.Join(remote, "src", "nested", "sub", "inner.txt"), remotePayload)
			dst := filepath.Join(base, "dst")
			require.NoError(t, os.MkdirAll(dst, 0o750))
			tc.plant(t, dst, outside)
			before := treeDigest(t, outside, "")

			err := recursiveCommand().copyFromRemote(fsPeer(t, remote), filepath.Join(remote, "src"), dst)

			assert.Equal(t, before, treeDigest(t, outside, ""), "outside tree changed")
			require.Error(t, err, "a destination link that leaves the root must stop the download")
		})
	}
}

// hostilePeer is a synthetic SFTP backend that returns crafted directory
// listings and serves remotePayload for every file it is asked to open. It
// records the cleaned path of each open so the test can see what was read.
type hostilePeer struct {
	mu       sync.Mutex
	listings map[string][][]os.FileInfo // successive replies per directory
	dirs     map[string]bool
	opened   []string
}

func newHostilePeer(listings map[string][][]os.FileInfo) *hostilePeer {
	h := &hostilePeer{listings: listings, dirs: map[string]bool{"/": true}}
	for dir := range listings {
		h.dirs[dir] = true
	}
	return h
}

func (h *hostilePeer) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.opened = append(h.opened, r.Filepath)
	return bytes.NewReader([]byte(remotePayload)), nil
}

func (h *hostilePeer) Filewrite(*sftp.Request) (io.WriterAt, error) { return nil, os.ErrPermission }

func (h *hostilePeer) Filecmd(*sftp.Request) error { return os.ErrPermission }

func (h *hostilePeer) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch r.Method {
	case "List":
		replies := h.listings[r.Filepath]
		if len(replies) == 0 {
			return listerAt(nil), nil
		}
		h.listings[r.Filepath] = replies[1:]
		return listerAt(replies[0]), nil
	case "Stat", "Lstat":
		if h.dirs[r.Filepath] {
			return listerAt{dirEntry(filepath.Base(r.Filepath))}, nil
		}
		return listerAt{fileEntry(filepath.Base(r.Filepath))}, nil
	}
	return nil, os.ErrInvalid
}

func (h *hostilePeer) openedPaths() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.opened...)
}

func hostileClient(t *testing.T, h *hostilePeer) *sftp.Client {
	t.Helper()
	clientEnd, serverEnd := net.Pipe()
	srv := sftp.NewRequestServer(serverEnd, sftp.Handlers{FileGet: h, FilePut: h, FileCmd: h, FileList: h})
	go func() { _ = srv.Serve() }()
	client, err := sftp.NewClientPipe(clientEnd, clientEnd)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = client.Close()
		_ = srv.Close()
	})
	return client
}

type listerAt []os.FileInfo

func (l listerAt) ListAt(dst []os.FileInfo, offset int64) (int, error) {
	if offset >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(dst, l[offset:])
	if n < len(dst) {
		return n, io.EOF
	}
	return n, nil
}

type entry struct {
	name string
	mode os.FileMode
	size int64
}

func (e entry) Name() string       { return e.name }
func (e entry) Size() int64        { return e.size }
func (e entry) Mode() os.FileMode  { return e.mode }
func (e entry) ModTime() time.Time { return time.Unix(0, 0) }
func (e entry) IsDir() bool        { return e.mode.IsDir() }
func (e entry) Sys() any           { return nil }

func dirEntry(name string) os.FileInfo { return entry{name: name, mode: fs.ModeDir | 0o755} }

func fileEntry(name string) os.FileInfo {
	return entry{name: name, mode: 0o644, size: int64(len(remotePayload))}
}

// TestCopyDirFromRemoteHostileListing serves crafted names from the remote
// root. Names that refer to the directory itself or its parent must stop the
// download; names the SFTP client reduces to a plain base name must land under
// that name. In every case the peer must only be asked for files under the
// remote root, and nothing outside the local root may change.
func TestCopyDirFromRemoteHostileListing(t *testing.T) {
	t.Parallel()
	cases := []struct {
		wire      string // the name as the peer sends it
		dir       bool   // whether the peer reports it as a directory
		wantErr   bool
		wantFiles map[string]string
	}{
		{wire: "x/..", dir: true, wantErr: true},
		{wire: "../..", dir: true, wantErr: true},
		{wire: "/..", dir: true, wantErr: true},
		{wire: "x/..", wantErr: true},
		{wire: "/..", wantErr: true},
		{wire: "/", dir: true, wantErr: true},
		{wire: "./.", dir: true, wantErr: true},
		{wire: "..", dir: true, wantFiles: map[string]string{}},
		{wire: "../x", wantFiles: map[string]string{"x": remotePayload}},
		{wire: "a/../../x", wantFiles: map[string]string{"x": remotePayload}},
		{wire: "/etc/x", wantFiles: map[string]string{"x": remotePayload}},
		{wire: "a/x", wantFiles: map[string]string{"x": remotePayload}},
	}
	for _, root := range []string{"data", "/data"} {
		for _, tc := range cases {
			kind := "file"
			if tc.dir {
				kind = "dir"
			}
			t.Run(fmt.Sprintf("root %s %s %q", root, kind, tc.wire), func(t *testing.T) {
				t.Parallel()
				first := fileEntry(tc.wire)
				if tc.dir {
					first = dirEntry(tc.wire)
				}
				// A peer that walks the client up one level per listing and
				// then offers a file to write there.
				h := newHostilePeer(map[string][][]os.FileInfo{
					"/data": {{first}},
					"/":     {{dirEntry("x/..")}, {fileEntry("planted")}},
				})
				base := t.TempDir()
				writeFile(t, filepath.Join(base, "witness.txt"), outsideMarker)
				dst := filepath.Join(base, "work", "dst")
				require.NoError(t, os.MkdirAll(dst, 0o750))
				before := treeDigest(t, base, dst)

				err := recursiveCommand().copyFromRemote(hostileClient(t, h), root, dst)

				assert.Equal(t, before, treeDigest(t, base, dst), "files outside the local root changed")
				for _, p := range h.openedPaths() {
					assert.True(t, strings.HasPrefix(p, "/data/"), "peer was asked to open %s, outside the remote root", p)
				}
				if tc.wantErr {
					require.Error(t, err, "a listing name that is not a single child entry must be rejected")
					return
				}
				require.NoError(t, err)
				assert.Equal(t, tc.wantFiles, treeContents(t, dst))
			})
		}
	}
}

// TestCopyDirFromRemoteFollowsRemoteLinks pins that the remote host resolves
// remote symlinks, as scp -r does: a link to a file outside the remote root
// downloads that file's content, and the copy still lands inside the local root.
func TestCopyDirFromRemoteFollowsRemoteLinks(t *testing.T) {
	t.Parallel()
	remote := t.TempDir()
	writeFile(t, filepath.Join(remote, "remote-outside", "secret.txt"), "remote-secret")
	writeFile(t, filepath.Join(remote, "src", "a.txt"), "alpha")
	symlink(t, filepath.Join("..", "remote-outside", "secret.txt"), filepath.Join(remote, "src", "leak.txt"))
	local := t.TempDir()
	writeFile(t, filepath.Join(local, "witness.txt"), outsideMarker)
	dst := filepath.Join(local, "dst")
	before := treeDigest(t, local, dst)

	require.NoError(t, recursiveCommand().copyFromRemote(fsPeer(t, remote), "src", dst))

	assert.Equal(t, map[string]string{"a.txt": "alpha", "leak.txt": "remote-secret"}, treeContents(t, dst))
	assert.Equal(t, before, treeDigest(t, local, dst), "files outside the local root changed")
}

// TestCopyDirFromRemoteRootSpellings checks that every spelling of the remote
// root puts the directory's contents directly in the destination, whether or
// not the destination already exists.
func TestCopyDirFromRemoteRootSpellings(t *testing.T) {
	t.Parallel()
	want := map[string]string{"a.txt": "alpha", "sub": "dir", "sub/b.txt": "bravo"}
	spellings := []struct {
		name string
		root func(remote string) string
	}{
		{name: "up", root: func(string) string { return "up" }},
		{name: "up/", root: func(string) string { return "up/" }},
		{name: "./up/", root: func(string) string { return "./up/" }},
		{name: "/abs/up", root: func(remote string) string { return filepath.ToSlash(filepath.Join(remote, "up")) }},
	}
	for _, sp := range spellings {
		for _, exists := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s destination exists %t", sp.name, exists), func(t *testing.T) {
				t.Parallel()
				base := t.TempDir()
				remote := filepath.Join(base, "remote")
				writeFile(t, filepath.Join(remote, "up", "a.txt"), "alpha")
				writeFile(t, filepath.Join(remote, "up", "sub", "b.txt"), "bravo")
				dst := filepath.Join(base, "dst")
				if exists {
					require.NoError(t, os.MkdirAll(dst, 0o750))
				}

				require.NoError(t, recursiveCommand().copyFromRemote(fsPeer(t, remote), sp.root(remote), dst))

				assert.Equal(t, want, treeContents(t, dst))
			})
		}
	}
}

// TestRecursiveCopyRefusesAbsoluteLinks checks that an absolute symlink stops
// a recursive copy with an error that says so, even when it points inside the
// root, in both directions.
func TestRecursiveCopyRefusesAbsoluteLinks(t *testing.T) {
	t.Parallel()
	t.Run("upload of a source link", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		src := filepath.Join(base, "src")
		writeFile(t, filepath.Join(src, "a.txt"), "alpha")
		symlink(t, filepath.Join(src, "a.txt"), filepath.Join(src, "abs.txt"))
		remote := filepath.Join(base, "remote")
		require.NoError(t, os.MkdirAll(remote, 0o750))

		err := recursiveCommand().copyToRemote(fsPeer(t, remote), src, filepath.Join(remote, "dst"))

		assert.EqualError(t, err, "failed to open local file "+filepath.Join(src, "abs.txt")+
			": symbolic link to absolute path "+filepath.Join(src, "a.txt")+
			" refused: recursive copies follow only relative links inside "+src)
	})
	t.Run("download over a destination link", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		remote := filepath.Join(base, "remote")
		writeFile(t, filepath.Join(remote, "src", "file.txt"), remotePayload)
		dst := filepath.Join(base, "dst")
		writeFile(t, filepath.Join(dst, "kept.txt"), "kept")
		symlink(t, filepath.Join(dst, "kept.txt"), filepath.Join(dst, "file.txt"))

		err := recursiveCommand().copyFromRemote(fsPeer(t, remote), "src", dst)

		assert.EqualError(t, err, "failed to create local file "+filepath.Join(dst, "file.txt")+
			": symbolic link to absolute path "+filepath.Join(dst, "kept.txt")+
			" refused: recursive copies follow only relative links inside "+dst)
		assert.Equal(t, map[string]string{"file.txt": "link:" + filepath.Join(dst, "kept.txt"), "kept.txt": "kept"}, treeContents(t, dst))
	})
}
