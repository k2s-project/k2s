#!/bin/bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

# install-nvidia-gpu-packages.sh  -  Debian 13 (Trixie) variant
#
# Installs the NVIDIA container toolkit on a node that has an NVIDIA driver. K2s does not install the
# kernel driver.
#
#   offline: from the .deb files of a node package built with --include-gpu (PackagesPath)
#   online:  from the NVIDIA apt repository (an empty PackagesPath), through the optional proxy
#
# Usage: bash install-nvidia-gpu-packages.sh <PackagesPath> [<Proxy>]
#        A <Proxy> of '-' reads the proxy URL from the first line of stdin, which keeps credentials out of
#        the process arguments.
#
# What this script adds to the node is recorded per package in /var/lib/k2s-gpu/toolkit-packages before
# installation, so partial failures remain removable and pre-existing packages are left alone.

set -euo pipefail

PACKAGES_PATH="${1:-}"
PROXY="${2:-}"
if [ "$PROXY" = - ]; then
    IFS= read -r PROXY || PROXY=''
fi
STATE_DIR="${K2S_GPU_STATE_DIR:-/var/lib/k2s-gpu}"
APT_PROXY_CONF_TEMPLATE="${K2S_GPU_APT_PROXY_CONF:-/etc/apt/apt.conf.d/95k2s-gpu-proxy-XXXXXX}"
APT_PROXY_CONF=''
DPKG_CONF_OPTIONS=(--force-confdef --force-confold)
NVIDIA_KEYRING="${K2S_GPU_NVIDIA_KEYRING:-/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg}"
NVIDIA_SOURCES="${K2S_GPU_NVIDIA_SOURCES:-/etc/apt/sources.list.d/nvidia-container-toolkit.list}"
ONLINE_PACKAGES=(libnvidia-container1 libnvidia-container-tools nvidia-container-runtime nvidia-container-toolkit)
TOOLKIT_PACKAGES=(nvidia-container-toolkit nvidia-container-runtime nvidia-container-toolkit-base libnvidia-container-tools libnvidia-container1)

log() { echo "[GpuInstall] $*"; }
fail() { echo "[GpuInstall] ERROR: $*" >&2; exit 1; }

is_installed() {
    local status selection error state
    status=$(dpkg-query -W -f='${Status}' "$1" 2>/dev/null || true)
    read -r selection error state <<< "$status"
    # The selection state may be 'hold' for a working installation.
    [ "$error" = ok ] && [ "$state" = installed ]
}

toolkit_ready() {
    is_installed nvidia-container-toolkit && command -v nvidia-container-runtime >/dev/null 2>&1
}

is_k2s_package_present() {
    local status state
    status=$(dpkg-query -W -f='${Status}' "$1" 2>/dev/null || true)
    read -r _ _ state <<< "$status"
    [ -n "$state" ] && [ "$state" != not-installed ]
}

record_k2s_owned_packages() {
    local package ownership_file="$STATE_DIR/toolkit-packages"
    touch "$ownership_file" || fail "Could not create the NVIDIA package ownership record '$ownership_file'"
    for package in "${TOOLKIT_PACKAGES[@]}"; do
        if ! is_k2s_package_present "$package" && ! grep -Fxq "$package" "$ownership_file"; then
            printf '%s\n' "$package" >> "$ownership_file" \
                || fail "Could not record K2s ownership of NVIDIA package '$package'"
        fi
    done
}

prune_uninstalled_k2s_packages() {
    local package ownership_file="$STATE_DIR/toolkit-packages" remaining_file
    if [ -f "$ownership_file" ]; then
        remaining_file="${ownership_file}.prune.$$"
        : > "$remaining_file" || { log "WARNING: Could not prune '$ownership_file'."; return 0; }
        while IFS= read -r package; do
            if is_k2s_package_present "$package"; then
                printf '%s\n' "$package" >> "$remaining_file" || log "WARNING: Could not update '$remaining_file'."
            fi
        done < "$ownership_file"
        if [ -s "$remaining_file" ]; then
            mv -f "$remaining_file" "$ownership_file" || log "WARNING: Could not update '$ownership_file'."
        else
            rm -f "$remaining_file" "$ownership_file" || log "WARNING: Could not remove empty ownership record '$ownership_file'."
        fi
    fi
}

cleanup_gpu_install() {
    local exit_status=$?
    trap - EXIT
    prune_uninstalled_k2s_packages || log 'WARNING: Could not prune the NVIDIA package ownership record.'
    if declare -F remove_apt_proxy >/dev/null; then
        remove_apt_proxy || log 'WARNING: Could not remove the temporary APT proxy configuration.'
    fi
    exit "$exit_status"
}

