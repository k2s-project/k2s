#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

if [[ -n ${K2S_LIFECYCLE_SH_LOADED:-} ]]; then
  return 0
fi
readonly K2S_LIFECYCLE_SH_LOADED=1

k2s_load_operation() {
  if [[ "${1:-}" != '--operation-file' || -z "${2:-}" ]]; then
    printf '%s\n' 'Expected --operation-file <configuration.json>. Use the k2s CLI to generate the operation configuration.' >&2
    return 2
  fi
  if [[ ! -f "$2" ]]; then
    printf 'Lifecycle operation file does not exist: %s\n' "$2" >&2
    return 2
  fi
  if [[ $(stat -c '%a' "$2") != 600 ]]; then
    printf 'Lifecycle operation file must have permissions 0600: %s\n' "$2" >&2
    return 1
  fi
  jq -e '(.installDir | type == "string" and length > 0) and (.configDir | type == "string" and length > 0) and ((.noProxy // []) | type == "array") and ((.skipStart // false) | type == "boolean") and ((.skipPurge // false) | type == "boolean") and ((.noRestart // false) | type == "boolean") and ((.stopAuthorized // false) | type == "boolean")' "$2" >/dev/null || {
    printf 'Invalid lifecycle operation configuration: %s\n' "$2" >&2
    return 2
  }
  K2S_INSTALL_DIR=$(jq -er '.installDir' "$2") || return 2
  K2S_CONFIG_DIR=$(jq -er '.configDir' "$2") || return 2
  K2S_VERSION=$(jq -r '.version // empty' "$2") || return 2
  K2S_CLUSTER_NAME=$(jq -r '.clusterName // "k2s-cluster"' "$2") || return 2
  K2S_CONTROL_PLANE_HOSTNAME=$(jq -r '.controlPlaneHostname // empty' "$2") || return 2
  # Kubernetes node and static pod names are always lower case (kubeadm lowercases the host name), so the
  # name stored in setup.json and on the worker must be, too: tests and tools derive pod names from it.
  K2S_CONTROL_PLANE_HOSTNAME=${K2S_CONTROL_PLANE_HOSTNAME:-$(hostname)}
  K2S_CONTROL_PLANE_HOSTNAME=${K2S_CONTROL_PLANE_HOSTNAME,,}
  K2S_PROXY=$(jq -r '.proxy // empty' "$2") || return 2
  K2S_NO_PROXY=$(jq -r '.noProxy // [] | join(",")' "$2") || return 2
  K2S_SKIP_START=$(jq -r '.skipStart // false' "$2") || return 2
  K2S_SKIP_PURGE=$(jq -r '.skipPurge // false' "$2") || return 2
  K2S_NO_RESTART=$(jq -r '.noRestart // false' "$2") || return 2
  K2S_STOP_AUTHORIZED=$(jq -r '.stopAuthorized // false' "$2") || return 2
  K2S_LINUX_ONLY=$(jq -r '.linuxOnly // false' "$2") || return 2
  K2S_WORKER_CPU_COUNT=$(jq -r '.workerCPUCount // empty' "$2") || return 2
  K2S_WORKER_MEMORY=$(jq -r '.workerMemory // empty' "$2") || return 2
  K2S_WORKER_DISK_SIZE=$(jq -r '.workerDiskSize // empty' "$2") || return 2
  K2S_WORKER_CPU_COUNT=${K2S_WORKER_CPU_COUNT:-4}
  K2S_WORKER_MEMORY=${K2S_WORKER_MEMORY:-8GB}
  K2S_WORKER_DISK_SIZE=${K2S_WORKER_DISK_SIZE:-64GB}
  K2S_WORKER_IMAGE_PATH=$(jq -r '.workerImagePath // empty' "$2") || return 2
  export K2S_INSTALL_DIR K2S_CONFIG_DIR K2S_VERSION K2S_CLUSTER_NAME K2S_CONTROL_PLANE_HOSTNAME K2S_PROXY K2S_NO_PROXY K2S_SKIP_START K2S_SKIP_PURGE K2S_NO_RESTART K2S_STOP_AUTHORIZED K2S_LINUX_ONLY K2S_WORKER_CPU_COUNT K2S_WORKER_MEMORY K2S_WORKER_DISK_SIZE K2S_WORKER_IMAGE_PATH
}

k2s_lock_and_run() {
  mkdir -p "$K2S_CONFIG_DIR" || return 1
  exec 9>"$K2S_CONFIG_DIR/lifecycle.lock"
  flock -w 300 9 || { k2s_log ERROR 'Timed out waiting for another K2s lifecycle operation.'; return 1; }
  "$@"
  local exit_code=$?
  flock -u 9
  exec 9>&-
  return "$exit_code"
}
k2s_cfg() { jq -er "$1" "$K2S_INSTALL_DIR/cfg/config.json"; }
k2s_kubectl() { kubectl --kubeconfig /etc/kubernetes/admin.conf "$@"; }
# kubectl --timeout does not limit the requests before a wait starts, so bound the whole invocation.
k2s_kubectl_within() { local seconds="$1"; shift; timeout --kill-after=5 "$seconds" kubectl --kubeconfig /etc/kubernetes/admin.conf "$@"; }

readonly K2S_KUBECTL_REQUEST_TIMEOUT_SECONDS=10

# Prints the kubectl request timeout for a poll: the time left until the deadline, at most the default.
k2s_kubectl_poll_timeout() {
  local remaining=$(($1 - SECONDS))
  (( remaining < K2S_KUBECTL_REQUEST_TIMEOUT_SECONDS )) || remaining=$K2S_KUBECTL_REQUEST_TIMEOUT_SECONDS
  (( remaining > 0 )) || remaining=1
  printf '%ss' "$remaining"
}

