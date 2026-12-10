#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

# Enables the 'gpu-node' addon on a native Linux host: deploys the NVIDIA device plugin on the worker nodes that
# are prepared for GPU workloads (label gpu=true, see lib/modules/linux/node/gpu-worker.module.sh).
# Counterpart of addons/gpu-node/Enable.ps1 on a Windows host. Invoked by 'k2s addons enable gpu-node'.
#
# Without --node, the nodes that 'k2s node add' prepared (it configures nodes that report an NVIDIA GPU) are served.
# With --node, the listed worker nodes are prepared here if they are not yet: the NVIDIA container toolkit is
# installed, CRI-O is configured and the node is labeled, over SSH like 'k2s node add' does. That is the way to make a
# worker a GPU node that was added without GPU content (for instance from a node package without --include-gpu,
# or before its driver was installed). The device plugin is deployed on all nodes labeled gpu=true, as on a Windows host.
#
# The manifests are applied one by one, not as a folder: addons/gpu-node/manifests holds two variants of the
# time-slicing ConfigMap (of which exactly one is applied) and the DCGM exporter, which this addon does not deploy.
#
# Usage: Enable-GpuNode.sh [--time-slices <1-16>] [--node <name>[,<name>...]] [--install-dir <dir>] [--config-dir <dir>]

set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export K2S_INSTALL_DIR="${K2S_INSTALL_DIR:-$(cd "$script_dir/../../../../../.." && pwd)}"
export K2S_LOG_FILE="${K2S_LOG_FILE:-/var/log/k2s.log}"
export KUBECONFIG="${KUBECONFIG:-/etc/kubernetes/admin.conf}"

source "$K2S_INSTALL_DIR/lib/modules/linux/common/logging.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/infra/proxy.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/infra/ssh.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/node/worker-node.module.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/node/gpu-worker.module.sh"

readonly GPU_ADDON_NAMESPACE='gpu-node'
readonly GPU_ADDON_DAEMONSETS=(nvidia-device-plugin nvidia-device-plugin-baremetal)

time_slices=1
node_selection=''
config_dir='/var/lib/k2s'
preserve_time_slicing=false

usage() {
  echo "Usage: $0 [--time-slices <1-16>] [--node <names>] [--preserve-time-slicing] [--install-dir <dir>] [--config-dir <dir>]" >&2
  exit 2
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --time-slices) time_slices="${2:-}"; shift 2 ;;
    --node) node_selection="${2:-}"; shift 2 ;;
    --preserve-time-slicing) preserve_time_slicing=true; shift ;;
    --install-dir) K2S_INSTALL_DIR="${2:-}"; shift 2 ;;
    --config-dir) config_dir="${2:-}"; shift 2 ;;
    -h|--help) usage ;;
    *) echo "Unknown argument: $1" >&2; usage ;;
  esac
done

if [[ ! $time_slices =~ ^[0-9]+$ ]] || (( time_slices < 1 || time_slices > 16 )); then
  k2s_log ERROR "--time-slices must be a number from 1 to 16, got '$time_slices'."
  exit 1
fi

manifests_dir="$K2S_INSTALL_DIR/addons/gpu-node/manifests"
for file in nvidia-device-plugin.yaml time-slicing-config.yaml time-slicing-config-default.yaml; do
  [[ -f $manifests_dir/$file ]] || { k2s_log ERROR "Addon manifest not found: $manifests_dir/$file"; exit 1; }
done
command -v kubectl >/dev/null 2>&1 || { k2s_log ERROR 'kubectl is not available.'; exit 1; }
command -v jq >/dev/null 2>&1 || { k2s_log ERROR 'jq is not available.'; exit 1; }

# Prepares the worker nodes of --node that are not yet GPU nodes. A node that has the labels gpu=true and gpu-platform
# was prepared by 'k2s node add' (or an earlier run) and is left as it is.
prepare_node() {
  local node="$1" node_os labels gpu_count platform proxy

  node_os="$(kubectl get node "$node" --ignore-not-found -o jsonpath='{.status.nodeInfo.operatingSystem}')" \
    || { k2s_log ERROR "Could not read node $node."; return 1; }
  if [[ -z $node_os ]]; then
    k2s_log ERROR "Node $node was not found in the cluster."
    return 1
  fi
  if [[ $node_os != linux ]]; then
    k2s_log ERROR "Node $node has OS '$node_os'. gpu-node can only target Linux nodes."
    return 1
  fi

  labels="$(kubectl get node "$node" -o json | jq -r '(.metadata.labels.gpu // "") + "/" + (.metadata.labels["gpu-platform"] // "")')" \
    || { k2s_log ERROR "Could not read the labels of node $node."; return 1; }
  if [[ $labels == true/bare-metal || $labels == true/wsl ]]; then
    k2s_log INFO "[GPU] Node $node is already prepared for GPU workloads."
    return 0
  fi

  # Reaches the node by the SSH entry that 'k2s node add' wrote to cluster.json.
  k2s_node_configure_from_config "$config_dir/cluster.json" "$node" || return 1
  gpu_count="$(k2s_node_gpu_count)"
  if [[ $gpu_count -lt 1 ]]; then
    k2s_log ERROR "Node $node ($K2S_NODE_IP) reports no NVIDIA GPU. Install and load the NVIDIA driver on the node (K2s does not install it); 'nvidia-smi -L' has to list the GPUs."
    return 1
  fi
  platform="$(k2s_node_gpu_platform)"
  k2s_log INFO "[GPU] Preparing node $node ($K2S_NODE_IP): $gpu_count NVIDIA GPU(s), platform $platform."
  k2s_log WARN "[GPU] CRI-O of node $node is restarted to apply the NVIDIA configuration."

  proxy="$(k2s_proxy_config_http "$config_dir")"
  k2s_node_copy_artifacts '' "$K2S_INSTALL_DIR/cfg/nodeextension/debian13/scripts" false \
    || { k2s_log ERROR "Could not copy the GPU setup scripts to node $node."; return 1; }
  if ! k2s_node_gpu_setup '' "$proxy"; then
    k2s_node_remove_staging
    k2s_log ERROR "GPU support could not be configured on node $node. The toolkit is downloaded from the NVIDIA apt repository; a node without internet access has to be re-added with a node package created with --include-gpu (see 'k2s system package --node-package')."
    return 1
  fi
  k2s_node_remove_staging
  k2s_node_gpu_label "$node" "$platform"
}

