#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0
#
# Adds a Debian 13 worker node (amd64 or arm64) to the K2s cluster that runs on this Linux host.
# Counterpart of lib/scripts/windows/worker/linux/bare-metal/Add.ps1. Invoked by 'k2s node add'.
#
# Without --node-package the node downloads its packages itself (online). Like on a Windows host, the node uses the
# proxy and no-proxy list of the K2s install (<config-dir>/proxy.conf).
#
# Usage: sudo Add.sh --ip-address <ip> --user <name> [--node-package <zip>] [--install-dir <dir>] [--config-dir <dir>]

set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export K2S_INSTALL_DIR="${K2S_INSTALL_DIR:-$(cd "$script_dir/../../../../../../" && pwd)}"
export K2S_LOG_FILE="${K2S_LOG_FILE:-/var/log/k2s.log}"

source "$K2S_INSTALL_DIR/lib/modules/linux/common/logging.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/common/paths.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/infra/proxy.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/infra/ssh.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/node/runtime.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/node/crio.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/node/worker-node.module.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/node/gpu-worker.module.sh"

ip_address=''
user_name=''
node_package=''
config_dir='/var/lib/k2s'

usage() {
  echo "Usage: sudo $0 --ip-address <ip> --user <name> [--node-package <zip>] [--install-dir <dir>] [--config-dir <dir>]" >&2
  exit 2
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --ip-address) ip_address="${2:-}"; shift 2 ;;
    --user) user_name="${2:-}"; shift 2 ;;
    --node-package) node_package="${2:-}"; shift 2 ;;
    --install-dir) K2S_INSTALL_DIR="${2:-}"; shift 2 ;;
    --config-dir) config_dir="${2:-}"; shift 2 ;;
    -h|--help) usage ;;
    *) echo "Unknown argument: $1" >&2; usage ;;
  esac
done

[[ -n $ip_address && -n $user_name && -n $config_dir ]] || usage
proxy="$(k2s_proxy_config_http "$config_dir")"
[[ ${EUID} -eq 0 ]] || { k2s_log ERROR 'Adding a node must be run as root (sudo).'; exit 1; }
[[ -z $node_package || -f $node_package ]] || { k2s_log ERROR "Node package not found: $node_package"; exit 1; }
for tool in unzip ssh ssh-keygen ssh-keyscan tar jq ip kubectl kubeadm dpkg-deb; do
  command -v "$tool" >/dev/null 2>&1 || { k2s_log ERROR "Required command is not available: $tool"; exit 1; }
done
# the worker runs the container runtime of the cluster
k2s_runtime_load "$config_dir" || exit 1

work_dir="$(mktemp -d)"
cluster_config="$config_dir/cluster.json"
node_name=''
node_configured=false
finish() {
  local result=$?
  if [[ $result -ne 0 && $node_configured == true ]]; then
    k2s_node_collect_diagnostics "$node_name"
    k2s_log ERROR "Adding node $node_name failed; its entry in $cluster_config is kept. Run 'k2s node remove --name $node_name' to clean up."
  fi
  rm -rf "$work_dir"
  exit "$result"
}
trap finish EXIT

if [[ -n $node_package ]]; then
  k2s_log INFO "[NodeAdd] Adding worker node $user_name@$ip_address from $(basename "$node_package")."
else
  k2s_log INFO "[NodeAdd] Adding worker node $user_name@$ip_address online."
fi

k2s_ssh_require_key || exit 1
k2s_node_configure "$user_name" "$ip_address" "$(k2s_ssh_private_key)"
k2s_node_trust_host

package_dir=''
kubeadm_deb=''
if [[ -n $node_package ]]; then
  unzip -q "$node_package" -d "$work_dir/package" || { k2s_log ERROR "Could not extract the node package: $node_package"; exit 1; }
  package_dir="$work_dir/package"
  [[ -d $package_dir/packages/debian13 && -d $package_dir/images ]] \
    || { k2s_log ERROR 'The node package has no packages/debian13 or images folder.'; exit 1; }
  kubeadm_deb="$(find "$package_dir/packages/debian13/kubernetes" -maxdepth 1 -name 'kubeadm_*.deb' | head -n 1)"
  [[ -n $kubeadm_deb ]] || { k2s_log ERROR 'The node package has no kubeadm package.'; exit 1; }
  if [[ "$(k2s_runtime_name)" == containerd && ! -f $package_dir/packages/debian13/containerd/SHA256SUMS ]]; then
    k2s_log ERROR 'The cluster runs containerd, but the node package has no containerd artifacts (packages/debian13/containerd).'
    exit 1
  fi
