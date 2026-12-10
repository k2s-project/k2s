#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

# Disables the 'gpu-node' addon on a native Linux host: removes the NVIDIA device plugin, its time-slicing
# configuration and the 'k2s-nvidia' RuntimeClass (all defined in addons/gpu-node/manifests/nvidia-device-plugin.yaml, which
# includes the gpu-node namespace). Counterpart of addons/gpu-node/Disable.ps1. Invoked by 'k2s addons disable gpu-node'.
#
# The nodes keep their GPU preparation (container toolkit, CRI-O configuration, labels), which belongs to the node and
# is removed with 'k2s node remove'. The addon can be enabled again at any time.
#
# Usage: Disable-GpuNode.sh [--install-dir <dir>]

set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export K2S_INSTALL_DIR="${K2S_INSTALL_DIR:-$(cd "$script_dir/../../../../../.." && pwd)}"
export K2S_LOG_FILE="${K2S_LOG_FILE:-/var/log/k2s.log}"
export KUBECONFIG="${KUBECONFIG:-/etc/kubernetes/admin.conf}"

source "$K2S_INSTALL_DIR/lib/modules/linux/common/logging.sh"

usage() {
  echo "Usage: $0 [--install-dir <dir>]" >&2
  exit 2
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --install-dir) K2S_INSTALL_DIR="${2:-}"; shift 2 ;;
    -h|--help) usage ;;
    *) echo "Unknown argument: $1" >&2; usage ;;
  esac
done

manifest="$K2S_INSTALL_DIR/addons/gpu-node/manifests/nvidia-device-plugin.yaml"
[[ -f $manifest ]] || { k2s_log ERROR "Addon manifest not found: $manifest"; exit 1; }
command -v kubectl >/dev/null 2>&1 || { k2s_log ERROR 'kubectl is not available.'; exit 1; }

k2s_log INFO '[GPU] Removing the NVIDIA device plugin'
kubectl delete -f "$manifest" --ignore-not-found 2>&1 | k2s_log_output \
  || { k2s_log ERROR 'Removing the NVIDIA device plugin failed.'; exit 1; }

k2s_log INFO '[GPU] The gpu-node addon is disabled.'
