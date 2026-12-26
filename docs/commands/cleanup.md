# Cleanup Command

The `cleanup` command deletes AWS VPC resources that holodeck created, after it
verifies their ownership and, unless forced, that the GitHub Actions run that
created them finished.

## Usage

```bash
holodeck cleanup [options] VPC_ID [VPC_ID...]
```

## Description

The cleanup command performs comprehensive deletion of AWS VPC resources including:

- EKS clusters in the VPC, with their node groups, load balancers, volumes and
  IAM roles (see [EKS Clusters](#eks-clusters))
- EC2 instances
- Network interfaces in state `available`
- Security groups (with ENI detachment)
- Subnets
- Route tables
- Internet gateways
- The VPC itself

Before it deletes anything in a VPC, it verifies the VPC and every resource in
it (see [Ownership](#ownership)) and, without `--force`, the GitHub Actions run
that created them (see [GitHub Run Check](#github-run-check)). A VPC that fails
either check is kept, with nothing in it deleted.

## Options

- `--region, -r`: AWS region (overrides AWS_REGION environment variable)
- `--force, -f`: Force cleanup without checking GitHub job status. Ownership,
  account and region are still verified.
- `--account`: AWS account ID the credentials must belong to. The cleanup
  refuses every VPC when they belong to another account.
- `--timeout, -t`: Timeout per VPC cleanup operation (default: 75m)

## Environment Variables

- `AWS_REGION`: Default AWS region if not specified via flag
- `AWS_DEFAULT_REGION`: Fallback region if AWS_REGION is not set
- `GITHUB_TOKEN`: GitHub token for the run check, with `actions: read` on the
  repository. Without it, only `--force` deletes.
- `GITHUB_API_URL`: GitHub API the run check asks, `https://api.github.com`
  when unset; GitHub Actions sets it, to the instance's API on GitHub
  Enterprise Server. A URL that is not `https://<host>[/<path>]` is refused
  before any request, so the token goes to that host only.

## Examples

### Clean up a single VPC

```bash
holodeck cleanup vpc-12345678
```

### Clean up multiple VPCs

```bash
holodeck cleanup vpc-12345678 vpc-87654321
```

### Force cleanup without job status check

```bash
holodeck cleanup --force vpc-12345678
```

### Refuse unless the credentials are for one account

```bash
holodeck cleanup --account 123456789012 vpc-12345678
```

### Clean up in a specific region

```bash
holodeck cleanup --region us-west-2 vpc-12345678
```

### Clean up with a longer timeout per VPC

```bash
holodeck cleanup --timeout 90m vpc-12345678
```

## Ownership

Every VPC is checked, `--force` included. The cleanup reads the account of its
credentials (`sts:GetCallerIdentity`), compares it with `--account` when set,
and keeps the VPC unless:

- the VPC is in that account and in the cleanup's region, and carries the
  tags `Project=holodeck` and `Name`, each once;
- each subnet, route table, internet gateway, security group, instance and
  network interface in the VPC is in that account, and a subnet is in an
  availability zone of the region;
- each of those, other than the main route table and the default security
  group, carries the VPC's values of `Project`, `GitHubRepository`,
  `GitHubWorkflow`, `GitHubRunId`, `GitHubRunAttempt` and `GitHubJob`, or
  else the tags EKS or Kubernetes set on what a cluster of the VPC created;
- each load balancer, target group, EKS cluster, node group and IAM role is in
  that account and region, by its ARN, and carries the same tags.

A delete call is made only for a resource that passed. When a delete is
denied, the cleanup of that VPC stops with the error. Run it again once the
permission is fixed: the checks run again, and it deletes what is left.

## GitHub Run Check

Without `--force`, the VPC must carry the tags `GitHubRepository`
(`owner/name`), `GitHubWorkflow`, `GitHubRunId`, `GitHubRunNumber` and
`GitHubRunAttempt`, which holodeck sets when it runs in GitHub Actions. The
cleanup reads that run from the GitHub API at `GITHUB_API_URL` with
`GITHUB_TOKEN` and deletes only when:

- the run's ID, number, repository and workflow file match the tags;
- the run is completed, and so is every job of the tagged attempt and of the
  latest attempt, on every page of their job lists.

Any other answer keeps the VPC: a missing token or tag, an HTTP status other
than 200, a redirect, a response that is not JSON, or a job list that is
incomplete, repeated or for another run. The error says why. A 429 is
reported as a spent rate limit, and so is a 403 with
`X-RateLimit-Remaining: 0`, a `Retry-After` header, or a JSON body of at most
64 KiB whose `message` says `rate limit` or whose `documentation_url` names
secondary rate limits. Any other 403 for the run names the `actions: read`
permission the token lacks, and a 404 names both causes: a deleted run, or
that permission. The commit is not compared: a `pull_request` run reports the
head of the pull request, not the merge commit that `CommitSHA` holds.

A VPC that no longer exists in the account and region has nothing left to
delete, so running the cleanup again after a full one succeeds.

## EKS Clusters

Before anything else in a VPC, `cleanup` lists the EKS clusters in the region
and tears down each one that runs in that VPC, with the steps of
`holodeck delete` for an eks environment
(see the [EKS guide](../guides/eks.md#delete-and-cleanup)):

1. the load balancers in the VPC, ELBv2 and Classic;
1. the cluster's node groups, then the cluster, each with a wait of up to 30
   minutes;
1. EBS volumes tagged `kubernetes.io/cluster/<cluster>=owned` in state
   `available`;
1. the cluster's IAM roles, found from the cluster's `roleArn` and each node
   group's `nodeRole`, and deleted only when their IAM path is `/holodeck/`. A
   node group deleted while the cleanup runs is skipped, so its node role is
   not found and is left to the
   [orphaned-role sweep](#orphaned-eks-roles);
1. the VPC, after a wait of up to 10 minutes for its network interfaces to be
   released;
1. a leak check for each cluster.

When the VPC held a cluster, that teardown deletes the VPC, and the steps in
[Description](#description) do not run. An error in it stops the cleanup of
that VPC with nothing else deleted in it, because deleting subnets under a live
cluster fails later and leaves the cluster billing. A VPC whose cluster is
already gone, after a teardown that stopped before its network interface wait,
takes those steps, which delete the network interfaces the cluster left
`available`.

- For every VPC it is given, also one without a cluster, `cleanup` lists the
  region's clusters (`eks:ListClusters`) and describes each one
  (`eks:DescribeCluster`). When `eks:ListClusters` is denied, it warns and
  takes the steps in [Description](#description), as before EKS support. Any
  other failure of either call fails the cleanup of that VPC. See
  [Permissions](#permissions).
- It does not check a cluster's age: a VPC you name is torn down even while
  its cluster is still being created.
- `--timeout` bounds the whole cleanup of one VPC, waits included. The node
  group and cluster waits allow 30 minutes each and the network interface wait
  10, so the default of 75 minutes lets every wait run to its bound; a delete
  took 11 to 17 minutes in our runs. A cleanup cut short can be run again, but
  once the cluster is gone a new run no longer finds the cluster's roles; the
  GitHub Action's cleanup mode deletes such roles later (see
  [Orphaned EKS Roles](#orphaned-eks-roles)).

For an environment that is still in your cache, prefer `holodeck delete <id>`:
it tears down by the IDs that `create` recorded.

## Orphaned EKS Roles

`holodeck cleanup` deletes IAM roles only as part of a cluster's teardown. The
GitHub Action's cleanup mode also sweeps orphaned roles after its VPCs: it
deletes a role under `/holodeck/` when its `holodeck.nvidia.com/region` tag is
the cleanup's region, the cluster that its `holodeck.nvidia.com/cluster` tag
names no longer exists, and the role is at least 6 hours old. The 6-hour floor
keeps the sweep off the roles of a create that is still in progress. A role
whose tags or cluster cannot be read is kept with a warning. See
[Cleanup Mode](../guides/github-action.md#cleanup-mode-periodic-vpc-maintenance).

## Permissions

The steps in [Description](#description) need the EC2 and ELB permissions
they needed before EKS support, and also `ec2:DeleteNetworkInterface` for the
network interfaces in state `available`, `sts:GetCallerIdentity`, and
`elasticloadbalancing:DescribeTags` for the load balancer and target group
tags. When a delete is denied, the cleanup of that VPC stops with the error.

`ec2:RevokeSecurityGroupIngress` and `ec2:RevokeSecurityGroupEgress` are needed
only when security groups in the VPC name each other in their rules, as the
control-plane and worker groups of a multinode environment do, because AWS does
not delete a group that a rule of another group names. The cleanup revokes only
the references to other groups. Rules for address ranges or prefix lists, such
as the default allow-all egress rule, and references of a group to itself keep
no group from being deleted and are not revoked. When a revoke is denied, the
cleanup warns, naming the group and the permission, and goes on to delete the
groups. References in one direction do not stop it: it deletes the group with
the rule first, then the group that the rule names. Groups that name each other
stay, and the cleanup of that VPC fails at the VPC. To finish it, grant the
permission that the warning names, or have the rules that name the other group
removed, and run the cleanup again.

The EKS and IAM read actions
below are optional: without them the cleanup warns and cleans as before; with
them it also tears down the EKS clusters in each VPC, and the GitHub Action
sweeps orphaned roles.

- `eks:ListClusters`, for every VPC, also one that holds no cluster. When it
  is denied, the cleanup of that VPC warns, naming the VPC and the
  permission, and takes the steps in [Description](#description). That
  cannot delete a cluster it does not see: deleting the subnets of a VPC that
  still holds a live EKS cluster fails with `DependencyViolation`.
- `eks:DescribeCluster`, `eks:ListNodegroups` and `eks:DescribeNodegroup`,
  for each cluster that `eks:ListClusters` returns, to find the clusters in
  the VPC and their node groups and node roles. When one of them is denied,
  the cleanup of that VPC fails with nothing in it deleted: the cluster is
  visible, so its VPC is not deleted blindly.
- `iam:GetRole`, for the leak check of the roles of a cluster it tore down.
  When it is denied, the leak check fails the cleanup of that VPC.
- `iam:ListRoles` and `iam:GetRole`, and `eks:DescribeCluster` for the
  cluster that each role names, for the GitHub Action's
  [orphaned-role sweep](#orphaned-eks-roles). When `iam:ListRoles` is denied,
  the sweep is skipped with a warning and the run does not fail; a role whose
  `iam:GetRole` or `eks:DescribeCluster` is denied is kept with a warning.

Tearing down a cluster and its roles also takes `eks:DeleteNodegroup`,
`eks:DeleteCluster`, `iam:ListAttachedRolePolicies`, `iam:DetachRolePolicy`
and `iam:DeleteRole`. The [CI policy](../guides/eks.md#iam-policy-for-ci)
(`docs/iam/holodeck-eks-ci-policy.json`) grants every action above. The
stale-VPC selector (`scripts/select-stale-vpcs.sh`) runs
`aws eks list-clusters` and `aws eks describe-cluster`. When
`eks:ListClusters` is denied, it warns on stderr and selects VPCs by their
instances alone, as before EKS support; any other failure of either call
exits 3 and selects no VPC. It also skips a VPC with no instance while the
GitHub Actions run that its tags name is not completed. The
[GitHub Action guide](../guides/github-action.md) says what it does when it
cannot read that run.

## Notes

- The command handles dependencies between resources automatically
- Security groups attached to ENIs are detached before deletion
- Non-main route tables are handled appropriately
- VPC deletion includes retry logic (3 attempts with 30-second delays)
- A failed delete is logged and the cleanup goes on, except a denied delete,
  which stops the cleanup of that VPC
