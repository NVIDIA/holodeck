# Get Command

The `get` command reads resources from a Holodeck environment: a kubeconfig
for its Kubernetes cluster, or an SSH config entry for its nodes.

## Usage

```bash
holodeck get kubeconfig [options] <instance-id>
holodeck get ssh-config [options] <instance-id>
```

## get kubeconfig

### Flags

- `-c, --cachepath <dir>`  Path to the cache directory
- `-o, --output <file>`    Output file path (default:
    `~/.kube/config-<instance-id>`)
- `-n, --node <name>`      Node name for multinode clusters (default: first
    control-plane)

### AWS and SSH environments

`get kubeconfig` downloads the kubeconfig over SSH from the instance; for a
multinode cluster, from the first control-plane node or from the node that
`--node` names. The environment must have `kubernetes.install: true`. With
`kubernetes.remoteAccess: true`, the server URL is rewritten to
`https://<host>:6443` for the host it was downloaded from (see
[Remote-access kubeconfig](../../README.md#remote-access-kubeconfig-opt-in)),
before the file is written: the output is written once and never read
back, so `-o /dev/stdout > kc.yaml` works on macOS too.

```bash
holodeck get kubeconfig abc123
holodeck get kubeconfig abc123 -o ./my-kubeconfig
holodeck get kubeconfig abc123 --node cp-0
```

### EKS environments

For `provider: eks`, `get kubeconfig` writes the kubeconfig from the EKS API
instead and connects to no node. The cluster name and region come from
`status.eks` in the cache file, the endpoint and the CA from `DescribeCluster`,
so the command needs AWS credentials. `--node` does not apply, and neither does
`kubernetes.install`. The file has mode `0600` and authenticates with
`aws eks get-token`, so `kubectl` needs the `aws` CLI (see
[Kubeconfig](../guides/eks.md#kubeconfig) in the EKS guide).

```bash
holodeck get kubeconfig a1b2c3d4 -o ./kubeconfig
```

```text
Wrote the kubeconfig of EKS cluster a1b2c3d4 to ./kubeconfig
Kubeconfig saved to: ./kubeconfig
To use: export KUBECONFIG=./kubeconfig
```

`create -k <path>` writes the same file when it creates the cluster.

### How the file is written

Every provider writes the kubeconfig the same way:

- The file is new, mode `0600`, and owned by the user that runs `holodeck`
    (root under `sudo`). Holodeck gives it to no other user.
- Symbolic links in the directory part of the path are followed, so a
    `~/.kube` that a dotfile manager links, `/tmp` on macOS, or a home
    directory on shared storage work. The links are resolved once; the
    directory they lead to is opened and checked to be the one resolved.
    A directory above it that is replaced in between is not detected.
    A `..` after a link leads to the parent of the link's target, as it
    does for any other program.
- A symbolic link at the path itself is replaced by the new file, not
    followed: the file it pointed to is left alone.
- The file is first written as `.kubeconfig.<random>` in the same directory
    and then renamed over the path, so a reader sees the old file or the
    whole new one. If `holodeck` is killed between the two steps, that file
    stays behind and holds the kubeconfig: delete it.
- The user must be able to create a file in the directory and to read the
    directory: a writable file in a directory the user cannot write to fails,
    and so does a directory the user may write to and search but not read,
    such as another user's drop directory of mode `0733`.
- A path that is a directory, a FIFO, a device or a socket, or a symbolic
    link to one, fails with `<path> exists and is not a regular file`: so do
    a shell's `>(...)` and `/dev/stdout` when standard output is a terminal
    or a pipe.
- In `/dev` itself, in `/dev/fd` and in `/proc/<pid>/fd`, nothing is
    created or renamed: the path must lead to an existing regular file,
    which is written in place, mode `0600`. So `-o /dev/stdout > kc.yaml`
    writes the kubeconfig into `kc.yaml`, and so does a relative path that
    leads there, such as `stdout` from `/dev`. Other directories under
    `/dev`, such as `/dev/shm`, are written as any other.
- A file that the rename cannot replace because it is a mount point, as a
    file bind-mounted into a container is (a Docker `-v file:file` or a
    Kubernetes `subPath`), is written in place instead, provided it is a
    regular file with one link. It is given mode `0600` before its content
    is replaced, so a file whose mode the user cannot change, one of
    another user, fails and keeps its content.

## get ssh-config

### Flags

- `-c, --cachepath <dir>`  Path to the cache directory
- `-n, --node <name>`      Node name for multinode clusters (default: all
    nodes)

### Output

`get ssh-config` prints an SSH config entry to stdout:

```text
# Holodeck instance: <instance-id>
Host holodeck-<instance-id>
    HostName <host>
    User <user>
    IdentityFile <private-key>
    StrictHostKeyChecking no
    UserKnownHostsFile /dev/null
```

For a multinode cluster it prints one `Host holodeck-<instance-id>-<node>`
entry per node, or only the one that `--node` names. The user is `ubuntu`
unless the environment sets another.

```bash
holodeck get ssh-config abc123 >> ~/.ssh/config
```

An eks environment has no node to SSH into: `get ssh-config` fails with
`get ssh-config is not supported for provider eks` before it prints anything.

## Common Errors & Logs

- `instance ID is required`: pass exactly one instance ID.
- `failed to get instance: ...`: the instance is not in the cache directory.
- `instance <instance-id> does not have Kubernetes installed`: the aws or ssh
    environment has `kubernetes.install: false`.
- `failed to download kubeconfig: ...`: the SSH download failed.
- `failed to write kubeconfig: ...`: the EKS kubeconfig could not be written,
    for example because `DescribeCluster` failed.
- `<path> exists and is not a regular file`: `-o` names a directory, a FIFO,
    a device or a socket; see [How the file is written](#how-the-file-is-written).
- `<dir> changed while it was opened`: the output's directory was replaced
    while the kubeconfig was written; run the command again.
- `get ssh-config is not supported for provider eks`: see above.

## Related Commands

- [create](create.md) - Create an environment
- [status](status.md) - Check environment status
- [delete](delete.md) - Delete an environment
