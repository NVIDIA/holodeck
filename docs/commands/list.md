# List Command

The `list` command displays all Holodeck environments and their current status.

## Usage

```bash
holodeck list [flags]
```

## Flags

- `-c, --cachepath <dir>`  Path to the cache directory (optional)
- `-q, --ids-only`         Only display instance IDs (optional)
- `-o, --output <format>`  Output format: `table`, `json` or `yaml` (default:
    `table`)

## Examples

### List All Environments

```bash
holodeck list
```

### List Only Instance IDs

```bash
holodeck list --ids-only
```

### List as JSON

```bash
holodeck list -o json
```

### Specify Cache Directory

```bash
holodeck list --cachepath=/tmp/holodeck-cache
```

## Sample Output

```text
INSTANCE ID   NAME        PROVIDER   TYPE     NODES   STATUS    PROVISIONED   AGE
a1b2c3d4      eks-smoke   eks        single   1       running   false         7s
```

TYPE is `single`, `cluster` or `cluster-ha`; for a cluster, NODES is ready
nodes over total nodes.

## EKS Environments

`list` reads the cache directory only, so it needs no AWS credentials for an
eks environment. It shows `single` and `1` in the TYPE and NODES columns of
every eks environment, whatever its node groups hold; `holodeck describe <id>`
names the cluster and its node groups. STATUS comes from the conditions in the
cache file: `progressing` while `create` runs, `running` once it finished,
`terminated` after a create that failed and rolled back, and
`degraded (v1alpha1.RollbackFailed)` when that rollback failed too. In both
failure cases the cache file stays; `holodeck delete <id>` tears down what is
left and removes it.

## Common Errors & Logs

- `No instances found` — No environments are currently managed by Holodeck.
- `failed to list instances: ...` — There was an error reading the cache or
    instance data.

## Related Commands

- [create](create.md) - Create an environment
- [status](status.md) - Check environment status
- [delete](delete.md) - Delete an environment
