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
	"text/template"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
)

// containerToolkitPackageTemplate installs CTK from distribution packages.
const containerToolkitPackageTemplate = `
COMPONENT="nvidia-container-toolkit"
SOURCE="package"
CHANNEL="{{.Channel}}"
VERSION="{{.Version}}"
CONTAINER_RUNTIME="{{.ContainerRuntime}}"
ENABLE_CDI="{{.EnableCDI}}"

# Check for NVIDIA GPU hardware before attempting installation
# This allows mixed CPU/GPU clusters to work correctly
holodeck_log "INFO" "$COMPONENT" "Checking for NVIDIA GPU hardware..."
if ! lspci 2>/dev/null | grep -qi 'nvidia\|3d controller'; then
    holodeck_log "INFO" "$COMPONENT" "No NVIDIA GPU detected on this node, skipping toolkit installation"
    exit 0
fi
holodeck_log "INFO" "$COMPONENT" "NVIDIA GPU detected, proceeding with toolkit installation"

holodeck_progress "$COMPONENT" 1 4 "Checking existing installation"

# holodeck_ctk_rpm_repo installs the published DNF/YUM repository file. It
# sets gpgcheck=0 and repo_gpgcheck=1, so packages are checked through the
# signed repository metadata. Earlier holodeck versions wrote the file with
# repo_gpgcheck=0; download the published file again to replace that copy.
CTK_REPO_FILE=/etc/yum.repos.d/nvidia-container-toolkit.repo
holodeck_ctk_rpm_repo() {
    local staged
    if [[ ! -f "${CTK_REPO_FILE}" ]] || grep -qx 'repo_gpgcheck=0' "${CTK_REPO_FILE}"; then
        staged=$(mktemp)
        if ! curl -fsSL --proto '=https' --proto-redir '=https' -o "${staged}" \
            "https://nvidia.github.io/libnvidia-container/${CHANNEL}/rpm/nvidia-container-toolkit.repo"; then
            holodeck_error 3 "$COMPONENT" "Failed to download the NVIDIA Container Toolkit repository file"
        fi
        holodeck_rpm_repo_requires_signed_metadata "${staged}"
        holodeck_install_rpm_repo "${staged}" "${CTK_REPO_FILE}"
        rm -f "${staged}"
    fi
    holodeck_rpm_repo_requires_signed_metadata "${CTK_REPO_FILE}"
}

# Earlier holodeck versions wrote that file and then installed the Toolkit,
# so check an existing file before an installed Toolkit ends the script.
case "${HOLODECK_OS_FAMILY}" in
    amazon|rhel)
        if [[ -e "${CTK_REPO_FILE}" ]]; then
            holodeck_ctk_rpm_repo
        fi
        ;;
esac

# Check if NVIDIA Container Toolkit is already installed and functional
if command -v nvidia-ctk &>/dev/null; then
    INSTALLED_VERSION=$(nvidia-ctk --version 2>/dev/null | head -1 || true)
    if [[ -n "$INSTALLED_VERSION" ]]; then
        if [[ -z "$VERSION" ]] || echo "$INSTALLED_VERSION" | grep -q "$VERSION"; then
            if holodeck_verify_toolkit; then
                holodeck_log "INFO" "$COMPONENT" "Already installed: ${INSTALLED_VERSION}"
                holodeck_mark_installed "$COMPONENT" "$INSTALLED_VERSION"
                exit 0
            fi
        fi
    fi
fi

holodeck_progress "$COMPONENT" 2 4 "Adding NVIDIA repository (${CHANNEL})"

# Add NVIDIA Container Toolkit repository based on OS family
case "${HOLODECK_OS_FAMILY}" in
    debian)
        # Debian/Ubuntu: Add NVIDIA apt repository with GPG keyring
        if [[ ! -f /usr/share/keyrings/nvidia-container-toolkit-keyring.gpg ]]; then
            holodeck_retry 3 "$COMPONENT" curl -fsSL \
                https://nvidia.github.io/libnvidia-container/gpgkey | \
                sudo gpg --dearmor -o /usr/share/keyrings/nvidia-container-toolkit-keyring.gpg
        fi

        REPO_URL="https://nvidia.github.io/libnvidia-container/${CHANNEL}/deb/nvidia-container-toolkit.list"
        if [[ ! -f /etc/apt/sources.list.d/nvidia-container-toolkit.list ]]; then
            curl -s -L "$REPO_URL" | \
                sed 's#deb https://#deb [signed-by=/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg] https://#g' | \
                sudo tee /etc/apt/sources.list.d/nvidia-container-toolkit.list > /dev/null
        fi
        holodeck_retry 3 "$COMPONENT" pkg_update
        ;;

    amazon|rhel)
        # Amazon Linux / RHEL-based: Add NVIDIA dnf/yum repository
        holodeck_ctk_rpm_repo
        holodeck_retry 3 "$COMPONENT" pkg_update
        ;;

    *)
        holodeck_error 2 "$COMPONENT" \
            "Unsupported OS family: ${HOLODECK_OS_FAMILY}" \
            "Supported: debian, amazon, rhel"
        ;;
esac

holodeck_progress "$COMPONENT" 3 4 "Installing NVIDIA Container Toolkit"

if [[ -n "$VERSION" ]]; then
    case "${HOLODECK_OS_FAMILY}" in
        debian)
            holodeck_retry 3 "$COMPONENT" install_packages_with_retry \
                "nvidia-container-toolkit=${VERSION}"
            ;;
        amazon|rhel)
            holodeck_retry 3 "$COMPONENT" install_packages_with_retry \
                "nvidia-container-toolkit-${VERSION}"
            ;;
    esac
else
    holodeck_retry 3 "$COMPONENT" install_packages_with_retry \
        nvidia-container-toolkit
fi

holodeck_progress "$COMPONENT" 4 4 "Configuring runtime"
sudo nvidia-ctk runtime configure \
    --runtime="${CONTAINER_RUNTIME}" \
    --set-as-default \
    --enable-cdi="${ENABLE_CDI}"

# Verify CNI configuration is preserved after nvidia-ctk
if [[ "${CONTAINER_RUNTIME}" == "containerd" ]]; then
    if ! sudo grep -q 'bin_dir = "/opt/cni/bin"' /etc/containerd/config.toml 2>/dev/null; then
        holodeck_log "INFO" "$COMPONENT" "Restoring CNI paths"
        sudo sed -i '/\[plugins."io.containerd.grpc.v1.cri".cni\]/,/\[/{s|bin_dir = .*|bin_dir = "/opt/cni/bin"|g}' \
            /etc/containerd/config.toml
    fi
fi

sudo systemctl restart "${CONTAINER_RUNTIME}"

# Write provenance
FINAL_VERSION=$(nvidia-ctk --version 2>/dev/null | head -1 || echo "installed")
sudo mkdir -p /etc/nvidia-container-toolkit
printf '%s\n' '{
  "source": "package",
  "channel": "'"${CHANNEL}"'",
  "version": "'"${FINAL_VERSION}"'",
  "installed_at": "'"$(date -Iseconds)"'"
}' | sudo tee /etc/nvidia-container-toolkit/PROVENANCE.json > /dev/null

holodeck_mark_installed "$COMPONENT" "$FINAL_VERSION"
holodeck_log "INFO" "$COMPONENT" "Successfully installed from package: ${FINAL_VERSION}"
`

