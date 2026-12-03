# Holodeck Example Configurations

This directory provides example environment configuration files for Holodeck.
Use these as starting points for your own environments.

## Available Examples

### 1. Basic AWS Environment (Kubeadm)

**File:** [`examples/aws_kubeadm.yaml`](../../examples/aws_kubeadm.yaml)

A minimal AWS environment using the kubeadm installer for Kubernetes.

```bash
holodeck create -f examples/aws_kubeadm.yaml
```

### 2. Basic AWS Environment (Kind)

**File:** [`examples/aws_kind.yaml`](../../examples/aws_kind.yaml)

A minimal AWS environment using the kind installer for Kubernetes.

```bash
holodeck create -f examples/aws_kind.yaml
```

### 3. Generic v1alpha1 Environment

**File:**
[`examples/v1alpha1_environment.yaml`](../../examples/v1alpha1_environment.yaml)

A generic example showing the full v1alpha1 environment spec, including
provider, instance, and Kubernetes options.

```bash
holodeck create -f examples/v1alpha1_environment.yaml
```

### 4. Custom Kubeadm Config

**File:** [`examples/kubeadm-config.yaml`](../../examples/kubeadm-config.yaml)

A sample kubeadm configuration file for advanced Kubernetes cluster setup.
Use with the `kubeadm` installer.

### 5. Kind Cluster Config

**File:** [`examples/kind.yaml`](../../examples/kind.yaml)

A sample kind cluster configuration for use with the kind installer.

---

## Multinode Cluster Examples

### 6. Simple Cluster (1 CP + 2 Workers)

**File:**
[`examples/aws_cluster_simple.yaml`](../../examples/aws_cluster_simple.yaml)

A basic multinode Kubernetes cluster with 1 control plane and 2 GPU worker
nodes.

```bash
holodeck create -f examples/aws_cluster_simple.yaml --provision
```

### 7. HA Cluster (3 CP + Workers)

**File:** [`examples/aws_cluster_ha.yaml`](../../examples/aws_cluster_ha.yaml)

A high-availability cluster with 3 control plane nodes for production workloads.

```bash
holodeck create -f examples/aws_cluster_ha.yaml --provision
```

### 8. Minimal Cluster (No GPU)

**File:**
[`examples/aws_cluster_minimal.yaml`](../../examples/aws_cluster_minimal.yaml)

A minimal cluster configuration for testing without GPU instances.

```bash
holodeck create -f examples/aws_cluster_minimal.yaml --provision
```

See the [Multinode Clusters Guide](../guides/multinode-clusters.md) for detailed
configuration options.

---

## Source Configuration Examples

### 9. OS Auto-Detection

**File:** [`examples/aws_simple_os.yaml`](../../examples/aws_simple_os.yaml)

Use the `os` field for automatic AMI resolution instead of specifying
AMI IDs directly.

```bash
holodeck create -f examples/aws_simple_os.yaml
```

### 10. All Components Pinned

**File:** [`examples/all_pinned.yaml`](../../examples/all_pinned.yaml)

Pin every component (driver, runtime, toolkit, Kubernetes) to exact
versions for reproducible environments.

### 11. NVIDIA Driver from Git

**File:** [`examples/driver_git_source.yaml`](../../examples/driver_git_source.yaml)

Build the NVIDIA driver from source using open-gpu-kernel-modules.
Useful for testing unreleased fixes or custom patches.

### 12. NVIDIA Driver from Runfile

**File:** [`examples/driver_runfile.yaml`](../../examples/driver_runfile.yaml)

Install the NVIDIA driver using the official `.run` installer.

### 13-15. CTK Source Examples

**Files:**

- [`ctk_package_pinned.yaml`](../../examples/ctk_package_pinned.yaml)
  — CTK pinned to a specific version
- [`ctk_git_source.yaml`](../../examples/ctk_git_source.yaml)
  — CTK built from git
- [`ctk_latest_source.yaml`](../../examples/ctk_latest_source.yaml)
  — CTK tracking latest branch

See the [CTK Installation Sources Guide](../guides/ctk-sources.md) for
detailed configuration options.

### 16-17. Container Runtime Source Examples

**Files:**

- [`runtime_containerd_git.yaml`](../../examples/runtime_containerd_git.yaml)
  — Containerd built from git
- [`runtime_containerd_latest.yaml`](../../examples/runtime_containerd_latest.yaml)
  — Containerd tracking latest

