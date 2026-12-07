#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

# Apply Debian delta package updates
# This script is copied into the delta package and executed on the Kubemaster VM
# to apply package changes (add/remove/upgrade) and run kubeadm upgrade.

set -euo pipefail

echo "[debian-delta] Apply start"

if [[ $EUID -ne 0 ]]; then
    echo "Run as root" >&2
    exit 1
fi

# The launcher passes the container runtime of the Linux nodes: the node image carries CRI-O and
# containerd, and the images of the delta must go to the store of the active one.
LINUX_RUNTIME=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        --linux-runtime)
            if [[ $# -lt 2 ]]; then
                echo "[debian-delta][error] --linux-runtime needs a value" >&2
                exit 1
            fi
            LINUX_RUNTIME="$2"
            shift 2
            ;;
        *)
            echo "[debian-delta][error] Unknown argument: $1" >&2
            exit 1
            ;;
    esac
done
case "$LINUX_RUNTIME" in
    crio|containerd) ;;
    *)
        echo "[debian-delta][error] --linux-runtime must be 'crio' or 'containerd', got '${LINUX_RUNTIME}'" >&2
        exit 1
        ;;
esac
echo "[debian-delta] Linux container runtime: $LINUX_RUNTIME"
CONTAINERD_CONFIG_FILE=/etc/containerd/config.toml

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR"

ADDED_FILE=packages.added
REMOVED_FILE=packages.removed
UPGRADED_FILE=packages.upgraded
PKG_DIR=packages
INSTALL_SPECS=()

# Remove packages that were removed between versions
if [[ -f "$REMOVED_FILE" ]]; then
    echo "[debian-delta] Purging removed packages"
    xargs -r dpkg --purge < "$REMOVED_FILE" || true
fi

# Collect added packages
if [[ -f "$ADDED_FILE" ]]; then
    while IFS= read -r l; do
        [[ -z "$l" ]] && continue
        INSTALL_SPECS+=("$l")
    done < "$ADDED_FILE"
fi

# Collect upgraded packages (format: name old_version new_version)
if [[ -f "$UPGRADED_FILE" ]]; then
    while IFS= read -r l; do
        [[ -z "$l" ]] && continue
        PKG=$(echo "$l" | awk '{print $1}')
        NEWV=$(echo "$l" | awk '{print $3}')
        INSTALL_SPECS+=("${PKG}=${NEWV}")
    done < "$UPGRADED_FILE"
fi