// containerToolkitGitTemplate installs CTK from a git ref via GHCR or source.
const containerToolkitGitTemplate = `
COMPONENT="nvidia-container-toolkit"
SOURCE="git"
GIT_REPO="{{.GitRepo}}"
GIT_REF="{{.GitRef}}"
GIT_COMMIT="{{.GitCommit}}"
GIT_COMMIT_SHA="{{.GitCommitSHA}}"
IMAGE_DIGEST="{{.ImageDigest}}"
CONTAINER_RUNTIME="{{.ContainerRuntime}}"
ENABLE_CDI="{{.EnableCDI}}"

# holodeck_ctk_image_packages DIGEST COMMIT WORK_DIR FORMAT ARCH
# Pulls ghcr.io/nvidia/container-toolkit@DIGEST, checks that the image was
# built from COMMIT, the full commit SHA, and sets CTK_PACKAGES to the libnvidia-container and
# nvidia-container-toolkit packages in it for FORMAT (deb or rpm) and ARCH.
# The image is pulled only by digest, never by tag. Returns 1 when DIGEST
# is empty or the image cannot be pulled; the caller then builds from source.
holodeck_ctk_image_packages() {
    local digest="$1" commit="$2" work="$3" format="$4" arch="$5"
    local image cli="" candidate carrier built="" name pattern
    local -a found
    CTK_PACKAGES=()
    if [[ -z "$digest" ]]; then
        holodeck_log "INFO" "$COMPONENT" "No git.imageDigest set; building from source"
        return 1
    fi
    image="ghcr.io/nvidia/container-toolkit@${digest}"
    for candidate in docker podman; do
        if command -v "$candidate" >/dev/null 2>&1 && sudo "$candidate" pull "$image"; then
            cli="$candidate"
            break
        fi
    done
    if [[ -z "$cli" ]]; then
        holodeck_log "WARN" "$COMPONENT" "Could not pull ${image}; building from source"
        return 1
    fi
    if ! carrier=$(sudo "$cli" create "$image") || [[ -z "$carrier" ]]; then
        holodeck_error 12 "$COMPONENT" "Could not create a container from ${image}"
    fi
    if ! sudo "$cli" cp "${carrier}:/artifacts" "${work}/"; then
        sudo "$cli" rm "$carrier" >/dev/null 2>&1 || true
        holodeck_error 12 "$COMPONENT" "Could not copy /artifacts from ${image}"
    fi
    sudo "$cli" rm "$carrier" >/dev/null 2>&1 || true
    if [[ -f "${work}/artifacts/manifest.txt" ]]; then
        built=$(sed -n 's/^#GIT_COMMIT=//p' "${work}/artifacts/manifest.txt" | head -n 1)
    fi
    if [[ -z "$built" || -z "$commit" || "$built" != "$commit" ]]; then
        holodeck_error 12 "$COMPONENT" "${image} was built from commit '${built}', expected ${commit}"
    fi
    for name in libnvidia-container1 libnvidia-container-tools nvidia-container-toolkit-base nvidia-container-toolkit; do
        if [[ "$format" == "deb" ]]; then
            pattern="${name}_*_${arch}.deb"
        else
            pattern="${name}-[0-9]*.${arch}.rpm"
        fi
        mapfile -t found < <(find "${work}/artifacts/packages" -type f -name "$pattern" 2>/dev/null)
        if [[ ${#found[@]} -ne 1 ]]; then
            holodeck_error 12 "$COMPONENT" "Expected one ${pattern} in ${image}, found ${#found[@]}"
        fi
        CTK_PACKAGES+=("${found[0]}")
    done
}

holodeck_progress "$COMPONENT" 1 5 "Checking existing installation"

# Check if already installed with this commit
if command -v nvidia-ctk &>/dev/null; then
    if [[ -f /etc/nvidia-container-toolkit/PROVENANCE.json ]]; then
        if command -v jq &>/dev/null; then
            INSTALLED_COMMIT=$(jq -r '.commit // empty' /etc/nvidia-container-toolkit/PROVENANCE.json)
            if [[ "$INSTALLED_COMMIT" == "$GIT_COMMIT" ]]; then
                if holodeck_verify_toolkit; then
                    holodeck_log "INFO" "$COMPONENT" "Already installed from commit: ${GIT_COMMIT}"
                    exit 0
                fi
            fi
        else
            holodeck_log "WARN" "$COMPONENT" "jq not found; skipping provenance check"
        fi
    fi
fi

holodeck_progress "$COMPONENT" 2 5 "Checking for a pre-built toolkit image"

WORK_DIR=$(mktemp -d)
trap 'rm -rf "$WORK_DIR"' EXIT

if [[ -f /etc/debian_version ]]; then
    CTK_PACKAGE_FORMAT="deb"
    CTK_PACKAGE_ARCH=$(dpkg --print-architecture)
else
    CTK_PACKAGE_FORMAT="rpm"
    CTK_PACKAGE_ARCH=$(uname -m)
fi

if holodeck_ctk_image_packages "${IMAGE_DIGEST}" "${GIT_COMMIT_SHA}" "${WORK_DIR}" "${CTK_PACKAGE_FORMAT}" "${CTK_PACKAGE_ARCH}"; then
    holodeck_progress "$COMPONENT" 4 5 "Installing packages from the toolkit image"

    holodeck_log "INFO" "$COMPONENT" "Installing: ${CTK_PACKAGES[*]##*/}"
    if [[ "${CTK_PACKAGE_FORMAT}" == "deb" ]]; then
        sudo dpkg -i "${CTK_PACKAGES[@]}"
    else
        sudo rpm -Uvh "${CTK_PACKAGES[@]}"
    fi

    GHCR_DIGEST="${IMAGE_DIGEST}"
else
    holodeck_progress "$COMPONENT" 3 5 "Cloning repository"

    # Validate repository URL (security: only allow GitHub URLs)
    if [[ -z "${GIT_REPO}" ]]; then
        holodeck_log "ERROR" "$COMPONENT" "GIT_REPO is empty; refusing to clone"
        exit 1
    fi
    if [[ "${GIT_REPO}" != https://github.com/* && "${GIT_REPO}" != git@github.com:* ]]; then
        holodeck_log "ERROR" "$COMPONENT" "GIT_REPO must be a GitHub URL: ${GIT_REPO}"
        exit 1
    fi

    if ! git clone --depth 1 "${GIT_REPO}" "${WORK_DIR}/src"; then
        holodeck_log "ERROR" "$COMPONENT" "Failed to clone repository ${GIT_REPO}"
        exit 1
    fi
    cd "${WORK_DIR}/src" || {
        holodeck_log "ERROR" "$COMPONENT" "Failed to enter source directory"
        exit 1
    }
    if ! git fetch --depth 1 origin "${GIT_REF}"; then
        holodeck_log "ERROR" "$COMPONENT" "Failed to fetch git ref ${GIT_REF}"
        exit 1
    fi
    if ! git checkout FETCH_HEAD; then
        holodeck_log "ERROR" "$COMPONENT" "Failed to checkout FETCH_HEAD"
        exit 1
    fi

    holodeck_progress "$COMPONENT" 4 5 "Building from source"

    # Install build dependencies - need recent Go version
    install_packages_with_retry make curl

    # Allow override via env var; default to known-good version
    GO_VERSION="${NVIDIA_CTK_GO_VERSION:-1.23.4}"

    # Detect architecture for Go download
    GO_ARCH="$(uname -m)"
    case "${GO_ARCH}" in
        x86_64|amd64)  GO_ARCH="amd64" ;;
        aarch64|arm64) GO_ARCH="arm64" ;;
        ppc64le)       GO_ARCH="ppc64le" ;;
        s390x)         GO_ARCH="s390x" ;;
        *)
            holodeck_log "ERROR" "$COMPONENT" "Unsupported architecture: ${GO_ARCH}"
            exit 1
            ;;
    esac

    # Install Go from official tarball (apt version is too old)
    if ! command -v /usr/local/go/bin/go &>/dev/null; then
        holodeck_log "INFO" "$COMPONENT" "Installing Go ${GO_VERSION} (${GO_ARCH})"
        curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz" | \
            sudo tar -C /usr/local -xzf -
    fi
    export PATH="/usr/local/go/bin:$PATH"
    export GOTOOLCHAIN=auto

    # Build command binaries
    if ! make cmds; then
        holodeck_log "ERROR" "$COMPONENT" "Failed to build command binaries with 'make cmds'"
        exit 1
    fi

    # Install binaries
    sudo install -m 755 nvidia-ctk /usr/local/bin/
    sudo install -m 755 nvidia-cdi-hook /usr/local/bin/
    # Install additional binaries if they exist
    for bin in nvidia-container-runtime nvidia-container-runtime-hook; do
        if [[ -f "$bin" ]]; then
            sudo install -m 755 "$bin" /usr/local/bin/
        fi
    done

    GHCR_DIGEST="source-build"
fi

# Ensure nvidia-container-runtime exists (newer toolkit versions may not
# build it as a separate binary). Create a symlink so container runtimes
# can find it at the expected path.
if ! command -v nvidia-container-runtime &>/dev/null; then
    holodeck_log "INFO" "$COMPONENT" "Creating nvidia-container-runtime symlink from nvidia-ctk"
    CTK_PATH=$(command -v nvidia-ctk)
    sudo ln -sf "$CTK_PATH" "$(dirname "$CTK_PATH")/nvidia-container-runtime"
fi
# nvidia-ctk runtime configure hardcodes /usr/bin/nvidia-container-runtime in
# the container runtime config. Ensure a binary or symlink exists there even
# when the actual binary was installed elsewhere (e.g. /usr/local/bin from
# a source build).
if [[ ! -f /usr/bin/nvidia-container-runtime ]]; then
    RUNTIME_SRC=$(command -v nvidia-container-runtime 2>/dev/null || command -v nvidia-ctk)
    holodeck_log "INFO" "$COMPONENT" "Symlinking ${RUNTIME_SRC} -> /usr/bin/nvidia-container-runtime"
    sudo ln -sf "$RUNTIME_SRC" /usr/bin/nvidia-container-runtime
fi

holodeck_progress "$COMPONENT" 5 5 "Configuring runtime"

sudo nvidia-ctk runtime configure \
    --runtime="${CONTAINER_RUNTIME}" \
    --set-as-default \
    --enable-cdi="${ENABLE_CDI}"

# Verify CNI configuration is preserved after nvidia-ctk
if [[ "${CONTAINER_RUNTIME}" == "containerd" ]]; then
    if ! sudo grep -q 'bin_dir = "/opt/cni/bin"' /etc/containerd/config.toml 2>/dev/null; then
        holodeck_log "INFO" "$COMPONENT" "Restoring CNI paths"
        sudo sed -i '/\[plugins."io.containerd.grpc.v1.cri".cni\]/,/\[/{s|bin_dir = .*|bin_dir = "/opt/cni/bin"|g}' \
            /etc/containerd/config.toml
    fi
fi

sudo systemctl restart "${CONTAINER_RUNTIME}"

# Verify
if ! holodeck_verify_toolkit; then
    holodeck_error 12 "$COMPONENT" \
        "NVIDIA Container Toolkit verification failed after git install" \
        "Check build logs and ${CONTAINER_RUNTIME} configuration"
fi

# Write provenance
FINAL_VERSION=$(nvidia-ctk --version 2>/dev/null | head -1 || echo "${GIT_COMMIT}")
sudo mkdir -p /etc/nvidia-container-toolkit
printf '%s\n' '{
  "source": "git",
  "repo": "'"${GIT_REPO}"'",
  "ref": "'"${GIT_REF}"'",
  "commit": "'"${GIT_COMMIT}"'",
  "ghcr_digest": "'"${GHCR_DIGEST}"'",
  "installed_at": "'"$(date -Iseconds)"'"
}' | sudo tee /etc/nvidia-container-toolkit/PROVENANCE.json > /dev/null

holodeck_mark_installed "$COMPONENT" "${GIT_COMMIT}"
holodeck_log "INFO" "$COMPONENT" "Successfully installed from git: ${GIT_COMMIT}"
`

