# Dry Run Command

The `dryrun` command validates an environment configuration and simulates the
creation process without making any actual changes.

## Usage

```bash
holodeck dryrun -f <environment.yaml>
```

## Flags

- `-f, --envFile <file>`   Path to the environment YAML file (required)

## Examples

### Basic Dry Run

```bash
holodeck dryrun -f environment.yaml
```

## What Gets Validated

The dry run command checks:

- Configuration file syntax
- Provider credentials
- Resource availability
- Network configuration
- Component compatibility
- Dependencies resolution
- **Custom templates**: Validates template names, phases, source
    configuration, URL schemes (HTTPS required), checksum formats,
    environment variable names, and file path safety.
- **SSH provider**: connects to `hostUrl` as `create` does, through
    `sshConfig.bastion` when one is set, and checks the host key of each hop
    under `sshConfig.knownHostsPolicy`. A rejected host key fails the check at
    the first attempt.

## Sample Output

```text
Dryrun environment my-environment 🔍
✔       Checking if instance type g4dn.xlarge is supported in region us-west-2
✔       Checking if image ami-0fe8bec493a81c7da is supported in region us-west-2
✔       Resolving dependencies 📦
Dryrun succeeded 🎉
```

## EKS Environments

For `provider: eks`, `dryrun` first checks the `spec.eks` block and rejects
the fields that do not apply to EKS, with no AWS call:

```text
invalid environment in env.yaml: spec.kubernetes.install is not supported for provider eks
```

Then it runs read-only checks in `spec.eks.region`, which need AWS
credentials. It creates nothing and writes no cache file:

- the region has at least two available Availability Zones;
- every instance type exists in the region, and the node group's AMI type
  resolves: a type with GPUs but no NVIDIA GPU, or an `amiType` for the wrong
  architecture, fails;
- two zones offer every instance type;
- the VPC quota `L-F678F1CE` (VPCs per Region) has room for one more VPC;
- the node groups on NVIDIA instance types fit the vCPU quotas `L-DB2E81BA`
  (Running On-Demand G and VT instances) for `g` types and `L-417A185B`
  (Running On-Demand P instances) for `p` types. Running instances are not
  subtracted.

A passing eks run prints none of the check lines of the sample above; between
its `Dryrun environment` and `Dryrun succeeded` lines it prints:

```text
Dry run passed for EKS environment <new-id> in us-west-2
```

`dryrun` reports every failure, one per line. An account's G and VT quota can
be 0 in a region, and `dryrun` reports that before anything is created. For
one `g4dn.xlarge` (4 vCPUs) node group named `gpu`:

```text
dryrun failed for eks environment <new-id>:
- vCPU quota L-DB2E81BA (Running On-Demand G and VT instances) in us-west-2 is 0; node groups gpu need 4
```

`<new-id>` stands for the instance ID that `create` draws and names the
cluster after. `create` does not read the quotas, so run `dryrun` before
creating GPU node groups in a new account or region. See the
[EKS guide](../guides/eks.md#commands).

## Common Errors & Logs

- `failed to read config file <file>: ...` — The environment YAML file is
    missing or invalid.
- `unknown provider ...` — The provider specified in the config is not
    supported.
- `invalid environment in <file>: ...`: a rule that needs no cloud call
    failed, such as a field that does not apply to `provider: eks`.
- `dryrun failed for eks environment <new-id>:`: one or more EKS checks
    failed; each failure follows on its own line, after a dash.
- `failed to connect to <host>` — SSH connection failed (for SSH provider).
- `Dryrun succeeded 🎉` — All validations passed.

## Related Commands

- [create](create.md) - Create an environment
- [status](status.md) - Check environment status
- [list](list.md) - List all environments