k2s_merge_no_proxy() {
  local pod_cidr service_cidr
  pod_cidr=$(k2s_cfg '.smallsetup.podNetworkCIDR') || return 1
  service_cidr=$(k2s_cfg '.smallsetup.servicesCIDR') || return 1
  K2S_NO_PROXY=$(printf '%s\n' "${K2S_NO_PROXY//,/$'\n'}" localhost 127.0.0.1 ::1 "$pod_cidr" "$service_cidr" .svc .cluster.local | awk 'NF && !seen[$0]++' | paste -sd, -)
  export K2S_NO_PROXY
}

k2s_require_host() {
  [[ ${EUID} -eq 0 ]] || { k2s_log_prereq_failure 'K2s Linux host operations must be run as root.'; return 3; }
  k2s_require_install_dir || return 1
  [[ $(. /etc/os-release; printf '%s-%s' "$ID" "$VERSION_ID") == debian-13* ]] || { k2s_log_prereq_failure 'K2s native Linux hosts require Debian 13.'; return 3; }
  local tool
  for tool in jq flock systemctl apt-get dpkg modprobe sysctl chattr lsattr ip ss; do
    command -v "$tool" >/dev/null 2>&1 || { k2s_log_prereq_failure "Required command is not available: $tool"; return 4; }
  done
  for tool in ssh ssh-keygen; do
    command -v "$tool" >/dev/null 2>&1 || { k2s_log_prereq_failure "Required command $tool is not available. Install the package openssh-client."; return 4; }
  done
  # The kube-apiserver client certificate for the ClusterIP webhook is issued with openssl (clusterip-webhook-auth.sh).
  command -v openssl >/dev/null 2>&1 || { k2s_log_prereq_failure 'Required command openssl is not available. Install the package openssl.'; return 4; }
  [[ $(wc -l < /proc/swaps) -le 1 ]] || { k2s_log_prereq_failure 'Swap must be disabled on the host.'; return 3; }
}

k2s_windows_worker_install() {
  [[ "$K2S_LINUX_ONLY" == true ]] || k2s_windows_worker_provision
}

k2s_control_plane_install() {
  local pod service cfg; pod=$(k2s_cfg '.smallsetup.podNetworkCIDR'); service=$(k2s_cfg '.smallsetup.servicesCIDR'); cfg=$(mktemp)
  cat > "$cfg" <<EOF
apiVersion: kubeadm.k8s.io/v1beta4
kind: InitConfiguration
nodeRegistration:
  criSocket: unix:///var/run/crio/crio.sock
---
apiVersion: kubeadm.k8s.io/v1beta4
kind: ClusterConfiguration
kubernetesVersion: $K2S_VERSION
networking:
  podSubnet: $pod
  serviceSubnet: $service
EOF
  systemctl enable --now crio || { rm -f "$cfg"; return 1; }
  kubeadm init --config="$cfg" || { rm -f "$cfg"; return 1; }
  rm -f "$cfg"
  systemctl enable kubelet || true
  local user="${SUDO_USER:-root}" home; home=$(getent passwd "$user" | cut -d: -f6); mkdir -p "$home/.kube"; cp /etc/kubernetes/admin.conf "$home/.kube/config"; chown -R "$user":"$(id -gn "$user")" "$home/.kube"
}

k2s_configure_kube_proxy_kubeswitch() {
  [[ "$K2S_LINUX_ONLY" == true ]] && return 0
  local kube_switch config_map
  kube_switch=$(k2s_cfg '.smallsetup.kubeSwitch') || return 1
  config_map=$(mktemp)
  k2s_kubectl -n kube-system get configmap kube-proxy -o json > "$config_map" || { rm -f "$config_map"; return 1; }
  jq --arg address "$kube_switch" '.data["config.conf"] |= sub("bindAddress: [^\\n]+"; "bindAddress: " + $address)' "$config_map" | k2s_kubectl apply -f - || { rm -f "$config_map"; return 1; }
  rm -f "$config_map"
  k2s_kubectl -n kube-system delete pods -l k8s-app=kube-proxy --ignore-not-found || return 1
  k2s_kubectl -n kube-system rollout status daemonset/kube-proxy --timeout=120s
}

k2s_install_control_plane_tools() {
  local script="$K2S_INSTALL_DIR/lib/modules/windows/node/k2s.node.module/linuxnode/distros/scripts/install-cli-tools.sh"
  [[ -f "$script" ]] || return 1
  bash "$script" || return 1
  command -v helm yq >/dev/null
}

k2s_enable_host_ssh() {
  if ! systemctl cat ssh.service >/dev/null 2>&1; then
    k2s_log WARN 'OpenSSH Server is not installed; inbound SSH access to the native Debian host is unavailable.'
    return 0
  fi
  k2s_log INFO 'Enabling SSH access on the native Debian host.'
  systemctl enable --now ssh || { k2s_log WARN 'Could not enable the native Debian host SSH service.'; return 0; }
}

k2s_clusterip_webhook_auth_script() {
  printf '%s\n' "$K2S_INSTALL_DIR/lib/modules/windows/node/k2s.node.module/linuxnode/distros/scripts/clusterip-webhook-auth.sh"
}

