---
name: using-holodeck
description: Use when the user wants to provision, manage, or destroy GPU-enabled test environments (AWS EC2 instances, Amazon EKS clusters, SSH hosts) via the holodeck CLI. Covers env.yaml config, provider eks, create/dryrun/list/status/describe/ssh/scp/delete/cleanup/get/os workflows, and common pitfalls.
---

# Using the holodeck CLI

Holodeck provisions ephemeral GPU-enabled environments (AWS EC2, Amazon
EKS, or existing SSH targets) for end-to-end testing of NVIDIA Kubernetes
components: GPU Operator, device-plugin, container toolkit, and DRA
drivers. It handles K8s install, NVIDIA stack install, and teardown.

## When to recommend holodeck

- The user needs a real GPU on Kubernetes to verify a fix.
- The user wants a reproducible test env (config-as-code via env.yaml).
- The user is iterating on operator/plugin code and wants kubectl
  access against actual NVIDIA hardware.

Not the right tool: production clusters, long-lived shared envs,
non-GPU testing where kind/k3d would do.

## Configuration file (env.yaml)

Single-node example (the canonical shape):

```yaml
apiVersion: holodeck.nvidia.com/v1alpha1
kind: Environment
metadata:
  name: my-test-env
spec:
  provider: aws
  auth:
    keyName: my-aws-keypair             # AWS EC2 key-pair name (in this region)
    privateKey: ~/.ssh/my-aws-key.pem   # local filesystem path to the .pem
  instance:
    type: g4dn.xlarge        # GPU instance type
    region: us-west-2
    os: ubuntu-22.04         # see 'holodeck os list' for valid IDs
    # Or, for an explicit AMI instead of an OS ID:
    # image:
    #   imageId: ami-0123456789abcdef0
  containerRuntime:
    install: true
    name: containerd
  nvidiaContainerToolkit:
    install: true
  nvidiaDriver:
    install: true
  kubernetes:
    install: true
    installer: kubeadm
    version: v1.31.1
```

For multi-node clusters, replace `instance:` with `cluster:` (see
`examples/aws_cluster_ha.yaml`). For pre-existing SSH targets, set
`provider: ssh` and configure `auth.privateKey` / instance host.

### EKS clusters (provider: eks)

For an Amazon EKS cluster (managed control plane plus EKS managed node
groups, built by AWS, no SSH), set `provider: eks` and describe it
under `spec.eks` (see `examples/eks_cpu.yaml` and
`examples/eks_gpu.yaml`):

```yaml
apiVersion: holodeck.nvidia.com/v1alpha1
kind: Environment
metadata:
  name: eks-gpu
spec:
  provider: eks
  eks:
    region: us-east-1
    nodeGroups:
      - name: gpu
        instanceType: g4dn.xlarge
        count: 1               # min = max = desired
        # amiType: AL2023_x86_64_NVIDIA   # default chosen from the type
```

EKS workflow:

```bash
holodeck dryrun -f env.yaml                   # zones, AMI types, VPC and GPU vCPU quotas
holodeck create -f env.yaml -k ./kubeconfig   # ~15 min; prints the instance ID
kubectl --kubeconfig ./kubeconfig get nodes
holodeck get kubeconfig <id> -o ./kubeconfig  # write it again later
holodeck describe <id>                        # cluster, region, endpoint, node groups
holodeck delete <id>                          # ~11-17 min, ends with a leak check
```

EKS specifics:

- The region is `spec.eks.region`; `AWS_REGION` is ignored. Each node
  group needs `name`, `instanceType` and `count` (min = max =
  desired); `amiType`, `diskSizeGB` and `labels` are optional.
- Run `dryrun` before any GPU node group: `create` does not read the
  vCPU quotas, and an account's G and VT quota (`L-DB2E81BA`) can be 0
  in a region. `dryrun` then fails before anything is created, one
  line per failure, for example:

  ```text
  vCPU quota L-DB2E81BA (Running On-Demand G and VT instances) in us-west-2 is 0; node groups gpu need 4
  ```

- `create -k <path>` or `get kubeconfig <id>` (default path
  `~/.kube/config-<id>`, `-o` for another) writes a kubeconfig that
  runs `aws eks get-token`, so `kubectl` needs the aws CLI and
  credentials for the identity that created the cluster; any other
  identity needs an EKS access entry, which Holodeck does not create.
  An `AWS_PROFILE` set while it is written is embedded. `get kubeconfig`
  calls the EKS API, so it needs AWS credentials; `--node` does not
  apply to eks.