See the [Container Runtime Sources Guide](../guides/runtime-sources.md)
for all runtime options.

### 18. Custom Templates

**File:**
[`examples/custom_templates.yaml`](../../examples/custom_templates.yaml)

Run user-provided scripts at specific provisioning phases. This example
shows inline scripts at pre-install, post-kubernetes, and post-install
phases.

```bash
holodeck create -f examples/custom_templates.yaml
```

See the [Custom Templates Guide](../guides/custom-templates.md) for all
source types (inline, file, URL) and configuration options.

### 19. ARM64 GPU Environment

**File:** [`examples/aws_arm64.yaml`](../../examples/aws_arm64.yaml)

An ARM64 GPU environment using g5g instances. Architecture is
automatically inferred from the instance type — no need to set
`architecture: arm64` explicitly.

```bash
holodeck create -f examples/aws_arm64.yaml
```

---

## End-to-End Integration Examples

### 20. AICR Integration Demo

**Folder:** [`examples/aicr-demo/`](../../examples/aicr-demo/)

Companion example for the
[AICR Integration guide](../guides/aicr-integration.md). Contains a
Holodeck Environment for `g6e.xlarge` (1× NVIDIA L40S) sized for the
guide's snapshot + recipe walkthrough.

```bash
holodeck create -f examples/aicr-demo/environment.yaml --provision
```

---

## EKS Examples

These use `provider: eks`: Holodeck creates an Amazon EKS cluster with managed
node groups, and `-k` writes its kubeconfig. Do not pass `--provision`; it is
rejected for eks. See the [EKS guide](../guides/eks.md) for every field.

### 21. EKS CPU Cluster

**File:** [`examples/eks_cpu.yaml`](../../examples/eks_cpu.yaml)

An EKS cluster in `us-west-2` with one node group of two `t3.medium` nodes.

```bash
holodeck dryrun -f examples/eks_cpu.yaml
holodeck create -f examples/eks_cpu.yaml -k ./kubeconfig
```

### 22. EKS GPU Cluster

**File:** [`examples/eks_gpu.yaml`](../../examples/eks_gpu.yaml)

An EKS cluster in `us-east-1` with a CPU node group of two `t3.medium` nodes
and a GPU node group of one `g4dn.xlarge` node on the `AL2023_x86_64_NVIDIA`
AMI with a 100 GiB disk. Holodeck installs the NVIDIA device plugin on the GPU
node; set `spec.eks.devicePlugin.install: false` to test your own device
plugin, GPU Operator or DRA driver instead. Run `dryrun` first: it checks the
account's G and VT vCPU quota in the region.

```bash
holodeck dryrun -f examples/eks_gpu.yaml
holodeck create -f examples/eks_gpu.yaml -k ./kubeconfig
```

---

## Updated AWS Examples

The example configurations now show that `ingressIpRanges` is optional:

**File:** [`examples/aws_kubeadm.yaml`](../../examples/aws_kubeadm.yaml)

```yaml
spec:
  provider: aws
  instance:
    type: g4dn.xlarge
    region: us-west-2
    # ingressIpRanges is now optional - your IP is detected automatically
    image:
      architecture: amd64
```

**File:** [`examples/aws_kind.yaml`](../../examples/aws_kind.yaml)

```yaml
spec:
  provider: aws
  instance:
    type: g4dn.xlarge
    region: eu-north-1
    # ingressIpRanges is now optional - your IP is detected automatically
    image:
      architecture: amd64
```

### Benefits of Automated IP Detection

- **Simplified Configuration**: No need to manually find and specify your
  public IP
- **Dynamic IP Support**: Works with changing IP addresses (DHCP, mobile
  networks)
- **Reduced Errors**: Eliminates "CIDR block malformed" errors
- **Better Security**: Ensures only your current public IP has access

## How to Use These Examples

1. Copy the desired YAML file to your working directory (optional).
1. Edit the file as needed (e.g., update region, instance type, image ID).
1. Create the environment:

   ```bash
   holodeck create -f <your-config>.yaml
   ```

1. Use `holodeck list`, `holodeck status <instance-id>`,
   and `holodeck delete <instance-id>` to manage your environment.

---

For more details on configuration options, see the
[Command Reference](../commands/README.md) and
[Quick Start Guide](../quick-start.md).
