# EKS Environments

<!-- Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
Licensed under the Apache License, Version 2.0 -->

With `provider: eks`, Holodeck creates an Amazon EKS cluster: a managed control
plane and one or more EKS managed node groups, CPU or GPU. It creates the
network, the IAM roles, the cluster and the node groups, writes a kubeconfig,
and `holodeck delete` removes all of it again, including the load balancers
that the workload's `type: LoadBalancer` Services created.

The nodes are built by AWS from Amazon Linux 2023 images. Holodeck never SSHes
into them and installs no driver, container runtime or Kubernetes on them. By
default, GPU node groups use the AWS NVIDIA AMI, which ships the NVIDIA driver
and the container toolkit.

## Before you start

- AWS credentials that the AWS SDK can load: environment variables, the shared
  credentials file, or an SSO profile named by `AWS_PROFILE`.
- The `aws` CLI on every machine that runs `kubectl` against the cluster,
  because the kubeconfig calls `aws eks get-token` (see
  [Kubeconfig](#kubeconfig)).
- IAM permissions for every call Holodeck makes. The policy described in
  [IAM policy for CI](#iam-policy-for-ci) lists them.

## Environment file

Two examples ship with Holodeck:
[`examples/eks_cpu.yaml`](../../examples/eks_cpu.yaml) (one CPU node group) and
[`examples/eks_gpu.yaml`](../../examples/eks_gpu.yaml) (a CPU and a GPU node
group):

```yaml
apiVersion: holodeck.nvidia.com/v1alpha1
kind: Environment
metadata:
  name: eks-gpu
spec:
  provider: eks
  eks:
    region: us-east-1
    kubernetesVersion: "1.37"
    endpointAccessCidrs: []
    nodeGroups:
      - name: cpu
        instanceType: t3.medium
        count: 2
      - name: gpu
        instanceType: g4dn.xlarge
        count: 1
        amiType: AL2023_x86_64_NVIDIA
        diskSizeGB: 100
        labels:
          nvidia.com/gpu.present: "true"
```

The fields under `spec.eks`:

| Field | Required | Default | Notes |
|-------|----------|---------|-------|
| `region` | Yes | | AWS region of the cluster. `AWS_REGION` is ignored. |
| `kubernetesVersion` | No | EKS default | For example `"1.37"`. The version EKS resolves is recorded in `status.eks` of the cache file. |
| `endpointAccessCidrs` | No | none | Extra CIDRs allowed to reach the public API endpoint. Your public IP (`/32`) is always allowed. |
| `devicePlugin.install` | No | `true` | `false` never installs the NVIDIA device plugin. See [GPU node groups](#gpu-node-groups-and-the-device-plugin). |
| `nodeGroups` | Yes | | At least one entry. |
| `nodeGroups[].name` | Yes | | Unique within the environment. |
| `nodeGroups[].instanceType` | Yes | | EC2 instance type of the nodes. |
| `nodeGroups[].count` | Yes | | At least 1. The node group's minimum, maximum and desired size are all `count`. |
| `nodeGroups[].amiType` | No | from the instance type | One of `AL2023_x86_64_STANDARD`, `AL2023_ARM_64_STANDARD`, `AL2023_x86_64_NVIDIA`, `AL2023_ARM_64_NVIDIA`. |
| `nodeGroups[].diskSizeGB` | No | EKS default | Root volume size in GiB. |
| `nodeGroups[].labels` | No | none | Kubernetes node labels. Keys and values are 1-63 characters. |

When `amiType` is unset, Holodeck reads the instance type's GPU and
architecture from EC2 (`DescribeInstanceTypes`) instead of guessing from its
name:

- a type with NVIDIA GPUs gets `AL2023_x86_64_NVIDIA`, or `AL2023_ARM_64_NVIDIA`
  on arm64;
- any other type gets `AL2023_x86_64_STANDARD` or `AL2023_ARM_64_STANDARD`, by
  architecture;
- a type with GPUs from another vendor, such as `g4ad.xlarge` (AMD), is
  rejected, because no EKS AMI in this release supports it.

An explicit `amiType` must match the instance type's architecture.
`AL2023_x86_64_STANDARD` on an NVIDIA type is allowed: it gives a GPU node
with no driver, for GPU Operator to install one.

### Fields that do not apply to EKS

Holodeck rejects every field that the eks provider would otherwise ignore,
before it creates anything: `spec.instance`, `spec.cluster`,
`spec.loadBalancer`, `spec.customTemplates`, `spec.kernel`, `spec.auth`, and
`install: true` under `nvidiaDriver`, `containerRuntime`,
`nvidiaContainerToolkit` or `kubernetes`.
The error names the field:

```text
invalid environment in env.yaml: spec.kubernetes.install is not supported for provider eks
```

A `spec.eks` block under any other provider is rejected with
`spec.eks is only supported for provider eks`.

## What create builds

`holodeck create` runs these steps in order and records every ID in the cache
file as soon as AWS returns it:

1. A VPC (`10.0.0.0/16`, DNS support and DNS hostnames on) with two public
   subnets (`10.0.0.0/19` and `10.0.32.0/19`) in two Availability Zones that
   offer every requested instance type, an internet gateway and one route
   table. There is no NAT gateway.
1. Two IAM roles under the IAM path `/holodeck/`: `<cluster>-eks-cluster`,
   which trusts `eks.amazonaws.com` and has `AmazonEKSClusterPolicy`, and
   `<cluster>-eks-node`, which trusts `ec2.amazonaws.com` and has
   `AmazonEKSWorkerNodePolicy`, `AmazonEKS_CNI_Policy` and
   `AmazonEC2ContainerRegistryReadOnly`.
1. The cluster, and a wait for it to become ACTIVE.
1. The node groups, in parallel, and a wait for them to become ACTIVE.
1. The NVIDIA device plugin, when a node group uses an NVIDIA AMI (see
   [below](#gpu-node-groups-and-the-device-plugin)).
1. The kubeconfig, when `-k, --kubeconfig` names a path.

The cluster name is the instance ID on the CLI, and
`ci<attempt>-<sha8>-<uid8>` in the GitHub Action. IAM role names are limited to
64 characters, so the cluster name can be at most 52.

The API server has a public and a private endpoint. The public endpoint accepts
only your public IP (`/32`) and the CIDRs in `endpointAccessCidrs`; it is never
open to `0.0.0.0/0` unless you list that CIDR yourself. The nodes reach the API
through the private endpoint inside the VPC. The cluster uses the
`API_AND_CONFIG_MAP` authentication mode, and the identity that ran `create`
gets cluster admin through its bootstrap access entry. Holodeck grants no other
identity access.

Each wait allows 30 minutes. In the design spike a create took 13 to 14 minutes
and a delete 13 to 17 minutes.

Rejections that need no AWS write (a GPU vendor without an AMI, an `amiType`
that does not match the architecture) happen before the first create call. Any
later failure rolls back: `create` tears down what it created, in the delete
order below, and returns the original error.

## Commands

```bash
holodeck dryrun -f examples/eks_gpu.yaml
holodeck create -f examples/eks_gpu.yaml -k ./kubeconfig
holodeck list
holodeck status <instance-id>
holodeck describe <instance-id>
holodeck get kubeconfig <instance-id> -o ./kubeconfig
holodeck delete <instance-id>
```

`dryrun` creates nothing and writes no cache file. It runs every check and
reports every failure, one per line:

- the region has at least two available Availability Zones;
- the AMI rules above;
- two zones offer every requested instance type;
- the VPC quota (`L-F678F1CE`, VPCs per Region) has room for one more VPC;
- the vCPUs of the node groups on NVIDIA instance types fit the
  `L-DB2E81BA` (Running On-Demand G and VT instances) and `L-417A185B`
  (Running On-Demand P instances) quotas. Running instances are not
  subtracted.

`list`, `status` and `describe` read the cache file only, so they need no AWS
credentials.

These commands do not apply to EKS and fail before any AWS call or SSH dial:

| Command | Error |
|---------|-------|
| `create --provision` | `create --provision is not supported for provider eks` |
| `ssh` | `ssh is not supported for provider eks` |
| `scp` | `scp is not supported for provider eks` |
| `update` | `update is not supported for provider eks` |
| `status --live` | `status --live is not supported for provider eks` |
| `get ssh-config` | `get ssh-config is not supported for provider eks` |

## Kubeconfig

`holodeck create -k <path>` and `holodeck get kubeconfig <instance-id>` write
the kubeconfig for `provider: eks`; neither connects to a node. Holodeck reads
the endpoint and the CA from `DescribeCluster`, and the cluster name and region
from `status.eks` in the cache file, so `AWS_REGION` never changes them. The
file is written with mode `0600`.

The user entry is an exec plugin:

```yaml
users:
  - name: <cluster>
    user:
      exec:
        apiVersion: client.authentication.k8s.io/v1beta1
        command: aws
        args:
          - eks
          - get-token
          - --output
          - json
          - --cluster-name
          - <cluster>
          - --region
          - <region>
```

When `AWS_PROFILE` is set while the kubeconfig is written, the exec entry also
sets `AWS_PROFILE` to that profile. Whoever runs `kubectl` therefore needs:

- the `aws` CLI on `PATH`;
- credentials for an identity that can reach the cluster. The identity that ran
  `create` is cluster admin; any other identity needs an EKS access entry, which
  Holodeck does not create.

## GPU node groups and the device plugin

> **Testing your own device plugin, GPU Operator or DRA driver in CI? Set
> `spec.eks.devicePlugin.install: false`.** Otherwise Holodeck installs the
> upstream NVIDIA device plugin v0.19.3 first, and the job tests that plugin
> instead of the build under test.

The EKS-optimized AL2023 NVIDIA AMIs do not include the NVIDIA Kubernetes
device plugin. So when at least one node group uses an NVIDIA AMI, and
`devicePlugin.install` is not `false`, Holodeck installs the static DaemonSet
`nvidia-device-plugin-daemonset` in `kube-system`: upstream
`deployments/static/nvidia-device-plugin.yml` at tag v0.19.3, with the image
pinned by digest. Holodeck labels every node group with an NVIDIA AMI
`holodeck.nvidia.com/nvidia-device-plugin=true`, and the DaemonSet's
`nodeSelector` selects that label, so the plugin runs only on those nodes.
`create` waits up to 10 minutes for the DaemonSet to be ready.

To bring your own device plugin, GPU Operator or DRA driver:

```yaml
spec:
  provider: eks
  eks:
    region: us-east-1
    devicePlugin:
      install: false
    nodeGroups:
      - name: gpu
        instanceType: g4dn.xlarge
        count: 1
```

With `amiType: AL2023_x86_64_STANDARD` on an NVIDIA instance type the node has
neither a driver nor the device plugin, and GPU Operator can install both.

## Delete and cleanup

`holodeck delete <instance-id>` tears the environment down by the names that
`create` recorded in the cache file (`status.eks`), never by the environment
name:

1. the load balancers in the VPC, Classic and ELBv2 (NLB or ALB), that the
   workload's `type: LoadBalancer` Services created, with their target groups
   and listeners;
1. the node groups, then the cluster, each with a wait of up to 30 minutes;
1. EBS volumes tagged `kubernetes.io/cluster/<cluster>=owned` in state
   `available`, which PersistentVolumeClaims leave behind when you installed
   the EBS CSI driver (Holodeck does not install it);
1. the IAM roles, each policy detached first;
1. the VPC: a wait of up to 10 minutes for network interfaces in use to be
   released, the deletion of the `available` ones, then the internet gateway,
   the route table, the subnets, the non-default security groups and the VPC;
1. a leak check, one query per resource type.

Every step treats NotFound as done, so running `delete` again after a partial
failure finishes the teardown. AccessDenied is never treated as NotFound.

Holodeck's periodic workflow (`.github/workflows/periodic.yaml`) sweeps its CI
account every 12 hours. For a VPC that holds an EKS cluster, the cluster's
`createdAt` decides the VPC's age, so a create in progress is never swept; a
cluster older than 6 hours is torn down with the steps above. Orphaned roles
under `/holodeck/` whose cluster no longer exists are deleted too. After a
killed job, the worst case is a control plane and one GPU node billing for about
18 hours, roughly $10 at g4dn.xlarge. The EKS control plane alone bills about
$0.10 per hour.

## IAM policy for CI

[`docs/iam/holodeck-eks-ci-policy.json`](../iam/holodeck-eks-ci-policy.json) is
the least-privilege policy for a CI principal that runs Holodeck: the aws and
eks providers, `delete`, and the periodic cleanup. It grants every action of
the AWS client interfaces Holodeck calls through (`internal/aws`), and
`TestIAMPolicyCoversClients` in `pkg/provider/eks/docs_test.go` fails when one
is missing. The periodic job uses the same secrets, so it needs the same
policy.

To apply it, replace `ACCOUNT_ID` with the CI account's 12-digit ID, create a
customer managed policy from the result and attach it to the CI principal:

```bash
sed 's/ACCOUNT_ID/<account-id>/g' docs/iam/holodeck-eks-ci-policy.json \
  > /tmp/holodeck-eks-ci-policy.json
aws iam create-policy --policy-name holodeck-eks-ci \
  --policy-document file:///tmp/holodeck-eks-ci-policy.json
aws iam attach-user-policy --user-name <ci-user> \
  --policy-arn arn:aws:iam::<account-id>:policy/holodeck-eks-ci
```

The policy has 3,948 characters without whitespace: it fits the 6,144-character
limit of a managed policy, but not the 2,048-character limit of an inline user
policy.

| Statement | Actions | Resource | Condition |
|-----------|---------|----------|-----------|
| `IAMRoleWrite` | `iam:CreateRole`, `iam:TagRole` | `role/holodeck/*` | `aws:RequestTag/Project` is `holodeck` |
| `IAMRolePolicies` | `iam:AttachRolePolicy`, `iam:DetachRolePolicy` | `role/holodeck/*` | `iam:PolicyARN` is one of the four EKS managed policies |
| `IAMPassRole` | `iam:PassRole` | `role/holodeck/*` | `iam:PassedToService` is `eks.amazonaws.com` |
| `IAMRoleReadDelete` | `iam:GetRole`, `iam:ListAttachedRolePolicies`, `iam:DeleteRole` | `role/holodeck/*` | none |
| `IAMList` | `iam:ListRoles` | `*` | none |
| `IAMServiceLinked` | `iam:CreateServiceLinkedRole` | the EKS and EKS node group service-linked roles | `iam:AWSServiceName` is `eks.amazonaws.com` or `eks-nodegroup.amazonaws.com` |
| `EKSCreate` | `eks:CreateCluster`, `eks:CreateNodegroup`, `eks:TagResource` | `*` | `aws:RequestTag/Project` is `holodeck` |
| `EKSDelete` | `eks:DeleteCluster`, `eks:DeleteNodegroup` | `*` | `aws:ResourceTag/Project` is `holodeck` |
| `EKSRead` | `eks:DescribeCluster`, `eks:DescribeNodegroup`, `eks:ListNodegroups`, `eks:ListClusters` | `*` | none |
| `EC2`, `ELB`, `SSM`, `Quotas` | every other action of the client interfaces | `*` | none |

What the conditions protect, and what they do not:

- The `iam:PolicyARN` and `iam:PassedToService` conditions are the security
  boundary. Without them the CI principal could create a `/holodeck/` role that
  trusts itself, attach `AdministratorAccess` to it and assume it. With them, a
  role it creates can carry only the four EKS managed policies and can be
  passed only to EKS.
- The `EKSDelete` condition is an accident guard, not a security boundary.
  `eks:TagResource` is granted on every cluster with only an
  `aws:RequestTag/Project` condition, so the CI principal can tag any cluster in
  the account `Project=holodeck`, after which the delete condition passes. The
  EC2 deletes (`ec2:DeleteVpc`, `ec2:TerminateInstances` and the others) are
  granted on every resource in the account anyway. Treat the CI principal as
  able to delete any EKS cluster and any VPC in its account, and keep that
  account for CI only.
- `eks:DescribeCluster`, `eks:DescribeNodegroup` and `iam:GetRole` carry no
  condition on purpose. A tag condition turns a missing resource's NotFound
  into AccessDenied, which breaks idempotent delete, the leak check and the
  orphaned-role sweep.
- `iam:ListRoles` and `eks:ListClusters` have no resource type, so they are
  granted on `*`.
- `iam:CreateServiceLinkedRole` is used only the first time EKS runs in the
  account, to create `AWSServiceRoleForAmazonEKS` and
  `AWSServiceRoleForAmazonEKSNodegroup`.

For Holodeck's own CI, apply this policy before the EKS-aware stale-VPC
selector merges: without `eks:ListClusters` and `eks:DescribeCluster` the
selector fails closed and stops every periodic sweep. The label-gated
`real-eks` workflow stays disabled until the repository variable
`HOLODECK_REAL_EKS` is `enabled`.
