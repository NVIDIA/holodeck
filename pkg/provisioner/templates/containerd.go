/*
 * Copyright (c) 2023, NVIDIA CORPORATION.  All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package templates

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
	"text/template"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
)

// containerdV1Template is used for containerd 1.x versions (default 1.7.27)
// Supports both Debian-based (apt) and RHEL-based (dnf/yum) distributions
const containerdV1Template = `
COMPONENT="containerd"
SOURCE="package"
DESIRED_VERSION="{{.Version}}"

holodeck_progress "$COMPONENT" 1 4 "Checking existing installation"

# Check if containerd is already installed and functional
if systemctl is-active --quiet containerd 2>/dev/null; then
    INSTALLED_VERSION=$(containerd --version 2>/dev/null | awk '{print $3}' || true)
    if [[ -n "$INSTALLED_VERSION" ]]; then
        if [[ -z "$DESIRED_VERSION" ]] || \
           [[ "$INSTALLED_VERSION" == "$DESIRED_VERSION" ]] || \
           [[ "$INSTALLED_VERSION" == "$DESIRED_VERSION."* ]]; then
            holodeck_log "INFO" "$COMPONENT" "Already installed: ${INSTALLED_VERSION}"

            if holodeck_verify_containerd; then
                holodeck_log "INFO" "$COMPONENT" "Containerd verified functional"
                holodeck_mark_installed "$COMPONENT" "$INSTALLED_VERSION"
                exit 0
            else
                holodeck_log "WARN" "$COMPONENT" \
                    "Containerd installed but not functional, attempting repair"
            fi
        else
            holodeck_log "INFO" "$COMPONENT" \
                "Version mismatch: installed=${INSTALLED_VERSION}, desired=${DESIRED_VERSION}"
        fi
    fi
fi

holodeck_progress "$COMPONENT" 2 4 "Installing containerd {{.Version}} using package repository"

# Install required packages (OS-agnostic)
holodeck_retry 3 "$COMPONENT" pkg_update
holodeck_retry 3 "$COMPONENT" install_packages_with_retry ca-certificates curl

# Source OS release info once for use in repository configuration
# shellcheck source=/etc/os-release
. /etc/os-release

# Add Docker/containerd repository based on OS family
case "${HOLODECK_OS_FAMILY}" in
    debian)
        # Debian/Ubuntu: Add Docker apt repository
        if [[ ! -f /etc/apt/keyrings/docker.gpg ]]; then
            sudo install -m 0755 -d /etc/apt/keyrings
            curl -fsSL https://download.docker.com/linux/ubuntu/gpg | \
                sudo gpg --dearmor -o /etc/apt/keyrings/docker.gpg
            sudo chmod a+r /etc/apt/keyrings/docker.gpg
        else
            holodeck_log "INFO" "$COMPONENT" "Docker GPG key already present"
        fi

        if [[ ! -f /etc/apt/sources.list.d/docker.list ]]; then
            echo \
              "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.gpg] https://download.docker.com/linux/${ID} \
              ${VERSION_CODENAME} stable" | \
              sudo tee /etc/apt/sources.list.d/docker.list > /dev/null
            holodeck_retry 3 "$COMPONENT" pkg_update
        else
            holodeck_log "INFO" "$COMPONENT" "Docker repository already configured"
        fi

        # Install containerd with specific version if provided
        if [[ -n "{{.Version}}" ]] && [[ "{{.Version}}" != "latest" ]]; then
            holodeck_log "INFO" "$COMPONENT" "Attempting to install containerd.io={{.Version}}*"
            if ! holodeck_retry 3 "$COMPONENT" pkg_install_version "containerd.io" "{{.Version}}*"; then
                holodeck_log "WARN" "$COMPONENT" \
                    "Specific version {{.Version}} not found, installing latest"
                holodeck_retry 3 "$COMPONENT" pkg_install containerd.io
            fi
        else
            holodeck_retry 3 "$COMPONENT" pkg_install containerd.io
        fi
        ;;

    amazon)
        # Amazon Linux: Use native containerd package (Docker's Fedora repo ships
        # binaries built against glibc 2.38, incompatible with AL2023's glibc 2.34).
        holodeck_log "INFO" "$COMPONENT" "Installing containerd from Amazon Linux repository"
        holodeck_retry 3 "$COMPONENT" pkg_install containerd
        ;;

    rhel)
        # RHEL-based: Add Docker repository for containerd.io
        if [[ ! -f /etc/yum.repos.d/docker-ce.repo ]]; then
            case "${ID}" in
                fedora)
                    sudo curl -fsSL -o /etc/yum.repos.d/docker-ce.repo \
                        https://download.docker.com/linux/fedora/docker-ce.repo
                    ;;
                *)
                    # Rocky, RHEL, CentOS, AlmaLinux
                    sudo curl -fsSL -o /etc/yum.repos.d/docker-ce.repo \
                        https://download.docker.com/linux/centos/docker-ce.repo
                    ;;
            esac
            holodeck_retry 3 "$COMPONENT" pkg_update
        else
            holodeck_log "INFO" "$COMPONENT" "Docker repository already configured"
        fi

        # Install containerd
        if [[ -n "{{.Version}}" ]] && [[ "{{.Version}}" != "latest" ]]; then
            holodeck_log "INFO" "$COMPONENT" "Attempting to install containerd.io-{{.Version}}"
            if ! holodeck_retry 3 "$COMPONENT" pkg_install_version "containerd.io" "{{.Version}}"; then
                holodeck_log "WARN" "$COMPONENT" \
                    "Specific version {{.Version}} not found, installing latest"
                holodeck_retry 3 "$COMPONENT" pkg_install containerd.io
            fi
        else
            holodeck_retry 3 "$COMPONENT" pkg_install containerd.io
        fi
        ;;

    *)
        holodeck_error 2 "$COMPONENT" \
            "Unsupported OS family: ${HOLODECK_OS_FAMILY}" \
            "Supported: debian, amazon, rhel"
        ;;
esac

holodeck_progress "$COMPONENT" 3 4 "Configuring containerd"

# Configure containerd
sudo mkdir -p /etc/containerd
containerd config default | sudo tee /etc/containerd/config.toml > /dev/null

# Set systemd as the cgroup driver
sudo sed -i 's/SystemdCgroup \= false/SystemdCgroup \= true/g' /etc/containerd/config.toml

# Use the sandbox image version that matches kubeadm expectations.
# containerd 1.7.x defaults to pause:3.8, but Kubernetes 1.33+ expects pause:3.10.
sudo sed -i 's|sandbox_image = .*|sandbox_image = "registry.k8s.io/pause:3.10"|g' /etc/containerd/config.toml

# Ensure CNI paths are configured correctly in the CRI plugin only.
# Note: We must NOT use a blanket bin_dir replacement because containerd 2.x
# configs include an image-verifier plugin with its own bin_dir setting.
sudo sed -i '/\[plugins.*cri.*\.cni\]/,/^\[/{s|conf_dir = .*|conf_dir = "/etc/cni/net.d"|; s|bin_dir = .*|bin_dir = "/opt/cni/bin"|}' /etc/containerd/config.toml

# Redirect the image-verifier bindir plugin to an empty directory if present.
# AL2023 native containerd (2.x) ships with this plugin pointing at /opt/cni/bin,
# which causes it to execute CNI plugin binaries (e.g. calico) as image verifiers,
# blocking image pulls with exit code 2. We can't disable it (CRI depends on it),
# so we redirect it to an empty directory instead.
if grep -q 'io.containerd.image-verifier.v1.bindir' /etc/containerd/config.toml 2>/dev/null; then
    holodeck_log "INFO" "$COMPONENT" "Redirecting containerd image-verifier to empty directory"
    sudo mkdir -p /etc/containerd/image-verifiers
    sudo sed -i '/io.containerd.image-verifier.v1.bindir/,/max_verifiers/{s|bin_dir = .*|bin_dir = "/etc/containerd/image-verifiers"|}' /etc/containerd/config.toml
fi

# Restart containerd
sudo systemctl restart containerd
sudo systemctl enable containerd

holodeck_progress "$COMPONENT" 4 4 "Verifying installation"

# Wait for containerd to be ready with timeout (120s for slow VMs)
timeout=120
while ! sudo ctr version &>/dev/null; do
    if [[ $timeout -le 0 ]]; then
        holodeck_error 11 "$COMPONENT" \
            "Timeout waiting for containerd to become ready" \
            "Check 'systemctl status containerd' and 'journalctl -u containerd'"
    fi
    if (( timeout % 15 == 0 )); then
        holodeck_log "INFO" "$COMPONENT" \
            "Waiting for containerd to become ready (${timeout}s remaining)"
    fi
    sleep 1
    ((timeout--))
done

if ! holodeck_verify_containerd; then
    holodeck_error 5 "$COMPONENT" \
        "Containerd installation verification failed" \
        "Run 'systemctl status containerd' to diagnose"
fi

FINAL_VERSION=$(containerd --version | awk '{print $3}')
holodeck_mark_installed "$COMPONENT" "$FINAL_VERSION"
holodeck_log "INFO" "$COMPONENT" "Successfully installed containerd ${FINAL_VERSION}"
`

// containerdSourceRuntimeFuncs defines the shell helpers the source-build
// templates use to install runc and to point containerd at it.
const containerdSourceRuntimeFuncs = `
# holodeck_install_runc URL SHA256 PREVIOUS_SHA256 DEST WORK_DIR
# Installs the runc binary at URL to DEST once its SHA-256 matches SHA256.
# An existing DEST is kept when it matches SHA256 with root ownership and
# mode 0755. It is replaced only when it matches SHA256 or one of the
# space-separated PREVIOUS_SHA256 digests, the releases earlier holodeck
# versions installed. Any other file stops the install, so a runtime holodeck
# did not install is never overwritten.
holodeck_install_runc() {
    local url="$1" want="$2" prev="$3" dest="$4" work="$5"
    local have staged
    if [[ -L "$dest" ]] || { [[ -e "$dest" ]] && [[ ! -f "$dest" ]]; }; then
        holodeck_error 5 "$COMPONENT" "${dest} exists and is not a regular file" \
            "Remove ${dest}, then rerun the installer"
    fi
    if [[ -f "$dest" ]]; then
        have=$(sha256sum "$dest" | awk '{print $1}')
        if [[ "$have" == "$want" ]] && \
           [[ "$(stat -c '%u:%g:%a' "$dest")" == "$(sudo id -u):$(sudo id -g):755" ]]; then
            holodeck_log "INFO" "$COMPONENT" "runc at ${dest} matches sha256 ${want}"
            return 0
        fi
        if [[ "$have" != "$want" ]] && [[ " ${prev} " != *" ${have} "* ]]; then
            holodeck_error 5 "$COMPONENT" "Unexpected runc at ${dest} (sha256 ${have}): not a runc release holodeck recognizes" \
                "Holodeck replaces runc 1.2.3, 1.2.6 and 1.3.0, which earlier versions installed, and no other binary; move ${dest} aside, then rerun"
        fi
        holodeck_log "INFO" "$COMPONENT" "Replacing runc at ${dest} (sha256 ${have})"
    fi
    staged="${work}/runc.download"
    rm -f "$staged"
    if ! curl -fsSL --proto '=https' --proto-redir '=https' -o "$staged" "$url"; then
        holodeck_error 3 "$COMPONENT" "Failed to download ${url}"
    fi
    have=$(sha256sum "$staged" | awk '{print $1}')
    if [[ "$have" != "$want" ]]; then
        holodeck_error 5 "$COMPONENT" "runc download ${url} has sha256 ${have}, expected ${want}"
    fi
    sudo install -d -m 0755 "$(dirname "$dest")"
    sudo install -m 0755 "$staged" "${dest}.holodeck-new"
    sudo mv -f "${dest}.holodeck-new" "$dest"
    holodeck_log "INFO" "$COMPONENT" "Installed runc at ${dest} (sha256 ${want})"
}

# holodeck_install_pinned_runc
# Installs runc 1.6.1 at /usr/local/sbin/runc with holodeck_install_runc. The
# digests come from the runc.sha256sum file of each release. Earlier holodeck
# versions installed runc 1.2.3, 1.2.6 or 1.3.0 at the same path; those are
# replaced.
holodeck_install_pinned_runc() {
    local version="1.6.1" arch want previous
    case "$(uname -m)" in
        x86_64|amd64)
            arch="amd64"
            want="6365b6142b042ad76e8bee7e9d2e55713f6ff67e7a764590257fc70b1a63fac8"
            previous="e6e8c8049b1910fce58fa68c057aaa5f42cee2a73834df5e59e5da7612d2739d"
            previous+=" 0774f49d1b1eebb5849e644db5e4dc6f2b06cee05f13b3d17d5d6ba62d6f2ebc"
            previous+=" 028986516ab5646370edce981df2d8e8a8d12188deaf837142a02097000ae2f2"
            ;;
        aarch64|arm64)
            arch="arm64"
            want="ee5749fa3e7478e8579c4c74db8d83f1a3636ce89f9527a83b573b468ab6eca5"
            previous="4ef19ab21ce1ae5a01e1d3fa5b005e45cdf59f5d3ab32541c9e262cb2b2d3451"
            previous+=" 12c612e2ebe6ca198de676ce75ed557e79fe6109032209bb8e25166c967fe170"
            previous+=" 85c5e4e4f72e442c8c17bac07527cd4f961ee48e4f2b71797f7533c94f4a52b9"
            ;;
        *)
            holodeck_error 2 "$COMPONENT" "No pinned runc release for $(uname -m)"
            ;;
    esac
    (
        work=$(mktemp -d)
        trap 'rm -rf "$work"' EXIT
        holodeck_install_runc "https://github.com/opencontainers/runc/releases/download/v${version}/runc.${arch}" \
            "$want" "$previous" /usr/local/sbin/runc "$work"
    )
}

# holodeck_pin_runc_handler CONFIG RUNC
# Sets BinaryName of the default CRI runc handler in CONFIG to RUNC, so the
# handler runs that binary whatever the service's search path holds.
holodeck_pin_runc_handler() {
    local config="$1" runc="$2"
    sudo sed -i -E \
        '/containerd\.runtimes\.runc\.options\]/,/^[[:space:]]*\[/{s|^([[:space:]]*)BinaryName = .*|\1BinaryName = "'"${runc}"'"|}' \
        "$config"
    if ! sudo grep -qxE '[[:space:]]*BinaryName = "'"${runc}"'"' "$config"; then
        holodeck_error 5 "$COMPONENT" "Could not point the default runc handler at ${runc}" \
            "Check the runc options table in ${config}"
    fi
}
`

// containerdGitTemplate builds and installs containerd from source.
const containerdGitTemplate = `
COMPONENT="containerd"
SOURCE="git"
GIT_REPO="{{.GitRepo}}"
GIT_REF="{{.GitRef}}"
GIT_COMMIT="{{.GitCommit}}"
` + containerdSourceRuntimeFuncs + `
holodeck_progress "$COMPONENT" 1 6 "Checking existing installation"

# Check if already installed with this commit
if command -v containerd &>/dev/null; then
    if [[ -f /etc/containerd/PROVENANCE.json ]]; then
        if command -v jq &>/dev/null; then
            INSTALLED_COMMIT=$(jq -r '.commit // empty' /etc/containerd/PROVENANCE.json)
            if [[ "$INSTALLED_COMMIT" == "$GIT_COMMIT" ]]; then
                if holodeck_verify_containerd; then
                    # The build is current; still replace a runc release
                    # an earlier holodeck version installed.
                    holodeck_install_pinned_runc
                    holodeck_log "INFO" "$COMPONENT" "Already installed from commit: ${GIT_COMMIT}"
                    exit 0
                fi
            fi
        fi
    fi
fi

holodeck_progress "$COMPONENT" 2 6 "Installing build dependencies"

holodeck_retry 3 "$COMPONENT" pkg_update
holodeck_retry 3 "$COMPONENT" install_packages_with_retry \
    build-essential ca-certificates curl git libseccomp-dev pkg-config

# Install Go toolchain
GO_VERSION="${CONTAINERD_GO_VERSION:-1.23.4}"
GO_ARCH="$(uname -m)"
case "${GO_ARCH}" in
    x86_64|amd64)  GO_ARCH="amd64" ;;
    aarch64|arm64) GO_ARCH="arm64" ;;
    *) holodeck_log "ERROR" "$COMPONENT" "Unsupported arch: ${GO_ARCH}"; exit 1 ;;
esac
if ! command -v /usr/local/go/bin/go &>/dev/null; then
    holodeck_log "INFO" "$COMPONENT" "Installing Go ${GO_VERSION}"
    curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz" | \
        sudo tar -C /usr/local -xzf -
fi
export PATH="/usr/local/go/bin:$PATH"
export GOTOOLCHAIN=auto

holodeck_progress "$COMPONENT" 3 6 "Cloning repository"
` + containerdGitCheckoutFunc + `
WORK_DIR=$(mktemp -d)
trap 'rm -rf "$WORK_DIR"' EXIT

if [[ -z "${GIT_REPO}" ]]; then
    holodeck_log "ERROR" "$COMPONENT" "GIT_REPO is empty"
    exit 1
fi

# Build the commit GIT_REF resolved to when this script was rendered, even
# if GIT_REF has moved since.
GIT_COMMIT_SHA="{{.GitCommitSHA}}"
holodeck_git_checkout_commit "${GIT_REPO}" "${GIT_COMMIT_SHA}" "${WORK_DIR}/src"
cd "${WORK_DIR}/src" || exit 1

holodeck_progress "$COMPONENT" 4 6 "Building from source"

if ! make; then
    holodeck_log "ERROR" "$COMPONENT" "Build failed"
    exit 1
fi

holodeck_progress "$COMPONENT" 5 6 "Installing binaries"

# Install the pinned runc release before containerd, so a failed or
# tampered download stops the install before containerd is replaced.
holodeck_install_pinned_runc
sudo make install

# Install CNI plugins if not present
CNI_VERSION="v1.6.2"
if [[ ! -f /opt/cni/bin/bridge ]]; then
    ARCH="${GO_ARCH}"
    CNI_TAR="cni-plugins-linux-${ARCH}-${CNI_VERSION}.tgz"
    curl -fsSL -o "${CNI_TAR}" \
        "https://github.com/containernetworking/plugins/releases/download/${CNI_VERSION}/${CNI_TAR}"
    sudo mkdir -p /opt/cni/bin
    sudo tar Cxzvf /opt/cni/bin "${CNI_TAR}"
fi

# Configure containerd
sudo mkdir -p /etc/containerd
containerd config default | sudo tee /etc/containerd/config.toml > /dev/null
sudo sed -i 's/SystemdCgroup = false/SystemdCgroup = true/g' /etc/containerd/config.toml
sudo sed -i '/\[plugins.*cri.*\.cni\]/,/^\[/{s|conf_dir = .*|conf_dir = "/etc/cni/net.d"|; s|bin_dir = .*|bin_dir = "/opt/cni/bin"|}' /etc/containerd/config.toml
holodeck_pin_runc_handler /etc/containerd/config.toml /usr/local/sbin/runc

# Disable the image-verifier bindir plugin if present (containerd 2.x feature)
if grep -q 'io.containerd.image-verifier.v1.bindir' /etc/containerd/config.toml 2>/dev/null; then
    sudo sed -i 's/disabled_plugins = \[\]/disabled_plugins = ["io.containerd.image-verifier.v1.bindir"]/' /etc/containerd/config.toml
fi

# Create systemd service
if [[ ! -f /etc/systemd/system/containerd.service ]]; then
    cat <<EOF | sudo tee /etc/systemd/system/containerd.service
[Unit]
Description=containerd container runtime
After=network.target local-fs.target
[Service]
Environment=PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
ExecStart=/usr/local/bin/containerd
Type=notify
Delegate=yes
KillMode=process
Restart=always
RestartSec=5
[Install]
WantedBy=multi-user.target
EOF
fi

sudo systemctl daemon-reload
sudo systemctl enable --now containerd

holodeck_progress "$COMPONENT" 6 6 "Verifying installation"

timeout=120
while ! sudo ctr version &>/dev/null; do
    if [[ $timeout -le 0 ]]; then
        holodeck_error 11 "$COMPONENT" "Timeout waiting for containerd" \
            "Check 'systemctl status containerd'"
    fi
    sleep 1; ((timeout--))
done

if ! holodeck_verify_containerd; then
    holodeck_error 5 "$COMPONENT" "Containerd verification failed after git build" \
        "Check build logs and 'systemctl status containerd'"
fi

FINAL_VERSION=$(containerd --version | awk '{print $3}')

sudo mkdir -p /etc/containerd
printf '%s\n' '{
  "source": "git",
  "repo": "'"${GIT_REPO}"'",
  "ref": "'"${GIT_REF}"'",
  "commit": "'"${GIT_COMMIT}"'",
  "version": "'"${FINAL_VERSION}"'",
  "installed_at": "'"$(date -Iseconds)"'"
}' | sudo tee /etc/containerd/PROVENANCE.json > /dev/null

holodeck_mark_installed "$COMPONENT" "${FINAL_VERSION}"
holodeck_log "INFO" "$COMPONENT" "Successfully installed containerd ${FINAL_VERSION} from git: ${GIT_COMMIT}"
`

// containerdLatestTemplate tracks a branch at provision time.
const containerdLatestTemplate = `
COMPONENT="containerd"
SOURCE="latest"
GIT_REPO="{{.GitRepo}}"
TRACK_BRANCH="{{.TrackBranch}}"
` + containerdSourceRuntimeFuncs + `
holodeck_progress "$COMPONENT" 1 6 "Resolving latest commit on ${TRACK_BRANCH}"

if [[ -z "${GIT_REPO}" ]]; then
    holodeck_log "ERROR" "$COMPONENT" "GIT_REPO is empty"
    exit 1
fi

if ! LATEST_COMMIT=$(git ls-remote "${GIT_REPO}" "refs/heads/${TRACK_BRANCH}" | cut -f1); then
    holodeck_log "ERROR" "$COMPONENT" "Failed to resolve ${TRACK_BRANCH} from ${GIT_REPO}"
    exit 1
fi
if [[ -z "$LATEST_COMMIT" ]]; then
    holodeck_log "ERROR" "$COMPONENT" "No commit found for branch ${TRACK_BRANCH}"
    exit 1
fi
SHORT_COMMIT="${LATEST_COMMIT:0:8}"
holodeck_log "INFO" "$COMPONENT" "Tracking ${TRACK_BRANCH} at ${SHORT_COMMIT}"

# Check if already at latest
if command -v containerd &>/dev/null; then
    if [[ -f /etc/containerd/PROVENANCE.json ]]; then
        if command -v jq &>/dev/null; then
            INSTALLED_COMMIT=$(jq -r '.commit // empty' /etc/containerd/PROVENANCE.json)
            if [[ "$INSTALLED_COMMIT" == "$SHORT_COMMIT" ]]; then
                if holodeck_verify_containerd; then
                    # The build is current; still replace a runc release
                    # an earlier holodeck version installed.
                    holodeck_install_pinned_runc
                    holodeck_log "INFO" "$COMPONENT" "Already at latest: ${SHORT_COMMIT}"
                    exit 0
                fi
            fi
        fi
    fi
fi

holodeck_progress "$COMPONENT" 2 6 "Installing build dependencies"

holodeck_retry 3 "$COMPONENT" pkg_update
holodeck_retry 3 "$COMPONENT" install_packages_with_retry \
    build-essential ca-certificates curl git libseccomp-dev pkg-config

GO_VERSION="${CONTAINERD_GO_VERSION:-1.23.4}"
GO_ARCH="$(uname -m)"
case "${GO_ARCH}" in
    x86_64|amd64)  GO_ARCH="amd64" ;;
    aarch64|arm64) GO_ARCH="arm64" ;;
    *) holodeck_log "ERROR" "$COMPONENT" "Unsupported arch: ${GO_ARCH}"; exit 1 ;;
esac
if ! command -v /usr/local/go/bin/go &>/dev/null; then
    curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz" | \
        sudo tar -C /usr/local -xzf -
fi
export PATH="/usr/local/go/bin:$PATH"
export GOTOOLCHAIN=auto

holodeck_progress "$COMPONENT" 3 6 "Cloning repository at ${TRACK_BRANCH}"
` + containerdGitCheckoutFunc + `
WORK_DIR=$(mktemp -d)
trap 'rm -rf "$WORK_DIR"' EXIT

# Build the commit recorded above, even if TRACK_BRANCH has moved since.
holodeck_git_checkout_commit "${GIT_REPO}" "${LATEST_COMMIT}" "${WORK_DIR}/src"
cd "${WORK_DIR}/src" || exit 1

holodeck_progress "$COMPONENT" 4 6 "Building from source"

if ! make; then
    holodeck_log "ERROR" "$COMPONENT" "Build failed"
    exit 1
fi

holodeck_progress "$COMPONENT" 5 6 "Installing binaries"

# Install the pinned runc release before containerd, so a failed or
# tampered download stops the install before containerd is replaced.
holodeck_install_pinned_runc
sudo make install

# Install CNI plugins if not present (same as git template)
CNI_VERSION="v1.6.2"
if [[ ! -f /opt/cni/bin/bridge ]]; then
    ARCH="${GO_ARCH}"
    CNI_TAR="cni-plugins-linux-${ARCH}-${CNI_VERSION}.tgz"
    curl -fsSL -o "${CNI_TAR}" \
        "https://github.com/containernetworking/plugins/releases/download/${CNI_VERSION}/${CNI_TAR}"
    sudo mkdir -p /opt/cni/bin
    sudo tar Cxzvf /opt/cni/bin "${CNI_TAR}"
fi

# Configure and start containerd
sudo mkdir -p /etc/containerd
containerd config default | sudo tee /etc/containerd/config.toml > /dev/null
sudo sed -i 's/SystemdCgroup = false/SystemdCgroup = true/g' /etc/containerd/config.toml
sudo sed -i '/\[plugins.*cri.*\.cni\]/,/^\[/{s|conf_dir = .*|conf_dir = "/etc/cni/net.d"|; s|bin_dir = .*|bin_dir = "/opt/cni/bin"|}' /etc/containerd/config.toml
holodeck_pin_runc_handler /etc/containerd/config.toml /usr/local/sbin/runc

# Disable the image-verifier bindir plugin if present (containerd 2.x feature)
if grep -q 'io.containerd.image-verifier.v1.bindir' /etc/containerd/config.toml 2>/dev/null; then
    sudo sed -i 's/disabled_plugins = \[\]/disabled_plugins = ["io.containerd.image-verifier.v1.bindir"]/' /etc/containerd/config.toml
fi

if [[ ! -f /etc/systemd/system/containerd.service ]]; then
    cat <<EOF | sudo tee /etc/systemd/system/containerd.service
[Unit]
Description=containerd container runtime
After=network.target local-fs.target
[Service]
Environment=PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
ExecStart=/usr/local/bin/containerd
Type=notify
Delegate=yes
KillMode=process
Restart=always
RestartSec=5
[Install]
WantedBy=multi-user.target
EOF
fi

sudo systemctl daemon-reload
sudo systemctl enable --now containerd

holodeck_progress "$COMPONENT" 6 6 "Verifying installation"

timeout=120
while ! sudo ctr version &>/dev/null; do
    if [[ $timeout -le 0 ]]; then
        holodeck_error 11 "$COMPONENT" "Timeout waiting for containerd" \
            "Check 'systemctl status containerd'"
    fi
    sleep 1; ((timeout--))
done

if ! holodeck_verify_containerd; then
    holodeck_error 5 "$COMPONENT" "Containerd verification failed" \
        "Check build logs and 'systemctl status containerd'"
fi

FINAL_VERSION=$(containerd --version | awk '{print $3}')

sudo mkdir -p /etc/containerd
printf '%s\n' '{
  "source": "latest",
  "repo": "'"${GIT_REPO}"'",
  "branch": "'"${TRACK_BRANCH}"'",
  "commit": "'"${SHORT_COMMIT}"'",
  "version": "'"${FINAL_VERSION}"'",
  "installed_at": "'"$(date -Iseconds)"'"
}' | sudo tee /etc/containerd/PROVENANCE.json > /dev/null

holodeck_mark_installed "$COMPONENT" "${FINAL_VERSION}"
holodeck_log "INFO" "$COMPONENT" "Successfully installed containerd from ${TRACK_BRANCH}: ${SHORT_COMMIT}"
`

// Pre-compiled templates for containerd installation.
// containerdGitCheckoutFunc defines holodeck_git_checkout_commit for the
// containerd source templates.
const containerdGitCheckoutFunc = `
# holodeck_git_checkout_commit REPO SHA DIR
# Fetches commit SHA, a full 40-character SHA-1, from REPO into a new
# repository at DIR and checks it out. Fetching by commit, not by branch or
# tag, builds exactly the commit that was resolved and recorded.
holodeck_git_checkout_commit() {
    local repo="$1" sha="$2" dir="$3" head
    if [[ ! "$sha" =~ ^[0-9a-f]{40}$ ]]; then
        holodeck_error 2 "$COMPONENT" "No resolved commit to build from ${repo}: '${sha}'"
    fi
    git init -q "$dir"
    git -C "$dir" remote add origin "$repo"
    if ! git -C "$dir" fetch -q --depth 1 origin "$sha"; then
        holodeck_error 3 "$COMPONENT" "Failed to fetch commit ${sha} from ${repo}"
    fi
    git -C "$dir" -c advice.detachedHead=false checkout -q --detach "$sha"
    head=$(git -C "$dir" rev-parse HEAD)
    if [[ "$head" != "$sha" ]]; then
        holodeck_error 5 "$COMPONENT" "Checked out ${head} from ${repo}, expected ${sha}"
    fi
}
`

// containerdFullCommitPattern matches a full git commit SHA.
var containerdFullCommitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

var (
	containerdV1Tmpl     = template.Must(template.New("containerd-v1").Parse(containerdV1Template))
	containerdGitTmpl    = template.Must(template.New("containerd-git").Parse(containerdGitTemplate))
	containerdLatestTmpl = template.Must(template.New("containerd-latest").Parse(containerdLatestTemplate))
)

// Containerd holds configuration for containerd installation.
type Containerd struct {
	// Source configuration
	Source string // "package", "git", "latest"

	// Package source fields
	Version string

	// Git source fields
	GitRepo   string
	GitRef    string
	GitCommit string // Resolved short SHA

	GitCommitSHA string // Resolved full SHA, the commit the git source builds

	// Latest source fields
	TrackBranch string
}

// NewContainerd creates a Containerd from an Environment spec.
func NewContainerd(env v1alpha1.Environment) (*Containerd, error) {
	cr := env.Spec.ContainerRuntime

	c := &Containerd{
		Source: string(cr.Source),
	}

	// Default to package source
	if c.Source == "" {
		c.Source = "package"
	}

	switch c.Source {
	case "package":
		var version string
		switch {
		case cr.Package != nil && cr.Package.Version != "":
			version = cr.Package.Version
		case cr.Version != "":
			// Legacy field support
			version = cr.Version
		default:
			version = "2.3.6" // Default
		}
		version = strings.TrimPrefix(version, "v")

		// Coerce bare-major "2" to "2.0.0" so apt/dnf gets a concrete
		// version string. Preserved from the prior major-version dispatch.
		if version == "2" {
			version = "2.0.0"
		}
		c.Version = version

	case "git":
		if cr.Git == nil {
			return nil, fmt.Errorf("git source requires 'git' configuration")
		}
		c.GitRepo = cr.Git.Repo
		c.GitRef = cr.Git.Ref
		if c.GitRepo == "" {
			c.GitRepo = "https://github.com/containerd/containerd.git"
		}

	case "latest":
		c.TrackBranch = "main"
		c.GitRepo = "https://github.com/containerd/containerd.git"
		if cr.Latest != nil {
			if cr.Latest.Track != "" {
				c.TrackBranch = cr.Latest.Track
			}
			if cr.Latest.Repo != "" {
				c.GitRepo = cr.Latest.Repo
			}
		}
	}

	return c, nil
}

// SetResolvedCommit sets the resolved git commit SHA.
func (t *Containerd) SetResolvedCommit(shortSHA string) {
	t.GitCommit = shortSHA
}

// Execute renders the appropriate template based on source.
func (t *Containerd) Execute(tpl *bytes.Buffer, env v1alpha1.Environment) error {
	var tmpl *template.Template

	switch t.Source {
	case "package", "":
		tmpl = containerdV1Tmpl
	case "git":
		// The SHA is rendered into the script. An empty one is refused by
		// the script before any fetch; refuse any other malformed value
		// here, before it reaches the script.
		if t.GitCommitSHA != "" && !containerdFullCommitPattern.MatchString(t.GitCommitSHA) {
			return fmt.Errorf("containerd: resolved commit %q is not a 40-digit lowercase hex SHA", t.GitCommitSHA)
		}
		tmpl = containerdGitTmpl
	case "latest":
		tmpl = containerdLatestTmpl
	default:
		return fmt.Errorf("unknown containerd source: %s", t.Source)
	}
	if err := tmpl.Execute(tpl, t); err != nil {
		return fmt.Errorf("failed to execute containerd template: %w", err)
	}
	return nil
}