k2s_clusterip_webhook_auth_exit_reason() {
  case "$1" in
    1) printf '%s' 'failed' ;;
    2) printf '%s' 'usage error' ;;
    3) printf '%s' 'conflict with existing configuration; nothing was changed' ;;
    4) printf '%s' 'missing prerequisite' ;;
    5) printf '%s' 'failed; the previous configuration was restored and verified' ;;
    6) printf '%s' 'failed; restoring the previous configuration could NOT be confirmed' ;;
    *) printf '%s' 'failed with an unexpected exit code' ;;
  esac
}

# Runs one command of clusterip-webhook-auth.sh (mutual TLS between kube-apiserver and the ClusterIP webhook).
# Succeeds only with exit code 0 and the success marker on the last output line.
k2s_clusterip_webhook_auth() {
  local command="$1" script output exit_code=0 last_line
  shift
  script=$(k2s_clusterip_webhook_auth_script)
  [[ -f "$script" && ! -L "$script" ]] || { k2s_log ERROR "[ClusterIP-Webhook] Provisioning script is missing: $script"; return 1; }
  output=$(bash "$script" "$command" "$@" 2>&1) || exit_code=$?
  K2S_WEBHOOK_AUTH_OUTPUT="$output"
  [[ -z "$output" ]] || printf '%s\n' "$output" | k2s_log_output
  last_line=$(printf '%s\n' "$output" | awk 'NF { line = $0 } END { print line }')
  if (( exit_code == 0 )) && [[ "$last_line" == "K2S-WEBHOOK-AUTH-OK:$command" ]]; then
    k2s_log INFO "[ClusterIP-Webhook] clusterip-webhook-auth.sh $command succeeded."
    return 0
  fi
  if (( exit_code == 0 )); then
    k2s_log ERROR "[ClusterIP-Webhook] clusterip-webhook-auth.sh $command ended without its success marker; treating it as failed."
    return 1
  fi
  k2s_log ERROR "[ClusterIP-Webhook] clusterip-webhook-auth.sh $command: $(k2s_clusterip_webhook_auth_exit_reason "$exit_code") (exit code $exit_code). See $K2S_LOG_FILE."
  return "$exit_code"
}

# verify may be inconclusive because of concurrent admissions; it is repeated once in that case only.
k2s_clusterip_webhook_verify() {
  local exit_code=0
  k2s_clusterip_webhook_auth verify || exit_code=$?
  (( exit_code != 0 )) || return 0
  if printf '%s\n' "$K2S_WEBHOOK_AUTH_OUTPUT" | grep -qx 'K2S-WEBHOOK-AUTH-VERIFY:inconclusive'; then
    k2s_log WARN '[ClusterIP-Webhook] The webhook verification was inconclusive; repeating it once.'
    exit_code=0
    k2s_clusterip_webhook_auth verify || exit_code=$?
  fi
  return "$exit_code"
}

k2s_clusterip_webhook_diagnostics() {
  k2s_kubectl -n k2s-webhook get pods -o wide 2>&1 | k2s_log_output || true
  k2s_kubectl -n k2s-webhook get events --sort-by=.lastTimestamp 2>&1 | tail -n 40 | k2s_log_output || true
}

# Deploys the ClusterIP allocation webhook with mutual TLS: the webhook requires the kube-apiserver client
# certificate (--client-ca-file from ConfigMap clusterip-webhook-client-ca), so the credentials, the kube-apiserver
# admission configuration and the published client CA must exist before the Deployment is applied.
k2s_deploy_clusterip_webhook() {
  local manifest_dir="$K2S_INSTALL_DIR/lib/manifests/clusterip-webhook" manifest command
  k2s_log INFO '[ClusterIP-Webhook] Deploying ClusterIP allocation webhook.'
  for manifest in namespace.yaml rbac.yaml; do
    k2s_kubectl apply -f "$manifest_dir/$manifest" || return 1
  done
  k2s_log INFO '[ClusterIP-Webhook] Provisioning kube-apiserver client credentials for the webhook (mutual TLS).'
  for command in provision ensure-apiserver publish; do
    k2s_clusterip_webhook_auth "$command" || return $?
  done
  if [[ -n $(k2s_kubectl get mutatingwebhookconfiguration k2s-webhook --ignore-not-found -o name) ]]; then
    k2s_log INFO '[ClusterIP-Webhook] MutatingWebhookConfiguration k2s-webhook exists; keeping its caBundle.'
  else
    k2s_kubectl apply -f "$manifest_dir/webhook-config.yaml" || return 1
  fi
  local rendered_deployment linux_service windows_service
  linux_service=$(k2s_cfg '.smallsetup.servicesCIDRLinux') || return 1
  windows_service=$(k2s_cfg '.smallsetup.servicesCIDRWindows') || return 1
  rendered_deployment=$(mktemp)
  sed "s|--linux-subnet=172.21.0.0/24|--linux-subnet=$linux_service|;s|--windows-subnet=172.21.1.0/24|--windows-subnet=$windows_service|" "$manifest_dir/deployment.yaml" > "$rendered_deployment" || { rm -f "$rendered_deployment"; return 1; }
  k2s_kubectl apply -f "$rendered_deployment" || { rm -f "$rendered_deployment"; return 1; }
  rm -f "$rendered_deployment"
  if ! k2s_kubectl -n k2s-webhook rollout status deployment/clusterip-webhook --timeout=120s; then
    k2s_log ERROR '[ClusterIP-Webhook] ClusterIP webhook rollout did not complete. Capturing pod and event diagnostics.'
    k2s_clusterip_webhook_diagnostics
    return 1
  fi
  k2s_log INFO '[ClusterIP-Webhook] Verifying webhook mutual TLS.'
  k2s_clusterip_webhook_verify
}

