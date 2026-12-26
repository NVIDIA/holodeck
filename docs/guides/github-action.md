# GitHub Action Usage Guide

<!-- Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
Licensed under the Apache License, Version 2.0 -->

This guide covers how to use Holodeck as a GitHub Action to provision
GPU-ready cloud environments for CI workflows.

## Overview

The `NVIDIA/holodeck` GitHub Action builds and runs Holodeck inside a Docker
container. It reads a Holodeck configuration file from your repository and
provisions a full GPU test environment — including cloud infrastructure,
NVIDIA drivers, container runtime, and optionally Kubernetes — then tears it
down automatically when the workflow job finishes.

The action has two operating modes, controlled by the `action` input:

- **`create`** (default): provision an environment from a Holodeck config
  file, run any subsequent workflow steps against it, and clean up
  automatically via the post-entrypoint when the job completes.
- **`cleanup`**: perform a standalone VPC cleanup for one or more VPC IDs.
  Useful for periodic maintenance workflows that remove stale resources.

## Inputs Reference

| Input | Required | Default | Description |
|-------|----------|---------|-------------|
| `action` | No | `create` | Action to perform: `create` or `cleanup`. |
| `holodeck_config` | Yes (create) | — | Path to the Holodeck `Environment` config file, relative to the repository root. |
| `aws_access_key_id` | No | — | AWS Access Key ID. Can be omitted if the runner already has AWS credentials configured. |
| `aws_secret_access_key` | No | — | AWS Secret Access Key. Can be omitted if the runner already has AWS credentials configured. |
| `aws_session_token` | No | — | AWS Session Token for temporary credentials, such as those of an assumed IAM role. Requires `aws_access_key_id` and `aws_secret_access_key`. See [Authenticate with an IAM role](#authenticate-with-an-iam-role). |
| `aws_ssh_key` | No | — | PEM-encoded SSH private key used to connect to provisioned EC2 instances. |
| `vsphere_ssh_key` | No | — | SSH private key for vSphere-backed environments. |
| `vsphere_username` | No | — | vSphere/vCenter username. |
| `vsphere_password` | No | — | vSphere/vCenter password. |
| `vpc_ids` | No | — | Space-separated VPC IDs to clean up. Required when `action` is `cleanup`. |
| `aws_region` | No | — | AWS region for VPC cleanup operations. |
| `force_cleanup` | No | `false` | When `true`, skip the GitHub run check. Ownership, account and region are still verified. |
| `github_token` | No | `${{ github.token }}` | Token the cleanup mode reads each VPC's GitHub Actions run with. It needs `actions: read` on the repository that ran it. |
| `aws_account_id` | No | | AWS account ID the credentials must belong to in cleanup mode. When they belong to another account, every VPC is kept. |

## Basic Usage: Provision, Test, Auto-Cleanup

The most common pattern provisions a GPU environment, runs your test suite
against it, and relies on the post-entrypoint to tear everything down when
the job finishes.

```yaml
name: GPU Integration Tests

on:
  push:
    branches: [main]
  pull_request:

jobs:
  gpu-test:
    runs-on: ubuntu-latest
    steps:
      - name: Checkout code
        uses: actions/checkout@v4

      - name: Set up Holodeck environment
        uses: NVIDIA/holodeck@main
        with:
          aws_access_key_id: ${{ secrets.AWS_ACCESS_KEY_ID }}
          aws_secret_access_key: ${{ secrets.AWS_SECRET_ACCESS_KEY }}
          aws_ssh_key: ${{ secrets.AWS_SSH_KEY }}
          holodeck_config: "tests/data/holodeck.yml"

      - name: Run GPU tests
        run: |
          # The kubeconfig is available at $GITHUB_WORKSPACE/kubeconfig
          # The provisioned host is accessible via the SSH key
          make test
```

## Authenticate with an IAM role

Instead of long-lived access keys, the action can use the temporary
credentials of an IAM role, for example one assumed through GitHub's OIDC
provider with
[`aws-actions/configure-aws-credentials`](https://github.com/aws-actions/configure-aws-credentials).
Temporary credentials are three values: an access key ID, a secret access key
and a session token. Holodeck needs all three.

```yaml
jobs:
  gpu-test:
    runs-on: ubuntu-latest
    permissions:
      id-token: write # lets the job request the OIDC token
      contents: read
    steps:
      - name: Checkout code
        uses: actions/checkout@v4

      - name: Assume the CI role
        id: creds
        uses: aws-actions/configure-aws-credentials@v6
        with:
          role-to-assume: arn:aws:iam::123456789012:role/holodeck-ci
          aws-region: us-east-1
          # Long enough for the whole job, including the post-entrypoint
          # cleanup. The role's maximum session duration must allow it.
          role-duration-seconds: 10800
          output-credentials: true

      - name: Set up Holodeck environment
        uses: NVIDIA/holodeck@main
        with:
          aws_access_key_id: ${{ steps.creds.outputs.aws-access-key-id }}
          aws_secret_access_key: ${{ steps.creds.outputs.aws-secret-access-key }}
          aws_session_token: ${{ steps.creds.outputs.aws-session-token }}
          aws_ssh_key: ${{ secrets.AWS_SSH_KEY }}
          holodeck_config: "tests/data/holodeck.yml"
```

`configure-aws-credentials` also exports `AWS_ACCESS_KEY_ID`,
`AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN` to the job's environment,
which GitHub passes into the action's container, so you can instead omit the
three credential inputs. Passing them explicitly, as above, keeps the
credentials the action uses visible in the workflow.

Notes:

- When `aws_access_key_id` is set, the action uses `aws_session_token`
  as the token, or no token at all when that input is empty. A
  session token already in the environment is never paired with keys from
  the inputs, since it would not match them.
- `aws_session_token` without `aws_access_key_id` is an error.
- The post-entrypoint deletes the environment with the same credentials,
  when the job ends. If they have expired by then, the cleanup fails and the
  resources stay until the periodic cleanup removes them. Set
  `role-duration-seconds` (default one hour) to cover the whole job, and
  raise the role's maximum session duration if needed. Role chaining caps a
  session at one hour.

### Holodeck Configuration File

The `holodeck_config` input points to an `Environment` manifest in your
repository. For example, `tests/data/holodeck.yml`:

```yaml
apiVersion: holodeck.nvidia.com/v1alpha1
kind: Environment
metadata:
  name: gpu-ci
  description: "GPU integration test environment"
spec:
  provider: aws
  auth:
    keyName: my-key-pair
    privateKey: /home/runner/.cache/key
  instance:
    type: g4dn.xlarge
    region: us-east-1
    image:
      architecture: amd64
  containerRuntime:
    install: true
    name: docker
  nvidiaContainerToolkit:
    install: true
  nvidiaDriver:
    install: true
  kubernetes:
    install: true
    installer: kubeadm
```

The path in `holodeck_config` is relative to the repository root
(`$GITHUB_WORKSPACE`). The action prepends the workspace path automatically.

## EKS Environments

Set `provider: eks` in the `holodeck_config` file to create an Amazon EKS
cluster with managed node groups instead of EC2 instances. The
[EKS guide](eks.md) describes the `spec.eks` fields, what Holodeck creates, and
the IAM policy the CI principal needs.

```yaml
jobs:
  eks-test:
    runs-on: ubuntu-latest
    timeout-minutes: 90
    env:
      # For the kubectl steps, which run on the runner host.
      AWS_ACCESS_KEY_ID: ${{ secrets.AWS_ACCESS_KEY_ID }}
      AWS_SECRET_ACCESS_KEY: ${{ secrets.AWS_SECRET_ACCESS_KEY }}
    steps:
      - name: Checkout code
        uses: actions/checkout@v4

      - name: Set up Holodeck EKS environment
        uses: NVIDIA/holodeck@main
        with:
          aws_access_key_id: ${{ secrets.AWS_ACCESS_KEY_ID }}
          aws_secret_access_key: ${{ secrets.AWS_SECRET_ACCESS_KEY }}
          holodeck_config: "tests/data/eks.yml"

      - name: Run tests
        run: kubectl --kubeconfig "$GITHUB_WORKSPACE/kubeconfig" get nodes
```

For `provider: eks`:

- `aws_ssh_key` is not needed. Holodeck does not SSH into EKS nodes.
- The action writes the kubeconfig to `$GITHUB_WORKSPACE/kubeconfig` whatever
  `kubernetes.install` says. The cluster name is `ci<attempt>-<sha8>-<uid8>`.
  The file has mode `0600` and belongs to the owner of the workspace, the
  user the later steps run as, so they can read it although the action's
  container runs as root.
- The kubeconfig authenticates with `aws eks get-token`. Steps that run
  `kubectl` run on the runner host, not in the action's container, so the
  runner host needs the `aws` CLI and AWS credentials in the step's
  environment. The `aws_access_key_id`, `aws_secret_access_key` and
  `aws_session_token` inputs reach only the action's container: pass the same
  credentials to the later steps, as job-level `env` (above) or with
  `aws-actions/configure-aws-credentials`, which exports them to every later
  step.
  The identity that created the cluster is its admin; any other identity needs
  an EKS access entry, which Holodeck does not create. The action image does
  not include the `aws` CLI, and Holodeck does not need it there.
- Allow about 35 minutes of job time per create-and-delete cycle in the
  typical case, plus the time your tests take, and set `timeout-minutes` to
  match. Holodeck's waits are bounded: 30 minutes each for the cluster and the
  node groups to become ACTIVE and to be deleted, 10 minutes for the device
  plugin and 10 for network interfaces to be released. A cycle in which every
  wait runs to its bound takes about 2.5 hours.
- The post-entrypoint deletes the environment by the names recorded at create
  time, including the load balancers (Classic or NLB) that the workload's
  `type: LoadBalancer` Services created. A delete took 11 minutes in a run
  with one CPU node and 13 to 17 minutes in the design spike, so a cancelled
  job may not finish its cleanup.
- Holodeck's periodic workflow sweeps its CI account every 12 hours and tears
  down EKS clusters older than 6 hours in stale VPCs, plus orphaned
  `/holodeck/` roles, once the release its `uses:` line pins has EKS support
  (see the [EKS guide](eks.md#delete-and-cleanup)). The worst-case leak window
  after a killed job is about 18 hours, roughly $10 at g4dn.xlarge. If your
  jobs use another AWS account, schedule the cleanup mode below there.
- CI that tests its own device plugin, GPU Operator or DRA driver must set
  `spec.eks.devicePlugin.install: false`, or the job tests Holodeck's upstream
  v0.19.3 device plugin instead of the build under test.

## Cleanup Mode: Periodic VPC Maintenance

Use `action: cleanup` in a scheduled workflow to remove stale VPCs that were
left behind by interrupted CI runs.

```yaml
name: Cleanup Stale VPCs

on:
  schedule:
    - cron: '0 3 * * *'   # daily at 03:00 UTC
  workflow_dispatch:
    inputs:
      force:
        description: 'Force cleanup without checking job status'
        required: false
        default: 'false'

jobs:
  cleanup:
    runs-on: ubuntu-latest
    permissions:
      actions: read # github_token reads the run of each VPC
      contents: read
    steps:
      - name: Checkout code
        uses: actions/checkout@v4

      - name: Clean up stale VPCs
        uses: NVIDIA/holodeck@main
        with:
          action: cleanup
          aws_access_key_id: ${{ secrets.AWS_ACCESS_KEY_ID }}
          aws_secret_access_key: ${{ secrets.AWS_SECRET_ACCESS_KEY }}
          aws_region: us-east-1
          vpc_ids: ${{ vars.STALE_VPC_IDS }}   # space-separated list
          force_cleanup: ${{ github.event.inputs.force || 'false' }}
```

Before it deletes anything in a VPC, the cleanup verifies that the VPC and
every resource in it belong to Holodeck, to the account of the credentials
(and to `aws_account_id` when set) and to `aws_region`, and keeps the VPC
otherwise. When `force_cleanup` is `false` (the default), it also reads, with
`github_token`, the GitHub Actions run that the VPC's tags name, and deletes
only when that run and every job of its tagged and latest attempts completed.
The default `github_token` needs `permissions: actions: read` on the job, as
in the example above. Without it the API answers 403 or 404, the error names
the missing permission, every VPC is kept and the step fails. A spent API
rate limit and a deleted run keep the VPC too. The error names a rate limit
when GitHub marks it as one, by status, header or error message, and names
both causes of a 404. A missing tag and any answer it cannot verify keep the
VPC as well. On GitHub Enterprise Server the cleanup asks the instance's API,
which `GITHUB_API_URL` names. Set `force_cleanup` to `true` to skip the run
check. See
[cleanup](../commands/cleanup.md#ownership) for each check.

For a VPC that holds an EKS cluster, the cleanup tears each cluster down first
(load balancers, node groups, the cluster, its owned volumes and its
`/holodeck/` roles), then the VPC, and runs the leak check; an error there
leaves the rest of that VPC in place. It does not check the cluster's age, so
pass only VPCs you mean to delete: Holodeck's periodic workflow selects them
with `scripts/select-stale-vpcs.sh`, which skips a VPC whose cluster is younger
than the hours it is given, and a VPC with no instance whose GitHub Actions run
is not completed.

After the VPCs, and also when one failed, the action deletes the IAM roles
under `/holodeck/`, tagged for the cleanup's region, whose EKS cluster no
longer exists and that are at least 6 hours old. `vpc_ids` may be empty; the
action then only sweeps those roles.

Cleanup mode needs the EC2 and ELB permissions it needed before EKS support,
and also `ec2:DeleteNetworkInterface` for the network interfaces in state
`available` and `elasticloadbalancing:DescribeTags`. When a delete is denied,
the cleanup of that VPC stops with the error; a later run resumes it. The EKS
and IAM read actions below are optional: without them it warns
and cleans as before; with them it also tears down the EKS clusters in each
VPC and sweeps the orphaned roles.

- `eks:ListClusters`, for every VPC, even when no VPC holds a cluster. When
  it is denied, the cleanup of that VPC warns and takes the steps it took
  before EKS support.
- `eks:DescribeCluster`, `eks:ListNodegroups` and `eks:DescribeNodegroup`,
  for each cluster that `eks:ListClusters` returns. When one of them is
  denied, the cleanup of that VPC fails with nothing in it deleted.
  `iam:GetRole` is needed for the leak check of a torn-down cluster's roles.
- `iam:ListRoles` and `iam:GetRole`, and `eks:DescribeCluster` for the
  cluster each role names, for the role sweep. When `iam:ListRoles` is
  denied, the sweep is skipped with a warning and the run does not fail; a
  role whose `iam:GetRole` or `eks:DescribeCluster` is denied is kept with a
  warning.

The [IAM policy for CI](eks.md#iam-policy-for-ci)
(`docs/iam/holodeck-eks-ci-policy.json`) grants these and the deletes they
lead to; [cleanup](../commands/cleanup.md#permissions) lists every action.
The stale-VPC selector (`scripts/select-stale-vpcs.sh`) runs
`aws eks list-clusters` and `aws eks describe-cluster` too. When
`eks:ListClusters` is denied, it warns and selects VPCs by their instances
alone, as before EKS support; any other failure of either call exits 3 and
selects no VPC. For a VPC with no instance it also reads the GitHub Actions run
that the VPC's tags name, with `gh` and the token in `GH_TOKEN`, which needs
`permissions: actions: read`. It selects the VPC when the run is completed or
not found. When it cannot read the run for another reason, it keeps the VPC
with a warning.

## Tips

### Store credentials as repository secrets

Never hard-code AWS credentials or SSH keys in your workflow files. Store
them as [encrypted secrets](https://docs.github.com/en/actions/security-guides/using-secrets-in-github-actions)
and reference them with `${{ secrets.NAME }}`.

Required secrets for AWS environments:

| Secret | Description |
|--------|-------------|
| `AWS_ACCESS_KEY_ID` | IAM access key with EC2 permissions. |
| `AWS_SECRET_ACCESS_KEY` | Corresponding IAM secret key. |
| `AWS_SSH_KEY` | PEM-encoded private key matching the `keyName` in your config. |

With an IAM role assumed through OIDC, as in
[Authenticate with an IAM role](#authenticate-with-an-iam-role), you need no
AWS key secrets, only `AWS_SSH_KEY`.

### Self-hosted runners with pre-configured credentials

The `aws_access_key_id`, `aws_secret_access_key`, `aws_session_token`, and
`aws_ssh_key` inputs are optional. If your self-hosted runner already has AWS
credentials configured (for example through an IAM instance role or
environment variables), you can omit those inputs entirely.

The action runs in a container, so on an EC2 runner that relies on its
instance role the container must reach the instance metadata service: with
IMDSv2, set the instance's metadata hop limit to 2 or more
(`aws ec2 modify-instance-metadata-options --http-put-response-hop-limit 2`).
With the default of 1, the token response never reaches the container and the
SDK finds no credentials.

A `credential_process` in an AWS profile also runs inside the container. The
image has `sh`, `bash`, the Debian base utilities and CA certificates. It has
no `aws`, `curl`, `git`, `openssl`, `python3`, `ssh` or `wget`, so a helper
that needs another tool must bring it, for example as a static binary in the
workspace.

### Kubeconfig output location

When `kubernetes.install` is `true` in your config, or the provider is `eks`,
the action writes the kubeconfig to `$GITHUB_WORKSPACE/kubeconfig`, mode
`0600`, owned by the owner of the workspace. It writes the file under a new
name and renames it into place, so a file or symbolic link already at that
path is replaced, not written through. The workspace itself must be a
directory: the action reads and writes nothing through a symbolic link at
the workspace path. When the workspace is a link, the main phase fails with
`workspace /github/workspace is a symbolic link` before it reads the config
or sends any request. When a step replaces it with a link during the create,
the main phase fails the same way and deletes the environment; after the
main phase, the post phase deletes the environment and leaves the
kubeconfig where it is. Subsequent steps can reference it directly:

```yaml
- name: Run kubectl
  run: kubectl --kubeconfig=$GITHUB_WORKSPACE/kubeconfig get nodes
```

### Post-entrypoint auto-cleanup

The `action.yml` runs `holodeck` as the `entrypoint` (the main phase) and
`holodeck-post` as the `post-entrypoint` (the post phase). When the job
finishes, whether it passes, fails, or is cancelled, GitHub Actions runs the
post phase, which destroys what the main phase of the same job created. You
do not need a separate cleanup step in most workflows. In `cleanup` mode the
post phase does nothing; the VPC cleanup runs once, in the main phase.

The main phase records the environment it creates in a checkpoint in the
runner's `HOME` (`.holodeck-action/<handle>/`, owner-only), outside the
workspace, before its first cloud write. The checkpoint records the
repository, run ID, attempt, job, the handle of this invocation, the
provider, the generated name, the AWS account and the region. The main
phase passes the handle to the post phase through `GITHUB_STATE`. The post
phase deletes only the resources the checkpoint records, and only when the
run, account and region still match; otherwise it fails without a delete
call.

When the main phase fails after it created resources, it deletes them. If
that delete fails, the checkpoint stays active and the post phase of the
same step retries it. A failed delete in the post phase is not retried:
GitHub runs the post phase once, and a re-run of the job is a new attempt
that cannot open the old checkpoint, so it creates and deletes a new
environment and leaves the old one. Remove the old one with the
[cleanup mode](#cleanup-mode-periodic-vpc-maintenance) (`action: cleanup`
with its VPC ID in `vpc_ids`) or with
[`holodeck cleanup <vpc-id>`](../commands/cleanup.md). The VPC ID is in
`$GITHUB_WORKSPACE/.cache/holodeck.yaml`, which the main phase writes for
later steps of the job.

The action reads no state back from the workspace:

- A `status` in the `holodeck_config` file is ignored.
- `holodeck_config` must name a regular file inside the workspace: an
  absolute path, `..`, or a symbolic link that leads out of the workspace is
  refused.
- `holodeck_ssh_key` in the workspace must be a regular file, not a
  symbolic link. The SSH key is staged in the checkpoint, not in
  `$GITHUB_WORKSPACE/.cache`, for provisioning only: the main phase removes
  it when it ends, whether it passes or fails, and the post phase removes
  it if it is still there. The checkpoint's record stays until the delete
  succeeds.
- `$GITHUB_WORKSPACE/.cache/holodeck.yaml` is a copy of the record for later
  steps. Changing or deleting it does not change what the post phase deletes.

This protects against workflow steps that can write the workspace. Anyone
who can change the runner's `HOME` or `GITHUB_STATE`, or who holds the
cloud role the action uses, is outside this protection.

### Pinning to a specific version

Use a tagged release instead of `@main` for reproducible builds:

```yaml
uses: NVIDIA/holodeck@v0.3.0
```