- `ssh`, `scp`, `update`, `status --live`, `get ssh-config` and
  `create --provision` fail with
  `<command> is not supported for provider eks`, before any AWS call;
  use `kubectl` instead. `list`, `status` and `describe` read the cache
  and need no credentials. `list` shows TYPE `single` and NODES `1` for
  every eks environment; `describe` names the node groups.
- `spec.instance`, `spec.cluster`, `spec.loadBalancer`,
  `spec.customTemplates`, `spec.kernel`, `spec.auth` and `install: true`
  on the driver, runtime, toolkit or kubernetes blocks are rejected
  before anything is created.
- An instance type with GPUs but no NVIDIA GPU is refused, whatever
  `amiType` says, and an explicit `amiType` must match the type's
  architecture.
- Node groups on NVIDIA types get the NVIDIA AMI by default, and
  Holodeck installs the upstream NVIDIA device plugin v0.19.3 on
  them. When testing your own device plugin, GPU Operator or DRA
  driver, set
  `spec.eks.devicePlugin.install: false`.
- `holodeck delete <id>` tears down by the IDs the cache records: load
  balancers, node groups, cluster, owned EBS volumes, the two IAM
  roles and the VPC, then a leak check. Every step treats NotFound as
  done. On any failure, `leak check failed: <kind> <id> still exists`
  included, the cache file stays and `list` still shows the
  environment: run `holodeck delete <id>` again. Use the same
  `AWS_PROFILE` as for `create`.
- A failed `create` rolls back what it made and keeps the cache file:
  `list` shows `terminated`, or `degraded (v1alpha1.RollbackFailed)`
  when the rollback failed too. `holodeck delete <id>` removes what is
  left.
- `holodeck cleanup <vpc-id>` on a VPC that holds an EKS cluster tears
  the cluster down too, with no age check. Its default `--timeout` of
  75m lets every EKS wait run to its bound; do not pass a shorter one.
  Prefer `holodeck delete <id>` while the environment is in the cache.
  The EKS and IAM read permissions are optional for `cleanup`: without
  `eks:ListClusters` it warns and cleans the VPC as before EKS support,
  without looking for clusters; with it, it also tears them down.
- Full reference: `docs/guides/eks.md`.

Run `holodeck os list` to discover supported OS identifiers. Today
that includes `ubuntu-20.04/22.04/24.04/26.04`, `rocky-9`,
`fedora-42`, and `amazon-linux-2023` (some are containerd-only —
check the `NOTES` column).

## Core workflows

**Validate the config first (read-only — no resources created, but
does make AWS describe API calls to check instance type, image, and
arch compatibility; requires valid AWS credentials):**
```bash
holodeck dryrun -f env.yaml
```
Recommended before any new config — provisioning failures cost real
money.

**Create + provision:**
```bash
holodeck create -f env.yaml --provision
```
Drop `--provision` to create the instance without installing the
Kubernetes/NVIDIA stack. For `provider: eks`, never pass `--provision`
(it is refused); pass `-k ./kubeconfig` instead.

**List active environments:**
```bash
holodeck list
holodeck list -o json   # for scripts; also -o yaml
holodeck list -q        # IDs only
```

**Show one environment's status / details:**
```bash
holodeck status <instance-id>
holodeck describe <instance-id>
```

**Shell into an instance:**
```bash
holodeck ssh <instance-id>
holodeck ssh <instance-id> -- nvidia-smi   # one-shot command
```

**Copy files:**
```bash
holodeck scp ./local-file.txt <instance-id>:/remote/path/local-file.txt   # destination names the file
holodeck scp <instance-id>:/remote/file.log ./local/file.log
```

**Get artifacts off the instance:**
```bash
holodeck get kubeconfig <instance-id>                    # downloads kubeconfig
holodeck get kubeconfig <instance-id> -o ./my.kubeconfig # -o is an output PATH (not a format)
holodeck get ssh-config <instance-id>                    # prints SSH config snippet to stdout
```

For eks, `get kubeconfig` writes the kubeconfig from the EKS API
instead of downloading it, and `get ssh-config` is refused.

**Update an existing environment** — bare `update <id>` is a no-op
("No changes to apply"):
```bash
holodeck update <id> --reprovision              # re-run all installers (idempotent)
holodeck update <id> --add-driver               # add NVIDIA driver
holodeck update <id> --add-kubernetes           # add K8s + kubeadm
holodeck update <id> --add-toolkit --enable-cdi # NVIDIA container toolkit
holodeck update <id> --label team=gpu-infra     # repeatable
```