# Makes 'k2s' available on the PATH of every user, also in 'sudo k2s' (sudo's secure_path contains
# /usr/local/bin), the way kubectl is. A link keeps the executable in the installation directory, which
# the CLI derives from its resolved location. A different file already at that path is left alone.
K2S_CLI_LINK=/usr/local/bin/k2s

k2s_cli_link_install() {
  local target="$K2S_INSTALL_DIR/k2s"
  if [[ ! -x "$target" ]]; then
    k2s_log WARN "Not linking k2s into /usr/local/bin: $target is not an executable."
    return 0
  fi
  if [[ -e "$K2S_CLI_LINK" ]] && [[ "$(readlink -f "$K2S_CLI_LINK")" != "$(readlink -f "$target")" ]]; then
    k2s_log WARN "Not linking k2s into /usr/local/bin: $K2S_CLI_LINK already exists and points elsewhere."
    return 0
  fi
  ln -sfn "$target" "$K2S_CLI_LINK" || { k2s_log WARN "Could not create $K2S_CLI_LINK."; return 0; }
  k2s_log INFO "Linked $K2S_CLI_LINK to $target."
}

# Removes only the link made by k2s_cli_link_install, never a file or a link to another installation.
k2s_cli_link_remove() {
  [[ -L "$K2S_CLI_LINK" && "$(readlink -f "$K2S_CLI_LINK")" == "$(readlink -f "$K2S_INSTALL_DIR/k2s")" ]] || return 0
  rm -f "$K2S_CLI_LINK"
}

# Short commands for the everyday kubectl calls, the Linux counterpart of the batch files in bin\ on a
# Windows host (kgp, kd, kl, ...). They are small scripts and not shell aliases, so that they also work
# with sudo and from scripts. Each one carries the marker below; a command of that name that does not
# carry it is not ours and is left alone.
K2S_SHORTCUT_DIR=/usr/local/bin
K2S_SHORTCUT_MARKER='# k2s-shortcut: created by the K2s installation, removed on uninstall'
K2S_SHORTCUT_NAMES=(k ka kaf kd kdp kdpn kg kgn kgp kl krp kcp ks c)

k2s_shortcut_body() {
  case "$1" in
    k)    echo 'exec kubectl "$@"' ;;
    ka)   echo 'exec kubectl apply "$@"' ;;
    kaf)  echo 'exec kubectl apply -f "$@"' ;;
    kd)   echo 'exec kubectl describe "$@"' ;;
    kdp)  echo 'exec kubectl describe pod "$@"' ;;
    kdpn) echo 'exec kubectl describe pod -n "$@"' ;;
    kg)   echo 'exec kubectl get "$@"' ;;
    kgn)  echo 'exec kubectl get nodes -o wide "$@"' ;;
    kgp)  echo 'exec kubectl get pods -o wide -A "$@"' ;;
    kl)   echo 'exec kubectl logs "$@"' ;;
    krp)  echo 'echo "removing pod $*"'; echo 'exec kubectl delete pod "$@" --force' ;;
    kcp)  echo 'echo "cleanup of all succeeded pods..."'
          echo 'kubectl delete pod --field-selector=status.phase==Succeeded -A'
          echo "kubectl get pods -A --field-selector=status.phase==Failed -o json | jq -r '.items[] | select(.status.reason == \"Evicted\") | [.metadata.namespace, .metadata.name] | @tsv' | while read -r ns name; do kubectl delete pod -n \"\$ns\" \"\$name\"; done" ;;
    ks)   echo 'exec k2s status -o wide' ;;
    c)    echo 'exec crictl "$@"' ;;
    *)    return 1 ;;
  esac
}

