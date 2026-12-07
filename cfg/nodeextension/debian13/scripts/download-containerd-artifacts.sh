#!/bin/bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0
#
# download-containerd-artifacts.sh <target path> [proxy]
#
# Downloads the upstream release artifacts of the containerd runtime for the architecture of this
# node - containerd, runc, nerdctl and BuildKit - and verifies them against the pinned checksums.
# The CNI plugins are not part of this set: the kubernetes-cni package, a dependency of the kubelet,
# provides them in /opt/cni/bin.

set -euo pipefail

# containerd and nerdctl have to match the versions of the Windows node (containerd.module.psm1).
CONTAINERD_VERSION='2.4.3'
NERDCTL_VERSION='2.4.2'
RUNC_VERSION='1.5.3'
BUILDKIT_VERSION='0.35.1'
CHECKSUM_FILE='SHA256SUMS'
# '<component> <version>' per line; the node delta package records these as LinuxContainerdStack
VERSIONS_FILE='VERSIONS'

log() { printf '[ContainerdArtifacts] %s\n' "$*"; }
fail() { log "ERROR: $*" >&2; return 1; }

node_architecture() {
    local machine
    machine="$(uname -m)"
    case "$machine" in
        x86_64) printf 'amd64\n' ;;
        aarch64) printf 'arm64\n' ;;
        *) fail "Unsupported CPU architecture '$machine'" ;;
    esac
}

artifact_urls() {
    local arch="$1"
    printf '%s\n' \
        "https://github.com/containerd/containerd/releases/download/v${CONTAINERD_VERSION}/containerd-${CONTAINERD_VERSION}-linux-${arch}.tar.gz" \
        "https://github.com/opencontainers/runc/releases/download/v${RUNC_VERSION}/runc.${arch}" \
        "https://github.com/containerd/nerdctl/releases/download/v${NERDCTL_VERSION}/nerdctl-${NERDCTL_VERSION}-linux-${arch}.tar.gz" \
        "https://github.com/moby/buildkit/releases/download/v${BUILDKIT_VERSION}/buildkit-v${BUILDKIT_VERSION}.linux-${arch}.tar.gz"
}

# SHA-256 of the release artifacts. A version change needs the checksums of the new artifacts.
pinned_checksum() {
    case "$1" in
        containerd-2.4.3-linux-amd64.tar.gz) printf '6dd3ba14eaf09019fc38e75a37943f1465d042044587919e3423214775c46f3c\n' ;;
        containerd-2.4.3-linux-arm64.tar.gz) printf '31c76b73c798aab4917ffd8664df0b97e9f378ad217b1edde81cc3bff1bcf19b\n' ;;
        runc.amd64) printf '50dcc0b257d724fe07f3852c2dda52340223f038227c7572644eec870741223e\n' ;;
        runc.arm64) printf '07b52aee923cc432c38fe4fb6809a08fc6471994efed650af3635350588a20be\n' ;;
        nerdctl-2.4.2-linux-amd64.tar.gz) printf '41a66995888043c0ba05f8061574eaba1b9e06b9b21c2a238215179df2728d3f\n' ;;
        nerdctl-2.4.2-linux-arm64.tar.gz) printf '6bb9cfe435be3745c079cde6c1fd14d6515a84de2b285993d1d3e2be2c4fa36a\n' ;;
        buildkit-v0.35.1.linux-amd64.tar.gz) printf 'b248c2b91698aafef11818fe8b681dc5e341581f7d5676709ff45ca1f29b0408\n' ;;
        buildkit-v0.35.1.linux-arm64.tar.gz) printf '46c7d1799250bd8b31266ed718715ab9d3464bad0455d5bfbe48e2eeb92ca965\n' ;;
        *) fail "No checksum is pinned for '$1'" ;;
    esac
}

verify_artifact() {
    local file="$1" name expected actual
    name="$(basename "$file")"
    expected="$(pinned_checksum "$name")" || return 1
    actual="$(sha256sum "$file" | cut -d ' ' -f 1)"
    if [[ "$actual" != "$expected" ]]; then
        fail "Checksum mismatch for '$name': expected $expected, got $actual"
        return 1
    fi
}

download_artifact() {
    local url="$1" target_path="$2" proxy="$3" name file
    name="$(basename "$url")"
    file="$target_path/$name"

    if [[ -f "$file" ]] && verify_artifact "$file" >/dev/null 2>&1; then
        log "Already available: $name"
        return 0
    fi

    local proxy_args=()
    if [[ -n "$proxy" ]]; then
        proxy_args=(--proxy "$proxy")
    fi

    log "Downloading $url"
    rm -f "$file" "$file.part"
    if ! curl -fsSL --retry 3 --retry-delay 2 --connect-timeout 30 "${proxy_args[@]}" -o "$file.part" "$url"; then
        rm -f "$file.part"
        fail "Download failed: $url"
        return 1
    fi
    mv -f "$file.part" "$file"

    # an artifact that does not match its pinned checksum must never reach the installation
    if ! verify_artifact "$file"; then
        rm -f "$file"
        return 1
    fi
}

# Lists exactly the artifacts of this download, so that the installation ignores stale files.
write_checksum_file() {
    local target_path="$1" arch="$2" url name checksum
    : > "$target_path/$CHECKSUM_FILE"
    while IFS= read -r url; do
        name="$(basename "$url")"
        checksum="$(pinned_checksum "$name")" || return 1
        printf '%s  %s\n' "$checksum" "$name" >> "$target_path/$CHECKSUM_FILE"
    done < <(artifact_urls "$arch")
}

# Component names match the containerd stack probe of the Windows host (container-runtime.module.psm1).
write_versions_file() {
    local target_path="$1"
    printf '%s %s\n' \
        containerd "$CONTAINERD_VERSION" \
        runc "$RUNC_VERSION" \
        nerdctl "$NERDCTL_VERSION" \
        buildkit "$BUILDKIT_VERSION" > "$target_path/$VERSIONS_FILE"
}

main() {
    local target_path="${1:?Argument missing: TargetPath}" proxy="${2:-}" arch url
    arch="$(node_architecture)"

    log "Downloading containerd runtime artifacts for '$arch' to '$target_path'"
    mkdir -p "$target_path"
    while IFS= read -r url; do
        download_artifact "$url" "$target_path" "$proxy"
    done < <(artifact_urls "$arch")
    write_checksum_file "$target_path" "$arch"
    write_versions_file "$target_path"

    log 'Containerd runtime artifacts downloaded and verified'
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then main "$@"; fi
