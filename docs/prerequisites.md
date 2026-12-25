# Prerequisites

This document outlines the requirements and setup needed to use Holodeck
effectively.

## System Requirements

- Linux or macOS operating system (Windows is not supported)
- Go 1.20 or later
- Make
- Git

## Provider-Specific Requirements

### AWS Provider

To use the AWS provider, you need:

1. AWS CLI installed and configured
1. Valid AWS credentials in one of these locations:
  - `~/.aws/credentials`
  - Environment variables:
        - `AWS_ACCESS_KEY_ID`
        - `AWS_SECRET_ACCESS_KEY`
        - `AWS_SESSION_TOKEN` (if using temporary credentials)
  - An AWS SSO (IAM Identity Center) profile selected with `AWS_PROFILE`,
    see [AWS SSO](#aws-sso-iam-identity-center)
  - An IAM role: a profile with `role_arn` and `source_profile` or
    `credential_source`, web identity (`AWS_ROLE_ARN` and
    `AWS_WEB_IDENTITY_TOKEN_FILE`), or the instance or container role of the
    machine running Holodeck. Temporary credentials from `aws sts
    assume-role` work as the three environment variables above, session
    token included.

1. Appropriate IAM permissions for:
  - EC2 instance management
  - VPC configuration
  - Security group management
  - IAM role management
  - Pre-flight checks run by `holodeck create` and `holodeck dryrun`:
    `ec2:DescribeInstanceTypes`
  - Recommended: `ec2:DescribeInstanceTypeOfferings` and
    `ec2:DescribeAvailabilityZones`, used to find an Availability Zone that
    offers the requested instance types. Without them Holodeck logs a
    warning and lets AWS choose the zone, and rejects a pinned
    `availabilityZone`
  - Only when the account's default EBS key is a customer managed KMS key:
    use of that key, see
    [Instance Metadata and Root Volume](commands/create.md#instance-metadata-and-root-volume)

#### AWS SSO (IAM Identity Center)

Holodeck resolves credentials like the AWS SDK default chain, with one
change that matches the aws CLI: when the active profile in the config file
is a complete SSO profile (`sso_account_id` and `sso_role_name`, plus
`sso_session` or `sso_start_url` and `sso_region`), the shared credentials
file does not override those fields, and it also holds static keys for the
profile, Holodeck uses SSO, so stale keys cannot shadow your SSO login.
Only the credentials change; other settings in either file still apply. It
prints one warning on stderr when that happens; remove the keys to silence
it. Static keys in the
environment, an explicit `AWS_SHARED_CREDENTIALS_FILE`, and a profile that
assumes a role (`role_arn`) keep the SDK behavior.

A profile created with `aws configure sso` works. Log in, select the
profile, then run Holodeck:

```bash
aws sso login --profile my-sso-profile
export AWS_PROFILE=my-sso-profile
holodeck create -f environment.yaml
```

Holodeck does not record the profile. Run `holodeck delete`, `status` and
`update` with the same `AWS_PROFILE` you used for `create`. The SSM
transport (`aws ssm start-session`) uses the same `AWS_PROFILE`.

When the SSO session has expired or was never started, the command fails
at its first AWS call and prints the `aws sso login --profile <name>`
command to run before you retry.

### EKS Provider

To use the EKS provider (`provider: eks`), you need:

1. AWS credentials, found the same way as for the AWS provider (SSO
   included).
1. IAM permissions for every EKS, IAM, EC2, Elastic Load Balancing and Service
   Quotas call Holodeck makes. The policy
   [`docs/iam/holodeck-eks-ci-policy.json`](iam/holodeck-eks-ci-policy.json)
   lists them; the [EKS guide](guides/eks.md#iam-policy-for-ci) explains its
   conditions and how to apply it.
1. The `aws` CLI and `kubectl` on every machine that uses the kubeconfig. The
   kubeconfig authenticates with `aws eks get-token`, so `kubectl` runs the
   `aws` CLI with credentials for the identity that created the cluster (any
   other identity needs an EKS access entry, which Holodeck does not create).
   Holodeck itself does not run the `aws` CLI for eks.
1. For GPU node groups, room in the region's vCPU quota for the instance
   family: `L-DB2E81BA` (Running On-Demand G and VT instances) for `g` types,
   `L-417A185B` (Running On-Demand P instances) for `p` types. It can be 0 in
   an account; `holodeck dryrun` reports it before anything is created.

When `AWS_PROFILE` is set while `create -k` or `get kubeconfig` writes the
kubeconfig, the kubeconfig passes it to `aws eks get-token`. `list`, `status`
and `describe` read the cache only and need no credentials; `create`, `dryrun`,
`get kubeconfig` and `delete` do.

`holodeck cleanup` and the GitHub Action's cleanup mode list the region's EKS
clusters (`eks:ListClusters`) and describe each one (`eks:DescribeCluster`)
for every VPC they clean up, with or without an EKS cluster in it. These EKS
permissions are optional for cleanup: without `eks:ListClusters` it warns and
cleans the VPC as before EKS support.

### SSH Provider

To use the SSH provider, you need:

1. SSH key pair
1. Access to a reachable host
1. Proper network connectivity to the target host
1. Sufficient permissions on the target host

## Environment Configuration

### AWS Configuration Example

```yaml
apiVersion: holodeck.nvidia.com/v1alpha1
kind: Environment
metadata:
  name: aws-env
spec:
  provider: aws
  instance:
    type: g4dn.xlarge
    region: us-west-2
```

### SSH Configuration Example

```yaml
apiVersion: holodeck.nvidia.com/v1alpha1
kind: Environment
metadata:
  name: ssh-env
spec:
  provider: ssh
  auth:
    keyName: user
    privateKey: "/path/to/private/key"
  instance:
    hostUrl: "host.example.com"
```

## Network Requirements

- **Outbound Internet Access**: Required for package downloads and IP detection
- **IP Detection Services**: Access to public IP detection services
  (ipify.org, ifconfig.me, icanhazip.com, ident.me)
- **Security Group Rules**: Automatically configured for your detected public IP
- **EKS API Endpoint**: Reachable from your detected public IP (`/32`) and the
  CIDRs in `spec.eks.endpointAccessCidrs` only
- **VPC Configuration**: Automatically configured if using AWS provider

## GPU & Driver Requirements

- Compatible NVIDIA GPU (for GPU workloads)
- Supported NVIDIA driver version
  (see [Create Command documentation](../commands/create.md#supported-nvidia-driver-versions)
  for the list)
- CUDA toolkit (optional, only if your workloads require it)

### Kernel Compatibility

When installing NVIDIA drivers, Holodeck requires kernel headers that match your
running kernel version.

**Important Notes:**

- The NVIDIA driver needs to compile kernel modules, which requires exact kernel
  headers
- If exact kernel headers are not available, Holodeck will attempt to find
  compatible headers
- Using non-exact kernel headers may cause driver compilation issues

**Kernel Version Support:**

- Ubuntu 22.04: Kernels 5.15.x through 6.8.x (check repository availability)
- Ubuntu 24.04: Kernels 6.8.x and newer
- Rocky Linux 9: Kernels 5.14.x (check `kernel-devel` package availability)
- Amazon Linux 2023: Kernels 6.1.x (check `kernel-devel` package availability)
- Custom kernels: Ensure corresponding headers are available in your package
  repositories

**Troubleshooting Kernel Header Issues:**

For Debian/Ubuntu:

1. Check available kernel headers:

   ```bash
   apt-cache search linux-headers | grep $(uname -r)
   ```

1. Install specific kernel headers manually:

   ```bash
   sudo apt-get install linux-headers-$(uname -r)
   ```

For RPM distributions (Rocky Linux, Amazon Linux):

1. Check available kernel headers:

   ```bash
   dnf list available kernel-devel | grep $(uname -r)
   ```

1. Install specific kernel headers manually:

   ```bash
   sudo dnf install -y kernel-devel-$(uname -r)
   ```

General:

1. If using a custom kernel, ensure matching headers are available in your
   distribution's package repositories

For more information, see the [Quick Start Guide](quick-start.md)
or the [Command Reference](commands/).