**Destroy:**
```bash
holodeck delete <instance-id>
```

For eks, `delete` ends with a leak check; when it fails, run it again
(see the EKS specifics above).

**Clean up orphaned AWS VPC resources (when a provision failed
mid-flight)** — region is required either via `--region` or the
`AWS_REGION` env var:
```bash
holodeck cleanup --region us-west-2 vpc-12345678
holodeck cleanup --region us-west-2 vpc-12345678 vpc-87654321   # multiple
AWS_REGION=us-west-2 holodeck cleanup vpc-12345678              # env-var form
```

## OS image discovery

```bash
holodeck os list                                       # table of supported OS IDs
holodeck os describe ubuntu-22.04                      # details for one OS
holodeck os ami ubuntu-22.04 --region us-east-1        # resolve to an AMI ID
holodeck os ami ubuntu-22.04 --region us-east-1 --arch arm64
```

## Output flags

Read commands (`list`, `status`, `describe`) accept
`-o table|json|yaml` (default `table`). Use `-o json` in scripts.
`os list` prints a fixed table and does not take `-o`.

## Common pitfalls

- **Instance IDs** — short hex strings (e.g. `878b6723`) shown by
  `holodeck list`. They are NOT AWS-style `i-…` IDs. Always grab the
  ID from `holodeck list` output, not the AWS console.
- **Flag ordering** — flags and the positional ID can go in either
  order on every subcommand: `update <id> --add-driver` and
  `update --add-driver <id>` both parse identically.
- **AWS credentials** — the SDK reads `AWS_ACCESS_KEY_ID` /
  `AWS_SECRET_ACCESS_KEY` from the environment (or any other
  SDK-supported source: shared credentials file, IAM role, etc.).
  For AWS SSO, run `aws sso login --profile X`, then
  `export AWS_PROFILE=X`, then `holodeck create ...`. Holodeck does not
  record the profile, so `delete`, `status` and `update` must run with
  the same `AWS_PROFILE`; the SSM transport uses it too. An expired SSO
  session fails with a message naming the `aws sso login` command.
  Like the aws CLI, SSO wins over static keys for the same profile in
  the shared credentials file (one warning on stderr), unless the
  profile assumes a role or `AWS_SHARED_CREDENTIALS_FILE` is set.
  These are **separate** from `auth.keyName` / `auth.privateKey` in
  env.yaml: those are **literal** values — `auth.keyName` is the EC2
  SSH key-pair name registered in the target region, and
  `auth.privateKey` is a filesystem path to the `.pem` on disk. Some
  example files in `examples/` use placeholder strings (e.g.
  `HOLODECK_AWS_ACCESS_KEY_ID`); those are intended as
  user-replaceable templates, NOT env-var references — holodeck does
  not call `os.Getenv` on them. Substitute actual values before
  running.
- **Region** — instance `region` must match a region with available
  GPU capacity. `g4dn` and `p4` families have limited inventory in
  some regions; `us-west-2` and `us-east-1` are reliable.
- **OS** — only IDs listed by `holodeck os list` are valid for
  `spec.instance.os`. For an explicit AMI, set
  `spec.instance.image.imageId` instead (and omit `os`).
- **Cache** — instance metadata lives in `~/.cache/holodeck/` by
  default; pass `--cachepath <dir>` to override. `list` shows only
  cached envs.
- **VPC leak** — failed provisions sometimes leave VPCs orphaned. Use
  `holodeck cleanup vpc-<id>` to remove them.
- **EKS leak**: an eks environment bills while it exists (the control
  plane alone about $0.10 per hour). While it is in the cache, run
  `holodeck delete <id>` again rather than `cleanup`; it finds every
  resource by the IDs `create` recorded.
- **EKS GPU quota**: a GPU node group needs room in the region's G and
  VT (`L-DB2E81BA`) or P (`L-417A185B`) vCPU quota; only `dryrun`
  checks it.

## Anti-patterns

- Don't run `create --provision` against an unfamiliar config without
  running `holodeck dryrun -f env.yaml` first — provisioning failures
  cost real money.
- Don't commit a populated env.yaml — `auth.privateKey` resolves to a
  filesystem path; keep it outside the repo and chmod the `.pem` to
  `0600`. Source AWS credentials from the environment / SDK chain,
  not from env.yaml.
- Don't manually `terraform destroy` against a holodeck-managed env;
  use `holodeck delete <id>`, which cleans up both infra and cache.