k2s_shortcuts_install() {
  local name path skipped=()
  for name in "${K2S_SHORTCUT_NAMES[@]}"; do
    path="$K2S_SHORTCUT_DIR/$name"
    if [[ -e "$path" || -L "$path" ]] && ! grep -qxF "$K2S_SHORTCUT_MARKER" "$path" 2>/dev/null; then
      skipped+=("$name")
      continue
    fi
    { printf '#!/bin/sh\n%s\n' "$K2S_SHORTCUT_MARKER"; k2s_shortcut_body "$name"; } > "$path" || { k2s_log WARN "Could not create $path."; continue; }
    chmod 755 "$path"
  done
  [[ ${#skipped[@]} -eq 0 ]] || k2s_log WARN "Shortcuts not created, a different command of that name exists in $K2S_SHORTCUT_DIR: ${skipped[*]}"
  k2s_log INFO "Installed the kubectl shortcuts in $K2S_SHORTCUT_DIR."
}

k2s_shortcuts_remove() {
  local name path
  for name in "${K2S_SHORTCUT_NAMES[@]}"; do
    path="$K2S_SHORTCUT_DIR/$name"
    if [[ -f "$path" && ! -L "$path" ]] && grep -qxF "$K2S_SHORTCUT_MARKER" "$path" 2>/dev/null; then
      rm -f "$path"
    fi
  done
}

k2s_install_cluster() {
  [[ ! -e /etc/kubernetes/admin.conf ]] || return 5
  k2s_log INFO 'Validating native Debian 13 host prerequisites.'
  k2s_require_host || return $?
  k2s_merge_no_proxy || return $?
  k2s_linux_artifacts_extract || return $?
  if [[ "$K2S_LINUX_ONLY" != true ]]; then
    k2s_log INFO 'Preflighting managed KVM Windows worker.'
    k2s_windows_worker_preflight_host || return $?
    k2s_windows_worker_install_host_dependencies || return $?
    k2s_windows_worker_preflight_tools || return $?
  fi
  k2s_log INFO 'Configuring K2s proxy compatibility network.'
  k2s_proxy_network_install || return $?
  k2s_log INFO 'Ensuring the K2s SSH key pair.'
  k2s_ssh_ensure_key || return $?
  k2s_enable_host_ssh || return $?
  k2s_log INFO 'Configuring K2s HTTP proxy service.'
  k2s_proxy_install || return $?
  k2s_proxy_config_write || return $?
  k2s_log INFO 'Provisioning Kubernetes and CRI-O packages.'
  k2s_packages_install || return $?
  k2s_crio_configure_mirror_registries || return $?
  k2s_crio_import_offline_images "${K2S_LINUX_ARTIFACTS_DIR:+$K2S_LINUX_ARTIFACTS_DIR/images}" || return $?
  k2s_log INFO 'Initializing the Kubernetes control plane.'
  k2s_control_plane_install || return $?
  k2s_log INFO 'Binding kube-proxy to the configured KubeSwitch IPv4 address.'
  k2s_configure_kube_proxy_kubeswitch || return $?
  local flannel="$K2S_INSTALL_DIR/lib/modules/windows/node/k2s.node.module/linuxnode/distros/containernetwork/masternode/flannel.template.yml"
  [[ -f "$flannel" ]] || return 1
  k2s_log INFO 'Deploying Flannel CNI.'
  # Flannel always uses host-gw (also for --linux-only): no VXLAN encapsulation anywhere in K2s.
  local flannel_backend='host-gw'
  # With a managed Windows worker, the worker is reachable only through the K2s switch (libvirt bridge),
  # like the Windows host's KubeMaster VM, whose Flannel interface is its NIC on the KubeSwitch. host-gw
  # adds the route to the worker's pod subnet on Flannel's interface, so Flannel must use the switch:
  # on the primary NIC that route fails ('network is unreachable') and replaces, and thereby removes,
  # the route the install added. --iface-can-reach selects the interface that reaches the worker. This
  # is the switch on the control plane and an ordinary NIC on a node added with 'k2s node add', which
  # has no K2s switch, so the DaemonSet needs no per-node settings. Without a worker there is no switch.
  local flannel_iface_args=() worker_ip
  if [[ "$K2S_LINUX_ONLY" != true ]]; then
    worker_ip=$(k2s_windows_worker_ip) || return 1
    flannel_iface_args=(-e "s|^\\( *\\)- --kube-subnet-mgr\$|&\\n\\1- --iface-can-reach=$worker_ip|")
  fi
  sed -e 's|NETWORK.NAME|cbr0|g' -e "s|NETWORK.ADDRESS|$(k2s_cfg '.smallsetup.podNetworkCIDR')|g" -e "s|NETWORK.TYPE|$flannel_backend|g" "${flannel_iface_args[@]}" "$flannel" | k2s_kubectl apply -f - || return 1
  k2s_log INFO 'Waiting for Flannel CNI to become ready.'
  if ! k2s_kubectl -n kube-flannel rollout status daemonset/kube-flannel-ds --timeout=120s; then
    k2s_log ERROR 'Flannel did not become ready. Capturing pod and event diagnostics.'
    k2s_kubectl -n kube-flannel get pods -o wide 2>&1 | k2s_log_output || true
    k2s_kubectl -n kube-flannel get events --sort-by=.lastTimestamp 2>&1 | tail -n 40 | k2s_log_output || true
    return 1
  fi
  k2s_deploy_clusterip_webhook || return $?
  k2s_log INFO 'Installing bundled Linux control-plane tools.'
  k2s_install_control_plane_tools || return $?
  k2s_linux_artifacts_cleanup
  k2s_kubectl taint nodes --all node-role.kubernetes.io/control-plane- || true
  k2s_log INFO 'Configuring K2s host DNS proxy.'
  k2s_save_resolver || return 1
  k2s_dns_start || { k2s_restore_resolver; return 1; }
  k2s_windows_worker_install || return $?
  if [[ -f "$K2S_INSTALL_DIR/lib/modules/linux/node/worker-node.module.sh" ]]; then
    source "$K2S_INSTALL_DIR/lib/modules/linux/node/worker-node.module.sh"
    k2s_node_publish_cluster_info || k2s_log WARN '[ClusterConfig] Could not publish kube-public/k2s-cluster-info ConfigMap.'
  fi
  k2s_cli_link_install
  k2s_shortcuts_install
  jq -n --arg v "$K2S_VERSION" --arg n "$K2S_CLUSTER_NAME" --arg h "$K2S_CONTROL_PLANE_HOSTNAME" --argjson linux_only "$K2S_LINUX_ONLY" '{SetupType:"k2s",LinuxOnly:$linux_only,Version:$v,ClusterName:$n,ControlPlaneNodeHostname:$h,WSL:false}' > "$K2S_CONFIG_DIR/setup.json"; chmod 644 "$K2S_CONFIG_DIR/setup.json"
}

k2s_start_cluster() {
  local start_worker="${1:-true}"
  k2s_log INFO 'Starting native Debian 13 K2s services.'
  if [[ "$K2S_LINUX_ONLY" == true ]]; then
    systemctl start k2s-proxy-network || return 1
  else
    k2s_windows_worker_network_create || return 1
  fi
  systemctl start k2s-httpproxy || return 1
  systemctl start crio || return 1
  systemctl start kubelet || return 1
  k2s_wait_for_api_server || return 1
  source "$K2S_INSTALL_DIR/lib/modules/linux/node/worker-node.module.sh"
  k2s_node_sync_host_routes
  k2s_node_host_routes_watch_start
  k2s_dns_start
  if [[ "$K2S_LINUX_ONLY" != true && "$start_worker" == true ]]; then
    k2s_windows_worker_start || return $?
  fi
  if [[ -f "$K2S_INSTALL_DIR/lib/modules/linux/node/worker-node.module.sh" ]]; then
    source "$K2S_INSTALL_DIR/lib/modules/linux/node/worker-node.module.sh"
    k2s_node_publish_cluster_info || k2s_log WARN '[ClusterConfig] Could not publish kube-public/k2s-cluster-info ConfigMap.'
    k2s_node_migrate_legacy_config "$K2S_CONFIG_DIR/cluster.json" || true
  fi
  k2s_wait_for_control_plane_pods
}

k2s_wait_for_api_server() {
  local timeout_seconds=60 deadline
  deadline=$((SECONDS + timeout_seconds))
  until k2s_kubectl cluster-info --request-timeout="$(k2s_kubectl_poll_timeout "$deadline")" >/dev/null 2>&1; do
    if (( SECONDS >= deadline )); then
      k2s_log ERROR "[ControlPlane] Kubernetes API server is not reachable after ${timeout_seconds}s. Check 'systemctl status kubelet' and 'journalctl -u kubelet'."
      return 1
    fi
    sleep 3
  done
}

# Mirrors Wait-ForControlPlanePodsReady on a Windows host: one deadline shared by all pods.
k2s_wait_for_control_plane_pods() {
  local timeout_seconds="${1:-300}" node_name deadline remaining component pod output
  node_name=${K2S_CONTROL_PLANE_HOSTNAME,,}
  deadline=$((SECONDS + timeout_seconds))
  k2s_log INFO "[ControlPlane] Waiting for control-plane pods to be Ready (timeout: ${timeout_seconds}s)."
  for component in etcd kube-apiserver kube-controller-manager kube-scheduler; do
    pod="$component-$node_name"
    # kubectl wait fails at once while the kubelet has not registered the mirror pod yet.
    until k2s_kubectl get pod -n kube-system "$pod" --request-timeout="$(k2s_kubectl_poll_timeout "$deadline")" >/dev/null 2>&1; do
      if (( SECONDS >= deadline )); then
        k2s_log ERROR "[ControlPlane] Control-plane pod '$pod' was not found within ${timeout_seconds}s."
        k2s_kubectl get pods -n kube-system -o wide --request-timeout="${K2S_KUBECTL_REQUEST_TIMEOUT_SECONDS}s" 2>&1 | k2s_log_output || true
        return 1
      fi
      sleep 3
    done
    remaining=$((deadline - SECONDS))
    if (( remaining <= 0 )); then
      k2s_log ERROR "[ControlPlane] Control-plane pod '$pod' did not become Ready within ${timeout_seconds}s."
      return 1
    fi
    k2s_log INFO "[ControlPlane] Waiting for pod '$pod' to be Ready (${remaining}s remaining)."
    if ! output=$(k2s_kubectl_within "$remaining" wait --timeout="${remaining}s" --for=condition=Ready -n kube-system "pod/$pod" 2>&1); then
      k2s_log ERROR "[ControlPlane] Control-plane pod '$pod' did not become Ready within ${timeout_seconds}s: ${output:-kubectl wait did not finish in time}"
      k2s_kubectl describe pod -n kube-system "$pod" --request-timeout="${K2S_KUBECTL_REQUEST_TIMEOUT_SECONDS}s" 2>&1 | k2s_log_output || true
      return 1
    fi
  done
  k2s_log INFO '[ControlPlane] All control-plane pods are Ready.'
}

k2s_stop_cluster() {
  [[ "$K2S_LINUX_ONLY" == true ]] || k2s_windows_worker_stop_gracefully || true
  k2s_dns_stop
  systemctl stop k2s-host-routes.timer k2s-host-routes.service 2>/dev/null || true
  systemctl stop kubelet 2>/dev/null || true
  k2s_log INFO 'Stopping all pods.'
  k2s_crio_stop_pods
  systemctl stop crio k2s-httpproxy k2s-proxy-network 2>/dev/null || true
  k2s_wait_for_api_port_release || k2s_log WARN 'Port 6443 is still in use after stopping K2s.'
}

K2S_COMPACT_TEMPORARY_DISK=
K2S_COMPACT_CONVERT_PID=
K2S_COMPACT_DOMAIN_XML=
K2S_COMPACT_DOMAIN_UNDEFINED=false
K2S_COMPACT_STOP_ATTEMPTED=false
K2S_COMPACT_WAS_WORKER_RUNNING=false
K2S_COMPACT_WAS_CONTROL_PLANE_RUNNING=false

k2s_control_plane_state() {
  local service state running=false
  for service in kubelet crio k2s-httpproxy; do
    state=$(systemctl show --property=ActiveState --value "$service") || {
      k2s_log ERROR "Cannot determine the control-plane state from service '$service'."
      return 1
    }
    case "$state" in
      active|activating|reloading|maintenance) running=true ;;
      inactive|failed|deactivating) ;;
      *)
        k2s_log ERROR "Cannot determine the control-plane state from service '$service' (state '${state:-unknown}')."
        return 1
        ;;
    esac
  done
  if [[ "$running" == true ]]; then
    printf 'running\n'
  else
    printf 'stopped\n'
  fi
}

