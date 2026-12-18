#!/bin/bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

BUILDAH_DEB_PACKAGES_PATH="${1:?Argument missing: BuildahDebPackagesPath}"

echo "[BuildahInstall] Installing buildah packages from '$BUILDAH_DEB_PACKAGES_PATH'"

# ---------------------------------------------------------------------------
# Wait for dpkg lock (unattended-upgrades may hold it)
# ---------------------------------------------------------------------------
wait_for_dpkg_lock() {
    local max_wait=300  # 5 minutes
    local waited=0
    while sudo fuser /var/lib/dpkg/lock-frontend >/dev/null 2>&1 || \
          sudo fuser /var/lib/dpkg/lock >/dev/null 2>&1 || \
          sudo fuser /var/lib/apt/lists/lock >/dev/null 2>&1; do
        if [ $waited -ge $max_wait ]; then
            echo "[BuildahInstall] ERROR: Timeout waiting for dpkg lock after ${max_wait}s" >&2
            exit 1
        fi
        echo "[BuildahInstall] Waiting for dpkg lock (held by another process)..."
        sleep 5
        waited=$((waited + 5))
    done
    if [ $waited -gt 0 ]; then
        echo "[BuildahInstall] dpkg lock released after ${waited}s"
    fi
}

wait_for_dpkg_lock

is_installed() {
    dpkg-query -W -f='${Status}' "$1" 2>/dev/null | grep -q '^install ok installed'
}

