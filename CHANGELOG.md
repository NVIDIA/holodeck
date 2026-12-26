# Changelog

All notable changes to this project will be documented in this file.

## [v0.9.0] - 2026-12-26

### Upgrade notes

- Cluster NodePorts: new clusters accept NodePort traffic (TCP and UDP 30000-32767) only from the VPC. To reach NodePorts from outside, list IPv4 CIDRs in `spec.cluster.workers.nodePortAllowedCidrs`; `["0.0.0.0/0"]` keeps the old behavior. Existing clusters keep their rules (#1010).
- EC2 instances: `create` now requires IMDSv2 (hop limit 2) and encrypts the root volume with the account's default EBS key. Requests to `169.254.169.254` without a session token fail, and a custom AMI needs cloud-init 19.4 or later. If the account's default EBS key is a customer managed key, the identity that runs `create` needs permission to use it. Existing instances are not changed. See "Instance Metadata and Root Volume" in `docs/commands/create.md` (#1016).
- GitHub Action image: `curl`, `git`, `openssl`, `python3`, `ssh`, `wget` and the build tools are no longer in the container. This affects only an AWS `credential_process` helper that calls them (#1014).
- Kubeadm installs: `create` prints `[REDACTED]` in place of join tokens and certificate keys. Run `sudo kubeadm token create --print-join-command` on the control plane to get a join command (#1018).
- Cleanup permissions: v0.8.0 stopped at a denied `ec2:RevokeSecurityGroupEgress` or `ec2:RevokeSecurityGroupIngress`, which its upgrade notes did not mention. It is a warning again, as in v0.7.0. The permissions are needed only for security groups with rules that name another security group (#1017).
- `holodeck skill add`: a project install stops at an absolute link, a dangling link or a link that leaves the project. Relative links inside the project still work (#1019).

### Security

- **aws: limit worker NodePort ingress to the VPC by default (#1010, @ArangoGutierrez)**: The cluster worker security group allowed NodePorts from `0.0.0.0/0`. It now allows the VPC, or the CIDRs in the new `nodePortAllowedCidrs`. An invalid entry, or more than 24 entries, is refused before any AWS request.
- **aws: require IMDSv2 and encrypt the root volume of EC2 instances (#1016, @ArangoGutierrez)**: The `RunInstances` requests for single nodes and clusters set neither option, so instances accepted IMDSv1 and had unencrypted root volumes unless the account or the AMI set them. EKS node groups need a launch template for these options; the EKS guide documents their current defaults.
- **provisioner: validate join data and keep it out of the output (#1018, @ArangoGutierrez)**: The join token, CA certificate hash and certificate key that the first control plane returns, and the control plane endpoint, must match their exact formats before they reach a script on another node. Join tokens and certificate keys in script output are replaced with `[REDACTED]`, also for single-node kubeadm. Before this, every kubeadm cluster create printed them.
- **skill: keep project installs inside the working directory (#1019, @ArangoGutierrez)**: `holodeck skill add` read and wrote through links that leave the project, replaced a linked `AGENTS.md` with a copy, and could delete user text between mismatched section markers. Project installs now use `os.Root`, follow and keep relative links inside the project, and refuse malformed markers with a message that says what to fix. `--global` path handling is unchanged.
- **GitHub Action: run from a Debian slim image (#1014, @ArangoGutierrez)**: The image was the Go build stage, with the toolchain, a C compiler and the source tree. It now holds the Action binary and the CA bundle: 88 Debian packages instead of 204, and 57 MB of compressed layers instead of 429 MB. Both base images are pinned by digest.
- **ci: pin actions to commit SHAs (#1011, @ArangoGutierrez)**: Workflows name external actions by commit SHA with the version in a comment, and a check fails on any other reference.
- **ci: log in to AWS with an IAM role (#966, @tariq1890)**: The end-to-end and cleanup workflows assume a role for each job through OIDC, in place of long-lived access keys.
- **ci: analyze all shipped Go code and run govulncheck (#1012, @ArangoGutierrez)**: CodeQL read only `cmd/cli`; it now reads every package. A new job reports known vulnerabilities in dependencies and the standard library on pull requests, on main and weekly.
- **docs: support the latest minor release (#1013, @ArangoGutierrez)**: `SECURITY.md` listed only 0.3.x as supported.

### Performance

- **instances: take EKS status from the cache already decoded (#1009, @ArangoGutierrez)**: `holodeck list` and `status` read each EKS cache file once instead of twice. Listing 1,000 EKS environments allocates 54 MiB instead of 111 MiB.
- **provisioner: keep one SSH connection per cluster node (#1020, @ArangoGutierrez)**: `ProvisionCluster` dialed each node again for every phase. A three-node cluster now needs 6 dials with Docker, and 3 without base dependencies, instead of 10. The commands and their order are unchanged.

### Bug Fixes

- **aws: terminate Xen instances without `SkipOsShutdown` (#1015, @ArangoGutierrez)**: EC2 refuses that option on Xen instance types, so `holodeck delete` and the VPC cleanup terminated nothing and left the VPC. Only for this error, the request is sent again without the option.
- **cleanup: go on when revoking security group rules is denied (#1017, @ArangoGutierrez)**: A denied revoke ended the cleanup of the VPC. It is now a warning that names the group and the permission, and the group deletes decide. Only rules that name another security group are revoked. Denied deletes and writes to unverified resources still stop the cleanup.
- **cli: keep the cause when a cluster create fails (#1021, @ArangoGutierrez)**: A failed multi-node `create --provision` ended with `%!w(<nil>)` in place of the provisioning error. When the cache file cannot be written either, multi-node and single-node `create` now name both failures.
- **cli: reach private cluster nodes through SSM on update (#1023, @ArangoGutierrez)**: `holodeck update` dialed an empty host for a cluster node without a public IP. It now uses SSM port forwarding, as `create` does, in the region the cache file records.
- **sshutil: close the ssh-agent connection with the dial that opened it (#1007, @ArangoGutierrez)**: With `useAgent`, every dial left a socket and a goroutine open for the life of the process.
- **provisioner: read SSM stderr after the child is reaped (#1008, @ArangoGutierrez)**: When an SSM tunnel failed to start, the error could miss the last output of the `aws` command.
- **homebrew: audit tap files by name and fix what it finds (#1006, @ArangoGutierrez)**: The formula test and the cask's quarantine hook pass Homebrew's audit.

### Dependencies

- Go module bumps (#1005): `aws-sdk-go-v2` `config` v1.34.2 (with `credentials`, `sso` and `sts`), `service/iam` v1.72.2 and `service/elasticloadbalancingv2` v1.68.2, and `smithy-go` v1.32.0.

## [v0.8.0] - 2026-12-24

### Upgrade notes

- GitHub Action: the post step runs as `holodeck-post` and deletes only what the main phase recorded in a checkpoint under the runner's HOME. The SSH key no longer stays at `.cache/key`, and the config and SSH key paths must be inside the workspace (#973, #986).
- AWS permissions: `create` needs `sts:GetCallerIdentity`, `delete` needs `ec2:Describe*` and `elasticloadbalancing:Describe*`, and cleanup needs `elasticloadbalancing:DescribeTags` and a token with `actions: read` (#975, #984).
- EKS caches written by earlier releases that miss a cluster or node group name are refused by `delete`. `docs/guides/eks.md` gives the manual delete (#974).
- Provisioning inputs are checked before any cloud call: a runfile driver needs an `https` URL and a `sha256:` checksum (#979), a custom `CalicoVersion` needs both manifest digests (#982), and an invalid toolkit configuration stops `create` and `dryrun` (#981). A URL template without a `checksum` that redirects to another host is rejected (#980).
- Package installs require signed repositories. The bootstrap no longer writes `/etc/apt/apt.conf.d/99allow-unauthenticated` and removes the copy earlier versions wrote, so other tools on the host lose that override. An unsigned Toolkit repository file stops the install (#977).
- `holodeck get ssh-config` follows `knownHostsPolicy` (default `accept-new`) and quotes key paths, and `ConnectSSH` takes a `cfg` argument (#987). `holodeck scp -r` refuses links that leave the selected directory, absolute links, links to directories and non-regular files (#983).
- `ApplyRemoteAccess` and `ErrChownFailed` are deprecated, and the kubeconfig writers no longer chown (#985).
- `CreateCluster` needs a writable cache file: it records each resource as soon as it exists (#990).
- containerd source builds stop when `/usr/local/sbin/runc` holds a binary that no earlier holodeck version installed (#992).
- The module's `go` directive is 1.27.0, so a project that imports holodeck needs Go 1.27 or later (#994).

### Features

- **GitHub Action: `aws_session_token` input for IAM role credentials (#965, @tariq1890)**: The action now takes the temporary credentials of an assumed IAM role, for example from `aws-actions/configure-aws-credentials` with `role-to-assume` and `output-credentials: true`. When `aws_access_key_id` is set, `AWS_SESSION_TOKEN` is set from the new input, or removed when it is empty, so a token left in the environment by an earlier step is never paired with keys from the inputs. `aws_session_token` without `aws_access_key_id` is an error. See "Authenticate with an IAM role" in `docs/guides/github-action.md`.

### Security

- **build: build with Go 1.27.5 and `golang.org/x/net` v0.64.0 (#995, @ArangoGutierrez)**: CI, releases and the Action image build with Go 1.27.5 since #994, and `go.mod` now sets `toolchain go1.27.5` for local builds and `go install`. `golang.org/x/net` moves to v0.64.0 (with `x/crypto` v0.60.0). This fixes GO-2026-7052, GO-2026-7051, GO-2026-7049 and GO-2026-7038, which govulncheck reported on holodeck's call paths with Go 1.27.4.
- **GitHub Action: the post step deletes only what the main phase recorded (#973, @ArangoGutierrez)**: The post step inferred its phase from the workspace `.cache` and deleted whatever that cache and the workspace config named. `action.yml` now runs the post phase as `holodeck-post`. The main phase records the environment in an owner-only checkpoint under the runner's HOME, bound to the run, job, step, provider, name, AWS account and region, and saves only its handle to `GITHUB_STATE`. The post phase checks that binding before it deletes: a missing, mismatched or corrupted checkpoint deletes nothing, and a failed delete keeps the checkpoint for a retry. Config and SSH key paths must stay inside the workspace, and the kubeconfig is installed without following links.
- **GitHub Action: remove the staged SSH key whatever the delete does (#986, @ArangoGutierrez)**: The main phase removes the key it staged for the provisioner when provisioning ends, pass or fail, and the post phase removes a leftover key before its first AWS request. The checkpoint record stays until the delete succeeds.
- **aws: delete only the resources the cache records for the environment (#975, @ArangoGutierrez)**: `create` records its region and AWS account before the first resource. `delete` acts only in that region and account, reads every ID from the cache file instead of the provider input, and checks each resource's `Name` tag and VPC before any state-changing request. A mismatch or describe error deletes nothing, and a failed create's rollback keeps every ID it could not remove. Before this, `delete` under another `AWS_REGION` read every resource as already deleted and removed the cache file while the resources kept running.
- **eks: delete only resources the environment owns (#974, @ArangoGutierrez)**: `TeardownEKS` checks, read-only, that the recorded VPC, cluster, IAM roles and gateway carry the environment name and that the VPC and cluster hold nothing unrecorded, before it deletes anything. A mismatch returns `OwnershipError` and deletes nothing. `create` records the cluster and node group names first and refuses an empty name.
- **cleanup: prove run completion and ownership before deleting a VPC (#984, @ArangoGutierrez)**: `CleanupVPC` deletes a VPC only when the GitHub API shows that the tagged run and every job of its tagged and latest attempts completed, and only after the account, region, owner and run tags of the VPC and its resources match. A denied delete stops, and a rerun resumes. Without a token, unforced cleanup now refuses. VPCs from earlier releases lack the `GitHubWorkflow` tag: unforced cleanup keeps them, and forced cleanup deletes them when the resource tags match.
- **kubeconfig: write a new 0600 file instead of writing through a link (#985, @ArangoGutierrez)**: `holodeck get kubeconfig`, `create --kubeconfig` and the eks writer opened the output with `O_TRUNC`, so an existing 0644 file stayed 0644 and a link at the output was written through. `utils.WriteKubeconfigFile` now renames a new 0600 file over the output inside a pinned directory. A link at the output is replaced, a linked `~/.kube` still works, and non-regular outputs are refused. A mount point or a redirected `/dev/stdout` is rewritten in place, mode first.
- **cli: apply the environment's host-key policy and bastion on every ssh path (#987, @ArangoGutierrez)**: `holodeck ssh`, `scp` and `dryrun` used `accept-new` whatever `knownHostsPolicy` said and bypassed a configured bastion, and `get ssh-config` printed `StrictHostKeyChecking no`. They now dial through one helper that applies the policy and the bastion, and `get ssh-config` emits the policy and, with a bastion, a `ProxyCommand`. A rejected host key stops the dial instead of being retried up to 20 times.
- **scp: keep recursive copies inside the selected local directory (#983, @ArangoGutierrez)**: `holodeck scp -r` followed source-tree links, wrote through destination links and trusted remote listing names, and a FIFO or a remote link to a device could hang it. Local entries now go through an `os.Root`, remote names must be single path elements, and every copied entry must be a regular file. `docs/commands/scp.md` lists the differences from `scp -r`.
- **templates: install only authenticated APT and DNF packages (#977, @ArangoGutierrez)**: APT installs pass `APT::Get::AllowUnauthenticated=false`, and refreshes fail on errors instead of falling back to cached indexes (apt 2.0 on Ubuntu 20.04 ignores that setting). The Toolkit repository file keeps `repo_gpgcheck=1`, and a file an earlier version wrote with `repo_gpgcheck=0` is replaced.
- **templates: build the resolved commit in containerd source installs (#978, @ArangoGutierrez)**: The git source build fetches and checks out the full SHA that holodeck resolved and recorded, and stops unless `HEAD` equals it, so a tag or branch moved after resolution no longer changes what is built. The git server must serve a commit by SHA, which GitHub does.
- **nvdriver: require HTTPS and SHA-256 for driver runfiles (#979, @ArangoGutierrez)**: `DriverRunfileSpec.Validate` requires an `https` URL and a `sha256:<64 hex>` checksum, and `create` and `dryrun` apply it before any cloud call. The download stays on HTTPS across redirects, and a file whose digest does not match is removed before the installer runs.
- **templates: refuse unsafe redirects when fetching custom templates (#980, @ArangoGutierrez)**: A redirect that leaves HTTPS is refused at each hop and, without a `checksum`, so is a redirect to another host. Same-host redirects and checksum-verified cross-host redirects still work. GitHub release asset URLs redirect to another host, so they need a `checksum`.
- **ctk: install prebuilt toolkit packages only from a digest-pinned image (#981, @ArangoGutierrez)**: The git and latest sources pulled an image tag that is not published and then built from source. The new `git.imageDigest` (`sha256:<64 hex>`) pulls the image by digest, requires its manifest to name the resolved commit and installs the toolkit packages for the host. Without it, or when the pull fails, holodeck builds from source. Only hosts with the docker or podman CLI use the image.
- **kubernetes: verify both Calico manifests before applying either (#982, @ArangoGutierrez)**: Kubeadm installs download `tigera-operator.yaml` and `custom-resources.yaml` and check each SHA-256 before `kubectl` runs. Digests for the default v3.31.5 are built in. A custom `CalicoVersion` needs `CalicoOperatorSHA256` and `CalicoCustomResourcesSHA256`, which `create` and `dryrun` check before any cloud call.
- **templates: install a verified runc in containerd source builds (#992, @ArangoGutierrez)**: The git and latest source templates installed runc 1.2.3, which is affected by CVE-2025-31133, CVE-2025-52565 and CVE-2025-52881, without an integrity check. They now install runc 1.6.1, checked against the SHA-256 in the release's `runc.sha256sum` before `make install`, also on hosts already built from the requested commit. An existing runc is replaced only when its digest is a release earlier holodeck versions installed, and the default runc handler and the service `PATH` point at the verified binary.
- **checkpoint: check the opened checkpoint file, not only its inode (#993, @ArangoGutierrez)**: The Action's checkpoint store opened a file or directory and accepted it when its device and inode matched the checks made before the open. What it opens must now pass the same owner, mode, type and link checks, and files open with `O_NONBLOCK`, so a FIFO put in a checked file's place fails instead of blocking the post phase.
- **aws: roll back a failed cluster create and record each step (#990, @ArangoGutierrez)**: `CreateCluster` writes the cache file after each step and instance launch, so `holodeck delete` sees every resource a failed create made, including the load balancer. On failure it deletes what it made, in reverse dependency order, through the same ownership checks as `delete`; a failed rollback keeps the record and both errors. `delete` continues past a failed listener or target group delete and returns every error.
- **cleanup: delete a load balancer's target groups and fail when one stays (#991, @ArangoGutierrez)**: The cleanup listed target groups after deleting the listeners, found none and reported success with the groups left behind. It now lists the groups first, deletes the listeners, the load balancer and then the groups, retrying a group still in use every 10 s up to 12 times. A failed list keeps the load balancer, and other failures are returned, so the EKS teardown fails instead of reporting success.

### Performance

- **jyaml: decode converted YAML without a `json.Decoder` buffer (#988, @ArangoGutierrez)**: `jyaml.Unmarshal`, which the CLI and the GitHub Action use for environment and cache files, converts with `yaml.YAMLToJSON` and decodes with `json.Unmarshal`, with the same values and errors as before. On a 100-template file it allocates 12.7% to 21.7% fewer bytes. `UnmarshalStrict` is unchanged.

### Bug Fixes

- **tests: deflake `TestWriteNeverExposesAPartialCache` on slow fsync (#989, @ArangoGutierrez)**: The test reads until the writer has finished 10 writes, with a 30 s deadline, so a slow fsync on ext4 no longer fails it.

### Dependencies

- Go module, GitHub Actions and Dockerfile bumps (#994): `k8s.io/apimachinery` v0.38.0 (with `golang.org/x/net` v0.63.0, `x/crypto` v0.59.0 and `x/sys` v0.50.0, and the `go` directive at 1.27.0), `aws-sdk-go-v2` `service/elasticloadbalancingv2` v1.65.3 and `service/ssm` v1.84.3, `smithy-go` v1.28.13, `pkg/sftp` v1.13.13, `github/codeql-action` v4.39.7, the `golang` image 1.27.5-bookworm, and the `NVIDIA/holodeck` action v0.7.0 in the periodic workflow.

## [v0.7.0] - 2026-12-03

### Features

- **Provider `eks`: Amazon EKS clusters with managed node groups (#961, @ArangoGutierrez)**: `provider: eks` with a `spec.eks` block (region, Kubernetes version, endpoint allowlist, node groups with instance type, count, AMI type, disk size and labels) creates an EKS control plane, managed node groups, a dedicated VPC and two IAM roles under `/holodeck/`. `holodeck create -k <path>` and `holodeck get kubeconfig` write a kubeconfig that authenticates with `aws eks get-token`, so the machine running `kubectl` needs the aws CLI and credentials. `dryrun` checks zones, AMI types and the VPC and GPU vCPU quotas before anything is created. `status`, `list` and `describe` work without credentials; `ssh`, `scp`, `update`, `get ssh-config` and `status --live` refuse eks environments. Every created ID is written to the cache as soon as AWS returns it, so `delete` and a failed `create` tear everything down, including workload load balancers and a cluster the cache never recorded, and verify nothing is left. On NVIDIA node groups Holodeck installs the upstream NVIDIA device plugin v0.19.3, pinned by digest; projects that test their own device plugin, GPU Operator or DRA driver must set `spec.eks.devicePlugin.install: false`. See `docs/guides/eks.md`.
- **GitHub Action and cleanup support eks (#961)**: the Action creates and deletes eks environments and hands the kubeconfig to the workspace owner, and cleanup tears down EKS clusters in stale VPCs and deletes orphaned `/holodeck/` roles older than 6 hours. The EKS and IAM read permissions are optional: a caller without `eks:ListClusters` or `iam:ListRoles` gets a warning and the same VPC cleanup as before. The periodic workflow starts using this once its `NVIDIA/holodeck` pin moves to this release.

### Changes

- **`holodeck cleanup --timeout` defaults to 75m per VPC (was 15m) (#961)**: an EKS teardown can take up to about 74 minutes. Cleanup also deletes leaked `available` network interfaces before it deletes subnets.
- **aws: use an AWS SSO login over static keys in the shared credentials file (#945, @ArangoGutierrez)**: When a profile has SSO configured in `~/.aws/config` and static keys in `~/.aws/credentials`, holodeck used the static keys, as the Go SDK does, so an `aws sso login` user with old keys left in the credentials file got a 401. holodeck now uses the SSO credentials, as the aws CLI does, when the config-file profile sets `sso_account_id`, `sso_role_name` and `sso_session` (or `sso_start_url` and `sso_region`) and the credentials file overrides none of them. It prints one warning on stderr. Static keys in the environment, `AWS_SHARED_CREDENTIALS_FILE` and a profile `role_arn` keep the previous behaviour, and only the credentials change: region, `ca_bundle`, `use_fips_endpoint` and the other settings still come from both files. This changes which identity holodeck uses for anyone with both SSO and static keys on the same profile. To keep the static keys, remove the SSO settings from that profile or point `AWS_SHARED_CREDENTIALS_FILE` at the credentials file. An expired, missing or revoked SSO session now fails with `run "aws sso login --profile <name>"` instead of a raw SDK error. The `aws.New`, `cleanup.New` and `holodeck os ami` paths share this loader.

### Bug Fixes

- **tests: unit tests no longer reach real AWS (#945)**: Tests that load an AWS config now run with a temporary HOME, no credentials and closed-port proxies. Before this, a developer with a live AWS session could create real resources, such as a VPC, from `go test`.

### CI

- **Periodic cleanup covers us-west-2 and skips recent VPCs (#940, @abrarshivani)**: The periodic VPC cleanup adds us-west-2 to its region matrix. It now selects only tagged VPCs with no instance launched in the last 6 hours, fails closed on any aws error, and runs regions with `fail-fast: false`. `scripts/select-stale-vpcs_test.sh` runs in the golang check job.
- **Label-gated `real-eks` workflow (#961)**: `.github/workflows/e2e-eks.yaml` creates and deletes a real EKS cluster for PRs labelled `real-eks`, weekly for the GPU variant and on `workflow_dispatch`. It is off until the repository variable `HOLODECK_REAL_EKS` is `enabled`. The stale-VPC selector skips VPCs that hold an EKS cluster younger than 6 hours.

### Dependencies

- Go module, GitHub Actions and Dockerfile bumps (#944): `aws-sdk-go-v2` v1.47.7 (`smithy-go` v1.28.8, `service/elasticloadbalancingv2` v1.63.8), `onsi/ginkgo/v2` v2.34.0, `pkg/sftp` v1.13.12, `k8s.io/apimachinery` v0.37.2, `github/codeql-action` v4.39.4, `docker/login-action` v4.8.0, the `golang` image 1.27.4-bookworm, and the `NVIDIA/holodeck` action v0.6.0 in the periodic workflow.
- EKS SDK modules (#961): `aws-sdk-go-v2` v1.48.2 (`smithy-go` v1.28.11) with new `service/eks` v1.105.8, `service/iam` v1.68.2, `service/servicequotas` v1.43.14 and `service/elasticloadbalancing` v1.42.2; `service/sts` becomes a direct dependency.

## [v0.6.0] - 2026-11-03

### Changes

- **Default containerd moves from 1.7.27 to 2.3.6, and default Kubernetes from v1.35.3 to v1.36.5 (#923, @tariq1890)**: An environment that does not pin these versions now gets containerd 2.3.6, the current LTS release from the `containerd.io` package, with Kubernetes v1.36.5 and crictl v1.36.0. Kubernetes 1.36 is listed as compatible with containerd 2.3. This is a major-version change of the container runtime for anyone relying on the defaults. To keep the previous versions, pin them in `env.yaml`: `containerRuntime.package.version: "1.7.27"` and `kubernetes.release.version: v1.35.3`.

### Performance

- **aws: skip the guest OS shutdown when terminating EC2 instances (#922, @tariq1890)**: `holodeck delete`, `holodeck cleanup` and the GitHub Action's VPC cleanup now terminate instances with `SkipOsShutdown`. Terminations took over 7 minutes before this change.

### Dependencies

- Go module and GitHub Actions bumps (#924, #925): `aws-sdk-go-v2` v1.47.5 (`config` v1.33.13, `service/ec2` v1.343.0, `service/ssm` v1.81.2, `smithy-go` v1.28.7), `onsi/ginkgo/v2` v2.33.1, `docker/login-action` v4.7.0, and the `NVIDIA/holodeck` action v0.5.1 in the periodic workflow.

## [v0.5.1] - 2026-10-25

### Security

- **fix(build): build releases with the CI Go toolchain, now 1.27.3 (#910)**: Release binaries were built with Go 1.26.0, because `release.yaml` installed whatever Go version `go.mod`'s `go` line named. The v0.5.0 binaries embed go1.26.0 and contain 46 known standard-library vulnerabilities, including GO-2026-6809, the `crypto/x509` intermediate-CA block added in go1.27.3 and go1.26.10. Releases now build with the Dockerfile's Go, the same as CI, and the Dockerfile moves to `golang:1.27.3-bookworm`.

### Bug Fixes

- **CI: golangci-lint 2.15.0 and ubuntu-26.04 runner fixes (#908, #909)**: An unchecked error in a `pkg/sshutil` test now fails the test with the error message. The docs-check job pins Ruby 4.0, because `'3.5'` only ever resolved to a preview build that has no ubuntu-26.04 binary.

### Dependencies

- Go module and GitHub Actions bumps (#907): `golang.org/x/crypto` v0.58.0 (with `x/sys` v0.49.0, `x/text` v0.43.0, `x/tools` v0.51.0), `urfave/cli/v3` v3.14.0, `onsi/gomega` v1.44.0, `stretchr/testify` v1.12.1, `mattn/go-isatty` v0.0.24 and `github/codeql-action` v4.39.1.

## [v0.5.0] - 2026-10-13

### Features

- **feat(aws): optional `availabilityZone` on instance and cluster specs (#878, @abrarshivani)**: Pins every subnet and node to one zone of the region. The pre-flight rejects a pinned zone that does not offer the requested instance types and lists the zones that do.

### Bug Fixes

- **fix(aws): create subnets in an availability zone that offers the instance types (#878, @abrarshivani)**: Subnets were created without an Availability Zone, so AWS could place them in a zone that does not offer the instance type (for example `g5g.xlarge` in us-west-2d). RunInstances then failed after the VPC existed, and the rollback could leak the VPC. The pre-flight now uses `DescribeInstanceTypeOfferings` to pick a standard zone that offers every instance type the environment needs, and `Create()`, `CreateCluster()` and `DryRun()` fail before anything is created when no zone does. An identity without `ec2:DescribeAvailabilityZones` or `ec2:DescribeInstanceTypeOfferings` gets a warning and the previous behaviour, unless `availabilityZone` is set.
- **fix(release): open tap bumps as PRs from per-release branches (#884)**: GoReleaser now commits the Homebrew Formula and Cask bumps to `brew/holodeck-formula-X.Y.Z` and `brew/holodeck-cask-X.Y.Z` and opens a PR for each, instead of committing to `main`. `HOMEBREW_TAP_GITHUB_TOKEN` needs only `Contents` and `Pull requests` write access.

### Security

- **golang.org/x/net bumped to v0.60.0 (#895)**: Fixes GO-2026-6603, GO-2026-6610, GO-2026-6611, GO-2026-6612 and GO-2026-6617. The other `golang.org/x` modules move with it (crypto v0.57.0, sys v0.48.0, text v0.42.0).

### Dependencies

- Go module, GitHub Actions and Dockerfile bumps (#894, #896). AWS SDK for Go v2 moves to v1.47.3 (`service/ec2` v1.338.4, `service/ssm` v1.79.3, `config` v1.33.9), `k8s.io/apimachinery` to v0.37.1 and `golang.org/x/sync` to v0.24.0. The release image builder moves to Go 1.27.2.

### New Contributors

- @abrarshivani made their first contribution in #878.

## [v0.4.0] - 2026-10-09

### Features

#### Unified SSH Subsystem (#856)
- **feat(ssh): unified SSH subsystem (#856)**: The provisioner, CLI and dryrun now share one context-aware dialer in `pkg/sshutil` with a single retry, timeout and keepalive policy. The earlier code had three separate dial implementations.
- **New optional `auth.sshConfig` block in env.yaml**: Configures a bastion (ProxyJump-style two-hop), ssh-agent authentication, the known_hosts policy (`accept-new`, `strict` or `off`), timeouts and retries. It is validated before any cloud action. An env.yaml without `sshConfig` behaves exactly as before. Cluster mode rejects `sshConfig` with an error until its semantics are designed (#855).
- **Hardened trust-on-first-use host key checking**: known_hosts verification now uses `x/crypto/ssh/knownhosts`, which handles hashed entries and is guarded by a cross-process file lock. The known_hosts location and format are unchanged.
- **Credential-free real-SSH E2E**: A new `real-ssh` lane provisions against a digest-pinned dockerized openssh-server in PR CI.

### Security

- **golang.org/x/crypto bumped to v0.56.0 (#881)**: Fixes GO-2026-6355 and GO-2026-6354 (denial of service on deadlocked SSH channels) and GO-2026-6303 (source-address critical option not enforced for non-public-key auth callbacks). `pkg/sshutil` reaches the affected code.
- **docs: add SECURITY.md security policy (#871)**

### Dependencies

- Go module, GitHub Actions and Dockerfile bumps (#845, #846, #847, #849, #857, #858, #859, #860, #861, #879). The release image builder moves to Go 1.27.1. `actions/setup-go` moves to v7 and `actions/stale` to v11.

## [v0.3.7] - 2026-07-13

### Bug Fixes

- **fix(cli): migrate to urfave/cli v3 (#850)**: Flags and positional arguments can now be interleaved in any order on the command line.

### CI

- **test(e2e): credential-free mock E2E suite (#844)**: Adds a mock E2E suite that needs no cloud credentials. Real-AWS runs are capped at 1 per PR, 2 post-merge and a weekly matrix.

### Documentation

- **docs(brew): split macOS Cask and Linux Formula install commands (#836)**

## [v0.3.6] - 2026-06-10

### Features

- **feat(release): ship macOS via Homebrew Cask (#835)**: macOS installs use a Cask, which avoids the Formula build-sandbox failure on macOS Tahoe. Linux keeps the Formula.

## [v0.3.5] - 2026-06-09

### Features

- **feat(release): make holodeck installable via Homebrew (#825)**

## [v0.3.4] - 2026-05-26

### Features

- **feat(api): add Kubernetes.RemoteAccess for external kubeconfig access (#818)**
- **feat: holodeck skill command (#812)**: Ships a skill catalog with installers for Claude, Cursor, Codex and Gemini.
- **Add Ubuntu 26.04 support (#811)**

### Bug Fixes

- **fix(provisioner): expose CRI-O bundled runtimes on PATH for AL2023 (#824)**

### Documentation

- **docs(guides): add holodeck + AICR integration preview (#819)**

## [v0.3.3] - 2026-05-06

### Bug Fixes

- **fix(provisioner): route containerd 2.x through the containerd.io package (#800)**: Removes the separate containerd 2.x binary-download template. All OS families now use the unified containerd.io template.

### Changes

- **update default driver branch to 580 (#790)**
- **update default versions of k8s components (#796)**
- **remove go dependency on sigs.k8s.io/controller-runtime (#793)**
- **chore(repo): adopt DGXC OSS issue-mgmt policy (#801)**

## [v0.3.2] - 2026-04-22

### Bug Fixes

#### Provisioning
- **fix containerd.io apt package install (#779)**
- **fix bug in NVIDIA Driver install script when package version is specified (#782)**
- **fix(nv-driver): strict post-install version check for pinned driver installs (#786)**

## [v0.3.1] - 2026-04-02

### Bug Fixes

#### SSH Reliability
- **fix: add SSH keepalive and handshake timeout (#772)** — SSH connections now send keepalive probes every 30 seconds to prevent session drops during long operations (e.g., `kubeadm init`). A 15-second handshake timeout prevents `connectOrDie` from blocking indefinitely against hosts that accept TCP but never complete the SSH handshake.

#### AWS Resource Cleanup — Provider
- **fix: HA NLB hairpin routing (#746, #762)** — Control-plane nodes now use `localhost:6443` for kubectl instead of the NLB endpoint, avoiding AWS NLB hairpin/loopback timeouts.
- **fix: switch HA NLB to internal scheme (#760)** — NLB uses internal scheme to keep traffic within the VPC.
- **fix: handle InvalidInternetGatewayID.NotFound in IGW detach (#772)** — The detach step now recognizes `InvalidInternetGatewayID.NotFound` alongside `Gateway.NotAttached` and skips retries.
- **fix: handle NotFound errors in NLB/listener/target-group deletion (#772)** — All NLB cleanup paths now check for `LoadBalancerNotFound`, `ListenerNotFound`, and `TargetGroupNotFound`, treating already-deleted resources as success.

#### AWS Resource Cleanup — Periodic Cleanup Action
- **fix: NLB cleanup in periodic VPC cleaner (#762)** — `DeleteVPCResources` now deletes NLB listeners, target groups, and load balancers before attempting subnet/IGW/VPC deletion, preventing `DependencyViolation` errors from NLB-owned ENIs.
- **fix: revoke cross-referencing SG rules before deletion (#766)** — Security groups that reference each other are now cleaned up by revoking all ingress/egress rules before attempting deletion.
- **fix: treat InvalidVpcID.NotFound as success in VPC cleanup (#769)** — VPCs that no longer exist are treated as successfully cleaned up.
- **fix: suppress NotFound warnings in all cleanup delete functions (#772)** — The periodic cleanup job no longer logs misleading warnings when IGWs, security groups, subnets, or route tables are already gone.

### CI

- **ci: update periodic cleanup and add manual trigger (#758, #765)** — Periodic cleanup workflow uses the latest holodeck binary and supports manual dispatch.

## [v0.3.0] - 2026-03-30

### Features

#### Production-Grade Cluster Networking (#720–#728)

A complete overhaul of multi-node cluster networking for production workloads:

- Add cluster networking cache constants and struct fields (#720, @ArangoGutierrez)
- Add public subnet for cluster mode (#723, @ArangoGutierrez)
- Add Transport abstraction for SSH connections (#724, @ArangoGutierrez)
- Separate control-plane and worker security groups (#725, @ArangoGutierrez)
- Cleanup dual security groups on cluster delete (#726, @ArangoGutierrez)
- Wire SSM transport for private-subnet cluster nodes (#727, @ArangoGutierrez)
- Wire cluster networking — private subnets, NAT, hostForNode, real tests (#728, @ArangoGutierrez)
- Add ELBv2/NLB support for HA clusters (#614, @ArangoGutierrez)

#### Custom Templates (#701–#706)

User-defined provisioning templates with full lifecycle phase support:

- Add `CustomTemplate` type and `TemplatePhase` enum to API (#701, @ArangoGutierrez)
- Implement custom template loader and executor (#702, @ArangoGutierrez)
- Add custom template input validation (#703, @ArangoGutierrez)
- Integrate custom templates into dependency resolver (#706, @ArangoGutierrez)

#### RPM Support (#676–#681, #693)

First-class support for RPM-based Linux distributions including Rocky Linux 9, Amazon Linux 2023, and Fedora 42 across all runtime stacks (Docker, containerd, CRI-O):

- Add RPM support to Docker template (#677, @ArangoGutierrez)
- Add RPM support to NVIDIA driver template (#676, @ArangoGutierrez)
- Add RPM support to Kubernetes templates (#678, @ArangoGutierrez)
- Add RPM support to kernel template (#681, @ArangoGutierrez)
- Add RPM support to CRI-O template (#680, @ArangoGutierrez)
- Add RPM support to container-toolkit package template (#679, @ArangoGutierrez)
- Add RPM docs, e2e validation, and Fedora 42 support (#693, @ArangoGutierrez)
- Add DNF/YUM package manager support to provisioner

#### ARM64 Support

- Add AMI architecture detection and cross-validation (#664, @ArangoGutierrez)
- Infer AMI architecture from instance type for ARM64 support (#669, @ArangoGutierrez)
- Propagate image architecture in cluster mode (#661, @ArangoGutierrez)
- Add ARM64 GPU end-to-end test on merge to main (#670, @ArangoGutierrez)
- Detect Kubernetes arch at runtime instead of defaulting to amd64 (#663, @ArangoGutierrez)
- Use runtime arch for NVIDIA CUDA repository URL (#662, @ArangoGutierrez)
- Make architecture field case-insensitive for backward compatibility

#### Multi-Node Kubernetes Cluster Support (#562, #660)

- Add full multinode Kubernetes cluster support (#562, @ArangoGutierrez)
- Parallelize node provisioning, join info, and source/dest check (#660, @ArangoGutierrez)
- Fix cluster-mode OS resolution to use per-node specs

#### Multi-Source Installation (#635–#637)

- Add component provenance tracking to environment status (#635, @ArangoGutierrez)
- Support multiple installation sources for container runtimes (package, runfile, git) (#637, @ArangoGutierrez)
- Support multiple installation sources for NVIDIA drivers (package, runfile, git) (#636, @ArangoGutierrez)
- Add git ref resolution for CTK installation from GitHub sources
- Add Kubernetes installation from custom sources

#### CLI Improvements (#563, #621)

- Complete CLI with full CRUD operations (create, delete, list, status, dryrun) (#563, #621, @ArangoGutierrez)

#### AWS Infrastructure

- Add retry logic with exponential backoff (#616, @ArangoGutierrez)
- Add cleanup mode for standalone VPC cleanup to GitHub Action (#4938a2ee, @ArangoGutierrez)
- Replace bash cleanup script with native Go implementation (@ArangoGutierrez)
- Idempotent provisioning templates with enhanced error handling (#570, @ArangoGutierrez)
- Add Ubuntu 20.04 to OS AMI registry

#### Stale Issue Management (#695)

- Add GitHub workflow to mark issues as stale after 90 days of inactivity (#695, @ArangoGutierrez)

---

### Bug Fixes

#### Cluster Networking

- Wait for NAT Gateway available state before creating routes, fixing race condition (#735, @ArangoGutierrez)
- Verify API server against local IP before switching to NLB (#721, @ArangoGutierrez)
- Remove local kubeadm config cleanup that races in cluster mode (#718, @ArangoGutierrez)
- Make kubeadm config local path unique per environment (#717, @ArangoGutierrez)
- Guard substring slice and redact join credentials in logs (#654, @ArangoGutierrez)
- Surface NLB errors instead of swallowing them (#645, @ArangoGutierrez)
- Disable Source/Dest Check on ENI for single-node deployments
- Restrict security group CIDR to detected public IP (#615, @ArangoGutierrez)
- Fail instead of silently falling back to `0.0.0.0/0` for security group (#650, @ArangoGutierrez)
- Implement cleanup on partial creation failures (#612, @ArangoGutierrez)
- Propagate image architecture in cluster mode (#661)

#### Provisioner / SSH

- Close SSH client before reassign, close pipe reader (#659, @ArangoGutierrez)
- Split SSH sessions in `createKindConfig` (#657, @ArangoGutierrez)
- Remove unreachable code in `connectOrDie`, wrap last error (#655, @ArangoGutierrez)
- Correct retry count in `connectOrDie` error message (#628, @ArangoGutierrez)
- Guard nil provider for SSH provider mode (#643, @ArangoGutierrez)
- Close SSH client in `GetKubeConfig` (#640, @ArangoGutierrez)
- Use TOFU known_hosts for interactive SSH sessions (#653, @ArangoGutierrez)
- Add mutex to TOFU known_hosts to prevent race condition (#644, @ArangoGutierrez)
- Use TOFU host key verification in all SSH connections (#625, #630, @ArangoGutierrez)
- Log SFTP `MkdirAll` error instead of discarding (#642, @ArangoGutierrez)

#### Security

- Validate node labels and IPs before shell interpolation (#656, @ArangoGutierrez)
- Security and concurrency: template input validation, error wrapping (#623, @ArangoGutierrez)
- Critical bugs: `storageSizeGB` race, `log.Fatalf` in goroutine, file permissions (#622, @ArangoGutierrez)
- Create kubeconfig with 0600 permissions (#629, @ArangoGutierrez)
- Handle `crypto/rand` failure in retry jitter (#641, @ArangoGutierrez)
- Validate instance type before creating resources (#672, @ArangoGutierrez)

#### AWS Provider

- Preserve error chain with `errors.Join`, copy tags for goroutines (#651, @ArangoGutierrez)
- Return errors from `GenerateInstanceID`, validate ID format (#648, @ArangoGutierrez)
- Replace `context.TODO()` with proper timeouts in `create.go` (#611, @ArangoGutierrez)
- Add context propagation and timeout support to cleanup (#608, @ArangoGutierrez)
- Address ignored errors with logging and documentation (#610, @ArangoGutierrez)
- Use `%w` for proper error wrapping (#609, @ArangoGutierrez)
- Validate instance type before creating resources (#672)

#### Templates and Provisioning

- Pre-release validation fixes for kubeadm, networking, and CTK (#716, @ArangoGutierrez)
- E2E fixes for RPM-based distros (Rocky Linux 9)
- Validate feature gates, track branches, and endpoint host (#647, @ArangoGutierrez)
- Address audit fixes for heterogeneous cluster support
- Restore CTK/K8s validation and fix test schema

#### Logger / Utility

- Replace shared channels with per-invocation context cancellation (#631, @ArangoGutierrez)
- Nil out completed cancel entries in `activeCancels` (#646, @ArangoGutierrez)
- Replace signal goroutine with `signal.NotifyContext` (#649, @ArangoGutierrez)

#### Tests

- Use valid hex instance IDs in delete and status tests (#713, @ArangoGutierrez)

---

### Performance

- Inject sleep function to speed up AWS provider tests (~200x faster) (#739, @ArangoGutierrez)
- Parallelize node provisioning, join info, and source/dest check in cluster mode (#660, @ArangoGutierrez)
- Pre-compile templates, hoist regex, filter `DescribeLoadBalancers` (#652, @ArangoGutierrez)

---

### CI/CD

- Split E2E tests into smoke (pre-merge) and full (post-merge) tiers (#740, @ArangoGutierrez)
- Add ARM64 GPU end-to-end test on merge to main (#670, @ArangoGutierrez)
- Add workflow to mark issues as stale with no activity (#695, @ArangoGutierrez)
- Pin holodeck action to v0.2.18 in periodic CI workflow

---

### Documentation

- Update multinode cluster guide with production-grade networking (#734, @ArangoGutierrez)
- Comprehensive documentation refresh (#707, @ArangoGutierrez)
- Add multi-source installation guides and examples (#634, @ArangoGutierrez)
- Add OS selection guide
- Add CTK multi-source installation guide
- Add GitHub project management templates and AI instructions

---

### Dependencies

- Updated AWS SDK Go v2 to latest (multiple bumps: `aws-sdk-go-v2`, `service/ec2`, `service/ssm`, `service/elasticloadbalancingv2`, `config`)
- Updated Kubernetes libraries: `k8s.io/apimachinery`, `sigs.k8s.io/controller-runtime` to v0.23.3
- Updated `golang.org/x/crypto` to v0.49.0 and `golang.org/x/sync` to v0.20.0
- Updated Go base image from 1.25.5 to 1.26.1 (bookworm)
- Updated GitHub Actions: `docker/build-push-action` v7, `docker/setup-buildx-action` v4, `docker/metadata-action` v6, `docker/login-action` v4, `docker/setup-qemu-action` v4, `aws-actions/configure-aws-credentials` v6, `actions/upload-artifact` v7
- Updated `github.com/onsi/ginkgo/v2` and `github.com/onsi/gomega` to latest
- Updated `github.com/pkg/sftp` to v1.13.10

---

## [v0.2.18] - 2025-12-13

See [GitHub Release](https://github.com/NVIDIA/holodeck/releases/tag/v0.2.18)
