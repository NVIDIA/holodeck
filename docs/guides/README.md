# Guides

This section is for in-depth guides and tutorials related to Holodeck.

## Available Guides

- [OS Selection Guide](os-selection.md): Learn how to use the simplified OS
    field for automatic AMI resolution, supported operating systems, and
    multi-architecture support.
- [Source Selection Guide](source-selection.md): Choose the right installation
    source for each component - packages, git, latest branches, or runfiles.
- [NVIDIA Driver Sources](driver-sources.md): Configure NVIDIA driver
    installation from packages, runfile installers, or building from source.
- [Container Runtime Sources](runtime-sources.md): Configure container runtime
    (containerd, Docker, CRI-O) installation from packages, git, or latest.
- [CTK Installation Sources](ctk-sources.md): Configure NVIDIA Container
    Toolkit installation from packages, git, or tracking latest branches.
- [IP Detection Guide](ip-detection.md): Learn about automatic IP
    detection for AWS environments, including configuration,
    troubleshooting, and best practices.
- [Multi-Node Clusters](multinode-clusters.md): Deploy Kubernetes clusters with
    multiple control-plane and worker nodes, including HA configuration.
- [RPM Distribution Guide](rpm-distributions.md): Setup and configuration for
    Rocky Linux 9 and Amazon Linux 2023, including RPM-specific considerations.
- [Custom Templates](custom-templates.md): Run user-provided scripts at
    specific provisioning phases with inline, file, or URL sources.
- [GitHub Action](github-action.md): Use holodeck as a GitHub Action to
    provision GPU test environments in CI workflows.
- [EKS Environments](eks.md): Create Amazon EKS clusters with managed CPU
    or GPU node groups, the NVIDIA device plugin, and the IAM policy for CI.
- [AICR Integration](aicr-integration.md): Preview walkthrough that
    provisions a single-node L40S cluster with Holodeck and captures
    an AICR snapshot + recipe. The Slurm and Dynamo deploy paths are
    pending upstream changes (see the guide's "What's coming"
    section).

## Contributing

To contribute a guide, simply add a new Markdown file to this folder and
update this README with a link.