# Installs packages with APT from the .deb files of a directory, which is the only package source:
# nothing is downloaded and packages that are already installed are kept. An installed package is
# replaced only when it is listed in $2 (the bundled version is required) or when a package being
# installed cannot work with the installed version; that case is logged as a warning. Only if the
# directory does not hold everything this host needs, the configured APT repositories are used for
# the rest. Keep in sync with install-k8s-packages.sh: both scripts are copied to nodes on
# their own, so they cannot share a file.
#   $1    directory with .deb files
#   $2    packages installed in exactly the bundled version
#   $3    packages installed only when they are missing
#   $4... additional apt-get options
install_bundled_debs() {
    local source_dir="$1" exact_packages="$2" missing_only_packages="$3"
    shift 3
    local repo deb package version link old new plan='' index=0 exit_code=0
    local -A bundled_version=() bundled_link=() requested_package=()
    local -a requested=() local_debs=() repo_opts install_opts

    repo="$(mktemp -d)"
    mkdir -p "$repo/lists/partial" "$repo/cache/archives/partial" "$repo/sourceparts"
    for deb in "$source_dir"/*.deb; do
        [ -e "$deb" ] || continue
        package="$(dpkg-deb -f "$deb" Package)"
        version="$(dpkg-deb -f "$deb" Version)"
        index=$((index + 1))
        # Linked under a plain name: the '%3a' in file names of epoch versions is not safe in an APT file: URI
        link="$repo/$index-$package.deb"
        ln -s "$(realpath "$deb")" "$link"
        {
            dpkg-deb -f "$deb" | awk 'NF'
            printf 'Filename: ./%s\nSize: %s\nSHA256: %s\n\n' "${link##*/}" "$(stat -Lc %s "$link")" "$(sha256sum "$link" | cut -d' ' -f1)"
        } >> "$repo/Packages"
        if [ -z "${bundled_version[$package]:-}" ] || dpkg --compare-versions "$version" gt "${bundled_version[$package]}"; then
            bundled_version[$package]="$version"
            bundled_link[$package]="$link"
        fi
    done

    for package in $exact_packages; do
        [ -n "${bundled_version[$package]:-}" ] || continue
        requested+=("$package=${bundled_version[$package]}")
        requested_package[$package]=1
    done
    for package in $missing_only_packages; do
        [ -n "${bundled_version[$package]:-}" ] || continue
        if ! is_installed "$package"; then
            requested+=("$package")
            requested_package[$package]=1
        fi
    done
    if [ ${#requested[@]} -eq 0 ]; then
        echo "[BuildahInstall] No packages to install from $source_dir"
        rm -rf "$repo"
        return 0
    fi

    gzip -c "$repo/Packages" > "$repo/Packages.gz"
    # The directory is a local source without a signed Release file, so APT has to be told to accept it
    printf 'deb [trusted=yes allow-insecure=yes] file:%s ./\n' "$repo" > "$repo/sources.list"
    repo_opts=(-o "Dir::Etc::sourcelist=$repo/sources.list" -o "Dir::Etc::sourceparts=$repo/sourceparts"
        -o "Dir::State::lists=$repo/lists" -o "Dir::Cache=$repo/cache" -o "Dir::Cache::archives=$repo/cache/archives"
        -o APT::Sandbox::User=root)
    install_opts=(--no-remove --no-install-recommends --allow-downgrades --allow-change-held-packages "$@")

    echo "[BuildahInstall] Installing from $source_dir: ${requested[*]}"
    if sudo apt-get "${repo_opts[@]}" update -qq \
        && plan="$(sudo apt-get "${repo_opts[@]}" install --simulate "${install_opts[@]}" "${requested[@]}" 2>&1)"; then
        while read -r package old new; do
            if [ -n "${requested_package[$package]:-}" ]; then
                echo "[BuildahInstall] Replacing installed $package $old with $new"
            else
                echo "[BuildahInstall] WARNING: Upgrading installed package $package from $old to $new, because a package being installed requires it"
            fi
        done < <(printf '%s\n' "$plan" | awk '$1 == "Inst" && $3 ~ /^\[/ { gsub(/\[|\]/, "", $3); sub(/^\(/, "", $4); print $2, $3, $4 }')
        sudo DEBIAN_FRONTEND=noninteractive apt-get "${repo_opts[@]}" install -y "${install_opts[@]}" "${requested[@]}" || exit_code=$?
    else
        echo "[BuildahInstall] WARNING: APT cannot install the packages from $source_dir alone; using the configured APT repositories for the rest:"
        printf '%s\n' "$plan"
        for package in "${!bundled_link[@]}"; do
            if [ -n "${requested_package[$package]:-}" ] || ! is_installed "$package"; then
                local_debs+=("${bundled_link[$package]}")
            fi
        done
        # Short timeouts and no retries, so that a host without internet access fails quickly
        sudo DEBIAN_FRONTEND=noninteractive apt-get -o Acquire::Retries=0 -o Acquire::http::Timeout=20 -o Acquire::https::Timeout=20 \
            install -y "${install_opts[@]}" "${local_debs[@]}" || exit_code=$?
    fi
    sudo rm -rf "$repo"
    return "$exit_code"
}

# Keep the package list in sync with download-buildah-packages.sh. nftables and libnftables1 must have the same
# version, so both are installed in the bundled version. The checks below decide whether the installation succeeded.
install_bundled_debs "$BUILDAH_DEB_PACKAGES_PATH" 'buildah crun netavark aardvark-dns nftables libnftables1' '' \
    -o Dpkg::Options::=--force-confnew 2>&1 \
    || echo "[BuildahInstall] WARNING: Installing the buildah packages reported errors; verifying the result"

# Verify buildah is actually usable - this is the definitive success check.
if ! sudo buildah --version > /dev/null 2>&1; then
    echo "[BuildahInstall] ERROR: buildah is not functional after installation"
    exit 1
fi

# netavark requires nft from nftables at runtime for networking during image builds.
if ! sudo dpkg-query -W -f='${Status}' nftables 2>/dev/null | grep -q "install ok installed"; then
    echo "[BuildahInstall] ERROR: nftables is not fully installed"
    exit 1
fi

if ! sudo nft --version > /dev/null 2>&1; then
    echo "[BuildahInstall] ERROR: nft binary is not available"
    exit 1
fi

# Add unqualified-search-registries only if not already present (prevents duplicate entries on retry)
sudo mkdir -p /etc/containers
if ! grep -q '^[[:space:]]*unqualified-search-registries[[:space:]]*=' /etc/containers/registries.conf 2>/dev/null; then
    echo 'unqualified-search-registries = ["docker.io", "quay.io"]' | sudo tee -a /etc/containers/registries.conf
else
    echo "[BuildahInstall] unqualified-search-registries already configured in /etc/containers/registries.conf, skipping"
fi

echo "[BuildahInstall] Finished installing buildah"
