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
# DEST is examined as root, since the calling user may not be able to search
# its directory. sudo exits 1 when it refuses a command, as a false test
# does, so each check prints what it found; a check that fails or prints
# nothing known stops the install. An existing DEST is kept when it matches
# SHA256 with root ownership and mode 0755. It is replaced only when it
# matches SHA256 or one of the space-separated PREVIOUS_SHA256 digests, the
# releases earlier holodeck versions installed. Any other file, or one whose
# digest cannot be computed, stops the install, so a runtime holodeck did not
# install is never overwritten. A missing directory for DEST is created with
# mode 0755; an existing one keeps its mode.
holodeck_install_runc() {
    local url="$1" want="$2" prev="$3" dest="$4" work="$5"
    local kind have staged dir
    kind=$(sudo sh -c 'if [ -L "$1" ]; then echo link; elif [ -f "$1" ]; then echo file; elif [ -e "$1" ]; then echo other; else echo none; fi' sh "$dest") || kind=""
    case "$kind" in
        none|file) ;;
        link|other)
            holodeck_error 5 "$COMPONENT" "${dest} exists and is not a regular file" \
                "Remove ${dest}, then rerun the installer"
            ;;
        *)
            holodeck_error 5 "$COMPONENT" "Cannot examine ${dest} as root" \
                "Check that the provisioning user can run sh with sudo, then rerun"
            ;;
    esac
    if [[ "$kind" == file ]]; then
        if ! have=$(sudo sha256sum "$dest") || [[ ! "${have%% *}" =~ ^[0-9a-f]{64}$ ]]; then
            holodeck_error 5 "$COMPONENT" "Cannot compute the sha256 of ${dest}" \
                "Check that root can read ${dest}, or move it aside, then rerun"
        fi
        have="${have%% *}"
        if [[ "$have" == "$want" ]] && \
           [[ "$(sudo stat -c '%u:%g:%a' "$dest")" == "$(sudo id -u):$(sudo id -g):755" ]]; then
            holodeck_log "INFO" "$COMPONENT" "runc at ${dest} matches sha256 ${want}"
            return 0
        fi
        if [[ "$have" != "$want" ]] && [[ " ${prev} " != *" ${have} "* ]]; then
            holodeck_error 5 "$COMPONENT" "Unexpected runc at ${dest} (sha256 ${have}): not a runc release holodeck recognizes" \
                "Holodeck replaces only the runc release binaries that earlier holodeck versions installed; move ${dest} aside, then rerun"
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
    dir=$(dirname "$dest")
    kind=$(sudo sh -c 'if [ -d "$1" ]; then echo dir; elif [ -e "$1" ] || [ -L "$1" ]; then echo other; else echo none; fi' sh "$dir") || kind=""
    case "$kind" in
        dir) ;;
        none) sudo install -d -m 0755 "$dir" ;;
        other)
            holodeck_error 5 "$COMPONENT" "${dir} exists and is not a directory" \
                "Move ${dir} aside, then rerun the installer"
            ;;
        *)
            holodeck_error 5 "$COMPONENT" "Cannot examine ${dir} as root" \
                "Check that the provisioning user can run sh with sudo, then rerun"
            ;;
    esac
    sudo install -m 0755 "$staged" "${dest}.holodeck-new"
    sudo mv -f "${dest}.holodeck-new" "$dest"
    holodeck_log "INFO" "$COMPONENT" "Installed runc at ${dest} (sha256 ${want})"
}