wait_for_dpkg_lock() {
    local max_wait=300 waited=0
    while sudo fuser /var/lib/dpkg/lock-frontend >/dev/null 2>&1 || \
          sudo fuser /var/lib/dpkg/lock >/dev/null 2>&1 || \
          sudo fuser /var/lib/apt/lists/lock >/dev/null 2>&1; do
        [ "$waited" -lt "$max_wait" ] || fail "Timeout waiting for the dpkg lock after ${max_wait}s"
        log 'Waiting for the dpkg lock (held by another process)...'
        sleep 5
        waited=$((waited + 5))
    done
}

# Installs the missing NVIDIA toolkit packages with APT from the .deb files of the node package, which is the only
# package source: nothing is downloaded and packages that are already installed are kept. An installed package is
# upgraded from the node package only when a package being installed cannot work with the installed version; that
# is logged as a warning. Same approach as install_bundled_debs in install-k8s-packages.sh, but without its
# fallback to the configured APT repositories: a supplied package path is an offline contract.
install_toolkit_from_debs() {
    local repo deb package link old new option plan='' index=0 exit_code=0
    local -A bundled=()
    local -a requested=() repo_opts install_opts=(--no-remove --no-install-recommends)

    repo=$(mktemp -d) || return 1
    mkdir -p "$repo/lists/partial" "$repo/cache/archives/partial" "$repo/sourceparts"
    for deb in "${debs[@]}"; do
        package=$(dpkg-deb -f "$deb" Package)
        index=$((index + 1))
        # Linked under a plain name: the '%3a' in file names of epoch versions is not safe in an APT file: URI
        link="$repo/$index-$package.deb"
        ln -s "$(realpath "$deb")" "$link"
        {
            dpkg-deb -f "$deb" | awk 'NF'
            printf 'Filename: ./%s\nSize: %s\nSHA256: %s\n\n' "${link##*/}" "$(stat -Lc %s "$link")" "$(sha256sum "$link" | cut -d' ' -f1)"
        } >> "$repo/Packages"
        bundled[$package]=1
    done
    for package in "${TOOLKIT_PACKAGES[@]}"; do
        if [ -n "${bundled[$package]:-}" ] && ! is_installed "$package"; then
            requested+=("$package")
        fi
    done
    if [ ${#requested[@]} -eq 0 ]; then
        rm -rf "$repo"
        return 0
    fi

    gzip -c "$repo/Packages" > "$repo/Packages.gz"
    # The directory is a local source without a signed Release file, so APT has to be told to accept it
    printf 'deb [trusted=yes allow-insecure=yes] file:%s ./\n' "$repo" > "$repo/sources.list"
    repo_opts=(-o "Dir::Etc::sourcelist=$repo/sources.list" -o "Dir::Etc::sourceparts=$repo/sourceparts"
        -o "Dir::State::lists=$repo/lists" -o "Dir::Cache=$repo/cache" -o "Dir::Cache::archives=$repo/cache/archives"
        -o APT::Sandbox::User=root)
    for option in "${DPKG_CONF_OPTIONS[@]}"; do
        install_opts+=(-o "Dpkg::Options::=$option")
    done

    log "Installing from '$PACKAGES_PATH': ${requested[*]}"
    if sudo apt-get "${repo_opts[@]}" update -qq 2>&1 \
        && plan=$(sudo apt-get "${repo_opts[@]}" install --simulate "${install_opts[@]}" "${requested[@]}" 2>&1); then
        while read -r package old new; do
            log "WARNING: Upgrading installed package $package from $old to $new, because a package being installed requires it"
        done < <(printf '%s\n' "$plan" | awk '$1 == "Inst" && $3 ~ /^\[/ { gsub(/\[|\]/, "", $3); sub(/^\(/, "", $4); print $2, $3, $4 }')
        sudo DEBIAN_FRONTEND=noninteractive apt-get "${repo_opts[@]}" install -y "${install_opts[@]}" "${requested[@]}" 2>&1 || exit_code=$?
    else
        log "WARNING: The packages in '$PACKAGES_PATH' cannot be installed on this node without packages from outside the node package:"
        printf '%s\n' "$plan"
        exit_code=1
    fi
    sudo rm -rf "$repo"
    return "$exit_code"
}

shopt -s nullglob
debs=()
if [ -n "$PACKAGES_PATH" ]; then
    [ -d "$PACKAGES_PATH" ] || fail "The supplied NVIDIA package path does not exist: '$PACKAGES_PATH'"
    debs=("$PACKAGES_PATH"/*.deb)
fi
shopt -u nullglob

if [ -n "$PACKAGES_PATH" ] && [ "${#debs[@]}" -eq 0 ]; then
    fail "The supplied NVIDIA package path contains no .deb packages: '$PACKAGES_PATH'. Use a node package created with --include-gpu."
fi

if toolkit_ready; then
    log 'The NVIDIA container toolkit is already installed; nothing to do.'
    exit 0
fi

wait_for_dpkg_lock

sudo mkdir -p "$STATE_DIR"

if [ "${#debs[@]}" -gt 0 ]; then
    trap cleanup_gpu_install EXIT
    record_k2s_owned_packages
    log "Installing the NVIDIA container toolkit from ${#debs[@]} packages in '$PACKAGES_PATH' (offline)"
    # The readiness check below decides whether the installation succeeded.
    install_toolkit_from_debs || log 'WARNING: Installing the NVIDIA container toolkit packages reported errors; verifying the result'
else
    log 'Installing the NVIDIA container toolkit from the NVIDIA apt repository (online)'
    curl_proxy=()
    # The temporary apt proxy must not stay on a long-lived node. Its cleanup is registered before credentials are written.
    stage_dir=''
    remove_apt_proxy() {
        [ -z "$stage_dir" ] || rm -rf "$stage_dir"
        if [ -n "$APT_PROXY_CONF" ]; then
            sudo rm -f "$APT_PROXY_CONF"
        fi
    }
    trap remove_apt_proxy EXIT
    if [ -n "$PROXY" ]; then
        curl_proxy=(-x "$PROXY")
        # A unique file readable by root only, because the proxy URL may contain credentials.
        APT_PROXY_CONF=$(sudo mktemp --suffix=.conf "$APT_PROXY_CONF_TEMPLATE") \
            || fail 'Could not create the temporary APT proxy configuration.'
        sudo chmod 0600 "$APT_PROXY_CONF" || fail 'Could not restrict the temporary APT proxy configuration.'
        printf 'Acquire::http::Proxy "%s";\nAcquire::https::Proxy "%s";\n' "$PROXY" "$PROXY" | sudo tee "$APT_PROXY_CONF" >/dev/null
    fi

    stage_dir=$(mktemp -d) || fail 'Could not create a staging directory for the NVIDIA repository files.'

    curl --retry 3 --retry-all-errors -fsSL "${curl_proxy[@]}" https://nvidia.github.io/libnvidia-container/gpgkey \
        | sudo gpg --dearmor --batch --yes -o "$stage_dir/keyring.gpg" \
        || fail 'Could not fetch the NVIDIA repository key. Check the internet access of the node or use a node package built with --include-gpu.'
    curl --retry 3 --retry-all-errors -fsSL "${curl_proxy[@]}" https://nvidia.github.io/libnvidia-container/stable/deb/nvidia-container-toolkit.list \
        | sed "s#deb https://#deb [signed-by=$NVIDIA_KEYRING] https://#g" > "$stage_dir/sources.list" \
        || fail 'Could not fetch the NVIDIA repository list. Check the internet access of the node or use a node package built with --include-gpu.'
    [ -s "$stage_dir/keyring.gpg" ] && [ -s "$stage_dir/sources.list" ] \
        || fail 'The downloaded NVIDIA repository files are empty. Check the internet access of the node or use a node package built with --include-gpu.'

    # Pre-existing files belong to the user: they are left untouched and not recorded as K2s-owned.
    if [ ! -e "$NVIDIA_KEYRING" ]; then
        sudo install -m 0644 "$stage_dir/keyring.gpg" "$NVIDIA_KEYRING" || fail "Could not install '$NVIDIA_KEYRING'"
        sudo touch "$STATE_DIR/apt-keyring"
    fi
    if [ ! -e "$NVIDIA_SOURCES" ]; then
        sudo install -m 0644 "$stage_dir/sources.list" "$NVIDIA_SOURCES" || fail "Could not install '$NVIDIA_SOURCES'"
        sudo touch "$STATE_DIR/apt-repository"
    fi

    sudo apt-get update 2>&1 || log 'WARNING: apt-get update reported errors'
    trap cleanup_gpu_install EXIT
    record_k2s_owned_packages
    sudo DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "${ONLINE_PACKAGES[@]}" 2>&1 \
        || fail 'Installing the NVIDIA container toolkit packages failed.'
fi

toolkit_ready || fail 'The NVIDIA container toolkit is not functional after the installation (nvidia-container-toolkit or nvidia-container-runtime is missing).'

sudo touch "$STATE_DIR/toolkit"
log 'Finished installing the NVIDIA container toolkit'