k2s_compact_restart_prior_state() {
  if [[ "$K2S_COMPACT_WAS_CONTROL_PLANE_RUNNING" == true ]]; then
    k2s_start_cluster "$K2S_COMPACT_WAS_WORKER_RUNNING"
  elif [[ "$K2S_COMPACT_WAS_WORKER_RUNNING" == true ]]; then
    k2s_windows_worker_network_create || return 1
    k2s_windows_worker_start
  fi
}

k2s_compact_cleanup() {
  local cleanup_status=0
  if [[ -n "$K2S_COMPACT_CONVERT_PID" ]]; then
    kill -TERM "$K2S_COMPACT_CONVERT_PID" 2>/dev/null || true
    wait "$K2S_COMPACT_CONVERT_PID" 2>/dev/null || true
    K2S_COMPACT_CONVERT_PID=
  fi
  if [[ -n "$K2S_COMPACT_TEMPORARY_DISK" ]]; then
    rm -f -- "$K2S_COMPACT_TEMPORARY_DISK" || cleanup_status=1
    K2S_COMPACT_TEMPORARY_DISK=
  fi
  if [[ -n "$K2S_COMPACT_DOMAIN_XML" ]]; then
    k2s_windows_worker_compact_restore_domain || cleanup_status=1
  fi
  if [[ "$K2S_COMPACT_STOP_ATTEMPTED" == true ]]; then
    if [[ "$K2S_NO_RESTART" == true ]]; then
      K2S_COMPACT_STOP_ATTEMPTED=false
      k2s_log INFO 'Cluster not restarted (--no-restart specified). To restart: k2s start'
    else
      k2s_log INFO 'Restarting the cluster to its previous state.'
      if k2s_compact_restart_prior_state; then
        K2S_COMPACT_STOP_ATTEMPTED=false
      else
        k2s_log ERROR 'Restarting the cluster failed. Start it manually with: k2s start'
        cleanup_status=1
      fi
    fi
  fi
  return "$cleanup_status"
}

