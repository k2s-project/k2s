#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

# Creates an offline installation package (zip) of K2s on a Linux host.
# Contents: k2s binary and tools, lib/, cfg/, addons/, Debian packages (packages/debian/)
# and container images as OCI archives (images/), plus package-manifest.json and checksums.

set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export K2S_INSTALL_DIR="${K2S_INSTALL_DIR:-$(cd "$script_dir/../../../../../../.." && pwd)}"
export K2S_LOG_FILE="${K2S_LOG_FILE:-/tmp/k2s-package.log}"

source "$K2S_INSTALL_DIR/lib/modules/linux/common/logging.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/common/validation.sh"

target_dir=""
package_name=""
proxy="${K2S_PACKAGE_PROXY:-}"
include_gpu=false
os_name="debian13"

while [[ $# -gt 0 ]]; do
  case "$1" in
    -d|--target-dir) target_dir="$2"; shift 2 ;;
    -n|--name) package_name="$2"; shift 2 ;;
    -p|--proxy) proxy="$2"; shift 2 ;;
    --os) os_name="$2"; shift 2 ;;
    --include-gpu) include_gpu=true; shift ;;
    -h|--help)
      echo "Usage: New-K2sPackage.sh -d <target-dir> -n <name.zip> [-p <proxy>] [--os <debian13>] [--include-gpu]"
      exit 0 ;;
    *) k2s_log ERROR "[Package] Unknown option: $1"; exit 1 ;;
  esac
done

[[ -n "$target_dir" ]] || { k2s_log ERROR "[Package] --target-dir is required"; exit 1; }
[[ -n "$package_name" ]] || { k2s_log ERROR "[Package] --name is required"; exit 1; }
[[ "$package_name" == *.zip ]] || { k2s_log ERROR "[Package] package name must end with .zip"; exit 1; }
[[ "$package_name" != */* ]] || { k2s_log ERROR "[Package] package name must not contain path separators"; exit 1; }

for cmd in zip sha256sum apt-get dpkg-query; do
  k2s_require_command "$cmd"
done

nodeext_scripts="$K2S_INSTALL_DIR/cfg/nodeextension/$os_name/scripts"
[[ -d "$nodeext_scripts" ]] || { k2s_log ERROR "[Package] unsupported OS '$os_name' (no $nodeext_scripts)"; exit 1; }
[[ -x "$K2S_INSTALL_DIR/k2s" ]] || { k2s_log ERROR "[Package] k2s binary not found in $K2S_INSTALL_DIR; build it first"; exit 1; }

mkdir -p "$target_dir"
target_dir="$(cd "$target_dir" && pwd)"
zip_path="$target_dir/$package_name"
stage="$(mktemp -d "${TMPDIR:-/tmp}/k2s-package.XXXXXX")"
trap 'rm -rf "$stage"' EXIT

k2s_log INFO "[Package] Staging in $stage"

copy_dir() {
  local rel="$1"
  [[ -d "$K2S_INSTALL_DIR/$rel" ]] || return 0
  mkdir -p "$stage/$(dirname "$rel")"
  cp -a "$K2S_INSTALL_DIR/$rel" "$stage/$rel"
}

cp -a "$K2S_INSTALL_DIR/k2s" "$stage/k2s"
for rel in bin lib cfg addons; do
  copy_dir "$rel"
done
for f in LICENSE README.md VERSION; do
  [[ -f "$K2S_INSTALL_DIR/$f" ]] && cp -a "$K2S_INSTALL_DIR/$f" "$stage/$f"
done

# Debian packages
k8s_version="$(grep -Eo "function Get-DefaultK8sVersion[^}]*return +['\"]v[0-9.]+['\"]" \
  "$K2S_INSTALL_DIR/lib/modules/windows/infra/k2s.infra.module/config/config.module.psm1" 2>/dev/null \
  | grep -Eo "v[0-9.]+" | head -n1 || true)"
[[ -n "$k8s_version" ]] || { k2s_log ERROR "[Package] cannot resolve default Kubernetes version"; exit 1; }

pkg_dir="$stage/packages/$os_name"
mkdir -p "$pkg_dir/kubernetes" "$pkg_dir/buildah" "$stage/images"
export K2S_PACKAGE_DOWNLOAD_ONLY=true
k2s_log INFO "[Package] Downloading Kubernetes packages ($k8s_version)"
bash "$nodeext_scripts/download-k8s-packages.sh" "$pkg_dir/kubernetes" "$k8s_version" "$proxy"
k2s_log INFO "[Package] Downloading buildah packages"
bash "$nodeext_scripts/download-buildah-packages.sh" "$pkg_dir/buildah" "$proxy"

# Container images as OCI archives
export_images() {
  local ref archive
  k2s_require_command skopeo
  [[ -n "$proxy" ]] && export HTTPS_PROXY="$proxy" HTTP_PROXY="$proxy"
  while IFS= read -r ref; do
    [[ -n "$ref" ]] || continue
    archive="$stage/images/$(echo "$ref" | sed -e 's#/#_#g' -e 's#:#__#g').tar"
    k2s_log INFO "[Package] Exporting image $ref"
    skopeo copy --retry-times 3 "docker://$ref" "oci-archive:$archive:$ref"
  done
}

images="$(command -v kubeadm >/dev/null 2>&1 && kubeadm config images list --kubernetes-version "$k8s_version" 2>/dev/null \
  | grep -E '^[^[:space:]]+/[^[:space:]]+:[^[:space:]]+$' || true)"
images+=$'\n'"docker.io/flannel/flannel-cni-plugin:v1.9.1-flannel3"$'\n'"docker.io/flannel/flannel:v0.28.10"
if [[ "$include_gpu" == true && -f "$K2S_INSTALL_DIR/addons/gpu-node/addon.manifest.yaml" ]]; then
  images+=$'\n'"$(grep -Eo 'nvcr\.io/nvidia/[A-Za-z0-9_./-]+:[A-Za-z0-9_.-]+' "$K2S_INSTALL_DIR/addons/gpu-node/addon.manifest.yaml" | sort -u)"
fi
printf '%s\n' "$images" | sort -u | export_images

# Manifest and checksums
cat > "$stage/package-manifest.json" <<EOF
{
  "kind": "k2s-linux-offline-package",
  "os": "$os_name",
  "architecture": "$(dpkg --print-architecture)",
  "kubernetesVersion": "$k8s_version",
  "includesGpu": $include_gpu,
  "createdAt": "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
}
EOF
(cd "$stage" && find . -type f ! -name SHA256SUMS -print0 | sort -z | xargs -0 sha256sum > SHA256SUMS)

rm -f "$zip_path"
(cd "$stage" && zip -qr "$zip_path" .)
k2s_log INFO "[Package] Created $zip_path"