// containerToolkitLatestTemplate tracks a branch at provision time.
const containerToolkitLatestTemplate = `
COMPONENT="nvidia-container-toolkit"
SOURCE="latest"
GIT_REPO="{{.GitRepo}}"
TRACK_BRANCH="{{.TrackBranch}}"
CONTAINER_RUNTIME="{{.ContainerRuntime}}"
ENABLE_CDI="{{.EnableCDI}}"

holodeck_progress "$COMPONENT" 1 5 "Resolving latest commit on ${TRACK_BRANCH}"

# Validate repository URL (security: only allow GitHub URLs)
if [[ -z "${GIT_REPO}" ]]; then
    holodeck_log "ERROR" "$COMPONENT" "GIT_REPO is empty; refusing to continue"
    exit 1
fi
if [[ "${GIT_REPO}" != https://github.com/* && "${GIT_REPO}" != git@github.com:* ]]; then
    holodeck_log "ERROR" "$COMPONENT" "GIT_REPO must be a GitHub URL: ${GIT_REPO}"
    exit 1
fi

# Resolve branch to latest commit
if ! LATEST_COMMIT=$(git ls-remote "${GIT_REPO}" "refs/heads/${TRACK_BRANCH}" | cut -f1); then
    holodeck_log "ERROR" "$COMPONENT" "Failed to resolve latest commit from ${GIT_REPO} branch ${TRACK_BRANCH}"
    exit 1
fi
if [[ -z "$LATEST_COMMIT" ]]; then
    holodeck_log "ERROR" "$COMPONENT" "No commit found for branch ${TRACK_BRANCH} in ${GIT_REPO}"
    exit 1
fi
SHORT_COMMIT="${LATEST_COMMIT:0:8}"

holodeck_log "INFO" "$COMPONENT" "Tracking ${TRACK_BRANCH} at ${SHORT_COMMIT}"

# Check if already at latest
if command -v nvidia-ctk &>/dev/null; then
    if [[ -f /etc/nvidia-container-toolkit/PROVENANCE.json ]]; then
        if command -v jq &>/dev/null; then
            INSTALLED_COMMIT=$(jq -r '.commit // empty' /etc/nvidia-container-toolkit/PROVENANCE.json)
            if [[ "$INSTALLED_COMMIT" == "$SHORT_COMMIT" ]]; then
                if holodeck_verify_toolkit; then
                    holodeck_log "INFO" "$COMPONENT" "Already at latest: ${SHORT_COMMIT}"
                    exit 0
                fi
            fi
        else
            holodeck_log "WARN" "$COMPONENT" "jq not found; skipping provenance check"
        fi
    fi
fi

# A tracked branch has no image digest to pin, so build from source.
WORK_DIR=$(mktemp -d)
trap 'rm -rf "$WORK_DIR"' EXIT

holodeck_progress "$COMPONENT" 3 5 "Cloning repository"

if ! git clone --depth 1 --branch "${TRACK_BRANCH}" "${GIT_REPO}" "${WORK_DIR}/src"; then
    holodeck_log "ERROR" "$COMPONENT" "Failed to clone ${GIT_REPO} branch ${TRACK_BRANCH}"
    exit 1
fi
cd "${WORK_DIR}/src" || {
    holodeck_log "ERROR" "$COMPONENT" "Failed to enter source directory"
    exit 1
}

holodeck_progress "$COMPONENT" 4 5 "Building from source"

# Install build dependencies - need recent Go version
install_packages_with_retry make curl

# Allow override via env var; default to known-good version
GO_VERSION="${NVIDIA_CTK_GO_VERSION:-1.23.4}"

# Detect architecture for Go download
GO_ARCH="$(uname -m)"
case "${GO_ARCH}" in
    x86_64|amd64)  GO_ARCH="amd64" ;;
    aarch64|arm64) GO_ARCH="arm64" ;;
    ppc64le)       GO_ARCH="ppc64le" ;;
    s390x)         GO_ARCH="s390x" ;;
    *)
        holodeck_log "ERROR" "$COMPONENT" "Unsupported architecture: ${GO_ARCH}"
        exit 1
        ;;
esac

# Install Go from official tarball (apt version is too old)
if ! command -v /usr/local/go/bin/go &>/dev/null; then
    holodeck_log "INFO" "$COMPONENT" "Installing Go ${GO_VERSION} (${GO_ARCH})"
    curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz" | \
        sudo tar -C /usr/local -xzf -
fi
export PATH="/usr/local/go/bin:$PATH"
export GOTOOLCHAIN=auto

# Build command binaries
if ! make cmds; then
    holodeck_log "ERROR" "$COMPONENT" "Failed to build command binaries with 'make cmds'"
    exit 1
fi

# Install binaries
sudo install -m 755 nvidia-ctk /usr/local/bin/
sudo install -m 755 nvidia-cdi-hook /usr/local/bin/
# Install additional binaries if they exist
for bin in nvidia-container-runtime nvidia-container-runtime-hook; do
    if [[ -f "$bin" ]]; then
        sudo install -m 755 "$bin" /usr/local/bin/
    fi
done

GHCR_DIGEST="source-build"

# Ensure nvidia-container-runtime exists (newer toolkit versions may not
# build it as a separate binary). Create a symlink so container runtimes
# can find it at the expected path.
if ! command -v nvidia-container-runtime &>/dev/null; then
    holodeck_log "INFO" "$COMPONENT" "Creating nvidia-container-runtime symlink from nvidia-ctk"
    CTK_PATH=$(command -v nvidia-ctk)
    sudo ln -sf "$CTK_PATH" "$(dirname "$CTK_PATH")/nvidia-container-runtime"
fi
# nvidia-ctk runtime configure hardcodes /usr/bin/nvidia-container-runtime in
# the container runtime config. Ensure a binary or symlink exists there even
# when the actual binary was installed elsewhere (e.g. /usr/local/bin from
# a source build).
if [[ ! -f /usr/bin/nvidia-container-runtime ]]; then
    RUNTIME_SRC=$(command -v nvidia-container-runtime 2>/dev/null || command -v nvidia-ctk)
    holodeck_log "INFO" "$COMPONENT" "Symlinking ${RUNTIME_SRC} -> /usr/bin/nvidia-container-runtime"
    sudo ln -sf "$RUNTIME_SRC" /usr/bin/nvidia-container-runtime
fi

holodeck_progress "$COMPONENT" 5 5 "Configuring runtime"

sudo nvidia-ctk runtime configure \
    --runtime="${CONTAINER_RUNTIME}" \
    --set-as-default \
    --enable-cdi="${ENABLE_CDI}"

if [[ "${CONTAINER_RUNTIME}" == "containerd" ]]; then
    if ! sudo grep -q 'bin_dir = "/opt/cni/bin"' /etc/containerd/config.toml 2>/dev/null; then
        holodeck_log "INFO" "$COMPONENT" "Restoring CNI paths"
        sudo sed -i '/\[plugins."io.containerd.grpc.v1.cri".cni\]/,/\[/{s|bin_dir = .*|bin_dir = "/opt/cni/bin"|g}' \
            /etc/containerd/config.toml
    fi
fi

sudo systemctl restart "${CONTAINER_RUNTIME}"

if ! holodeck_verify_toolkit; then
    holodeck_error 12 "$COMPONENT" \
        "NVIDIA Container Toolkit verification failed" \
        "Check build logs and ${CONTAINER_RUNTIME} configuration"
fi

FINAL_VERSION=$(nvidia-ctk --version 2>/dev/null | head -1 || echo "${SHORT_COMMIT}")
sudo mkdir -p /etc/nvidia-container-toolkit
printf '%s\n' '{
  "source": "latest",
  "repo": "'"${GIT_REPO}"'",
  "branch": "'"${TRACK_BRANCH}"'",
  "commit": "'"${SHORT_COMMIT}"'",
  "ghcr_digest": "'"${GHCR_DIGEST}"'",
  "installed_at": "'"$(date -Iseconds)"'"
}' | sudo tee /etc/nvidia-container-toolkit/PROVENANCE.json > /dev/null

holodeck_mark_installed "$COMPONENT" "${SHORT_COMMIT}"
holodeck_log "INFO" "$COMPONENT" "Successfully installed from ${TRACK_BRANCH}: ${SHORT_COMMIT}"
`