k2s_compact_handle_signal() {
  local signal="$1" exit_code=130
  [[ "$signal" != TERM ]] || exit_code=143
  [[ "$signal" != HUP ]] || exit_code=129
  trap - INT TERM HUP
  k2s_log WARN "Compaction interrupted by $signal; cleaning up."
  k2s_compact_cleanup || true
  exit "$exit_code"
}

# The managed Windows worker is the only VM on a Linux host, so its QCOW2 overlay
# is the disk to compact. Like the Windows-host VHDX compaction, the whole
# cluster is stopped while the disk is rewritten and restarted afterwards.
k2s_compact_cluster() {
  if [[ "$K2S_LINUX_ONLY" == true ]]; then
    k2s_log ERROR 'Linux-only setups have no VM disk to compact; the control plane runs natively on the host.'
    return 2
  fi
  k2s_windows_worker_compact_recover_domain || return $?
  local disk state control_plane_state result=0 cleanup_result
  disk=$(k2s_windows_worker_disk) || return $?
  k2s_log INFO "Windows worker disk: $disk"
  k2s_windows_worker_compact_preflight "$disk" || return $?
  K2S_COMPACT_TEMPORARY_DISK=
  K2S_COMPACT_CONVERT_PID=
  K2S_COMPACT_DOMAIN_XML=
  K2S_COMPACT_DOMAIN_UNDEFINED=false
  K2S_COMPACT_STOP_ATTEMPTED=false
  K2S_COMPACT_WAS_WORKER_RUNNING=false
  K2S_COMPACT_WAS_CONTROL_PLANE_RUNNING=false
  trap 'k2s_compact_handle_signal INT' INT
  trap 'k2s_compact_handle_signal TERM' TERM
  trap 'k2s_compact_handle_signal HUP' HUP

  if ! state=$(k2s_windows_worker_domain_state); then
    k2s_log ERROR 'Cannot determine the Windows worker state; refusing to compact its disk.'
    result=1
  elif [[ "$state" == running ]]; then
    K2S_COMPACT_WAS_WORKER_RUNNING=true
  elif [[ "$state" != 'shut off' ]]; then
    k2s_log ERROR "The Windows worker is in state '${state:-unknown}'. Compaction requires it to be running or shut off."
    result=1
  fi
  if (( result == 0 )); then
    if ! control_plane_state=$(k2s_control_plane_state); then
      result=1
    elif [[ "$control_plane_state" == running ]]; then
      K2S_COMPACT_WAS_CONTROL_PLANE_RUNNING=true
    fi
  fi
  if (( result == 0 )) &&
    { [[ "$K2S_COMPACT_WAS_WORKER_RUNNING" == true ]] || [[ "$K2S_COMPACT_WAS_CONTROL_PLANE_RUNNING" == true ]]; } &&
    [[ "$K2S_STOP_AUTHORIZED" != true ]]; then
    k2s_log ERROR 'The cluster is running, but stopping it was not authorized. Rerun with --yes to authorize stopping.'
    result=1
  fi
  if (( result == 0 )) && [[ "$K2S_COMPACT_WAS_WORKER_RUNNING" == true ]]; then
    k2s_log INFO 'Trimming free space inside the Windows worker.'
    k2s_windows_worker_trim || k2s_log WARN 'Trimming free space inside the Windows worker failed; continuing with the compaction.'
  fi
  if (( result == 0 )) &&
    { [[ "$K2S_COMPACT_WAS_WORKER_RUNNING" == true ]] || [[ "$K2S_COMPACT_WAS_CONTROL_PLANE_RUNNING" == true ]]; }; then
    k2s_log INFO 'Stopping the cluster for the compaction.'
    K2S_COMPACT_STOP_ATTEMPTED=true
    k2s_stop_cluster
    if ! state=$(k2s_windows_worker_domain_state) || [[ "$state" != 'shut off' ]]; then
      k2s_log ERROR "The Windows worker is in state '${state:-unknown}' after stopping the cluster; cannot compact its disk."
      result=1
    fi
    if ! control_plane_state=$(k2s_control_plane_state) || [[ "$control_plane_state" != stopped ]]; then
      k2s_log ERROR "The control plane is in state '${control_plane_state:-unknown}' after stopping the cluster; cannot compact its disk."
      result=1
    fi
  elif (( result == 0 )); then
    k2s_log INFO 'The Windows worker and control plane are stopped; skipping the cluster stop.'
  fi
  if (( result == 0 )); then
    k2s_windows_worker_compact_disk "$disk" || result=$?
  fi
  if k2s_compact_cleanup; then
    :
  else
    cleanup_result=$?
    (( result != 0 )) || result=$cleanup_result
  fi
  trap - INT TERM HUP
  return "$result"
}

