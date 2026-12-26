# Delete Command

The `delete` command removes a Holodeck environment and cleans up associated
resources.

## Usage

```bash
holodeck delete [flags] <instance-id> [<instance-id>...]
```

## Flags

- `-c, --cachepath <dir>`  Path to the cache directory (default:
    `~/.cache/holodeck`)

## Examples

### Basic Deletion

```bash
holodeck delete 123e4567-e89b-12d3-a456-426614174000
```

### Specify Cache Directory

```bash
holodeck delete 123e4567-e89b-12d3-a456-426614174000 --cachepath=/tmp/holodeck-cache
```

## What Gets Deleted

- Cloud instances (if using AWS provider)
- The EKS cluster, its node groups, load balancers and IAM roles (if using the
  EKS provider; see [below](#eks-environments))
- Associated network resources
- Security groups
- IAM roles (if created)
- Local environment state

## Sample Output

```text
Successfully deleted instance 123e4567-e89b-12d3-a456-426614174000 (my-env)
```

## AWS Environments

For `provider: aws`, `create` records in the cache file, before it makes any
resource, the region it acts in and the account ID of its credentials
(`sts:GetCallerIdentity`). `delete` acts in the recorded region, whatever
`AWS_REGION` says, and deletes nothing when the credentials belong to another
account:

```text
error verifying the region and account of the cache file: the cache file records account 111122223333 in region us-west-2, the credentials belong to account 444455556666; no resources were deleted
```

A failed `create` keeps both in the cache file, with every resource its
rollback could not remove, so `delete` removes them, then the cache file. For
a cluster these include the instances, the load balancer and its target group;
the cache file does not record a listener, and `delete` finds it through its
load balancer.

A cache file from an earlier Holodeck records neither, so `delete` acts in
`AWS_REGION`, else in the region of the spec. When it finds one of the
resources the cache file records, it first records that region and the
account of the credentials, so a retry after a failed delete acts there too.
When none of them exists there, `delete` keeps the cache file and fails:

```text
none of the resources the cache file records exist in region us-east-1 of account 111122223333, and the cache file does not record the region and account the environment was created in: if it was created in another region or account, rerun with AWS_REGION set to its region and credentials of its account; if its resources were already deleted, remove the cache file /home/user/.cache/holodeck/123e4567-e89b-12d3-a456-426614174000.yaml
```

## EKS Environments

For `provider: eks`, `delete` tears the environment down by the names and IDs
that `create` recorded in `status.eks` of the cache file, in the region the
cache records (`AWS_REGION` does not change it):

1. the load balancers in the VPC (ELBv2 and Classic) that `type: LoadBalancer`
   Services created;
1. the node groups, then the cluster, each with a wait of up to 30 minutes;
1. EBS volumes tagged `kubernetes.io/cluster/<cluster>=owned` in state
   `available`;
1. the two IAM roles, each policy detached first;
1. the VPC, after a wait of up to 10 minutes for its network interfaces to be
   released;
1. a leak check, one query per resource type.

Before the first delete, `delete` checks with read-only calls that the cache
describes the environment exactly: the VPC, the cluster, the IAM roles and a
detached internet gateway carry the environment's name in their `Name` tag,
the roles are under `/holodeck/`, the recorded subnets, route table and
internet gateway are in the recorded VPC, and the VPC and the cluster hold no
subnet, route table, route table association, internet gateway, cluster or
node group the cache does not record. Any disagreement deletes nothing and
fails with `eks environment <name>: deleted nothing: <problems>`. `create`
writes the cluster and node group names to the cache before it creates them,
so a `create` that failed or was killed after AWS made one leaves a cache
that names it.

It needs AWS credentials that may delete these resources; Holodeck does not
record the profile, so with SSO run it with the `AWS_PROFILE` you used for
`create`. A delete of an environment with one CPU node group, which took 11
minutes, printed:

```text
Tearing down EKS cluster a1b2c3d4
Deleting EKS node group cpu
Deleting EKS cluster a1b2c3d4
Deleting IAM role a1b2c3d4-eks-cluster
Deleting IAM role a1b2c3d4-eks-node
Tearing down VPC vpc-0123456789abcdef0
Detaching internet gateway igw-0123456789abcdef0 from VPC vpc-0123456789abcdef0
Deleting internet gateway igw-0123456789abcdef0
Deleting route table rtb-0123456789abcdef0
Deleted 2 subnets
Deleted 0 security groups
Successfully deleted VPC: vpc-0123456789abcdef0
Deleted EKS environment a1b2c3d4
Successfully deleted instance a1b2c3d4 (eks-smoke)
```

Every step treats NotFound as done. When a step fails, or the leak check finds
a resource (`leak check failed: <kind> <id> still exists`), `delete` keeps the
cache file and fails with
`failed to delete instance <id>: failed to delete EKS resources: ...`; run
`holodeck delete <id>` again to finish the teardown. See the
[EKS guide](../guides/eks.md#delete-and-cleanup).

## Common Errors & Logs

- `at least one instance ID is required` — You must provide an instance ID to delete.
- `failed to get instance <id>: ...` — The specified instance ID does not exist
    or cannot be found.
- `failed to delete instance <id>: ...` — There was an error during deletion.
- `Successfully deleted instance <id> (<name>)` — Success log after deletion.

## Related Commands

- [create](create.md) - Create an environment
- [status](status.md) - Check environment status
- [list](list.md) - List all environments