# Install local .deb files if present
if [[ -d "$PKG_DIR" ]]; then
    shopt -s nullglob
    DEBS=($PKG_DIR/*.deb)
    if [[ ${#DEBS[@]} -gt 0 ]]; then
        echo "[debian-delta] Installing local .deb files (${#DEBS[@]})"
        dpkg -i "${DEBS[@]}" || true
        # Attempt to fix missing dependencies without network if possible
        if command -v apt-get >/dev/null 2>&1; then
            apt-get -y --no-install-recommends install -f || true
        fi
    else
        echo "[debian-delta] No local .deb files present"
    fi
fi

# Verify installed versions match expectations
if [[ ${#INSTALL_SPECS[@]} -gt 0 ]]; then
    echo "[debian-delta] Ensuring target versions for ${#INSTALL_SPECS[@]} packages"
    # Attempt version enforcement using dpkg (requires local .debs); fallback echo warnings
    for spec in "${INSTALL_SPECS[@]}"; do
        P=${spec%%=*}
        V=${spec#*=}
        CUR=$(dpkg-query -W -f='${Version}' "$P" 2>/dev/null || echo missing)
        if [[ "$CUR" != "$V" ]]; then
            echo "[debian-delta][warn] Version mismatch for $P expected $V got $CUR"
        fi
    done
else
    echo "[debian-delta] No packages specified for install/upgrade"
fi

# An upgraded CRI-O package may enable and start CRI-O again; on a containerd node it must stay off,
# so that kubeadm and crictl see a single CRI endpoint.
if [[ "$LINUX_RUNTIME" == "containerd" ]]; then
    systemctl disable --now crio >/dev/null 2>&1 || true
    if systemctl is-active --quiet crio; then
        echo "[debian-delta][error] CRI-O is still active on a containerd node" >&2
        exit 1
    fi
    if ! systemctl is-active --quiet containerd; then
        echo "[debian-delta][error] containerd is not active" >&2
        exit 1
    fi
fi

# Hard guard: if the package declares an expected Kubernetes version, the installed kubelet MUST match
# it after the .deb install. Otherwise the package is incomplete (the Kubernetes .deb files were not
# downloaded during package creation) and the kubeadm upgrade below would silently re-apply the OLD
# version, leaving the Linux control plane unchanged. Fail loudly instead.
EXPECTED_K8S_FILE=expected-k8s-version
if [[ -f "$EXPECTED_K8S_FILE" ]]; then
    EXPECTED_K8S="$(tr -d '[:space:]' < "$EXPECTED_K8S_FILE")"
    ACTUAL_K8S="$(kubelet --version 2>/dev/null | grep -oE '[0-9]+\.[0-9]+\.[0-9]+' || echo '')"
    if [[ -n "$EXPECTED_K8S" && "$ACTUAL_K8S" != "$EXPECTED_K8S" ]]; then
        echo "[debian-delta][error] Kubernetes version mismatch after package install: expected v${EXPECTED_K8S}, got v${ACTUAL_K8S:-none}." >&2
        echo "[debian-delta][error] The delta package is incomplete - the Kubernetes .deb files were not bundled (likely a failed download during package creation). Rebuild the delta package and re-apply." >&2
        exit 1
    fi
    echo "[debian-delta] Verified installed Kubernetes version v${ACTUAL_K8S} matches expected v${EXPECTED_K8S}"
fi

# Run kubeadm upgrade to migrate cluster configuration (manifests, kubelet flags, etc.)
echo "[debian-delta] Running kubeadm upgrade to migrate cluster configuration"
KUBE_VERSION=$(kubelet --version 2>/dev/null | grep -oE '[0-9]+\.[0-9]+\.[0-9]+' || echo "")

if [[ -n "$KUBE_VERSION" ]]; then
    echo "[debian-delta] Detected Kubernetes version: v${KUBE_VERSION}"

    # Load container images for air-gapped kubeadm upgrade
    # kubeadm upgrade apply requires control plane images (kube-apiserver, kube-controller-manager, etc.)
    # These images are pre-bundled in the delta package and copied to the VM
    IMAGES_DIR="$SCRIPT_DIR/images"
    if [[ -d "$IMAGES_DIR" ]]; then
        shopt -s nullglob
        TARFILES=("$IMAGES_DIR"/*.tar)
        if [[ ${#TARFILES[@]} -gt 0 ]]; then
            echo "[debian-delta] Loading ${#TARFILES[@]} container images for offline upgrade"
            for tarfile in "${TARFILES[@]}"; do
                echo "[debian-delta] Importing image: $(basename "$tarfile")"
                if [[ "$LINUX_RUNTIME" == "containerd" ]]; then
                    # kubeadm needs these images offline, so a failed import stops the update
                    if ! ctr -n k8s.io images import --local --sync-fs "$tarfile" 2>&1; then
                        echo "[debian-delta][error] Failed to import image into containerd: $(basename "$tarfile")" >&2
                        exit 1
                    fi
                # Use buildah to import OCI archive (matches K2s Linux image format)
                elif ! buildah pull oci-archive:"$tarfile" 2>&1; then
                    echo "[debian-delta][warn] Failed to import image: $(basename "$tarfile")"
                fi
            done
            if [[ "$LINUX_RUNTIME" == "containerd" ]]; then
                # containerd does not write unpacked image files to the disk by itself
                sync
            fi
            echo "[debian-delta] Container images loaded successfully"
        fi
    fi

    # Reload systemd to pick up any changes to kubelet.service
    systemctl daemon-reload

    KUBEADM_PAUSE_IMAGE="$(kubeadm config images list --kubernetes-version "v${KUBE_VERSION}" | grep '/pause:' | tail -n 1 || true)"
    if [[ -n "$KUBEADM_PAUSE_IMAGE" && "$LINUX_RUNTIME" == "containerd" ]]; then
        echo "[debian-delta] Configuring containerd sandbox image from kubeadm: $KUBEADM_PAUSE_IMAGE"
        if [[ ! -f "$CONTAINERD_CONFIG_FILE" ]]; then
            echo "[debian-delta][error] containerd configuration not found: $CONTAINERD_CONFIG_FILE" >&2
            exit 1
        fi
        if grep -qE '^[[:space:]]*sandbox_image[[:space:]]*=' "$CONTAINERD_CONFIG_FILE"; then
            sed -i -E "s|^([[:space:]]*)sandbox_image[[:space:]]*=.*|\1sandbox_image = \"$KUBEADM_PAUSE_IMAGE\"|" "$CONTAINERD_CONFIG_FILE"
        elif grep -qF '[plugins."io.containerd.grpc.v1.cri"]' "$CONTAINERD_CONFIG_FILE"; then
            sed -i "/^\[plugins\.\"io\.containerd\.grpc\.v1\.cri\"\]/a\\  sandbox_image = \"$KUBEADM_PAUSE_IMAGE\"" "$CONTAINERD_CONFIG_FILE"
        else
            echo "[debian-delta][error] No CRI plugin section in $CONTAINERD_CONFIG_FILE to set the sandbox image" >&2
            exit 1
        fi
        if ! systemctl restart containerd; then
            echo "[debian-delta][error] Failed to restart containerd after sandbox image configuration" >&2
            exit 1
        fi
        for attempt in 1 2 3 4 5 6 7 8 9 10; do
            crictl version >/dev/null 2>&1 && break
            sleep 2
        done
        if ! crictl version >/dev/null 2>&1; then
            echo "[debian-delta][error] containerd does not answer CRI requests after its restart" >&2
            exit 1
        fi
    elif [[ -n "$KUBEADM_PAUSE_IMAGE" ]]; then
        echo "[debian-delta] Configuring CRI-O pause image from kubeadm: $KUBEADM_PAUSE_IMAGE"
        mkdir -p /etc/crio/crio.conf.d
        {
            echo '[crio.image]'
            echo "pause_image = \"$KUBEADM_PAUSE_IMAGE\""
        } > /etc/crio/crio.conf.d/20-k2s-kubeadm-pause.conf
        if ! systemctl restart crio; then
            echo "[debian-delta][warn] Failed to restart CRI-O after pause image configuration; continuing"
        fi
    else
        echo "[debian-delta][warn] Could not resolve pause image from kubeadm; keeping the $LINUX_RUNTIME default"
    fi

    # Verify kubeadm-required images are available before upgrade (informational)
    # This helps diagnose air-gapped environment issues and keeps pause version checks aligned with kubeadm.
    echo "[debian-delta] Verifying required kubeadm images..."
    MISSING_IMAGES=0
    REQUIRED_IMAGES=""
    if ! KUBEADM_IMAGES_OUTPUT="$(kubeadm config images list --kubernetes-version "v${KUBE_VERSION}" 2>&1)"; then
        echo "[debian-delta][warn] Could not retrieve kubeadm image list for Kubernetes v${KUBE_VERSION}"
        MISSING_IMAGES=$((MISSING_IMAGES + 1))
    else
        REQUIRED_IMAGES="$(printf '%s\n' "$KUBEADM_IMAGES_OUTPUT" | grep -E '^[^[:space:]]+/[^[:space:]]+:[^[:space:]]+$' || true)"
        if [[ -z "$REQUIRED_IMAGES" ]]; then
            echo "[debian-delta][warn] Kubeadm image list for Kubernetes v${KUBE_VERSION} is empty"
            MISSING_IMAGES=$((MISSING_IMAGES + 1))
        fi
    fi
    while IFS= read -r required_image; do
        [[ -z "$required_image" ]] && continue
        image_repo="${required_image%:*}"
        image_tag="${required_image##*:}"
        if ! crictl images 2>/dev/null | awk -v repo="$image_repo" -v tag="$image_tag" '$1 == repo && $2 == tag { found = 1 } END { exit found ? 0 : 1 }'; then
            echo "[debian-delta][warn] Kubeadm image may be missing: $required_image"
            MISSING_IMAGES=$((MISSING_IMAGES + 1))
        fi
    done <<< "$REQUIRED_IMAGES"
    if [[ $MISSING_IMAGES -eq 0 ]]; then
        echo "[debian-delta] All required kubeadm images verified"
    else
        echo "[debian-delta][warn] $MISSING_IMAGES kubeadm image(s) may be missing - kubeadm will attempt to proceed"
    fi

    # Run kubeadm upgrade apply with appropriate flags
    # --yes: auto-approve the upgrade
    # --certificate-renewal=false: preserve existing certificates
    # --etcd-upgrade=false: do not upgrade etcd (already handled by package)
    # --ignore-preflight-errors: skip CoreDNS plugin migration warnings and image pull attempts (air-gapped)
    if kubeadm upgrade apply "v${KUBE_VERSION}" --yes --certificate-renewal=false --etcd-upgrade=false --ignore-preflight-errors=CoreDNSUnsupportedPlugins,ImagePull 2>&1; then
        echo "[debian-delta] kubeadm upgrade completed successfully"

        # Cleanup imported image archives to free disk space
        if [[ -d "$IMAGES_DIR" ]]; then
            echo "[debian-delta] Cleaning up imported image archives"
            rm -rf "$IMAGES_DIR"
        fi
    else
        echo "[debian-delta][error] kubeadm upgrade failed; the control plane was not upgraded" >&2

        # Cleanup imported image archives even on failure
        if [[ -d "$IMAGES_DIR" ]]; then
            echo "[debian-delta] Cleaning up imported image archives"
            rm -rf "$IMAGES_DIR"
        fi

        # Fallback: Clean deprecated kubelet flags manually
        KUBEADM_FLAGS_FILE="/var/lib/kubelet/kubeadm-flags.env"
        if [[ -f "$KUBEADM_FLAGS_FILE" ]]; then
            echo "[debian-delta] Cleaning deprecated kubelet flags from $KUBEADM_FLAGS_FILE"
            # Remove --pod-infra-container-image (deprecated in 1.27, removed in 1.34)
            sed -i 's/--pod-infra-container-image=[^ "]*//g' "$KUBEADM_FLAGS_FILE"
            # Clean up whitespace
            sed -i 's/  */ /g' "$KUBEADM_FLAGS_FILE"
            sed -i 's/" /"/g' "$KUBEADM_FLAGS_FILE"
            echo "[debian-delta] Kubelet flags after cleanup: $(cat $KUBEADM_FLAGS_FILE)"
        fi
        exit 1
    fi
else
    echo "[debian-delta][warn] Could not detect Kubernetes version, skipping kubeadm upgrade"
fi

echo "[debian-delta] Apply complete"
