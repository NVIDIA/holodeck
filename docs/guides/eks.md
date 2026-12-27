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

- a type with an NVIDIA GPU gets `AL2023_x86_64_NVIDIA`, or
  `AL2023_ARM_64_NVIDIA` on arm64;
- a type without a GPU gets `AL2023_x86_64_STANDARD` or
  `AL2023_ARM_64_STANDARD`, by architecture.

A type that has GPUs but no NVIDIA GPU is rejected whatever `amiType` says,
an explicit `AL2023_x86_64_STANDARD` included, because no EKS AMI in this
release supports it. The error names the vendor that `DescribeInstanceTypes`
reports:

```text
instance type <type> has <vendor> GPUs; no EKS AMI in this release supports them
```

An explicit `amiType` must match the instance type's architecture:

```text
node group <name>: amiType <amiType> does not match instance type <type> (<arch>)
```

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
and a delete 13 to 17 minutes. In a run on 2026-12-02 with one `t3.medium`
node group, create took 15 minutes and delete 11.

Rejections that need no AWS write (a GPU vendor without an AMI, an `amiType`
that does not match the architecture) happen before the first create call. Any
later failure rolls back: `create` tears down what it created, in the delete
order below, and returns the original error.

### Node Metadata and Root Volume Defaults

Holodeck creates node groups without a launch template, and EKS takes instance
metadata and volume encryption options only through one. So AWS and your
account decide them:

- By default the AL2023 nodes require IMDSv2 with a hop limit of 1. Pods
  outside the host network cannot read the instance metadata or the node
  role's credentials.