var (
	ctkPackageTmpl = template.Must(template.New("ctk-package").Parse(containerToolkitPackageTemplate))
	ctkGitTmpl     = template.Must(template.New("ctk-git").Parse(containerToolkitGitTemplate))
	ctkLatestTmpl  = template.Must(template.New("ctk-latest").Parse(containerToolkitLatestTemplate))
)

// ContainerToolkit holds configuration for NVIDIA Container Toolkit installation.
type ContainerToolkit struct {
	ContainerRuntime string
	EnableCDI        bool

	// Source configuration
	Source       string // "package", "git", "latest"
	Version      string // For package source
	Channel      string // stable/experimental
	GitRepo      string
	GitRef       string
	GitCommit    string // Resolved short SHA
	GitCommitSHA string // Resolved full SHA
	ImageDigest  string // Packaging image digest for git source
	TrackBranch  string // For latest source
}

// NewContainerToolkit creates a ContainerToolkit from an Environment spec.
func NewContainerToolkit(env v1alpha1.Environment) (*ContainerToolkit, error) {
	runtime := string(env.Spec.ContainerRuntime.Name)
	if runtime == "" {
		runtime = "containerd"
	}

	nct := env.Spec.NVIDIAContainerToolkit

	ctk := &ContainerToolkit{
		ContainerRuntime: runtime,
		EnableCDI:        nct.EnableCDI,
		Source:           string(nct.Source),
	}

	// Default to package source
	if ctk.Source == "" {
		ctk.Source = "package"
	}

	switch ctk.Source {
	case "package":
		if nct.Package != nil {
			ctk.Version = nct.Package.Version
			ctk.Channel = nct.Package.Channel
		} else if nct.Version != "" {
			// Legacy field support
			ctk.Version = nct.Version
		}
		if ctk.Channel == "" {
			ctk.Channel = "stable"
		}

	case "git":
		if nct.Git == nil {
			return nil, fmt.Errorf("git source requires 'git' configuration")
		}
		if err := nct.Git.ValidateImageDigest(); err != nil {
			return nil, fmt.Errorf("nvidia container toolkit: %w", err)
		}
		ctk.GitRepo = nct.Git.Repo
		ctk.GitRef = nct.Git.Ref
		ctk.ImageDigest = nct.Git.ImageDigest
		if ctk.GitRepo == "" {
			ctk.GitRepo = "https://github.com/NVIDIA/nvidia-container-toolkit.git"
		}

	case "latest":
		ctk.TrackBranch = "main"
		ctk.GitRepo = "https://github.com/NVIDIA/nvidia-container-toolkit.git"
		if nct.Latest != nil {
			if nct.Latest.Track != "" {
				ctk.TrackBranch = nct.Latest.Track
			}
			if nct.Latest.Repo != "" {
				ctk.GitRepo = nct.Latest.Repo
			}
		}
	}

	return ctk, nil
}

