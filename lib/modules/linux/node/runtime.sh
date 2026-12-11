#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0
#
# Container runtime of a Linux node. A node can carry containerd and CRI-O, but runs exactly one of
# them: the runtime that was selected when the cluster was installed (K2S_LINUX_RUNTIME).

if [[ -n ${K2S_RUNTIME_SH_LOADED:-} ]]; then
  return 0
fi
readonly K2S_RUNTIME_SH_LOADED=1

# install-containerd-artifacts.sh marks the configuration of the containerd that K2s installed
: "${K2S_CONTAINERD_CONFIG_FILE:=/etc/containerd/config.toml}"
readonly K2S_CONTAINERD_OWNERSHIP_MARK='^# Managed by K2s'
: "${K2S_CRICTL_CONFIG_FILE:=/etc/crictl.yaml}"
# seconds that the containers of a node get to end by themselves when the node stops
: "${K2S_CONTAINER_STOP_TIMEOUT:=30}"
# namespace of the images and containers that the kubelet uses
readonly K2S_CONTAINERD_NAMESPACE='k8s.io'

# Takes the runtime of the installed cluster from its setup, unless the caller already set one.
# Without an argument the setup is the one in K2S_CONFIG_DIR, or in the default configuration directory.
# A setup that predates the runtime selection runs CRI-O.
k2s_runtime_load() {
  local config_dir="${1:-${K2S_CONFIG_DIR:-/var/lib/k2s}}"
  if [[ -z "${K2S_LINUX_RUNTIME:-}" && -n "$config_dir" && -f "$config_dir/setup.json" ]]; then
    # a setup that cannot be read must not pass for a setup without a runtime, which runs CRI-O
    if ! K2S_LINUX_RUNTIME=$(jq -r '.LinuxContainerRuntime // empty' "$config_dir/setup.json"); then
      printf 'Cannot read the Linux container runtime from %s\n' "$config_dir/setup.json" >&2
      return 2
    fi
  fi
  K2S_LINUX_RUNTIME=${K2S_LINUX_RUNTIME:-crio}
  k2s_runtime_service "$K2S_LINUX_RUNTIME" >/dev/null || { printf 'Unsupported Linux container runtime: %s\n' "$K2S_LINUX_RUNTIME" >&2; return 2; }
  export K2S_LINUX_RUNTIME
}

# Prints the runtime of the cluster.
k2s_runtime_name() {
  printf '%s\n' "${K2S_LINUX_RUNTIME:-crio}"
}

# Prints the systemd service of a runtime; without an argument, of the runtime of the cluster.
k2s_runtime_service() {
  case "${1:-$(k2s_runtime_name)}" in
    containerd) printf 'containerd\n' ;;
    crio) printf 'crio\n' ;;
    *) return 1 ;;
  esac
}

# Prints all services of a runtime in start order. BuildKit builds into the image store of containerd.
k2s_runtime_services() {
  case "${1:-$(k2s_runtime_name)}" in
    containerd) printf 'containerd\nbuildkit\n' ;;
    crio) printf 'crio\n' ;;
    *) return 1 ;;
  esac
}

# Prints the CRI socket of a runtime; without an argument, of the runtime of the cluster.
k2s_runtime_cri_socket() {
  case "${1:-$(k2s_runtime_name)}" in
    containerd) printf 'unix:///run/containerd/containerd.sock\n' ;;
    crio) printf 'unix:///run/crio/crio.sock\n' ;;
    *) return 1 ;;
  esac
}

# Prints the command that loads an image archive into the image store of the cluster runtime.
# containerd registers a layer before the files of the layer are on the disk. A power loss in that moment
# leaves a layer without files, which containerd keeps for a day and which every later import of the image
# uses. '--sync-fs' writes the files first; it has an effect only together with '--local'.
k2s_runtime_image_import_command() {
  local archive="$1"
  case "$(k2s_runtime_name)" in
    containerd) printf 'ctr -n %s images import --local --sync-fs %s && sync\n' "$K2S_CONTAINERD_NAMESPACE" "$archive" ;;
    crio) printf 'buildah pull oci-archive:%s\n' "$archive" ;;
    *) return 1 ;;
  esac
}

# Writes the image store of this node to the disk after an image was added to it. Only containerd
# needs it, see k2s_runtime_image_import_command.
k2s_runtime_sync_image_store() {
  [[ "$(k2s_runtime_name)" != containerd ]] || sync
}

# Succeeds if the containerd of this node was installed by K2s. A machine can come with its own
# containerd, for example as part of Docker; K2s leaves that one alone.
k2s_runtime_containerd_is_managed() {
  grep -qs "$K2S_CONTAINERD_OWNERSHIP_MARK" "$K2S_CONTAINERD_CONFIG_FILE"
}

# Succeeds if this machine has a containerd that K2s did not install.
k2s_runtime_containerd_is_foreign() {
  local path
  ! k2s_runtime_containerd_is_managed || return 1
  for path in "$K2S_CONTAINERD_CONFIG_FILE" /usr/bin/containerd /usr/local/bin/containerd \
    /etc/systemd/system/containerd.service /usr/lib/systemd/system/containerd.service /lib/systemd/system/containerd.service; do
    [[ ! -e "$path" ]] || return 0
  done
  return 1
}

