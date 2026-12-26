# Create Command

The `create` command creates a new Holodeck environment from a configuration
file.

## Usage

```bash
holodeck create [flags]
```

## Flags

- `-f, --envFile <file>`   Path to the environment YAML file (required)
- `-p, --provision`        Provision the environment after creation (optional)
- `-k, --kubeconfig <file>` Path to the kubeconfig file (optional)
- `-c, --cachepath <dir>`  Path to the cache directory (optional)
- `-n, --non-interactive`  Skip all prompts and use the defaults (optional;
    also `HOLODECK_NONINTERACTIVE`)

## Examples

### Basic Creation

```bash
holodeck create -f environment.yaml
```

### Create and Provision

```bash
holodeck create -f environment.yaml --provision
```

### Specify Kubeconfig and Cache Directory

```bash
holodeck create -f environment.yaml --kubeconfig=mykubeconfig --cachepath=/tmp/holodeck-cache
```

`--kubeconfig` writes the file as `get kubeconfig` does: a new file, mode
`0600`, owned by the user that runs `holodeck`. Links in the directory part
of the path are followed, a link at the path is replaced, and a directory,
FIFO or device at the path fails. See
[How the file is written](get.md#how-the-file-is-written).

## Configuration File Format

The environment configuration file should be in YAML format.

### Single Instance

```yaml
apiVersion: holodeck.nvidia.com/v1alpha1
kind: Environment
metadata:
  name: my-environment
  description: "My test environment"
spec:
  provider: aws  # or ssh
  instance:
    type: g4dn.xlarge
    region: us-west-2
  kubernetes:
    install: true
    version: v1.28.5
```

### Multinode Cluster

For multinode Kubernetes clusters, use the `cluster` block instead of
`instance`:

```yaml
apiVersion: holodeck.nvidia.com/v1alpha1
kind: Environment
metadata:
  name: my-cluster
spec:
  provider: aws
  auth:
    keyName: my-key
    privateKey: ~/.ssh/my-key.pem

  cluster:
    region: us-west-2
    controlPlane:
      count: 1
      instanceType: m5.xlarge
    workers:
      count: 2
      instanceType: g4dn.xlarge

  kubernetes:
    install: true
    installer: kubeadm
```

See the [Multinode Clusters Guide](../guides/multinode-clusters.md) for detailed
configuration options and examples.

### EKS Cluster

With `provider: eks`, Holodeck creates an Amazon EKS control plane and managed
node groups from a `spec.eks` block instead of EC2 instances:

```yaml
apiVersion: holodeck.nvidia.com/v1alpha1
kind: Environment
metadata:
  name: eks-cpu
spec:
  provider: eks
  eks:
    region: us-west-2
    nodeGroups:
      - name: cpu
        instanceType: t3.medium
        count: 2
```

For eks, `-k, --kubeconfig` writes the cluster's kubeconfig, which calls
`aws eks get-token`, and `-p, --provision` is rejected with
`create --provision is not supported for provider eks`. The cluster and its
IAM roles are named after the instance ID that `create` prints. Run
[dryrun](dryrun.md#eks-environments) first: `create` does not check the vCPU
quotas. See the [EKS guide](../guides/eks.md) for every field, the commands
that apply, and the device plugin Holodeck installs on NVIDIA node groups.

### Availability Zone

Not every instance type is offered in every Availability Zone of a region.
Holodeck creates the environment's subnets in a zone that offers all of the
requested instance types, and fails before creating any resources if no zone
does. To pin a zone, set `availabilityZone` under `instance` (or `cluster`):

```yaml
  instance:
    type: g5g.xlarge
    region: us-west-2
    availabilityZone: <zone>
```

Zone names differ between AWS accounts, so leave `availabilityZone` unset to let
Holodeck choose, or pick a zone that offers the instance type; if it does not,
the pre-flight error lists the zones that do.

Choosing a zone needs the `ec2:DescribeAvailabilityZones` and
`ec2:DescribeInstanceTypeOfferings` permissions; without them Holodeck lets AWS
choose the zone and rejects a pinned `availabilityZone`.

### Instance Metadata and Root Volume

Holodeck launches every EC2 instance, single-node or cluster, with these
settings, whatever the defaults of the AWS account or the AMI are:

- **IMDSv2 is required**, with a hop limit of 2, so containers and pods on the
  instance can still read the instance metadata. Requests to
  `169.254.169.254` without a session token are refused.
- **The root volume is encrypted** with the account's default EBS key for the
  region. An AMI that you own and that is already encrypted keeps its key.

A custom AMI needs a cloud-init that supports IMDSv2 (19.4 or later). An older
one cannot read your SSH public key from the metadata service.

Pods of a `kind` cluster are one hop further away than the limit allows. If
they need the metadata service, raise the limit on the running instance:

```bash
aws ec2 modify-instance-metadata-options --instance-id <instance-id> \
  --http-put-response-hop-limit 3
```

The AWS managed key `aws/ebs`, the default EBS key unless you changed it, needs
no extra IAM permissions. When the default is a customer managed key, the
identity that runs `create` needs `kms:CreateGrant`, `kms:Decrypt`,
`kms:DescribeKey`, `kms:GenerateDataKeyWithoutPlaintext` and `kms:ReEncrypt*`
on it. Without them the instance terminates right after launch with
`Client.InternalError`, and `create` fails while it waits for the instance to
run.

EKS node groups do not use these settings, see
[EKS node defaults](../guides/eks.md#node-metadata-and-root-volume-defaults).

## Automated IP Detection

Holodeck now automatically detects your public IP address when creating AWS
environments. This eliminates the need to manually specify your IP address in
the configuration file.

### How It Works

- **Automatic Detection**: Your public IP is automatically detected using
  reliable HTTP services
- **Fallback Services**: Multiple IP detection services ensure reliability
  (ipify.org, ifconfig.me, icanhazip.com, ident.me)
- **Proper CIDR Format**: IP addresses are automatically formatted with
  `/32` suffix for AWS compatibility
- **Timeout Protection**: 15-second overall timeout with 5-second
  per-service timeout

### Configuration

The `ingressIpRanges` field in your configuration is now optional for AWS
environments:

```yaml
spec:
  provider: aws
  instance:
    type: g4dn.xlarge
    region: us-west-2
    # ingressIpRanges is now optional - your IP is detected automatically
    # ingressIpRanges:
    #   - "192.168.1.1/32"  # Only needed for additional IP ranges
```

### Manual IP Override

If you need to specify additional IP ranges or override the automatic
detection, you can still use the `ingressIpRanges` field:

```yaml
spec:
  provider: aws
  instance:
    type: g4dn.xlarge
    region: us-west-2
    ingressIpRanges:
      - "10.0.0.0/8"      # Corporate network
      - "172.16.0.0/12"   # Additional network
```

Your detected public IP will be automatically added to the security group rules.

## Sample Output

```text
Created instance 123e4567-e89b-12d3-a456-426614174000
```

## Common Errors & Logs

- `error reading config file: ...` — The environment YAML file is missing or
  invalid.
- `failed to provision: ...` — Provisioning failed due to a configuration or
  provider error.
- `error getting IP address: ...` — IP detection failed (check network
  connectivity to IP detection services).
- `Created instance <instance-id>` — Success log after creation.

## Supported NVIDIA Driver Versions

The following NVIDIA driver versions are supported (prefix match is allowed):

- 575.51.03-0ubuntu1
- 570.86.15-0ubuntu1
- 570.86.10-0ubuntu1
- 565.57.01-0ubuntu1
- 560.35.05-0ubuntu1
- 560.35.03-1
- 560.28.03-1
- 555.42.06-1
- 555.42.02-1
- 550.144.03-0ubuntu1
- 550.127.08-0ubuntu1
- 550.127.05-0ubuntu1
- 550.90.12-0ubuntu1
- 550.90.07-1
- 550.54.15-1
- 550.54.14-1
- 545.23.08-1
- 545.23.06-1
- 535.230.02-0ubuntu1
- 535.216.03-0ubuntu1
- 535.216.01-0ubuntu1
- 535.183.06-1
- 535.183.01-1
- 535.161.08-1
- 535.161.07-1
- 535.154.05-1
- 535.129.03-1
- 535.104.12-1
- 535.104.05-1
- 535.86.10-1
- 535.54.03-1
- 530.30.02-1
- 525.147.05-1
- 525.125.06-1
- 525.105.17-1
- 525.85.12-1
- 525.60.13-1
- 520.61.05-1
- 515.105.01-1
- 515.86.01-1
- 515.65.07-1
- 515.65.01-1
- 515.48.07-1
- 515.43.04-1

## Supported NVIDIA Driver Branches

The following NVIDIA driver branches are supported (prefix match is allowed):

- 575
- 570
- 565
- 560
- 555
- 550

## Related Commands

- [delete](delete.md) - Delete an environment
- [status](status.md) - Check environment status
- [dryrun](dryrun.md) - Test environment creation
