/*
 * Copyright (c) 2024, NVIDIA CORPORATION.  All rights reserved.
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
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/pkg/sftp"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/cmd/cli/common"
	"github.com/NVIDIA/holodeck/internal/instances"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/jyaml"

	cli "github.com/urfave/cli/v3"
)

type command struct {
	log       *logger.FunLogger
	cachePath string
	node      string
	recursive bool
}

// NewCommand constructs the scp command with the specified logger
func NewCommand(log *logger.FunLogger) *cli.Command {
	c := command{
		log: log,
	}
	return c.build()
}

func (m command) build() *cli.Command {
	// Create the 'scp' command
	scpCmd := cli.Command{
		Name:      "scp",
		Usage:     "Copy files to/from a Holodeck instance",
		ArgsUsage: "<source> <destination>",
		Description: `Copy files to or from a Holodeck instance using SFTP.

Use <instance-id>:<path> syntax to specify remote paths. A single-file copy
writes the destination path itself, so name the file there, not its directory.

Examples:
  # Copy local file to remote instance
  holodeck scp ./local-file.txt abc123:/home/ubuntu/local-file.txt

  # Copy remote file into a local directory
  holodeck scp abc123:/var/log/syslog ./logs/syslog

  # Copy directory recursively
  holodeck scp -r ./config/ abc123:/home/ubuntu/config/

  # For multinode clusters, specify a node
  holodeck scp --node worker-0 ./script.sh abc123:/tmp/script.sh`,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:        "cachepath",
				Aliases:     []string{"c"},
				Usage:       "Path to the cache directory",
				Destination: &m.cachePath,
			},
			&cli.StringFlag{
				Name:        "node",
				Aliases:     []string{"n"},
				Usage:       "Node name for multinode clusters (default: first control-plane)",
				Destination: &m.node,
			},
			&cli.BoolFlag{
				Name:        "recursive",
				Aliases:     []string{"r"},
				Usage:       "Copy directories recursively",
				Destination: &m.recursive,
			},
		},
		Action: func(_ context.Context, cmd *cli.Command) error {
			if cmd.NArg() != 2 {
				return fmt.Errorf("source and destination are required")
			}
			//nolint:contextcheck // run -> common.ConnectSSH is a CLI action boundary with no ctx parameter by design (public signature is locked); threading requires a signature change out of scope here.
			return m.run(cmd.Args().Get(0), cmd.Args().Get(1))
		},
	}

	return &scpCmd
}

// pathSpec represents a parsed path (local or remote)
type pathSpec struct {
	instanceID string
	path       string
	isRemote   bool
}

func parsePath(path string) pathSpec {
	// Check for instance-id:path format
	if idx := strings.Index(path, ":"); idx > 0 {
		// Make sure it's not a Windows path like C:\ or a local path containing a separator before ':'
		if idx == 1 && len(path) > 2 && path[2] == '\\' {
			return pathSpec{path: path, isRemote: false}
		}
		if strings.ContainsAny(path[:idx], "/\\") {
			return pathSpec{path: path, isRemote: false}
		}
		return pathSpec{
			instanceID: path[:idx],
			path:       path[idx+1:],
			isRemote:   true,
		}
	}
	return pathSpec{path: path, isRemote: false}
}

func (m command) run(src, dst string) error {
	srcSpec := parsePath(src)
	dstSpec := parsePath(dst)

	// Validate that exactly one is remote
	if srcSpec.isRemote == dstSpec.isRemote {
		if srcSpec.isRemote {
			return fmt.Errorf("cannot copy between two remote locations")
		}
		return fmt.Errorf("one of source or destination must be a remote path (instance-id:path)")
	}

	// Get instance ID from the remote spec
	var instanceID string
	if srcSpec.isRemote {
		instanceID = srcSpec.instanceID
	} else {
		instanceID = dstSpec.instanceID
	}

	// Get instance details
	manager := instances.NewManager(m.log, m.cachePath)
	instance, err := manager.GetInstance(instanceID)
	if err != nil {
		return fmt.Errorf("failed to get instance: %w", err)
	}
	// An eks environment has no node to copy files to or from; reject it
	// before any host lookup or dial.
	if instance.Provider == v1alpha1.ProviderEKS {
		return errors.New("scp is not supported for provider eks")
	}

	// Load environment for SSH details
	env, err := jyaml.UnmarshalFromFile[v1alpha1.Environment](instance.CacheFile)
	if err != nil {
		return fmt.Errorf("failed to read environment: %w", err)
	}

	// Determine host URL
	hostUrl, err := common.GetHostURL(&env, m.node, true)
	if err != nil {
		return fmt.Errorf("failed to get host URL: %w", err)
	}

	// Get SSH credentials
	keyPath := env.Spec.PrivateKey
	userName := env.Spec.Username
	if userName == "" {
		userName = "ubuntu"
	}

	// Create SSH and SFTP clients
	sshClient, err := common.ConnectSSH(m.log, keyPath, userName, hostUrl, env.Spec.SSHConfig)
	if err != nil {
		return fmt.Errorf("failed to connect: %w", err)
	}
	defer sshClient.Close() //nolint:errcheck

	sftpClient, err := sftp.NewClient(sshClient)
	if err != nil {
		return fmt.Errorf("failed to create SFTP client: %w", err)
	}
	defer sftpClient.Close() //nolint:errcheck

	// Perform the copy
	if srcSpec.isRemote {
		return m.copyFromRemote(sftpClient, srcSpec.path, dstSpec.path)
	}
	return m.copyToRemote(sftpClient, srcSpec.path, dstSpec.path)
}

func (m command) copyToRemote(client *sftp.Client, localPath, remotePath string) error {
	info, err := os.Stat(localPath)
	if err != nil {
		return fmt.Errorf("failed to stat local path: %w", err)
	}

	if info.IsDir() {
		if !m.recursive {
			return fmt.Errorf("%s is a directory, use -r for recursive copy", localPath)
		}
		return m.copyDirToRemote(client, localPath, remotePath)
	}

	return m.copyFileToRemote(client, localPath, remotePath)
}

func (m command) copyFileToRemote(client *sftp.Client, localPath, remotePath string) error {
	// Open local file
	localFile, err := os.Open(localPath) //nolint:gosec // localPath is user-provided CLI arg
	if err != nil {
		return fmt.Errorf("failed to open local file: %w", err)
	}
	defer localFile.Close() //nolint:errcheck

	return m.upload(client, localFile, localPath, remotePath)
}

// upload writes src to remotePath, creating the remote parent directory first.
func (m command) upload(client *sftp.Client, src io.Reader, localName, remotePath string) error {
	// Ensure remote directory exists (use path, not filepath, for POSIX remote paths)
	remoteDir := path.Dir(remotePath)
	if err := client.MkdirAll(remoteDir); err != nil {
		m.log.Warning("Failed to create remote directory %s (may already exist): %v", remoteDir, err)
	}

	// Create remote file
	remoteFile, err := client.Create(remotePath)
	if err != nil {
		return fmt.Errorf("failed to create remote file: %w", err)
	}
	defer remoteFile.Close() //nolint:errcheck

	// Copy content
	bytes, err := io.Copy(remoteFile, src)
	if err != nil {
		return fmt.Errorf("failed to copy file: %w", err)
	}

	m.log.Info("Copied %s -> %s (%d bytes)", localName, remotePath, bytes)
	return nil
}

// copyDirToRemote uploads the tree under localPath. Entries are opened through
// an os.Root, so a relative symlink to a file is followed only while it
// resolves inside localPath; an absolute symlink, or one that leads outside,
// stops the copy with an error. A link to a directory is not followed: like
// any entry that is not a regular file, it stops the copy.
func (m command) copyDirToRemote(client *sftp.Client, localPath, remotePath string) error {
	root, err := os.OpenRoot(localPath)
	if err != nil {
		return fmt.Errorf("failed to open local directory: %w", err)
	}
	defer root.Close() //nolint:errcheck

	return fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("failed to read local directory %s: %w", filepath.Join(localPath, filepath.FromSlash(rel)), err)
		}

		// rel is a clean slash-separated path inside the root, so the remote
		// target stays under remotePath.
		remoteTarget := path.Join(remotePath, rel)

		if d.IsDir() {
			if err := client.MkdirAll(remoteTarget); err != nil {
				return fmt.Errorf("failed to create remote directory %s: %w", remoteTarget, err)
			}
			return nil
		}

		return m.copyRootFileToRemote(client, root, filepath.FromSlash(rel), remoteTarget)
	})
}

// copyRootFileToRemote uploads the regular file name, resolved inside root.
// The open does not block, so a FIFO cannot stall it, and the file type is
// checked on the opened handle, so the entry cannot change between the check
// and the read.
func (m command) copyRootFileToRemote(client *sftp.Client, root *os.Root, name, remotePath string) error {
	localName := filepath.Join(root.Name(), name)

	localFile, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("failed to open local file %s: %w", localName, explainRootError(root, name, err))
	}
	defer localFile.Close() //nolint:errcheck

	info, err := localFile.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat local file %s: %w", localName, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", localName)
	}

	return m.upload(client, localFile, localName, remotePath)
}

// explainRootError replaces the error that os.Root returns for an absolute
// symlink, which reports the path as escaping the root even when the link
// points inside it.
func explainRootError(root *os.Root, name string, err error) error {
	target, linkErr := root.Readlink(name)
	if linkErr != nil || !filepath.IsAbs(target) {
		return err
	}
	return fmt.Errorf("symbolic link to absolute path %s refused: recursive copies follow only relative links inside %s", target, root.Name())
}

func (m command) copyFromRemote(client *sftp.Client, remotePath, localPath string) error {
	info, err := client.Stat(remotePath)
	if err != nil {
		return fmt.Errorf("failed to stat remote path: %w", err)
	}

	if info.IsDir() {
		if !m.recursive {
			return fmt.Errorf("%s is a directory, use -r for recursive copy", remotePath)
		}
		return m.copyDirFromRemote(client, remotePath, localPath)
	}

	return m.copyFileFromRemote(client, remotePath, localPath)
}

func (m command) copyFileFromRemote(client *sftp.Client, remotePath, localPath string) error {
	return m.download(client, remotePath, localPath, func() (*os.File, error) {
		// Ensure local directory exists
		if err := os.MkdirAll(filepath.Dir(localPath), 0750); err != nil {
			return nil, fmt.Errorf("failed to create local directory: %w", err)
		}
		return os.Create(localPath) //nolint:gosec // localPath is user-provided CLI arg
	})
}

// download copies remotePath into the local file that create opens. The remote
// file is opened first, so a missing source creates no local file.
func (m command) download(client *sftp.Client, remotePath, localName string, create func() (*os.File, error)) error {
	// Open remote file
	remoteFile, err := client.Open(remotePath)
	if err != nil {
		return fmt.Errorf("failed to open remote file: %w", err)
	}
	defer remoteFile.Close() //nolint:errcheck

	// Create local file
	localFile, err := create()
	if err != nil {
		return fmt.Errorf("failed to create local file %s: %w", localName, err)
	}
	defer localFile.Close() //nolint:errcheck

	// Copy content
	bytes, err := io.Copy(localFile, remoteFile)
	if err != nil {
		return fmt.Errorf("failed to copy file: %w", err)
	}

	m.log.Info("Copied %s -> %s (%d bytes)", remotePath, localName, bytes)
	return nil
}

// copyDirFromRemote downloads the tree under remotePath into localPath. Each
// name in a remote listing must be a single path element, so every path the
// client requests is under remotePath. The remote host resolves remote
// symlinks itself, so a link to a regular file is followed wherever it points,
// as with scp -r. An entry that is not a regular file, or a link to one, stops
// the copy before it is opened. Local files are created through an os.Root, so
// a link that already exists under localPath cannot redirect a write outside
// it.
func (m command) copyDirFromRemote(client *sftp.Client, remotePath, localPath string) error {
	if err := os.MkdirAll(localPath, 0750); err != nil {
		return fmt.Errorf("failed to create local directory: %w", err)
	}
	root, err := os.OpenRoot(localPath)
	if err != nil {
		return fmt.Errorf("failed to open local directory: %w", err)
	}
	defer root.Close() //nolint:errcheck

	// Directories still to list, as slash-separated paths relative to both roots.
	pending := []string{"."}
	for len(pending) > 0 {
		dir := pending[len(pending)-1]
		pending = pending[:len(pending)-1]

		remoteDir := path.Join(remotePath, dir)
		entries, err := client.ReadDir(remoteDir)
		if err != nil {
			m.log.Warning("Skipping %s: %v", remoteDir, err)
			continue
		}

		for _, entry := range entries {
			name := entry.Name()
			if !isEntryName(name) {
				return fmt.Errorf("remote directory %s lists an invalid entry name %q", remoteDir, name)
			}
			rel := path.Join(dir, name)
			localName := filepath.FromSlash(rel)

			if entry.IsDir() {
				if err := root.Mkdir(localName, 0750); err != nil && !errors.Is(err, fs.ErrExist) {
					return fmt.Errorf("failed to create local directory %s: %w", filepath.Join(localPath, localName), err)
				}
				pending = append(pending, rel)
				continue
			}

			// Stat follows a remote link to its target. Opening a FIFO
			// blocks the remote server and a device such as /dev/zero never
			// ends, so only a regular file is opened.
			remoteName := path.Join(remotePath, rel)
			info, err := client.Stat(remoteName)
			if err != nil {
				return fmt.Errorf("failed to stat remote file %s: %w", remoteName, err)
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("%s is not a regular file", remoteName)
			}

			create := func() (*os.File, error) {
				f, err := root.Create(localName)
				if err != nil {
					return nil, explainRootError(root, localName, err)
				}
				return f, nil
			}
			if err := m.download(client, remoteName, filepath.Join(localPath, localName), create); err != nil {
				return err
			}
		}
	}

	return nil
}

// isEntryName reports whether name, taken from a directory listing, is a single
// path element that names a child of that directory.
func isEntryName(name string) bool {
	return name != "." &&
		!strings.ContainsRune(name, '/') &&
		!strings.ContainsRune(name, filepath.Separator) &&
		filepath.IsLocal(name)
}