# holodeck_install_pinned_runc
# Installs runc 1.6.1 at /usr/local/sbin/runc with holodeck_install_runc. The
# digests come from the runc.sha256sum file of each release. Holodeck v0.2.8
# to v0.2.14 installed the latest runc release when they ran and later
# versions installed 1.2.3, all at the same path, so every stable release
# from 1.2.3 on is replaced.
holodeck_install_pinned_runc() {
    local version="1.6.1" arch column want previous
    case "$(uname -m)" in
        x86_64|amd64)
            arch="amd64"
            column=2
            want="6365b6142b042ad76e8bee7e9d2e55713f6ff67e7a764590257fc70b1a63fac8"
            ;;
        aarch64|arm64)
            arch="arm64"
            column=3
            want="ee5749fa3e7478e8579c4c74db8d83f1a3636ce89f9527a83b573b468ab6eca5"
            ;;
        *)
            holodeck_error 2 "$COMPONENT" "No pinned runc release for $(uname -m)"
            ;;
    esac
    # Each stable runc release from 1.2.3 before 1.6.1: version, amd64
    # sha256, arm64 sha256.
    previous=$(awk -v column="$column" '{ printf "%s%s", sep, $column; sep = " " }' <<'RUNC_RELEASES'
1.2.3 e6e8c8049b1910fce58fa68c057aaa5f42cee2a73834df5e59e5da7612d2739d 4ef19ab21ce1ae5a01e1d3fa5b005e45cdf59f5d3ab32541c9e262cb2b2d3451
1.2.4 e83565aa78ec8f52a4d2b4eb6c4ca262b74c5f6770c1f43670c3029c20175502 285f6c4c3de1d78d9f536a0299ae931219527b2ebd9ad89df5a1072896b7e82a
1.2.5 fbd851fce6a8e0d67a9d184ea544c2abf67c9fd29b80fcc1adf67dfe9eb036a1 bfc6575f4c601740539553b639ad6f635c23f76695ed484171bd864df6a23f76
1.2.6 0774f49d1b1eebb5849e644db5e4dc6f2b06cee05f13b3d17d5d6ba62d6f2ebc 12c612e2ebe6ca198de676ce75ed557e79fe6109032209bb8e25166c967fe170
1.2.7 7c6564ab7b562a275778e59dd6bd43404768e5462e31cbac6b15e36e14693ca8 b540e52e2e2d285b7ac9336d788195eb832292e4aa311dbd936ff7e8514e6cb7
1.2.8 09d2b25f31d3a819c97854c223ff9b36be7fdb0ce57fec709af499e1e19e8e89 7c463d49d83f2da9f5ba6db395600c8da6c5445fd4597c2de8e8b0f82eb1bebb
1.2.9 b21fda1d5a1510b19c3f6fb43ecb3a92887654a9d0c2b64e84b8b08f24ff0e30 c155ae4716480be73a1c3bbedfa23df179800ba39ca83eb59f5b1b9b72a7ecbd
1.3.0 028986516ab5646370edce981df2d8e8a8d12188deaf837142a02097000ae2f2 85c5e4e4f72e442c8c17bac07527cd4f961ee48e4f2b71797f7533c94f4a52b9
1.3.1 53bfce31ca047e537e0767b21c9d529d4b5b3e1cb9c590ca81654f9a5615d80d e531c276312ec701be7edf2b998ac4220c858d02d274bef5546945964792d074
1.3.2 e7a8e30bd6d248f494aae9163521ff4eb112a30602ac56ada0871e3531269c2d 06fbccb4528ecd490f3f333d6dcf22c876bd72a024813a0c0a46312121f4c5fd
1.3.3 8781ab9f71c12f314d21c8e85f13ca1a82d90cf475aa5131a7b543fcc5487543 3c9a8e9e6dafd00db61f4611692447ebab4a56388bae4f82192aed67b66df712
1.3.4 5966ca40b6187b30e33bfc299c5f1fe72e8c1aa01cf3fefdadf391668f47f103 d6dcab36d1b6af1b72c7f0662e5fcf446a291271ba6006532b95c4144e19d428
1.3.5 66fa8390be8fb3b23dfbb60c767368bb5b51f1acfa88692bbff1a82953d4d9e9 bd843d75a788e612c9df286b1fa519a44fcbb7a7b8d01e2268431433cc7c718c
1.3.6 3f3921dbbee7723e9868f97e88e51ffc910206e3ba55646e74d93d24ea76023c 6be27a061ef89bb14c6cb495405bba80f46cea213b8f79378a6086b1bac6b747
1.3.7 3c8d24628a006cf52d8791cf8c4586f3a0cb7e29bed8ae4264aca3cb1edb972d 9edac6cba77b34d955bcdbf7001a1193f8964b255f0a7cf06ced3adf11f7cc00
1.4.0 c5d4995c5aec204d7e1827d9d9a6b45042602736f7f415f484252e576dcdac28 2adbeed4c751d6f2201c642ed06269ff4370fcc4165abd3f323e19c653716c31
1.4.1 b6d50dad89a420cafcdc0eebf4bed132a45b161d5bc1ba4ddd8cc4422d24a983 80d5757c46152c35151621cf394ee08cec881716169d0fdd40f9ce124d3c85f5
1.4.2 ac8a90f9e225bb9322189937b230cdc5478d5753f0e31e1bda98a5cf06bd9539 ea54032310588e115633aa2f4bba8bf9500257f657e1deca88df5778775138db
1.4.3 f6ae8efc0fa40079e1475e97cbe9d1bd3f106a28d6af78a11d9f1bd565515e60 633301e2e32f8a5ad54031aab4901eb00308bec677dd15faa2751e8f9dab5ca4
1.4.4 378e4c545dee19f310bf470fae5b4d1362d740f3f10a5eb6f788ca392c4592de c8a884f3d884664feef2ad227d980f28963798b61c9351a1882b7a675393403f
1.4.5 22e59962a5735051866690cbc71ccfd529dbbd35d912078b4f3bc313435f1b41 f5ff61e55b266cfeff005d3a12878a420a167151cc2303fa29ae1d52e0b3991e
1.5.0 0363e69bebd3a027d1239364ab9b4f4873f6bc4e7a7878e94b4ea59f08551297 1f6d8c553add066a6aaf838d3172d4c5ed3c6b065b6f7eed2f4a4aa4af261e59
1.5.1 177df879d50c913eb205e898d5c1c05a18f574053c0ce5524c471208eaf06f6f ca70e7dbd6616ca782a59b5d3ac86909123fdaa9fa3f89dcf29051c70eee7ce9
1.5.2 599f6f94ff8c5057241eff0d54c3c74f95c34935b6457b33fe545defc61e9488 d10ecae898361832a059be2089bab92d158aec54661b18ed7346ed79628b46b0
1.5.3 50dcc0b257d724fe07f3852c2dda52340223f038227c7572644eec870741223e 07b52aee923cc432c38fe4fb6809a08fc6471994efed650af3635350588a20be
1.5.4 cb3340bc6f990d86cb1bd0167f2e74fdf0c035238adac367960f623838f95a1c bfe0d025eef4c1da81e025e8cca5cc542063ae166d0c870fa63ebee640ca8124
1.6.0 84da88622bbfa6dcccf52262ef52e81847ff5831190be71fdc7db1358bd199a4 604f08e0fabd63a58853210cee48f1edd16aa79bbef15a1a7d8f07f9f4fe2f72
RUNC_RELEASES
)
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