target_nodes=()
if [[ -n $node_selection ]]; then
  IFS=',' read -r -a requested_nodes <<< "$node_selection"
  for requested in "${requested_nodes[@]}"; do
    requested="${requested//[[:space:]]/}"
    requested="${requested,,}"
    [[ -n $requested ]] || continue
    [[ " ${target_nodes[*]:-} " == *" $requested "* ]] || target_nodes+=("$requested")
  done
  if [[ ${#target_nodes[@]} -eq 0 ]]; then
    k2s_log ERROR '--node needs at least one node name.'
    exit 1
  fi
  for node in "${target_nodes[@]}"; do
    prepare_node "$node" || exit 1
  done
fi

gpu_node_names="$(kubectl get nodes -l gpu=true -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')" \
  || { k2s_log ERROR 'Could not list the nodes of the cluster.'; exit 1; }
gpu_nodes=()
if [[ -n $gpu_node_names ]]; then
  mapfile -t gpu_nodes <<< "$gpu_node_names"
fi
if [[ ${#gpu_nodes[@]} -eq 0 ]]; then
  k2s_log ERROR "No node is prepared for GPU workloads. Add a Linux worker with an NVIDIA driver using 'k2s node add' (the GPU is detected and configured automatically), or name an existing worker with 'k2s addons enable gpu-node --node <name>'."
  exit 1
fi
k2s_log INFO "[GPU] Deploying the NVIDIA device plugin for: ${gpu_nodes[*]}"

if [[ $preserve_time_slicing == true ]]; then
  k2s_log INFO '[GPU] Preserving the existing GPU time-slicing configuration.'
elif (( time_slices > 1 )); then
  k2s_log INFO "[GPU] Configuring GPU time-slicing (replicas per GPU: $time_slices)"
  sed "s/__TIME_SLICES__/$time_slices/" "$manifests_dir/time-slicing-config.yaml" | kubectl apply -f - 2>&1 | k2s_log_output \
    || { k2s_log ERROR 'Applying the time-slicing configuration failed.'; exit 1; }
else
  kubectl apply -f "$manifests_dir/time-slicing-config-default.yaml" 2>&1 | k2s_log_output \
    || { k2s_log ERROR 'Applying the time-slicing configuration failed.'; exit 1; }
fi

kubectl apply -f "$manifests_dir/nvidia-device-plugin.yaml" 2>&1 | k2s_log_output \
  || { k2s_log ERROR 'Applying the NVIDIA device plugin failed.'; exit 1; }

# The ConfigMap is mounted with subPath, so running plugin pods only pick up a changed configuration after a restart.
if [[ $preserve_time_slicing != true ]]; then
  for daemonset in "${GPU_ADDON_DAEMONSETS[@]}"; do
    kubectl -n "$GPU_ADDON_NAMESPACE" rollout restart "daemonset/$daemonset" 2>&1 | k2s_log_output \
      || { k2s_log ERROR "Restarting the NVIDIA device plugin DaemonSet $daemonset failed."; exit 1; }
  done
fi

for daemonset in "${GPU_ADDON_DAEMONSETS[@]}"; do
  kubectl -n "$GPU_ADDON_NAMESPACE" rollout status "daemonset/$daemonset" --timeout=180s 2>&1 | k2s_log_output \
    || { k2s_log ERROR "The NVIDIA device plugin DaemonSet $daemonset did not become ready. Check: kubectl -n $GPU_ADDON_NAMESPACE logs daemonset/$daemonset"; exit 1; }
done

# Nodes that were asked for must advertise GPUs; without --node every GPU node is checked.
nodes_to_verify=("${gpu_nodes[@]}")
if [[ ${#target_nodes[@]} -gt 0 ]]; then
  nodes_to_verify=("${target_nodes[@]}")
fi
for node in "${nodes_to_verify[@]}"; do
  registered=false
  for _ in $(seq 1 30); do
    gpu_count="$(kubectl get node "$node" -o jsonpath='{.status.allocatable.nvidia\.com/gpu}' 2>/dev/null || true)"
    if [[ $gpu_count =~ ^[0-9]+$ ]] && (( gpu_count > 0 )); then
      registered=true
      k2s_log INFO "[GPU] Node $node advertises $gpu_count nvidia.com/gpu slot(s)."
      break
    fi
    sleep 2
  done
  if [[ $registered != true ]]; then
    k2s_log ERROR "Node $node did not advertise nvidia.com/gpu within 60 seconds. Check the NVIDIA driver and container toolkit on the node and the device plugin pod logs in namespace $GPU_ADDON_NAMESPACE."
    exit 1
  fi
done

k2s_log INFO '[GPU] The gpu-node addon is enabled.'
