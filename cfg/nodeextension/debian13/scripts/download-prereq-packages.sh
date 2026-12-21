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
PACKAGES=(jq unzip openssh-client util-linux iproute2 procps kmod e2fsprogs psmisc openssl sudo)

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
    log_info "Configuring apt proxy"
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

DEPENDS_OPTS=(--recurse --no-recommends --no-suggests --no-conflicts --no-breaks --no-replaces --no-enhances)

# Prints the names of the packages in the (transitive) dependency closure of the given packages
dependency_closure() {
    apt-cache depends "${DEPENDS_OPTS[@]}" "$@" 2>/dev/null | awk '/^[^ <]/ && !/:/ { print $1 }' | sort -u
}

# Base system of a minimal Debian 13 install: Essential packages and those of priority required/important,
# including everything they depend on (libc6, libssl3t64, libsystemd0, util-linux libraries, ...).
# These are never bundled as dependencies; only the packages listed in PACKAGES are always downloaded.
declare -A BASE_PACKAGES=()
load_base_packages() {
    local name
    local -a roots
    mapfile -t roots < <(apt-cache dumpavail | awk -v RS= -F'\n' '{
        pkg = ""; pri = ""; ess = ""
        for (i = 1; i <= NF; i++) {
            if ($i ~ /^Package: /) pkg = substr($i, 10)
            else if ($i ~ /^Priority: /) pri = substr($i, 11)
            else if ($i ~ /^Essential: yes/) ess = "yes"
        }
        if (pkg != "" && (ess == "yes" || pri == "required" || pri == "important")) print pkg
    }' | sort -u)
    (( ${#roots[@]} > 0 )) || { log_info "ERROR: could not determine the base system packages"; return 1; }
    while IFS= read -r name; do
        BASE_PACKAGES["$name"]=1
    done < <(dependency_closure "${roots[@]}")
    log_info "Base system packages that are not bundled: ${#BASE_PACKAGES[@]}"
}

# Downloads the dependencies of a package (transitively) that are not part of the base system
download_dependencies() {
    local package_name="$1" dependency
    for dependency in $(dependency_closure "$package_name"); do
        [[ "$dependency" == "$package_name" || -n "${BASE_PACKAGES[$dependency]:-}" ]] && continue
        apt-cache policy "$dependency" 2>/dev/null | grep -q 'Candidate: [^(]' || continue
        sudo apt-get download "$dependency" 2>/dev/null || { log_info "ERROR: could not download dependency $dependency"; return 1; }
    done
}

load_base_packages || exit 1

for package in "${PACKAGES[@]}"; do
    download_package "$package" || exit 1
    download_dependencies "$package" || exit 1
done

for package in "${PACKAGES[@]}"; do
    if ! compgen -G "$PREREQ_DEB_PACKAGES_PATH/${package}_*.deb" >/dev/null; then
        log_info "ERROR: required package was not downloaded: $package"
        exit 1
    fi
done

log_info "Total packages: $(ls "$PREREQ_DEB_PACKAGES_PATH"/*.deb | wc -l)"
log_info "Finished downloading host prerequisite packages successfully"