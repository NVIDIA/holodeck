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

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
)

const CommonFunctions = `

export HOLODECK_ENVIRONMENT=true

# === OS FAMILY DETECTION ===
# Detect OS family and set appropriate package manager
detect_os_family() {
    if [[ -f /etc/os-release ]]; then
        . /etc/os-release
        case "${ID}" in
            ubuntu|debian)
                echo "debian"
                ;;
            amzn|amazon)
                echo "amazon"
                ;;
            rocky|rhel|centos|fedora|almalinux)
                echo "rhel"
                ;;
            *)
                # Try to detect from ID_LIKE
                case "${ID_LIKE}" in
                    *debian*|*ubuntu*)
                        echo "debian"
                        ;;
                    *rhel*|*fedora*|*centos*)
                        echo "rhel"
                        ;;
                    *)
                        echo "unknown"
                        ;;
                esac
                ;;
        esac
    else
        echo "unknown"
    fi
}

export HOLODECK_OS_FAMILY=$(detect_os_family)

# Map Amazon Linux version to compatible Fedora version for Docker repos.
# Docker doesn't provide Amazon Linux packages, so we use Fedora packages.
# This mapping ensures compatibility as new AL versions are released.
get_amzn_fedora_version() {
    if [[ -f /etc/os-release ]]; then
        . /etc/os-release
        if [[ "${ID}" == "amzn" ]]; then
            case "${VERSION_ID}" in
                2023)
                    # Amazon Linux 2023 is based on Fedora 34-36, but Docker
                    # packages work best with Fedora 39 (tested and stable)
                    echo "39"
                    ;;
                2024*)
                    # Amazon Linux 2024 (when released) should use Fedora 40+
                    echo "40"
                    ;;
                2)
                    # Amazon Linux 2 is based on RHEL 7/CentOS 7
                    # Use Fedora 35 which has compatible glibc
                    echo "35"
                    ;;
                *)
                    # Default to latest known working version
                    echo "39"
                    ;;
            esac
        fi
    fi
}

export HOLODECK_AMZN_FEDORA_VERSION=$(get_amzn_fedora_version)

# Set environment variables based on OS family
case "${HOLODECK_OS_FAMILY}" in
    debian)
        export DEBIAN_FRONTEND=noninteractive
        export HOLODECK_PKG_MGR="apt"
        ;;
    amazon|rhel)
        export HOLODECK_PKG_MGR="dnf"
        # Fall back to yum if dnf is not available
        if ! command -v dnf &>/dev/null && command -v yum &>/dev/null; then
            export HOLODECK_PKG_MGR="yum"
        fi
        # Ensure /usr/local/bin is in sudo's secure_path (RHEL-family excludes it by default).
        # Without this, 'sudo kubeadm' and similar commands fail with "command not found"
        # because kubeadm/kubelet/kubectl are installed to /usr/local/bin.
        if ! sudo grep -qr '/usr/local/bin' /etc/sudoers /etc/sudoers.d 2>/dev/null; then
            echo 'Defaults    secure_path = /sbin:/bin:/usr/sbin:/usr/bin:/usr/local/bin' | \
                sudo tee /etc/sudoers.d/holodeck-path > /dev/null
            sudo chmod 0440 /etc/sudoers.d/holodeck-path
        fi
        ;;
    *)
        export HOLODECK_PKG_MGR="unknown"
        ;;
esac

# === CLOUD-INIT SYNCHRONIZATION ===
# Wait for cloud-init to complete before any provisioning (PR #552)
# This prevents race conditions with package managers, systemd, and network configuration
if command -v cloud-init &>/dev/null; then
    echo "[holodeck] Waiting for cloud-init to complete..."
    /usr/bin/cloud-init status --wait || true
    echo "[holodeck] cloud-init completed, proceeding with provisioning"
fi

# === HOLODECK IDEMPOTENCY FRAMEWORK ===

export HOLODECK_STATE_DIR="/var/lib/holodeck/state"
export HOLODECK_LOG_FORMAT="${HOLODECK_LOG_FORMAT:-text}"

# Initialize state directory
sudo mkdir -p "${HOLODECK_STATE_DIR}"

# Exit codes:
# 0  = Success
# 1  = General error
# 2  = Invalid input/configuration
# 3  = Network error (retryable)
# 4  = Dependency error
# 5  = Verification failed
# 10 = Driver error
# 11 = Runtime error
# 12 = Toolkit error
# 13 = Kubernetes error

# Check if a component is installed with the expected version
holodeck_is_installed() {
    local component="$1"
    local version="$2"
    local state_file="${HOLODECK_STATE_DIR}/${component}.state"

    if [[ ! -f "$state_file" ]]; then
        return 1
    fi

    if [[ -n "$version" ]]; then
        grep -q "^version=${version}$" "$state_file" || return 1
    fi

    grep -q "^status=installed$" "$state_file" || return 1
    return 0
}

# Mark a component as installed
holodeck_mark_installed() {
    local component="$1"
    local version="$2"
    local state_file="${HOLODECK_STATE_DIR}/${component}.state"
    local installed_at
    installed_at=$(date -Iseconds)

    printf 'status=installed\nversion=%s\ninstalled_at=%s\n' \
        "$version" "$installed_at" | sudo tee "$state_file" > /dev/null
}

# Log with structure
holodeck_log() {
    local level="$1"
    local component="$2"
    local message="$3"
    local timestamp
    timestamp=$(date -Iseconds)

    if [[ "$HOLODECK_LOG_FORMAT" == "json" ]]; then
        # Escape special characters for JSON
        local escaped_message
        escaped_message=$(printf '%s' "$message" | sed 's/\\/\\\\/g; s/"/\\"/g; s/	/\\t/g')
        printf '{"timestamp":"%s","level":"%s","component":"%s","message":"%s"}\n' \
            "$timestamp" "$level" "$component" "$escaped_message"
    else
        printf "[%s] [%-5s] [%s] %s\n" "$timestamp" "$level" "$component" "$message"
    fi
}

# Report error with context and exit
holodeck_error() {
    local code="$1"
    local component="$2"
    local message="$3"
    local remediation="${4:-}"

    holodeck_log "ERROR" "$component" "$message"
    if [[ -n "$remediation" ]]; then
        holodeck_log "INFO" "$component" "Remediation: $remediation"
    fi
    exit "$code"
}

# Progress reporting for multi-step operations
holodeck_progress() {
    local component="$1"
    local current="$2"
    local total="$3"
    local message="$4"

    holodeck_log "INFO" "$component" "[${current}/${total}] ${message}"
}

# Smart retry with exponential backoff for network operations
holodeck_retry() {
    local max_attempts="$1"
    local component="$2"
    shift 2
    local cmd=("$@")

    local attempt=1
    local delay=5
    local rc

    while true; do
        set +e
        "${cmd[@]}"
        rc=$?
        set -e

        if [[ $rc -eq 0 ]]; then
            return 0
        fi

        if [[ $attempt -ge $max_attempts ]]; then
            holodeck_log "ERROR" "$component" "Failed after ${max_attempts} attempts"
            return $rc
        fi

        holodeck_log "WARN" "$component" \
            "Attempt ${attempt}/${max_attempts} failed, retrying in ${delay}s"
        sleep "$delay"
        ((attempt++))
        if (( delay < 60 )); then
            delay=$((delay * 2))
            if (( delay > 60 )); then
                delay=60
            fi
        fi
    done
}

# Verify a command exists
holodeck_require_command() {
    local cmd="$1"
    local component="$2"

    if ! command -v "$cmd" &>/dev/null; then
        holodeck_error 4 "$component" "Required command not found: $cmd" \
            "Ensure $cmd is installed and in PATH"
    fi
}

# Download URL over HTTPS, redirects included, to DEST and check it against
# the SHA-256 digest SHA256 (64 hex digits, optional "sha256:" prefix).
# The download is tried three times, whatever the failure; the check runs
# once, on the file the download wrote. DEST is removed when the download or
# the check fails, so callers never see an unverified file.
# Usage: holodeck_download_verified URL SHA256 DEST
holodeck_download_verified() {
    local url="$1" want="${2#sha256:}" dest="$3" have
    want="${want,,}"
    if [[ ! "$want" =~ ^[0-9a-f]{64}$ ]]; then
        rm -f "$dest"
        holodeck_error 2 "$COMPONENT" "Invalid SHA-256 for ${url}: ${2}"
    fi
    rm -f "$dest"
    if ! holodeck_retry 3 "$COMPONENT" curl -fsSL --proto '=https' --proto-redir '=https' -o "$dest" "$url"; then
        rm -f "$dest"
        holodeck_error 3 "$COMPONENT" "Failed to download ${url}"
    fi
    have=$(sha256sum "$dest" | awk '{print $1}')
    if [[ "$have" != "$want" ]]; then
        rm -f "$dest"
        holodeck_error 5 "$COMPONENT" "${url} has sha256 ${have}, expected ${want}"
    fi
}

# === VERIFICATION FUNCTIONS ===

holodeck_verify_driver() {
    nvidia-smi &>/dev/null || return 1
    return 0
}

holodeck_verify_containerd() {
    systemctl is-active --quiet containerd || return 1
    sudo ctr version &>/dev/null || return 1
    return 0
}

holodeck_verify_docker() {
    systemctl is-active --quiet docker || return 1
    # Use sudo because usermod -aG docker doesn't apply to current session
    sudo docker info &>/dev/null || return 1
    return 0
}

holodeck_verify_crio() {
    systemctl is-active --quiet crio || return 1
    return 0
}

holodeck_verify_toolkit() {
    command -v nvidia-ctk &>/dev/null || return 1
    nvidia-ctk --version &>/dev/null || return 1
    # Verify the runtime binary exists (needed by container runtimes)
    if ! command -v nvidia-container-runtime &>/dev/null; then
        holodeck_log "WARN" "nvidia-container-toolkit" \
            "nvidia-container-runtime binary not found, creating symlink from nvidia-ctk"
        local ctk_path
        ctk_path=$(command -v nvidia-ctk)
        sudo ln -sf "$ctk_path" /usr/bin/nvidia-container-runtime
    fi
    return 0
}

holodeck_verify_kubernetes() {
    local kubeconfig="${1:-/etc/kubernetes/admin.conf}"
    kubectl --kubeconfig="$kubeconfig" get nodes &>/dev/null || return 1
    return 0
}

# === PACKAGE MANAGER ABSTRACTION ===

# holodeck_remove_apt_unauthenticated_override FILE
# Earlier holodeck versions wrote FILE with "APT::Get::AllowUnauthenticated 1;",
# which lets every APT install on the host accept unauthenticated packages.
# Remove FILE when it holds exactly that line. Keep a FILE with any other
# content, or a link, for its owner to review; holodeck's own APT calls turn
# the setting off on the command line either way.
holodeck_remove_apt_unauthenticated_override() {
    local file="$1"
    if [[ ! -e "$file" ]] && [[ ! -L "$file" ]]; then
        return 0
    fi
    if [[ ! -L "$file" ]] && [[ -f "$file" ]] && \
       printf 'APT::Get::AllowUnauthenticated 1;\n' | cmp -s - "$file"; then
        sudo rm -f "$file"
        holodeck_log "INFO" "apt" "Removed ${file}, written by an earlier holodeck version"
        return 0
    fi
    holodeck_log "WARN" "apt" \
        "Keeping ${file}: it differs from the file earlier holodeck versions wrote; holodeck still installs only authenticated packages"
}

holodeck_remove_apt_unauthenticated_override /etc/apt/apt.conf.d/99allow-unauthenticated

# holodeck_rpm_repo_requires_signed_metadata FILE
# Stops unless every enabled section of the DNF repository FILE sets
# repo_gpgcheck, so DNF checks the repository's signed metadata and, through
# it, each package digest.
holodeck_rpm_repo_requires_signed_metadata() {
    local file="$1" unsigned
    unsigned=$(awk '
        function bool(v) {
            v = tolower(v)
            gsub(/[[:space:]]/, "", v)
            return (v == "1" || v == "true" || v == "yes" || v == "on") ? 1 : 0
        }
        function value(line) {
            sub(/^[^=]*=/, "", line)
            return line
        }
        function flush() {
            if (section != "" && enabled && !signed) {
                out = out (out == "" ? "" : " ") section
            }
        }
        /^[[:space:]]*\[/ {
            flush()
            section = $0
            gsub(/^[[:space:]]*\[|\][[:space:]]*$/, "", section)
            enabled = 1
            signed = 0
            next
        }
        /^[[:space:]]*enabled[[:space:]]*=/ { enabled = bool(value($0)); next }
        /^[[:space:]]*repo_gpgcheck[[:space:]]*=/ { signed = bool(value($0)); next }
        END { flush(); print out }
    ' "$file")
    if [[ -n "$unsigned" ]]; then
        holodeck_error 5 "$COMPONENT" \
            "${file} enables repositories without signed metadata: ${unsigned}" \
            "Set repo_gpgcheck=1 in each enabled section of ${file}; earlier holodeck versions wrote repo_gpgcheck=0"
    fi
}

# holodeck_install_rpm_repo STAGED FILE
# Installs the downloaded repository file STAGED as FILE. Earlier holodeck
# versions wrote FILE as STAGED with repo_gpgcheck=1 changed to
# repo_gpgcheck=0; replace FILE when it is exactly that copy. Keep a FILE with
# any other content, or a link, for its owner to review. The comparison uses
# sha256sum: minimal RPM images do not install diffutils.
holodeck_install_rpm_repo() {
    local staged="$1" file="$2"
    if [[ ! -e "$file" ]] && [[ ! -L "$file" ]]; then
        sudo install -m 0644 "$staged" "$file"
        return 0
    fi
    if [[ ! -L "$file" ]] && [[ -f "$file" ]] && \
       [[ "$(sed 's/^repo_gpgcheck=1/repo_gpgcheck=0/' "$staged" | sha256sum)" == "$(sha256sum < "$file")" ]]; then
        sudo install -m 0644 "$staged" "$file"
        holodeck_log "INFO" "$COMPONENT" "Replaced ${file}, written by an earlier holodeck version with repo_gpgcheck=0"
        return 0
    fi
    holodeck_log "WARN" "$COMPONENT" "Keeping ${file}: it differs from the file earlier holodeck versions wrote"
}

# Update package cache. DNF and YUM ask before they import the key a
# repository names in gpgkey; the script has no terminal on stdin to answer,
# so without -y the import is refused and the refresh fails with a repomd.xml
# signature error.
pkg_update() {
    case "${HOLODECK_PKG_MGR}" in
        apt)
            sudo apt-get -o Acquire::Retries=3 -o APT::Update::Error-Mode=any update
            ;;
        dnf)
            sudo dnf -y makecache --refresh
            ;;
        yum)
            sudo yum -y makecache
            ;;
        *)
            holodeck_log "ERROR" "pkg" "Unsupported package manager: ${HOLODECK_PKG_MGR}"
            return 1
            ;;
    esac
}

# Install packages (OS-agnostic)
pkg_install() {
    local packages=("$@")
    case "${HOLODECK_PKG_MGR}" in
        apt)
            sudo DEBIAN_FRONTEND=noninteractive \
                apt-get -o APT::Get::AllowUnauthenticated=false install -y --no-install-recommends "${packages[@]}"
            ;;
        dnf)
            sudo dnf install -y --allowerasing "${packages[@]}"
            ;;
        yum)
            sudo yum install -y "${packages[@]}"
            ;;
        *)
            holodeck_log "ERROR" "pkg" "Unsupported package manager: ${HOLODECK_PKG_MGR}"
            return 1
            ;;
    esac
}

# Install a specific version of a package
pkg_install_version() {
    local package="$1"
    local version="$2"
    case "${HOLODECK_PKG_MGR}" in
        apt)
            sudo DEBIAN_FRONTEND=noninteractive \
                apt-get -o APT::Get::AllowUnauthenticated=false install -y --no-install-recommends "${package}=${version}"
            ;;
        dnf)
            sudo dnf install -y --allowerasing "${package}-${version}"
            ;;
        yum)
            sudo yum install -y "${package}-${version}"
            ;;
        *)
            holodeck_log "ERROR" "pkg" "Unsupported package manager: ${HOLODECK_PKG_MGR}"
            return 1
            ;;
    esac
}

# Add a repository (Debian: apt repo, RHEL: dnf/yum repo)
pkg_add_repo() {
    local repo_name="$1"
    local repo_url="$2"
    local gpg_key="$3"
    
    case "${HOLODECK_PKG_MGR}" in
        apt)
            # GPG key setup
            if [[ -n "$gpg_key" ]] && [[ ! -f "/etc/apt/keyrings/${repo_name}.gpg" ]]; then
                sudo install -m 0755 -d /etc/apt/keyrings
                curl -fsSL "$gpg_key" | sudo gpg --dearmor -o "/etc/apt/keyrings/${repo_name}.gpg"
                sudo chmod a+r "/etc/apt/keyrings/${repo_name}.gpg"
            fi
            # Add repo if not present
            if [[ ! -f "/etc/apt/sources.list.d/${repo_name}.list" ]]; then
                echo "$repo_url" | sudo tee "/etc/apt/sources.list.d/${repo_name}.list" > /dev/null
            fi
            ;;
        dnf|yum)
            # For RHEL-based, repo_url is the .repo file URL or content
            if [[ ! -f "/etc/yum.repos.d/${repo_name}.repo" ]]; then
                if [[ "$repo_url" == http* ]]; then
                    sudo curl -fsSL -o "/etc/yum.repos.d/${repo_name}.repo" "$repo_url"
                else
                    echo "$repo_url" | sudo tee "/etc/yum.repos.d/${repo_name}.repo" > /dev/null
                fi
            fi
            ;;
        *)
            holodeck_log "ERROR" "pkg" "Unsupported package manager: ${HOLODECK_PKG_MGR}"
            return 1
            ;;
    esac
}

# Get architecture in package-manager format
pkg_arch() {
    case "${HOLODECK_PKG_MGR}" in
        apt)
            dpkg --print-architecture
            ;;
        dnf|yum)
            uname -m
            ;;
        *)
            uname -m
            ;;
    esac
}

# Get OS codename/version for repository URLs
pkg_os_codename() {
    if [[ -f /etc/os-release ]]; then
        . /etc/os-release
        case "${HOLODECK_OS_FAMILY}" in
            debian)
                echo "${VERSION_CODENAME:-${UBUNTU_CODENAME:-unknown}}"
                ;;
            amazon|rhel)
                echo "${VERSION_ID%%.*}"
                ;;
            *)
                echo "unknown"
                ;;
        esac
    else
        echo "unknown"
    fi
}

# === LEGACY FUNCTIONS (preserved for compatibility) ===

install_packages_with_retry() {
    local max_retries=5 retry_delay=5
    local packages=("$@")
    
    for ((i=1; i<=max_retries; i++)); do
        echo "[$i/$max_retries] Updating package cache"
        if pkg_update; then
            echo "[$i/$max_retries] Installing: ${packages[*]}"
            if pkg_install "${packages[@]}"; then
                return 0
            fi
        fi
        echo "Attempt $i failed; sleeping ${retry_delay}s" >&2
        sleep "$retry_delay"
    done
    echo "All ${max_retries} attempts failed" >&2
    return 1
}

with_retry() {
	local max_attempts="$1"
	local delay="$2"
	local count=0
	local rc
	shift 2

	while true; do
		set +e
		"$@"
		rc="$?"
		set -e

		count="$((count+1))"

		if [[ "${rc}" -eq 0 ]]; then
			return 0
		fi

		if [[ "${max_attempts}" -le 0 ]] || [[ "${count}" -lt "${max_attempts}" ]]; then
			sleep "${delay}"
		else
			break
		fi
	done

	return 1
}
`

// Template is the interface that wraps the Execute method.
type Template interface {
	Execute(tpl *bytes.Buffer, env v1alpha1.Environment) error
}
