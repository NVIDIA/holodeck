# Command Reference

This document provides detailed information about all available Holodeck
commands.

## Basic Commands

- [create](create.md) - Create a new environment
- [cleanup](cleanup.md) - Clean up AWS VPC resources
- [delete](delete.md) - Delete an existing environment
- [list](list.md) - List all environments
- [status](status.md) - Check the status of an environment
- [dryrun](dryrun.md) - Perform a dry run of environment creation
- [get](get.md) - Write a kubeconfig or print an SSH config entry
- [scp](scp.md) - Copy files to or from an instance

### EKS Environments

For `provider: eks`, the `create`, `dryrun`, `list`, `status`, `describe`,
`get kubeconfig`, `delete` and `cleanup` commands apply. `create --provision`,
`ssh`, `scp`, `update`, `status --live` and `get ssh-config` fail with
`<command> is not supported for provider eks`, before any AWS call or SSH
dial. See the [EKS guide](../guides/eks.md#commands).

### OS Commands

Manage supported operating systems and AMI resolution:

| Command | Description |
|---------|-------------|
| `holodeck os list` | List all supported operating systems |
| `holodeck os describe <os>` | Show details for a specific OS |
| `holodeck os ami <os> --region <region>` | Resolve the AMI ID for a region |

See the [OS Selection Guide](../guides/os-selection.md) for details.

## Command Usage

All commands follow this general pattern:

```bash
holodeck [command] [flags]
```

For detailed help on any command:

```bash
holodeck [command] --help
```

## Global Options

- `--log-level string` - Log level (debug, info, warn, error) (default: "info")
- `--no-color` - Disable color output

## Examples

### Create an Environment

```bash
holodeck create -f environment.yaml
```

### List Environments

```bash
holodeck list
```

### Check Environment Status

```bash
holodeck status <instance-id>
```

### Delete an Environment

```bash
holodeck delete <instance-id>
```

### Dry Run

```bash
holodeck dryrun -f environment.yaml
```

For detailed information about each command, click on the command name above.
