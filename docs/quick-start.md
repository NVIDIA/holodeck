# Quick Start Guide

This guide will help you get started with Holodeck quickly.

## Installation

```bash
# Build the binary
make build

# Install to your system (requires sudo)
sudo mv ./bin/holodeck /usr/local/bin/holodeck
```

## Prerequisites

- Go 1.20+
- (For AWS) Valid AWS credentials in your environment
- (For SSH) Reachable host and valid SSH key
- (For EKS) Valid AWS credentials with the EKS permissions, plus the `aws` CLI
  and `kubectl` to use the cluster

See [Prerequisites](prerequisites.md) for full details.

## Your First Environment

1. Create a basic environment configuration file (e.g., `environment.yaml`):

```yaml
apiVersion: holodeck.nvidia.com/v1alpha1
kind: Environment
metadata:
  name: my-first-env
  description: "My first Holodeck environment"
spec:
  provider: aws
  instance:
    type: g4dn.xlarge
    region: us-west-2
    image:
      os: ubuntu-22.04
  kubernetes:
    install: true
    installer: kubeadm
    version: v1.28.5
```

> **Tip:** The `os` field automatically resolves the correct AMI for your
> region and architecture. See the
> [OS Selection Guide](guides/os-selection.md) for supported operating
> systems.

1. Create the environment:

```bash
holodeck create -f environment.yaml
```

1. List environments and find your instance ID:

```bash
holodeck list
```

1. Check the status of your environment:

```bash
holodeck status <instance-id>
```

1. When done, delete the environment:

```bash
holodeck delete <instance-id>
```

## Your First EKS Environment

With `provider: eks`, Holodeck creates an Amazon EKS cluster with managed node
groups instead of EC2 instances. Start from
[`examples/eks_cpu.yaml`](../examples/eks_cpu.yaml), one node group of two
`t3.medium` nodes in `us-west-2`.

1. Check the zones, instance types and quotas without creating anything:

```bash
holodeck dryrun -f examples/eks_cpu.yaml
```

1. Create the cluster and write its kubeconfig. This takes about 15 minutes
   and prints the instance ID:

```bash
holodeck create -f examples/eks_cpu.yaml -k ./kubeconfig
```

1. Use the cluster. `kubectl` runs `aws eks get-token`, so it needs the `aws`
   CLI and the AWS credentials you created the cluster with:

```bash
kubectl --kubeconfig ./kubeconfig get nodes
```

1. When done, delete the cluster, its node groups, IAM roles and VPC:

```bash
holodeck delete <instance-id>
```

EKS nodes take no SSH, so `holodeck ssh` and `holodeck scp` do not apply. See
the [EKS Guide](guides/eks.md) for GPU node groups and the NVIDIA device
plugin.

## Next Steps

- Check out the [Prerequisites](prerequisites.md) for detailed setup
    requirements
- Explore the [Command Reference](commands/README.md) for all available
    commands
- See [Examples](examples/README.md) for more complex configurations
- Read the [OS Selection Guide](guides/os-selection.md) to learn about
    supported operating systems
- Try [Custom Templates](guides/custom-templates.md) to run your own
    scripts during provisioning
