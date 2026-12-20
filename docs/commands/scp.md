# SCP Command

The `scp` command copies files to or from a Holodeck instance over SFTP.

## Usage

```bash
holodeck scp [flags] <source> <destination>
```

Write the remote side as `<instance-id>:<path>`.

## Flags

- `-c, --cachepath <dir>`  Path to the cache directory
- `-n, --node <name>`      Node name for multinode clusters (default: first
    control-plane)
- `-r, --recursive`        Copy directories recursively

## Examples

```bash
# Copy a local file to the instance
holodeck scp ./local-file.txt abc123:/home/ubuntu/

# Copy a directory recursively
holodeck scp -r ./config/ abc123:/home/ubuntu/config/

# For multinode clusters, specify a node
holodeck scp --node worker-0 ./script.sh abc123:/tmp/
```

## Recursive Copies

The contents of the source directory land directly in the destination
directory, which is created when missing. `abc123:up`, `abc123:up/`,
`abc123:./up/` and `abc123:/home/ubuntu/up` name the same tree.

On the local side, the copy reads and writes only inside the selected
directory:

- A relative symbolic link is followed while it resolves inside the directory.
- An absolute symbolic link, or a link that leads outside the directory, stops
  the copy with an error, even when it points back inside.
- In an upload, an entry that is not a regular file, such as a FIFO, stops the
  copy with an error.
- In a download, a link already present in the destination is treated the
  same way, so a download cannot write through it.

On the remote side, the remote host resolves symbolic links:

- A remote link to a regular file is downloaded as the file it points to,
  wherever that file is on the instance, as with `scp -r`.
- A remote entry that is not a regular file, or a link to one, such as a FIFO,
  a device or a directory, stops the copy with `is not a regular file` before a
  local file is created for it. `scp -r` instead reports a FIFO or a device and
  copies the rest, and it follows a link to a directory.
- Each name in a remote directory listing must be a single path element; any
  other name stops the copy.
