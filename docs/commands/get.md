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
[Remote-access kubeconfig](../../README.md#remote-access-kubeconfig-opt-in)).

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
    StrictHostKeyChecking <accept-new|yes|no>
    UserKnownHostsFile <known-hosts-file>
    ProxyCommand ssh -i <key> -p <port> -l <user> ... -W '[%h]:%p' -- <bastion>
```

The host-key options make OpenSSH check host keys as holodeck does under
`sshConfig.knownHostsPolicy`:

| knownHostsPolicy | StrictHostKeyChecking | UserKnownHostsFile |
|------------------|-----------------------|--------------------|
| unset, `accept-new` | `accept-new` | holodeck's known_hosts |
| `strict` | `yes` | holodeck's known_hosts |
| `off` | `no` | `/dev/null` |

holodeck's known_hosts is `holodeck/known_hosts` in the user cache directory
(`~/.cache` on Linux, `~/Library/Caches` on macOS), the file that holodeck's
own connections read and record. The private key and known_hosts paths are
printed in double quotes when they hold a space, `=` or another special
character, with each `%` doubled, so that ssh reads each back as one file.
`ProxyCommand` appears only when `sshConfig.bastion` is set: it reaches the
host through the bastion with the bastion's user, key and port, and checks the
bastion's host key with the same options. It passes the bastion's key with
`-i` when the path holds no `%` and no `${`, since ssh expands such a path to
itself. Otherwise it passes the key as `IdentityFile`, written like the
known_hosts path, and doubles each `%` in it once more, since ssh expands
`ProxyCommand` before it runs it. An interactive `holodeck ssh` passes the
environment's key to ssh by the same rule and builds the same `ProxyCommand`.
A bastion value with a special character is in single quotes there. A run of
backslashes at the end of such a value, or before a single quote in it, goes
after the quotes with each backslash written as `\\`: OpenSSH 8.7 and later
read `\'` as an escape even inside single quotes when they check the command.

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
- `get ssh-config is not supported for provider eks`: see above.
- `invalid sshConfig: ...`: `get ssh-config` refuses an invalid
    `sshConfig`, such as an unknown `knownHostsPolicy`, before it prints
    anything.
- `cannot pass holodeck's known_hosts path "..." to ssh: it contains ...`:
    the user cache directory holds `"`, `${`, a control character, or a
    backslash before another backslash, a single quote or a space. ssh
    expands `${`, and OpenSSH reads those backslashes as escapes from
    release 8.7 on but not before, so no form names the same file for
    both. Any other backslash is passed unchanged. An interactive
    `holodeck ssh` fails the same way.
- `cannot pass the key path "..." to ssh: ...`: the environment's private
    key holds one of the same characters, or ends in a backslash and would
    be printed in double quotes. `get ssh-config` refuses such a key for its
    `IdentityFile` line. An interactive `holodeck ssh` refuses it only when
    the path holds `%` or `${`, since it passes any other key with `-i`, on
    the bastion hop too.
- `cannot pass the bastion key path "..." to ssh: ...`: the key the bastion
    hop uses holds `${`, or holds `%` and breaks the key path rule above.
    A bastion key with neither `%` nor `${` goes to `-i`, whatever
    backslashes it holds.

## Related Commands

- [create](create.md) - Create an environment
- [status](status.md) - Check environment status
- [delete](delete.md) - Delete an environment