k2s_wait_for_api_port_release() {
  local deadline=$((SECONDS + 60))
  while ss -ltn | awk '$4 ~ /:6443$/ { found=1 } END { exit !found }'; do
    (( SECONDS < deadline )) || return 1
    sleep 2
  done
}

k2s_stop_cluster_for_uninstall() {
  local container_id
  [[ "$K2S_LINUX_ONLY" == true ]] || k2s_windows_worker_stop || true
  k2s_dns_stop || true
  systemctl disable --now kubelet 2>/dev/null || true

  # Stop static-pod containers before CRI-O is disabled so kube-apiserver
  # releases port 6443 deterministically for the next installation.
  if command -v crictl >/dev/null 2>&1; then
    for container_id in $(k2s_crictl ps -q 2>/dev/null); do
      k2s_crictl stop "$container_id" 2>/dev/null || true
      k2s_crictl rm "$container_id" 2>/dev/null || true
    done
    # Remove any residual pods/containers (etcd, apiserver, etc.) that would otherwise be
    # resumed on the next start and keep control-plane ports (6443/2379/2380/10257/10259) bound.
    k2s_crictl rm -fa 2>/dev/null || true
    k2s_crictl rmp -fa 2>/dev/null || true
  fi
  systemctl disable --now crio 2>/dev/null || true
  systemctl stop k2s-host-routes.timer k2s-host-routes.service 2>/dev/null || true
  systemctl stop k2s-httpproxy k2s-proxy-network 2>/dev/null || true

  if ! k2s_wait_for_api_port_release; then
    k2s_log WARN 'Port 6443 remained open after stopping CRI-O; forcing the K2s CRI-O service to stop.'
    systemctl kill --kill-who=all --signal=SIGKILL crio 2>/dev/null || true
    k2s_wait_for_api_port_release || { k2s_log ERROR 'Port 6443 remains in use after K2s service cleanup.'; return 1; }
  fi
}

k2s_uninstall_cluster() {
  if [[ "$K2S_SKIP_PURGE" != true ]]; then
    # Keep the API server available long enough to remove all node records.
    # kubeadm reset clears host files but does not remove Nodes from the API.
    [[ "$K2S_LINUX_ONLY" == true ]] || k2s_windows_worker_stop || true
    k2s_kubectl delete nodes --all --ignore-not-found --wait=true --timeout=60s 2>/dev/null || true
    k2s_kubectl delete namespace k2s-webhook kube-flannel --ignore-not-found --wait=true --timeout=120s 2>/dev/null || true
  fi
  k2s_stop_cluster_for_uninstall || return $?
  [[ "$K2S_LINUX_ONLY" == true ]] || k2s_windows_worker_remove || true
  if [[ "$K2S_SKIP_PURGE" != true ]]; then
    kubeadm reset -f 2>/dev/null || true
    rm -rf /etc/kubernetes /var/lib/etcd /var/lib/kubelet /etc/cni/net.d/10-flannel.conflist /run/flannel
  fi
  ip link delete cni0 2>/dev/null || true
  ip link delete flannel.1 2>/dev/null || true
  rm -f /etc/systemd/system/k2s-dnsproxy.service /etc/k2s/dnsproxy.yaml /etc/systemd/system/kubelet.service.d/20-k2s-logging.conf
  k2s_crio_remove_mirror_registries
  k2s_proxy_cleanup || return $?
  [[ "$K2S_SKIP_PURGE" == true ]] || k2s_ssh_remove_key || true
  k2s_cli_link_remove
  k2s_shortcuts_remove
  rm -rf "$K2S_CONFIG_DIR"
}

k2s_dispatch_lifecycle() {
  local operation="$1"
  shift

  k2s_load_operation "$@" || return $?
  k2s_initialize_logging --capture
  k2s_log INFO "Starting native Debian 13 lifecycle operation: $operation"
  trap 'exit_code=$?; k2s_log ERROR "Native Debian 13 lifecycle operation failed at shell line $LINENO (exit code $exit_code)"' ERR
  if k2s_lock_and_run "k2s_${operation}_cluster"; then
    k2s_log INFO "Completed native Debian 13 lifecycle operation: $operation"
  else
    local exit_code=$?
    k2s_log ERROR "Native Debian 13 lifecycle operation failed: $operation (exit code $exit_code)"
    return "$exit_code"
  fi
}
