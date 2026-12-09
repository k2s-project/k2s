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
#   online:  from the NVIDIA apt repository (no .deb files in PackagesPath), through the optional proxy
#
# Usage: bash install-nvidia-gpu-packages.sh <PackagesPath> [<Proxy>]
#
# What this script adds to the node is recorded in /var/lib/k2s-gpu, so that removing the node only
# removes what K2s installed and leaves a toolkit that was there before alone.

set -euo pipefail

PACKAGES_PATH="${1:-}"
PROXY="${2:-}"
STATE_DIR=/var/lib/k2s-gpu
APT_PROXY_CONF=/etc/apt/apt.conf.d/95k2s-proxy
NVIDIA_KEYRING=/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg
NVIDIA_SOURCES=/etc/apt/sources.list.d/nvidia-container-toolkit.list
ONLINE_PACKAGES=(libnvidia-container1 libnvidia-container-tools nvidia-container-runtime nvidia-container-toolkit)

log() { echo "[GpuInstall] $*"; }
fail() { echo "[GpuInstall] ERROR: $*" >&2; exit 1; }

is_installed() {
    [ "$(dpkg-query -W -f='${Status}' "$1" 2>/dev/null || true)" = 'install ok installed' ]
}

toolkit_ready() {
    is_installed nvidia-container-toolkit && command -v nvidia-container-runtime >/dev/null 2>&1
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

if toolkit_ready; then
    log 'The NVIDIA container toolkit is already installed; nothing to do.'
    exit 0
fi

wait_for_dpkg_lock

shopt -s nullglob
debs=()
if [ -n "$PACKAGES_PATH" ] && [ -d "$PACKAGES_PATH" ]; then
    debs=("$PACKAGES_PATH"/*.deb)
fi
shopt -u nullglob

sudo mkdir -p "$STATE_DIR"

if [ "${#debs[@]}" -gt 0 ]; then
    log "Installing the NVIDIA container toolkit from ${#debs[@]} packages in '$PACKAGES_PATH' (offline)"
    # Multi-pass dpkg: the alphabetical order can place a package before its dependencies are configured.
    for pass in 1 2 3; do
        log "dpkg install pass $pass"
        sudo DEBIAN_FRONTEND=noninteractive dpkg --force-confnew -i "${debs[@]}" 2>&1 || true
    done
    sudo DEBIAN_FRONTEND=noninteractive apt-get --fix-broken install -y --no-remove 2>&1 || true
else
    log 'Installing the NVIDIA container toolkit from the NVIDIA apt repository (online)'
    curl_proxy=()
    apt_proxy_configured=false
    if [ -n "$PROXY" ]; then
        curl_proxy=(-x "$PROXY")
        printf 'Acquire::http::Proxy "%s";\nAcquire::https::Proxy "%s";\n' "$PROXY" "$PROXY" | sudo tee "$APT_PROXY_CONF" >/dev/null
        apt_proxy_configured=true
    fi
    # The temporary apt proxy must not stay on a long-lived node.
    remove_apt_proxy() {
        if [ "$apt_proxy_configured" = true ]; then
            sudo rm -f "$APT_PROXY_CONF"
        fi
    }
    trap remove_apt_proxy EXIT

    repo_existed=true
    [ -f "$NVIDIA_SOURCES" ] || repo_existed=false

    curl --retry 3 --retry-all-errors -fsSL "${curl_proxy[@]}" https://nvidia.github.io/libnvidia-container/gpgkey \
        | sudo gpg --dearmor --batch --yes -o "$NVIDIA_KEYRING" \
        || fail 'Could not fetch the NVIDIA repository key. Check the internet access of the node or use a node package built with --include-gpu.'
    curl --retry 3 --retry-all-errors -fsSL "${curl_proxy[@]}" https://nvidia.github.io/libnvidia-container/stable/deb/nvidia-container-toolkit.list \
        | sed "s#deb https://#deb [signed-by=$NVIDIA_KEYRING] https://#g" \
        | sudo tee "$NVIDIA_SOURCES" >/dev/null \
        || fail 'Could not fetch the NVIDIA repository list. Check the internet access of the node or use a node package built with --include-gpu.'
    if [ "$repo_existed" = false ]; then
        sudo touch "$STATE_DIR/apt-repository"
    fi

    sudo apt-get update 2>&1 || log 'WARNING: apt-get update reported errors'
    sudo DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "${ONLINE_PACKAGES[@]}" 2>&1 \
        || fail 'Installing the NVIDIA container toolkit packages failed.'
fi

toolkit_ready || fail 'The NVIDIA container toolkit is not functional after the installation (nvidia-container-toolkit or nvidia-container-runtime is missing).'

sudo touch "$STATE_DIR/toolkit"
log 'Finished installing the NVIDIA container toolkit'