// ctkFullCommitPattern matches a full git commit SHA.
var ctkFullCommitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// SetResolvedCommit sets the resolved git commit SHA.
func (t *ContainerToolkit) SetResolvedCommit(shortSHA string) {
	t.GitCommit = shortSHA
}

// Execute renders the appropriate template based on source.
func (t *ContainerToolkit) Execute(tpl *bytes.Buffer, env v1alpha1.Environment) error {
	var tmpl *template.Template

	switch t.Source {
	case "package", "":
		tmpl = ctkPackageTmpl
	case "git":
		// The image check compares the full SHA, and the value is
		// rendered into the script: accept only a full lowercase SHA.
		if (t.ImageDigest != "" || t.GitCommitSHA != "") && !ctkFullCommitPattern.MatchString(t.GitCommitSHA) {
			return fmt.Errorf("nvidia container toolkit: resolved commit %q is not a 40-digit lowercase hex SHA", t.GitCommitSHA)
		}
		tmpl = ctkGitTmpl
	case "latest":
		tmpl = ctkLatestTmpl
	default:
		return fmt.Errorf("unknown CTK source: %s", t.Source)
	}

	if err := tmpl.Execute(tpl, t); err != nil {
		return fmt.Errorf("failed to execute container-toolkit template: %w", err)
	}

	return nil
}