- The root volumes are encrypted only when
  [EBS encryption by default](https://docs.aws.amazon.com/ebs/latest/userguide/encryption-by-default.html)
  is on. It is a setting of the account in one region and applies to every new
  volume there. To use it, turn it on before `create`:

```bash
aws ec2 enable-ebs-encryption-by-default --region <region>
```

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

`dryrun` creates nothing and writes no cache file. It runs these checks and
reports every failure, one per line:

- the region has at least two available Availability Zones;
- the AMI rules above;
- two zones offer every requested instance type;
- the VPC quota (`L-F678F1CE`, VPCs per Region) has room for one more VPC;
- the vCPUs of the node groups on NVIDIA instance types fit the
  `L-DB2E81BA` (Running On-Demand G and VT instances) quota for `g` types and
  the `L-417A185B` (Running On-Demand P instances) quota for `p` types.
  Running instances are not subtracted.

The zone check runs only when the region check passed, and the AMI and vCPU
checks only when `DescribeInstanceTypes` described every instance type.

An account's G and VT quota can be 0 in a region. `dryrun` reports that before
anything is created. For one `g4dn.xlarge` (4 vCPUs) node group named `gpu` in
`us-west-2`:

```text
dryrun failed for eks environment <new-id>:
- vCPU quota L-DB2E81BA (Running On-Demand G and VT instances) in us-west-2 is 0; node groups gpu need 4
```

`<new-id>` stands for the instance ID that `create` draws. `create` does not
read the quotas, so without `dryrun` a quota of 0 shows up only when the node
group does not become ACTIVE, after the cluster is up; `create` then rolls
back. Request a quota increase in Service Quotas, or pick a region with room.

A create of an environment with one CPU node group, no device plugin and
`-k ./kubeconfig` prints:

```text
Creating AMI types for EKS cluster a1b2c3d4
Creating network for EKS cluster a1b2c3d4
Created VPC vpc-0123456789abcdef0
Created subnet subnet-0123456789abcdef0 (10.0.0.0/19) in us-west-2a
Created subnet subnet-0fedcba9876543210 (10.0.32.0/19) in us-west-2b
Creating iam roles for EKS cluster a1b2c3d4
Created IAM role a1b2c3d4-eks-cluster
Created IAM role a1b2c3d4-eks-node
Creating cluster for EKS cluster a1b2c3d4
Created EKS cluster a1b2c3d4; waiting for it to be active
Creating node groups for EKS cluster a1b2c3d4
Created EKS node group cpu; waiting for it to be active
Creating kubeconfig for EKS cluster a1b2c3d4
Wrote the kubeconfig of EKS cluster a1b2c3d4 to ./kubeconfig
Created EKS environment a1b2c3d4

Successfully created EKS environment: a1b2c3d4
Kubernetes Access:
   Kubeconfig saved to: /home/user/kubeconfig
   export KUBECONFIG=/home/user/kubeconfig
   Write a kubeconfig: holodeck get kubeconfig a1b2c3d4
   kubectl needs the aws CLI and the AWS credentials used for create
Next Steps:
   - Get environment status: holodeck status a1b2c3d4
   - List instances: holodeck list
   - Delete environment: holodeck delete a1b2c3d4
```

With a node group on an NVIDIA AMI, a `Creating nvidia device plugin` step
runs before the kubeconfig step.

`list`, `status` and `describe` read the cache file only, so they need no AWS
credentials. `list` shows `single` and `1` in its TYPE and NODES columns for
every eks environment, whatever its node groups hold; `describe` names the
cluster and its node groups:

```text
=== Provider ===
Type:     eks
Username:
Key Name:

=== EKS ===
Cluster:             a1b2c3d4
Region:              us-west-2
Endpoint:            https://ABCDEF0123456789ABCDEF0123456789.gr7.us-west-2.eks.amazonaws.com
Kubernetes Version:  1.37
Node Groups:         cpu
```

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
file is written with mode `0600`. `get kubeconfig` calls `DescribeCluster`, so
unlike `list`, `status` and `describe` it needs AWS credentials. It writes
`~/.kube/config-<instance-id>` unless `-o` names another path, and its `--node`
flag does not apply to eks. See [get](../commands/get.md).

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
   and listeners. An ELBv2 target group goes after its load balancer, and
   while AWS reports it in use its delete is retried every 10 seconds, 12
   attempts in all. A failure on one load balancer or target group does not
   stop the others: the teardown tries them all, then fails with the target
   group errors listed after these steps. A request AWS denies ends the step
   at the load balancer it was for;
1. the node groups, then the cluster, each with a wait of up to 30 minutes;
1. EBS volumes tagged `kubernetes.io/cluster/<cluster>=owned` in state
   `available`, which PersistentVolumeClaims leave behind when you installed
   the EBS CSI driver (Holodeck does not install it);
1. the IAM roles, each policy detached first;
1. the VPC: a wait of up to 10 minutes for network interfaces in use to be
   released, the deletion of the `available` ones, then the internet gateway,
   the route table, the subnets, the non-default security groups and the VPC;
1. a leak check, one query per resource type.

Before the first delete, `delete` and the rollback of a failed `create` check
with read-only calls that the cache describes the environment exactly, so
`create` refuses an environment without `metadata.name` before any call. The
VPC, the cluster, the IAM roles and a detached internet gateway must carry
the environment's name in their `Name` tag, and the roles must be under
`/holodeck/`. Each recorded role must also be `<cluster>-eks-cluster` or
`<cluster>-eks-node` of the recorded cluster and carry
`holodeck.nvidia.com/cluster=<cluster>`; when the cache records no cluster,
the roles must both belong to the cluster the recorded cluster role is
named for. The recorded subnets, route table and internet gateway must be
in the recorded VPC. The VPC and the cluster must hold no route table
association, internet gateway, cluster (`eks:ListClusters`,
`eks:DescribeCluster`) or node group the cache does not record, and no
subnet or route table the cache does not record unless it carries the
environment's name in its `Name` tag. `create` tags a subnet or route table
in its create call but records it only once the call returns, so one whose
response was lost is still deleted. Any disagreement deletes nothing and
fails with
`eks environment <name>: deleted nothing: <problems>`, which lists each one.
`create` writes the cluster and node group names to the cache before it
creates them, so a `CreateCluster` or `CreateNodegroup` call that failed on
the client after AWS made the resource, or a `create` killed during that
call, leaves a cache that names it. A cache written by an earlier Holodeck
after such a failure does not name the resource:

- After a failed `CreateCluster` it records the VPC but not the cluster.
  `delete` reports `eks cluster <name> in vpc <vpc> is not recorded`; delete
  that cluster by hand (`aws eks delete-cluster --name <name>`), then run
  `delete` again.
- After a failed `CreateNodegroup` it records the cluster but not the node
  group. `delete` reports `node group <cluster>/<nodegroup> is not
  recorded`; delete that node group by hand (`aws eks delete-nodegroup
  --cluster-name <cluster> --nodegroup-name <nodegroup>`), wait until it is
  gone, then run `delete` again.

Every step treats NotFound as done, so running `delete` again after a partial
failure finishes the teardown. AccessDenied is never treated as NotFound. A
resource that is still there after the teardown fails the leak check with
`leak check failed: <kind> <id> still exists`. When `delete` fails, the cache
file stays, so `list` still shows the environment and the next `delete` finds
it.

The load balancer step fails with one of these errors, one per line, for each
load balancer whose target groups it could not list and each target group it
could not delete:

- `describe target groups of load balancer <arn>: <cause>`: the target group
  list failed, so the load balancer and its listeners stay, and the next
  `delete` finds its target groups through them.
- `delete target group <arn> after 12 attempts: <cause>`: still in use after
  the last attempt.
- `delete target group <arn>: wait to retry: <cause>`: the teardown was
  cancelled during the wait before the next attempt.
- `delete target group <arn>: <cause>`: any other error, such as
  AccessDenied, which is not retried. After AccessDenied the step still tries
  the other target groups of that load balancer, then stops.

After any of the last three, no later run finds the target group unless a
listener still forwards to it, and the leak check does not look for target
groups, so delete the group by hand.

`holodeck cleanup <vpc-id>` on a VPC that holds an EKS cluster tears that
cluster down with the same steps; see
[cleanup](../commands/cleanup.md#eks-clusters).

Holodeck's periodic workflow (`.github/workflows/periodic.yaml`) sweeps its CI
account every 12 hours: `scripts/select-stale-vpcs.sh 6` selects the stale
VPCs and the cleanup action deletes them. The selector skips a VPC that holds
an EKS cluster created less than 6 hours ago (by the cluster's `createdAt`), so
a cluster that is still creating is never swept. A VPC that holds no instance
is picked only when the GitHub Actions run that its tags name is completed or
not found, so a create in progress is also kept between its VPC and its
cluster. On each run that selects a VPC, the cleanup action tears down the EKS
clusters in every VPC it is given, with the steps above, then deletes the
orphaned roles under `/holodeck/` whose cluster no longer exists and that are
at least 6 hours old. That takes a
cleanup action from a release with EKS support: the workflow runs the release
that its `uses:` line pins. After a killed job, the worst case is a control
plane and one GPU node billing for about 18 hours, roughly $10 at g4dn.xlarge.
The EKS control plane alone bills about $0.10 per hour.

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

The policy has 4,159 characters without whitespace: it fits the 6,144-character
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
| `EKSCreate` | `eks:CreateCluster`, `eks:TagResource` | `*` | `aws:RequestTag/Project` is `holodeck` |
| `EKSCreateNodegroup` | `eks:CreateNodegroup` | `*` | `aws:RequestTag/Project` and the cluster's `aws:ResourceTag/Project` are `holodeck` |
| `EKSDelete` | `eks:DeleteCluster`, `eks:DeleteNodegroup` | `*` | `aws:ResourceTag/Project` is `holodeck` |
| `EKSRead` | `eks:DescribeCluster`, `eks:DescribeNodegroup`, `eks:ListNodegroups`, `eks:ListClusters` | `*` | none |
| `SSM` | `ssm:GetParameter` | the public parameters, `arn:aws:ssm:*::parameter/aws/service/*` | none |
| `EC2`, `ELB`, `Quotas` | every other action of the client interfaces | `*` | none |

What the conditions protect, and what they do not:

- The `iam:PolicyARN` and `iam:PassedToService` conditions are the security
  boundary. Without them the CI principal could create a `/holodeck/` role that
  trusts itself, attach `AdministratorAccess` to it and assume it. With them, a
  role it creates can carry only the four EKS managed policies and can be
  passed only to EKS.
- `iam:CreateRole` puts no limit on the new role's trust policy. With these
  credentials, someone could create a `/holodeck/` role that the CI principal
  itself, or another AWS account, can assume. That role still carries only the
  four EKS managed policies, but the cluster and CNI policies include EC2
  network interface, security group and Elastic Load Balancing write actions on
  every resource, so an outside account that assumes it gains those in the CI
  account. A permissions boundary (`iam:CreateRole` conditioned on
  `iam:PermissionsBoundary`) would close this and is a planned follow-up; until
  then, treat leaked CI credentials as able to hand those actions to another
  account.
- `eks:CreateNodegroup` is authorized against the target cluster, so its
  `aws:ResourceTag/Project` condition reads the cluster's tags: a node group can
  be created only in a cluster tagged `Project=holodeck`, as every cluster
  Holodeck creates is. With the request tag alone, the CI principal could add
  nodes running under a `/holodeck/` role it controls to any cluster in the
  account.
- The `EKSDelete` and `EKSCreateNodegroup` resource-tag conditions are accident
  guards, not a security boundary. `eks:TagResource` is granted on every cluster
  with only an `aws:RequestTag/Project` condition, so the CI principal can tag
  any cluster in the account `Project=holodeck`, after which both conditions
  pass. The EC2 deletes (`ec2:DeleteVpc`, `ec2:TerminateInstances` and the
  others) are granted on every resource in the account anyway. Treat the CI
  principal as able to delete any EKS cluster and any VPC in its account and to
  add node groups to any EKS cluster in it, and keep that account for CI only.
- `eks:DescribeCluster`, `eks:DescribeNodegroup` and `iam:GetRole` carry no
  condition on purpose. A tag condition turns a missing resource's NotFound
  into AccessDenied, which breaks idempotent delete, the leak check and the
  orphaned-role sweep.
- `iam:ListRoles` and `eks:ListClusters` have no resource type, so they are
  granted on `*`.
- `ssm:GetParameter` is granted only on the public parameters under
  `/aws/service/`, whose ARNs carry no account ID. Holodeck reads AMI IDs only
  from there. On `*` the CI principal could also read the parameters stored in
  its own account.
- `iam:CreateServiceLinkedRole` is used only the first time EKS runs in the
  account, to create `AWSServiceRoleForAmazonEKS` and
  `AWSServiceRoleForAmazonEKSNodegroup`.

The EKS and IAM read actions are optional for the periodic cleanup: without
them it cleans as before EKS support, and with them it also sweeps EKS
clusters and orphaned roles. The stale-VPC selector
(`scripts/select-stale-vpcs.sh`) runs `aws eks list-clusters` and
`aws eks describe-cluster`; without `eks:ListClusters` it warns and selects
VPCs by their instances alone, without the cluster-age check.
The cleanup action and `holodeck cleanup` call `eks:ListClusters` for every VPC
too; without it they warn and clean each VPC as before EKS support, without
looking for its clusters, and without `iam:ListRoles` the action skips its
orphaned-role sweep with a warning. The label-gated `real-eks` workflow stays
disabled until the repository variable `HOLODECK_REAL_EKS` is `enabled`.
