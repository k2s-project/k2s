#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0
#
# GPU support for a Debian 13 worker node that is added to a K2s cluster running on this Linux host.
# Used by lib/scripts/linux/debian/worker/bare-metal/Add.sh; counterpart of
# lib/modules/windows/node/k2s.node.module/linuxnode/setup/gpu-worker.module.psm1 on a Windows host.
#
# The node must already have an NVIDIA driver (K2s does not install kernel drivers). When it reports a GPU,
# K2s installs the NVIDIA container toolkit, configures CRI-O (CDI and the 'nvidia' runtime handler) and labels
# the node, so that the device plugin of the gpu-node addon (addons/gpu-node) is scheduled on it:
#   gpu=true, accelerator=nvidia and gpu-platform=bare-metal|wsl.
#
# Needs k2s_node_ssh and the constants of node/worker-node.module.sh.

if [[ -n ${K2S_GPU_WORKER_MODULE_LOADED:-} ]]; then
  return 0
fi
readonly K2S_GPU_WORKER_MODULE_LOADED=1

readonly K2S_NODE_GPU_PACKAGES_DIR="$K2S_NODE_REMOTE_DIR/packages/debian13/nvidia-gpu"
# Image archives of the NVIDIA images in a node package (see imageArchiveName in internal/provider/node_package_images_linux.go).
readonly K2S_NODE_GPU_IMAGE_ARCHIVES='images/nvcr.io_nvidia_*'
readonly K2S_NODE_GPU_PACKAGES_ARCHIVE_DIR='packages/debian13/nvidia-gpu'

# Prints the number of NVIDIA GPUs the driver of the node reports; 0 if there is none. Never fails.
k2s_node_gpu_count() {
  local output count
  # nvidia-smi of a GPU-PV (WSL) worker is in /usr/lib/wsl/lib, which is not in the PATH of a non-interactive SSH session.
  output=$(k2s_node_ssh 'for smi in nvidia-smi /usr/lib/wsl/lib/nvidia-smi /usr/bin/nvidia-smi /usr/local/bin/nvidia-smi; do if command -v "$smi" >/dev/null 2>&1; then "$smi" -L 2>/dev/null; exit; fi; done' 2>/dev/null </dev/null || true)
  count=$(grep -c '^GPU [0-9]*:' <<< "$output" || true)
  printf '%s\n' "${count:-0}"
}

# Warns when the node has NVIDIA hardware but no working driver, the most common reason for a missing GPU.
k2s_node_gpu_warn_if_driver_missing() {
  local hardware
  hardware=$(k2s_node_ssh 'lspci -nn 2>/dev/null | grep -ciE "(vga|3d|display).*nvidia" || true' 2>/dev/null </dev/null || true)
  if [[ ${hardware//[[:space:]]/} =~ ^[1-9][0-9]*$ ]]; then
    k2s_log WARN "[GPU] $K2S_NODE_IP has NVIDIA hardware, but 'nvidia-smi' reports no GPU. Install and load the NVIDIA driver on the node (K2s does not install it); the node is added without GPU support."
  fi
}

# Prints 'wsl' for a node that gets its GPU through GPU paravirtualization (/dev/dxg), otherwise 'bare-metal'.
k2s_node_gpu_platform() {
  if k2s_node_ssh 'test -e /dev/dxg' 2>/dev/null </dev/null; then
    printf 'wsl\n'
  else
    printf 'bare-metal\n'
  fi
}

# Prints the tar options that leave the GPU content of a node package out for a node without GPU.
k2s_node_gpu_package_excludes() {
  printf '%s\n' "--exclude=$K2S_NODE_GPU_PACKAGES_ARCHIVE_DIR" "--exclude=$K2S_NODE_GPU_IMAGE_ARCHIVES"
}

# Online: pre-pulls the device plugin image, so that the DaemonSet does not wait for the pull. Best effort.
k2s_node_gpu_pull_device_plugin_image() {
  local manifest="$K2S_INSTALL_DIR/addons/gpu-node/addon.manifest.yaml" image
  image=$(grep -oE 'nvcr\.io/nvidia/k8s-device-plugin:[A-Za-z0-9_.-]+' "$manifest" 2>/dev/null | head -n 1 || true)
  if [[ -z $image ]]; then
    k2s_log WARN "[GPU] No device plugin image found in $manifest; it is pulled when the DaemonSet starts."
    return 0
  fi
  k2s_log INFO "[GPU] Pulling $image on $K2S_NODE_IP."
  k2s_node_ssh "sudo crictl inspecti $(printf '%q' "$image") >/dev/null 2>&1 || sudo crictl pull $(printf '%q' "$image")" 2>&1 | k2s_log_output \
    || k2s_log WARN "[GPU] Could not pull $image; it is pulled when the DaemonSet starts."
}

# Installs the NVIDIA container toolkit and configures CRI-O. The toolkit comes from the node package when the
# node was added with one (its .deb files are on the node), otherwise from the NVIDIA apt repository.
# Returns non-zero on failure; the caller then adds the node without GPU support, like on a Windows host.
k2s_node_gpu_setup() {
  local package_dir="$1" proxy="$2" packages_path=''
  if [[ -n $package_dir ]]; then
    packages_path="$K2S_NODE_GPU_PACKAGES_DIR"
  fi
  k2s_log INFO "[GPU] Installing the NVIDIA container toolkit on $K2S_NODE_IP ($([[ -n $packages_path ]] && echo 'from the node package' || echo 'online'))."
  # The proxy may contain credentials: it goes through stdin, not through process arguments.
  printf '%s\n' "$proxy" | k2s_node_ssh "sudo bash $K2S_NODE_REMOTE_DIR/scripts/install-nvidia-gpu-packages.sh $(printf '%q -' "$packages_path")" 2>&1 \
    | k2s_node_mask_proxy "$proxy" | k2s_log_output \
    || { k2s_log ERROR "[GPU] Installing the NVIDIA container toolkit failed on $K2S_NODE_IP."; return 1; }

  k2s_log INFO "[GPU] Configuring CRI-O for NVIDIA GPUs on $K2S_NODE_IP."
  k2s_node_ssh "sudo bash $K2S_NODE_REMOTE_DIR/scripts/configure-nvidia-crio.sh" 2>&1 | k2s_log_output \
    || { k2s_log ERROR "[GPU] Configuring CRI-O for NVIDIA GPUs failed on $K2S_NODE_IP."; return 1; }

  if [[ -z $package_dir ]]; then
    k2s_node_gpu_pull_device_plugin_image
  fi
}

# Labels the node, which is what schedules the device plugin on it (see addons/gpu-node/manifests).
k2s_node_gpu_label() {
  local node_name="$1" platform="$2"
  k2s_log INFO "[GPU] Labeling node $node_name as GPU node (platform: $platform)."
  KUBECONFIG="$K2S_NODE_KUBECONFIG" kubectl label node "$node_name" gpu=true accelerator=nvidia "gpu-platform=$platform" --overwrite 2>&1 | k2s_log_output \
    || { k2s_log ERROR "[GPU] Could not label node $node_name as GPU node."; return 1; }
}