fi

k2s_node_check_prerequisites
k2s_node_check_runtime_ownership
if [[ -n $kubeadm_deb ]]; then
  k2s_node_check_package_architecture "$kubeadm_deb"
fi

# GPU support is configured when the node reports an NVIDIA GPU, like on a Windows host. A node without one is
# added as before, and the GPU content of a node package (--include-gpu) is not copied to it.
gpu_count="$(k2s_node_gpu_count)"
gpu_platform=''
skip_gpu=true
if [[ $gpu_count -gt 0 && "$(k2s_runtime_name)" != crio ]]; then
  # the GPU setup configures CRI-O and would start it beside the runtime of the cluster
  k2s_log WARN "[GPU] GPU support of a Linux worker node is available with the CRI-O runtime only; this cluster runs '$(k2s_runtime_name)', so node $ip_address is added without GPU support."
elif [[ $gpu_count -gt 0 ]]; then
  skip_gpu=false
  gpu_platform="$(k2s_node_gpu_platform)"
  k2s_log INFO "[GPU] $gpu_count NVIDIA GPU(s) detected on $ip_address (platform: $gpu_platform)."
else
  k2s_node_gpu_warn_if_driver_missing
fi
node_name="$(k2s_node_hostname)"
k2s_log INFO "[NodeAdd] Node name: $node_name"
k2s_node_check_not_in_cluster "$node_name" "$cluster_config"
flannel_backend="$(k2s_node_flannel_backend)"
host_ip=''
if [[ $flannel_backend == host-gw ]]; then
  host_ip="$(k2s_node_host_ip)"
fi
no_proxy="$(k2s_node_no_proxy "$(k2s_proxy_config_no_proxy "$config_dir")" "$host_ip")"

k2s_node_config_add "$cluster_config" "$node_name"
node_configured=true

k2s_node_copy_artifacts "$package_dir" "$K2S_INSTALL_DIR/cfg/nodeextension/debian13/scripts" "$skip_gpu"
k2s_node_harden prepare
if [[ -z $package_dir ]]; then
  k2s_node_download_packages "$(kubeadm version -o short)" "$proxy"
fi
k2s_node_install_packages "$proxy" "$no_proxy"
k2s_node_select_runtime
if [[ -n $package_dir ]]; then
  k2s_node_import_images
fi
k2s_node_harden cleanup
k2s_node_configure_registry_mirrors
if [[ -n $host_ip ]]; then
  k2s_node_add_routes "$host_ip"
fi

# A failing GPU setup does not fail the node: it is added without GPU support, as on a Windows host.
gpu_ready=false
if [[ $skip_gpu == false ]]; then
  if k2s_node_gpu_setup "$package_dir" "$proxy"; then
    gpu_ready=true
  else
    k2s_log WARN "[GPU] GPU support could not be configured on $node_name; the node is added without it. See $K2S_LOG_FILE."
  fi
fi

k2s_node_join
k2s_node_wait_registered "$node_name"
k2s_node_label_worker "$node_name"
if [[ $gpu_ready == true ]]; then
  k2s_node_gpu_label "$node_name" "$gpu_platform" \
    || k2s_log WARN "[GPU] Node $node_name was not labeled as GPU node; the NVIDIA device plugin is not scheduled on it."
fi
k2s_node_wait_ready "$node_name"
k2s_node_remove_staging

k2s_log INFO "[NodeAdd] Worker node $node_name ($ip_address) added to the cluster."
if [[ $gpu_ready == true ]]; then
  k2s_log INFO "[GPU] Node $node_name is ready for GPU workloads. Enable the 'gpu-node' addon (k2s addons enable gpu-node) to deploy the NVIDIA device plugin."
fi
