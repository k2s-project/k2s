#!/bin/bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0
#
# download-prereq-packages.sh  -  Debian 13 (Trixie) variant
#
# Downloads the basic host tools that 'k2s install' needs before it starts (jq, unzip, ssh, flock, ip, ss, sysctl,
# modprobe, chattr, lsattr, fuser) and their dependencies as .deb packages for offline installation.
# Works like download-buildah-packages.sh: each package is downloaded with 'apt-get download', then a simulated
# reinstall reveals the dependencies that have to be downloaded as well.
#
# Arguments:
#   $1 - Target path to store the downloaded .deb packages
#   $2 - Optional HTTP/HTTPS proxy URL

PREREQ_DEB_PACKAGES_PATH="${1:?Argument missing: PrereqDebPackagesPath}"
PROXY="${2:-}"
PACKAGES=(jq unzip openssh-client util-linux iproute2 procps kmod e2fsprogs psmisc)

log_info() {
    echo "[PrereqPkg] $1"
}

cleanup_proxy_config() {
    if [ -n "$PROXY" ]; then
        sudo rm -f /etc/apt/apt.conf.d/95k2s-proxy
    fi
}
trap cleanup_proxy_config EXIT

log_info "Starting download of host prerequisite packages to $PREREQ_DEB_PACKAGES_PATH"

rm -rf "$PREREQ_DEB_PACKAGES_PATH"
mkdir -p "$PREREQ_DEB_PACKAGES_PATH"

# APT sandbox config
echo 'APT::Sandbox::User "root";' | sudo tee /etc/apt/apt.conf.d/10sandbox-for-k2s > /dev/null

if [ -n "$PROXY" ]; then
    log_info "Configuring apt proxy: $PROXY"
    printf 'Acquire::http::Proxy "%s";\nAcquire::https::Proxy "%s";\n' "$PROXY" "$PROXY" | sudo tee /etc/apt/apt.conf.d/95k2s-proxy > /dev/null
fi

log_info "Refreshing apt package list"
if ! sudo env DEBIAN_FRONTEND=noninteractive apt-get update -qq -o Acquire::Retries=2; then
    log_info "ERROR: apt-get update failed"
    exit 1
fi

cd "$PREREQ_DEB_PACKAGES_PATH" || exit 1

download_package() {
    local package_name="$1"
    log_info "Downloading: $package_name"
    sudo apt-get download "$package_name" || { log_info "ERROR: could not download $package_name"; return 1; }
}

# A Debian 13 host always has the packages of priority required/important (libc6, libssl3t64, util-linux, ...),
# so they are not bundled as dependencies; only the packages listed in PACKAGES are always downloaded.
is_base_package() {
    local priority
    priority=$(apt-cache show --no-all-versions "$1" 2>/dev/null | awk -F': ' '$1 == "Priority" { print $2; exit }')
    [[ "$priority" == "required" || "$priority" == "important" ]]
}

download_dependency() {
    if is_base_package "$1"; then
        return 0
    fi
    sudo apt-get download "$1" 2>/dev/null || log_info "WARNING: could not download dependency $1"
}

# Downloads what apt would install for the given package archive(s) besides the archive itself
download_missing_dependencies() {
    local simulation dependencies
    if ! simulation=$(sudo DEBIAN_FRONTEND=noninteractive apt-get --reinstall install -y \
        --no-install-recommends --no-install-suggests --simulate "$@" 2>/dev/null); then
        log_info "ERROR: dependency simulation failed"
        return 1
    fi
    dependencies=$(printf '%s\n' "$simulation" | awk '$1 == "Inst" { print $2 }' | sort -u)
    [[ -z "$dependencies" ]] && return 0
    local dep
    for dep in $dependencies; do
        download_dependency "$dep"
    done
}

# Direct dependencies are downloaded as well: they may already be installed on this machine and are then not reported
# by the simulation, but can be missing on the target host.
download_direct_dependencies() {
    local package_name="$1" dependency
    for dependency in $(apt-cache depends --no-recommends --no-suggests --no-conflicts --no-breaks --no-replaces --no-enhances "$package_name" \
        | awk '/^ +Depends:/ { print $2 }' | grep -v '^<' | sort -u); do
        apt-cache policy "$dependency" 2>/dev/null | grep -q 'Candidate: [^(]' || continue
        download_dependency "$dependency"
    done
}

for package in "${PACKAGES[@]}"; do
    download_package "$package" || exit 1
    download_direct_dependencies "$package"
done

mapfile -t debs < <(ls "$PWD"/*.deb)
download_missing_dependencies "${debs[@]}" || exit 1

if ! ls "$PREREQ_DEB_PACKAGES_PATH"/jq_*.deb "$PREREQ_DEB_PACKAGES_PATH"/unzip_*.deb >/dev/null 2>&1; then
    log_info "ERROR: required packages were not downloaded"
    exit 1
fi

log_info "Total packages: $(ls "$PREREQ_DEB_PACKAGES_PATH"/*.deb | wc -l)"
log_info "Finished downloading host prerequisite packages successfully"