# Succeeds if K2s may act on the runtime of the cluster: on CRI-O, and on the containerd that it installed.
# The containers and the service of another containerd belong to something else on the machine.
k2s_runtime_is_managed() {
  [[ "$(k2s_runtime_name)" != containerd ]] || k2s_runtime_containerd_is_managed
}

# Stops a runtime and keeps it from starting at boot. A runtime that is not installed is skipped,
# and so is a containerd that K2s did not install.
k2s_runtime_disable() {
  local runtime="$1" service
  if [[ "$runtime" == containerd ]] && ! k2s_runtime_containerd_is_managed; then
    return 0
  fi
  for service in $(k2s_runtime_services "$runtime" | tac); do
    systemctl disable --now "$service" 2>/dev/null || true
  done
  if systemctl is-active --quiet "$(k2s_runtime_service "$runtime")"; then
    k2s_log ERROR "The container runtime '$runtime' is still active."
    return 1
  fi
}

# Waits until a runtime answers CRI requests. It accepts them only some time after its service started.
k2s_runtime_wait_ready() {
  local socket attempt
  socket="$(k2s_runtime_cri_socket "${1:-}")" || return 1
  for attempt in 1 2 3 4 5 6 7 8 9 10; do
    crictl --runtime-endpoint "$socket" version >/dev/null 2>&1 && return 0
    sleep 2
  done
  crictl --runtime-endpoint "$socket" version
}

# Makes the runtime of the cluster the only active one on this node: kubeadm and crictl need exactly
# one CRI endpoint. The other runtime is stopped, crictl is pointed to the selected one, which is
# then enabled and started.
k2s_runtime_select() {
  local runtime service socket other
  runtime="$(k2s_runtime_name)"
  service="$(k2s_runtime_service "$runtime")" || { k2s_log ERROR "Unsupported Linux container runtime: $runtime"; return 1; }
  socket="$(k2s_runtime_cri_socket "$runtime")"
  if ! systemctl cat "$service.service" >/dev/null 2>&1; then
    k2s_log ERROR "The container runtime '$runtime' is not installed on this node."
    return 1
  fi
  for other in containerd crio; do
    [[ "$other" != "$runtime" ]] || continue
    k2s_runtime_disable "$other" || return 1
  done
  printf 'runtime-endpoint: %s\nimage-endpoint: %s\ntimeout: 30\n' "$socket" "$socket" > "$K2S_CRICTL_CONFIG_FILE" || return 1
  systemctl daemon-reload || return 1
  systemctl enable --now "$service" || return 1
  k2s_runtime_wait_ready "$runtime"
}

# Starts the runtime of the cluster.
k2s_runtime_start() {
  systemctl start "$(k2s_runtime_service)"
}

# Stops all pods of the node. Their containers are stopped first, all at once and with time to end by
# themselves: stopping a pod ends what is left of it at once.
k2s_runtime_stop_pods() {
  local socket service containers container pod
  local -a stops=()
  command -v crictl >/dev/null 2>&1 || return 0
  socket="$(k2s_runtime_cri_socket)" || return 1
  service="$(k2s_runtime_service)" || return 1
  systemctl is-active --quiet "$service" || return 0
  if ! containers="$(crictl --runtime-endpoint "$socket" ps -q 2>/dev/null)"; then
    k2s_log WARN 'The containers of this node cannot be listed and are not stopped.'
    return 0
  fi
  for container in $containers; do
    crictl --runtime-endpoint "$socket" stop --timeout "$K2S_CONTAINER_STOP_TIMEOUT" "$container" >/dev/null 2>&1 &
    stops+=("$!")
  done
  [[ ${#stops[@]} -eq 0 ]] || wait "${stops[@]}" || true
  for pod in $(crictl --runtime-endpoint "$socket" pods -q 2>/dev/null); do
    crictl --runtime-endpoint "$socket" stopp "$pod" >/dev/null 2>&1 || true
  done
}

# CRI-O runs every container under its own conmon outside crio.service, so stopping the service leaves
# all pods running. They are stopped through CRI-O first, as K2s did before containerd was selectable.
k2s_runtime_stop_crio_pods() {
  local socket pod
  command -v crictl >/dev/null 2>&1 && systemctl is-active --quiet crio || return 0
  socket="$(k2s_runtime_cri_socket crio)"
  for pod in $(crictl --runtime-endpoint "$socket" pods -q 2>/dev/null); do
    crictl --runtime-endpoint "$socket" stopp "$pod" >/dev/null 2>&1 || true
  done
}

# Stops the runtime of the cluster. Neither runtime ends its containers when its service stops
# (containerd leaves its shims, CRI-O its conmon processes), so the pods are stopped first.
k2s_runtime_stop() {
  local service
  if ! k2s_runtime_is_managed; then
    ! k2s_runtime_containerd_is_foreign || k2s_log WARN 'The containerd of this machine was not installed by K2s and is left running.'
    return 0
  fi
  if [[ "$(k2s_runtime_name)" == containerd ]]; then
    k2s_runtime_stop_pods
  else
    k2s_runtime_stop_crio_pods
  fi
  for service in $(k2s_runtime_services | tac); do
    systemctl stop "$service" 2>/dev/null || true
  done
}
