# Holodeck

[![Latest Release](https://img.shields.io/github/v/release/NVIDIA/holodeck?label=latest%20release)](https://github.com/NVIDIA/holodeck/releases/latest)

[![CI Pipeline](https://github.com/NVIDIA/holodeck/actions/workflows/ci.yaml/badge.svg?branch=main)](https://github.com/NVIDIA/holodeck/actions/workflows/ci.yaml)

A tool for creating and managing GPU-ready Cloud test environments.

---

## 📖 Documentation

- [Quick Start](docs/quick-start.md)
- [Prerequisites](docs/prerequisites.md)
- [Commands Reference](docs/commands/)
- [Contributing Guide](docs/contributing/)
- [Examples](docs/examples/)
- [Latest Release](https://github.com/NVIDIA/holodeck/releases/latest)

---

## ✨ Features

- **Multi-OS Support**: Ubuntu, Rocky Linux 9, Amazon Linux 2023 with
    automatic AMI resolution
    ([guide](docs/guides/os-selection.md))
- **Multi-Architecture**: x86_64 and ARM64 with automatic architecture
    inference
- **Custom Templates**: Run user-provided scripts at any provisioning
    phase ([guide](docs/guides/custom-templates.md))
- **Multi-Node Clusters**: HA Kubernetes clusters with kubeadm
    ([guide](docs/guides/multinode-clusters.md))
- **Amazon EKS**: EKS clusters with managed CPU or GPU node groups, the
    NVIDIA device plugin on GPU nodes, and teardown with a leak check
    ([guide](docs/guides/eks.md))
- **Flexible Sources**: Install components from packages, git, runfiles,
    or latest branches
    ([guide](docs/guides/source-selection.md))
- **Automatic IP Detection**: No manual IP configuration needed for AWS
    ([guide](docs/guides/ip-detection.md))

---

## 🚀 Quick Start

See [docs/quick-start.md](docs/quick-start.md) for a full walkthrough.

### Install via Homebrew

```bash
brew tap nvidia/holodeck https://github.com/NVIDIA/holodeck
```

**macOS** (arm64 / amd64) — installs via Cask:

```bash
brew install --cask nvidia/holodeck/holodeck
holodeck --help
```

**Linux** (arm64 / amd64) — installs via Formula:

```bash
brew install --formula nvidia/holodeck/holodeck
holodeck --help
```

The `--cask` / `--formula` flags are required to disambiguate: the tap
ships both an `holodeck` Cask (macOS-only) and an `holodeck` Formula
(Linux-only, declares `depends_on :linux`), and brew defaults to the
Formula when both exist by the same name. Pre-built binaries for both
platforms are downloaded from the [GitHub Releases
page](https://github.com/NVIDIA/holodeck/releases/latest). Run
`brew upgrade --cask nvidia/holodeck/holodeck` (macOS) or
`brew upgrade --formula nvidia/holodeck/holodeck` (Linux) to update.

> **Why the platform split?** macOS uses a Cask because brew's Formula
> build-sandbox triggers a `PTY.open` failure on macOS Tahoe (26.x) +
> brew 5.1.x + portable-ruby 4.0.x. Casks skip that sandbox path, so
> `brew install --cask` works cleanly. Until Apple Developer code signing
> and notarization are wired up, the Cask's `postflight_steps` hook removes the
> `com.apple.quarantine` xattr so Gatekeeper doesn't block the unsigned
> binary.
>
> | Platform | Mechanism | File |
> | --- | --- | --- |
> | macOS (arm64 / amd64) | Homebrew **Cask** | `Casks/holodeck.rb` |
> | Linux (arm64 / amd64) | Homebrew **Formula** | `Formula/holodeck.rb` |

### Install from source

```bash
make build
sudo mv ./bin/holodeck /usr/local/bin/holodeck
holodeck --help
```

---

## 🛠️ Prerequisites

- Go 1.20+
- (For AWS) Valid AWS credentials in your environment
- (For SSH) Reachable host and valid SSH key
- (For EKS) Valid AWS credentials with the EKS permissions, plus the `aws`
  CLI and `kubectl` to use the cluster

See [docs/prerequisites.md](docs/prerequisites.md) for details.

---

## ⚠️ Important: Kernel Compatibility

When installing NVIDIA drivers, Holodeck requires kernel headers matching your running kernel
version. If exact headers are unavailable, Holodeck will attempt to find compatible ones,
though this may cause driver compilation issues.

For kernel compatibility details and troubleshooting, see
[Kernel Compatibility](docs/prerequisites.md#kernel-compatibility) in the prerequisites documentation.

---

## 📝 How to Contribute

See [docs/contributing/](docs/contributing/) for full details.

### Main Makefile Targets

- `make build` – Build the holodeck binary
- `make test` – Run all tests
- `make lint` – Run linters
- `make clean` – Remove build artifacts

---

## 🧑‍💻 Usage

See [docs/commands/](docs/commands/) for detailed command documentation and examples.

```bash
holodeck --help
```

### Example: Create an environment

```bash
holodeck create -f ./examples/v1alpha1_environment.yaml
```

### Example: Create an EKS cluster

```bash
holodeck dryrun -f ./examples/eks_cpu.yaml
holodeck create -f ./examples/eks_cpu.yaml -k ./kubeconfig
kubectl --kubeconfig ./kubeconfig get nodes
```

The [EKS guide](docs/guides/eks.md) lists the `spec.eks` fields and the
commands that apply to EKS.

### Example: List environments

```bash
holodeck list
```

### Example: Delete an environment

```bash
holodeck delete <instance-id>
```

### Example: Clean up AWS VPC resources

```bash
holodeck cleanup vpc-12345678
```

Without `--force`, cleanup asks the GitHub API (`GITHUB_API_URL`, default
`https://api.github.com`) with `GITHUB_TOKEN` whether the GitHub Actions run
that made the VPC finished, and keeps the VPC otherwise. The token needs
`actions: read`. A workflow that runs the action's cleanup mode with the
default `github_token` grants it to the job:

```yaml
permissions:
  actions: read
  contents: read
```

### Example: Check status

```bash
holodeck status <instance-id>
```

### Example: Dry Run

```bash
holodeck dryrun -f ./examples/v1alpha1_environment.yaml
```

### Remote-access kubeconfig (opt-in)

By default, the kubeconfig holodeck produces is configured for in-VM
use: file mode `0600` owned by the holodeck process user, and the
server URL points at the cluster's internal IP. To run `kubectl` from
outside the VPC (e.g., a GitHub Actions runner that provisioned the
cluster), set `kubernetes.remoteAccess: true`:

```yaml
spec:
  kubernetes:
    install: true
    installer: kubeadm
    remoteAccess: true
```

What changes when this is `true`:

- The kubeconfig server URL is rewritten to `https://<PublicDnsName>:6443`.
- The kubeconfig file is chowned to the bind-mounted workspace owner
  so the runner user (not just the action container's root) can read
  it. File mode stays `0600`.

What does **not** change:

- The security group still opens `6443` only to the auto-detected
  caller egress IP (`utils.GetIPAddress()`), not `0.0.0.0/0`.
- The embedded cluster admin cert is owner-only.

Platform: Linux/Darwin. On Windows, the chown step is a no-op.

**For downstream CI repos** (gpu-operator, k8s-device-plugin): set
`remoteAccess: true` in your `holodeck.yaml` and replace any
`rsync + ssh + remote-run` blocks in your workflow with a direct
`kubectl --kubeconfig=$GITHUB_WORKSPACE/kubeconfig …` step.

## Agentic skills

Holodeck ships an embedded catalog of agentic skills that teach an AI
coding agent how to drive the CLI correctly. List the catalog:

```bash
holodeck skill list
```

Install a skill into your AI agent's native format:

```bash
# Claude Code (project-local: ./.claude/skills/<name>/SKILL.md)
holodeck skill add using-holodeck --claude

# Multiple agents at once
holodeck skill add using-holodeck --claude --cursor --codex --gemini

# Or install everything for every agent, user-wide
holodeck skill add --all --all-agents --global
```

Supported agents: Claude Code, Cursor, Codex CLI, Gemini CLI. Skills
are short markdown guides authored against the actual CLI behavior;
they version with the code so updates land alongside the features
they describe.

## 📂 More

- [Examples](docs/examples/)
- [Guides](docs/guides/)

---

For more information, see the [documentation](docs/README.md) directory.
