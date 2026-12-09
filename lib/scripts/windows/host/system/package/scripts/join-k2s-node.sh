#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0
#
# Self-join bootstrap script shipped inside K2s node packages ('k2s system package --node-package').
# Prepares a Linux worker node offline and/or joins it to a K2s cluster using only a kubeadm join token,
# without requiring any k2s command or SSH access from the K2s host.
#
# Supports three execution modes:
#   1. Full (default): prepare the node offline AND join the cluster in one step.
#   2. --prepare-only: install offline packages, configure CRI-O & images (for golden-image baking;
#                      no cluster connectivity or join token required).
#   3. --join-only:    configure cluster routes/mirrors from kube-public/k2s-cluster-info and run
#                      kubeadm join on an already-prepared node.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

API_SERVER=""
TOKEN=""
CA_CERT_HASH=""
HOST_IP=""
NODE_IP=""
CONTROL_PLANE_CIDR=""
POD_CIDR=""
FLANNEL_BACKEND=""
NODE_TYPE="HOST"
SSH_USER=""
PROXY_URL=""
NO_PROXY_LIST=""
PREPARE_ONLY=false
JOIN_ONLY=false
SKIP_PACKAGES=false
SKIP_IMAGES=false
FORCE_GPU=false

usage() {
  cat >&2 <<EOF
Usage:
  # Full prepare + join:
  sudo $0 --api-server <host:port> --token <token> --discovery-token-ca-cert-hash <sha256:...> [options]

  # Phase 1 - Golden image / factory preparation (no cluster needed):
  sudo $0 --prepare-only [--with-gpu]

  # Phase 2 - Site / first-boot join on an already-prepared node:
  sudo $0 --join-only --api-server <host:port> --token <token> --discovery-token-ca-cert-hash <sha256:...> [options]

Options:
  --prepare-only                  Prepare OS, packages, CRI-O, and offline images only (do not join)
  --join-only                     Join an already-prepared node (skips package and image installation)
  --api-server <host:port>        Kubernetes API server endpoint (e.g. 172.19.1.100:6443)
  --token <token>                 kubeadm bootstrap token
  --discovery-token-ca-cert-hash  CA cert hash (sha256:...)
  --host-ip <ip>                  K2s host LAN IP used as gateway for cluster routes
  --node-ip <ip>                  Explicit worker node InternalIP (default: auto-detected)
  --control-plane-cidr <cidr>     Control plane CIDR (default: kube-public/k2s-cluster-info or 172.19.1.0/24)
  --pod-cidr <cidr>               Cluster pod CIDR (default: kube-public/k2s-cluster-info or 172.20.0.0/16)
  --node-type <HOST|VM-EXISTING>  K2s node type label (default: HOST)
  --ssh-user <user>               Optional SSH username annotation (k2s.io/ssh-user)
  --proxy <url>                   Optional HTTP proxy for CRI-O and k2s.io/proxy annotation
  --with-gpu                      Install bundled NVIDIA GPU packages/images even if nvidia-smi is absent
  --skip-packages                 Skip installing .deb packages from ./packages
  --skip-images                   Skip loading container images from ./images
EOF
  exit 2
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --prepare-only) PREPARE_ONLY=true; shift ;;
    --join-only) JOIN_ONLY=true; shift ;;
    --api-server) API_SERVER="${2:-}"; shift 2 ;;
    --token) TOKEN="${2:-}"; shift 2 ;;
    --discovery-token-ca-cert-hash) CA_CERT_HASH="${2:-}"; shift 2 ;;
    --host-ip) HOST_IP="${2:-}"; shift 2 ;;
    --node-ip) NODE_IP="${2:-}"; shift 2 ;;
    --control-plane-cidr) CONTROL_PLANE_CIDR="${2:-}"; shift 2 ;;
    --pod-cidr) POD_CIDR="${2:-}"; shift 2 ;;
    --node-type) NODE_TYPE="${2:-}"; shift 2 ;;
    --ssh-user) SSH_USER="${2:-}"; shift 2 ;;
    --proxy) PROXY_URL="${2:-}"; shift 2 ;;
    --with-gpu) FORCE_GPU=true; shift ;;
    --skip-packages) SKIP_PACKAGES=true; shift ;;
    --skip-images) SKIP_IMAGES=true; shift ;;
    -h|--help) usage ;;
    *) echo "[K2sJoin] Unknown argument: $1" >&2; usage ;;
  esac
done

[[ ${EUID} -eq 0 ]] || { echo "[K2sJoin] ERROR: Must be run as root (sudo)." >&2; exit 1; }
if [[ $PREPARE_ONLY == true && $JOIN_ONLY == true ]]; then
  echo "[K2sJoin] ERROR: --prepare-only and --join-only cannot be used together." >&2
  exit 2
fi
if [[ $PREPARE_ONLY == false ]]; then
  [[ -n $API_SERVER && -n $TOKEN && -n $CA_CERT_HASH ]] || usage
  [[ $NODE_TYPE == "HOST" || $NODE_TYPE == "VM-EXISTING" ]] || { echo "[K2sJoin] ERROR: --node-type must be HOST or VM-EXISTING." >&2; exit 1; }
fi

log() {
  echo "[K2sJoin] $*"
}

wait_for_dpkg_lock() {
  local max_wait=300 waited=0
  while fuser /var/lib/dpkg/lock-frontend >/dev/null 2>&1 || \
        fuser /var/lib/dpkg/lock >/dev/null 2>&1 || \
        fuser /var/lib/apt/lists/lock >/dev/null 2>&1; do
    if (( waited >= max_wait )); then
      echo "[K2sJoin] ERROR: Timeout waiting for dpkg lock after ${max_wait}s" >&2
      exit 1
    fi
    log "Waiting for dpkg lock..."
    sleep 5
    waited=$((waited + 5))
  done
}

detect_nvidia_gpu() {
  if [[ $FORCE_GPU == true ]]; then
    return 0
  fi
  local p
  for p in nvidia-smi /usr/bin/nvidia-smi /usr/local/bin/nvidia-smi; do
    if command -v "$p" >/dev/null 2>&1 && "$p" -L 2>/dev/null | grep -qE 'GPU [0-9]+:'; then
      return 0
    fi
  done
  return 1
}

run_harden_stage() {
  local stage="$1"
  local harden_script="$SCRIPT_DIR/scripts/harden-node.sh"
  if [[ -f $harden_script ]]; then
    log "Running node hardening ($stage)..."
    bash "$harden_script" "$stage"
  fi
}

prepare_node() {
  # 1. Disable swap (required by kubelet)
  log "Disabling swap..."
  swapoff -a || true
  sed -i.bak '/\sswap\s/s/^/#/' /etc/fstab || true

  run_harden_stage prepare

  local gpu_present=false
  if detect_nvidia_gpu; then
    gpu_present=true
    log "NVIDIA GPU detected (or --with-gpu set); GPU packages/images will be included if bundled."
  fi

  # 2. Install offline .deb packages if bundled
  if [[ $SKIP_PACKAGES == false && -d "$SCRIPT_DIR/packages" ]]; then
    wait_for_dpkg_lock
    local os_dir
    os_dir="$(find "$SCRIPT_DIR/packages" -mindepth 1 -maxdepth 1 -type d | head -n 1 || true)"
    if [[ -n $os_dir ]]; then
      local -a subdirs=(buildah kubernetes)
      if [[ $gpu_present == true ]]; then
        subdirs+=(nvidia-gpu)
      fi
      local subdir
      for subdir in "${subdirs[@]}"; do
        if [[ -d "$os_dir/$subdir" ]] && compgen -G "$os_dir/$subdir/*.deb" >/dev/null; then
          log "Installing offline packages from $os_dir/$subdir..."
          dpkg -i --force-confdef --force-confold "$os_dir/$subdir"/*.deb || \
            DEBIAN_FRONTEND=noninteractive apt-get install -f -y --no-download
        fi
      done
    fi
  fi

  # 3. Kernel modules, sysctl, and shared mount for Kubernetes networking
  log "Configuring bridged traffic kernel modules and sysctl..."
  printf 'overlay\nbr_netfilter\n' >/etc/modules-load.d/k8s.conf
  modprobe overlay || true
  modprobe br_netfilter || true
  cat >/etc/sysctl.d/k8s.conf <<'EOF'
net.bridge.bridge-nf-call-iptables  = 1
net.bridge.bridge-nf-call-ip6tables = 1
net.ipv4.ip_forward                 = 1
EOF
  sysctl --system >/dev/null 2>&1 || true
  echo '@reboot root mount --make-rshared /' >/etc/cron.d/sharedmount
  mount --make-rshared / || true

  # 4. Configure CRI-O (lower default bridge priority, image retention, pause image, registries.conf)
  if [[ -f /etc/cni/net.d/10-crio-bridge.conf ]]; then
    mv /etc/cni/net.d/10-crio-bridge.conf /etc/cni/net.d/100-crio-bridge.conf
  fi

  mkdir -p /etc/containers
  if ! grep -q '^[[:space:]]*unqualified-search-registries[[:space:]]*=' /etc/containers/registries.conf 2>/dev/null; then
    echo 'unqualified-search-registries = ["docker.io", "quay.io"]' >> /etc/containers/registries.conf
  fi

  # CRI-O offline image retention (matches install-k8s-packages.sh)
  mkdir -p /etc/crio/crio.conf.d /etc/systemd/system/crio.service.d
  cat >/usr/local/sbin/k2s-crio-precheck <<'EOF'
#!/bin/sh
if [ ! -e /var/lib/crio/clean.shutdown ] && [ -e /var/lib/crio/clean.shutdown.supported ]; then
    crio check --quick --repair --force || echo "k2s-crio-precheck: crio check exited with $?, continuing without wipe"
fi
exit 0
EOF
  chmod 755 /usr/local/sbin/k2s-crio-precheck
  printf '[crio]\ninternal_repair = false\n' >/etc/crio/crio.conf.d/99-k2s-image-retention.conf
  printf '[Service]\nExecStartPre=/usr/local/sbin/k2s-crio-precheck\n' >/etc/systemd/system/crio.service.d/99-k2s-image-retention.conf

  if command -v kubeadm >/dev/null 2>&1; then
    local k8s_ver pause_img
    k8s_ver="$(kubeadm version -o short 2>/dev/null || true)"
    pause_img="$(kubeadm config images list --kubernetes-version "$k8s_ver" 2>/dev/null | grep '/pause:' | tail -n 1 || true)"
    if [[ -n $pause_img ]]; then
      log "Configuring CRI-O pause image: $pause_img"
      printf '[crio.image]\npause_image = "%s"\n' "$pause_img" >/etc/crio/crio.conf.d/20-k2s-kubeadm-pause.conf
    fi
  fi

  apt-mark hold cri-o kubelet kubeadm kubectl cri-tools >/dev/null 2>&1 || true

  systemctl daemon-reload
  systemctl enable --now crio || true

  # 5. Load bundled offline container images into CRI-O storage
  if [[ $SKIP_IMAGES == false && -d "$SCRIPT_DIR/images" ]] && compgen -G "$SCRIPT_DIR/images/*.tar" >/dev/null; then
    log "Loading offline container images into CRI-O..."
    local tar_file base_name
    for tar_file in "$SCRIPT_DIR/images"/*.tar; do
      base_name="$(basename "$tar_file")"
      if [[ $gpu_present == false && ( $base_name == *device-plugin* || $base_name == *dcgm* ) ]]; then
        log "Skipping GPU image $base_name (no NVIDIA GPU detected)."
        continue
      fi
      log "Importing image $base_name..."
      if command -v buildah >/dev/null 2>&1; then
        buildah pull "oci-archive:$tar_file" >/dev/null
      elif command -v podman >/dev/null 2>&1; then
        podman load -i "$tar_file" >/dev/null
      else
        echo "[K2sJoin] ERROR: Neither buildah nor podman is available to import $base_name." >&2
        exit 1
      fi
    done
  fi

  run_harden_stage cleanup
  log "Node offline preparation completed."
}

# Fetch non-secret cluster info from kube-public/k2s-cluster-info if available.
fetch_cluster_info() {
  local info_json=""
  if command -v curl >/dev/null 2>&1; then
    info_json="$(curl -sk --connect-timeout 5 "https://${API_SERVER}/api/v1/namespaces/kube-public/configmaps/k2s-cluster-info" 2>/dev/null || true)"
  fi
  if [[ -n $info_json ]] && command -v jq >/dev/null 2>&1; then
    [[ -n $CONTROL_PLANE_CIDR ]] || CONTROL_PLANE_CIDR="$(jq -r '.data.controlPlaneCIDR // empty' <<<"$info_json" 2>/dev/null || true)"
    [[ -n $POD_CIDR ]] || POD_CIDR="$(jq -r '.data.clusterPodCIDR // empty' <<<"$info_json" 2>/dev/null || true)"
    [[ -n $FLANNEL_BACKEND ]] || FLANNEL_BACKEND="$(jq -r '.data.flannelBackend // empty' <<<"$info_json" 2>/dev/null || true)"
    if [[ -z $HOST_IP ]]; then
      if [[ $NODE_TYPE == "VM-EXISTING" ]]; then
        HOST_IP="$(jq -r '.data.kubeSwitchIP // .data.hostIP // empty' <<<"$info_json" 2>/dev/null || true)"
      elif [[ $FLANNEL_BACKEND != "vxlan" ]]; then
        HOST_IP="$(jq -r '.data.hostIP // empty' <<<"$info_json" 2>/dev/null || true)"
      fi
    fi

    local mirrors_json=""
    mirrors_json="$(jq -r '.data.mirrorRegistries // empty' <<<"$info_json" 2>/dev/null || true)"
    if [[ -n $mirrors_json && $mirrors_json != "[]" && $mirrors_json != "null" ]]; then
      mkdir -p /etc/containers/registries.conf.d
      # Accept either a JSON array of objects or a single object.
      jq -c 'if type == "array" then .[] else . end' <<<"$mirrors_json" 2>/dev/null | while IFS= read -r entry; do
        local reg mirror fname
        reg="$(jq -r '.registry // empty' <<<"$entry")"
        mirror="$(jq -r '.mirror // empty' <<<"$entry")"
        [[ -n $reg && -n $mirror ]] || continue
        fname="${reg//:/}"
        cat >"/etc/containers/registries.conf.d/${fname}.conf" <<MIRROR_EOF
[[registry]]
location="${reg}"
insecure=true
[[registry.mirror]]
location="${mirror}"
insecure=true
MIRROR_EOF
      done
      systemctl restart crio || true
    fi
  fi
}

configure_crio_proxy() {
  [[ -n $PROXY_URL ]] || return 0
  local cp_cidr="${CONTROL_PLANE_CIDR:-172.19.1.0/24}"
  local pod_cidr="${POD_CIDR:-172.20.0.0/16}"
  NO_PROXY_LIST="localhost,127.0.0.1,::1,${cp_cidr},${pod_cidr},172.21.0.0/16,.local,.cluster.local,.svc${HOST_IP:+,${HOST_IP}}"
  mkdir -p /etc/systemd/system/crio.service.d
  cat >/etc/systemd/system/crio.service.d/http-proxy.conf <<EOF
[Service]
Environment='HTTP_PROXY=${PROXY_URL}'
Environment='HTTPS_PROXY=${PROXY_URL}'
Environment='http_proxy=${PROXY_URL}'
Environment='https_proxy=${PROXY_URL}'
Environment='NO_PROXY=${NO_PROXY_LIST}'
Environment='no_proxy=${NO_PROXY_LIST}'
EOF
  systemctl daemon-reload
  systemctl restart crio || true
}

configure_bootstrap_api_route() {
  [[ -n $HOST_IP ]] || return 0
  local api_host="${API_SERVER%:*}"
  [[ -n $api_host ]] || return 0
  # Only add a route via HOST_IP if API server is not already on-link or equal to HOST_IP.
  if [[ $api_host != "$HOST_IP" ]]; then
    local route_info
    route_info="$(ip -4 route get "$api_host" 2>/dev/null || true)"
    if [[ $route_info != *" dev "* || $route_info == *" via "* ]]; then
      ip route replace "${api_host}/32" via "$HOST_IP" || true
    fi
  fi
}

configure_routes() {
  local cp_cidr="${CONTROL_PLANE_CIDR:-172.19.1.0/24}"
  local pod_cidr="${POD_CIDR:-172.20.0.0/16}"
  [[ -n $HOST_IP ]] || return 0

  log "Configuring persistent K2s routes via host $HOST_IP ($cp_cidr, $pod_cidr)..."
  ip route replace "$cp_cidr" via "$HOST_IP" || true
  ip route replace "$pod_cidr" via "$HOST_IP" || true

  # Remove temporary /32 bootstrap route once the control-plane CIDR route is installed.
  local api_host="${API_SERVER%:*}"
  if [[ -n $api_host && $api_host != "$HOST_IP" ]]; then
    ip route delete "${api_host}/32" via "$HOST_IP" 2>/dev/null || true
  fi

  cat >/etc/systemd/system/k2s-routes.service <<EOF
[Unit]
Description=K2s Kubernetes Routes
After=network-online.target systemd-networkd.service
Wants=network-online.target
PartOf=systemd-networkd.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh -c 'for i in 1 2 3 4 5 6 7 8 9 10; do ping -c 1 -W 2 ${HOST_IP} >/dev/null 2>&1 && break; sleep 2; done; ip route replace ${cp_cidr} via ${HOST_IP}; ip route replace ${pod_cidr} via ${HOST_IP}'

[Install]
WantedBy=multi-user.target
EOF
  systemctl daemon-reload
  systemctl enable k2s-routes.service
}

detect_node_ip() {
  if [[ -n $NODE_IP ]]; then
    return 0
  fi
  local probe_target="${HOST_IP:-${API_SERVER%:*}}"
  if [[ -n $probe_target ]]; then
    NODE_IP="$(ip -4 route get "$probe_target" 2>/dev/null | awk '{ for (i = 1; i < NF; i++) if ($i == "src") { print $(i + 1); exit } }' || true)"
  fi
}

join_cluster() {
  if [[ -n $HOST_IP ]]; then
    configure_bootstrap_api_route
  fi
  fetch_cluster_info
  configure_crio_proxy
  if [[ -n $HOST_IP ]]; then
    configure_routes
  fi
  detect_node_ip

  mkdir -p /etc/kubernetes/kubelet.conf.d /var/lib/kubelet
  systemctl enable --now crio || true

  local join_cfg
  join_cfg="$(mktemp /tmp/k2s-join-config.XXXXXX.yaml)"
  trap 'rm -f "$join_cfg"' EXIT

  cat >"$join_cfg" <<EOF
apiVersion: kubeadm.k8s.io/v1beta4
kind: JoinConfiguration
discovery:
  bootstrapToken:
    apiServerEndpoint: "${API_SERVER}"
    token: "${TOKEN}"
    caCertHashes:
      - "${CA_CERT_HASH}"
nodeRegistration:
  criSocket: "unix:///run/crio/crio.sock"
  kubeletExtraArgs:
    - name: config-dir
      value: "/etc/kubernetes/kubelet.conf.d"
    - name: node-labels
      value: "k2s.io/managed=true,k2s.io/node-type=${NODE_TYPE},kubernetes.io/role=worker"
EOF

  if [[ -n $NODE_IP ]]; then
    cat >>"$join_cfg" <<EOF
    - name: node-ip
      value: "${NODE_IP}"
EOF
  fi

  cat >>"$join_cfg" <<'EOF'
---
apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
failCgroupV1: false
EOF

  log "Joining K2s cluster at ${API_SERVER} (nodeType=${NODE_TYPE}${NODE_IP:+, nodeIP=${NODE_IP}})..."
  kubeadm join --config "$join_cfg" --ignore-preflight-errors=IsPrivilegedUser,SystemVerification

  # Apply optional k2s.io annotations using the node's own kubelet.conf (allowed by NodeRestriction).
  local node_name
  node_name="$(hostname | tr '[:upper:]' '[:lower:]')"
  local -a annotate_args=()
  [[ -n $SSH_USER ]] && annotate_args+=("k2s.io/ssh-user=${SSH_USER}")
  [[ -n $PROXY_URL ]] && annotate_args+=("k2s.io/proxy=${PROXY_URL}")

  if [[ ${#annotate_args[@]} -gt 0 && -f /etc/kubernetes/kubelet.conf ]] && command -v kubectl >/dev/null 2>&1; then
    log "Applying K2s node annotations to '${node_name}'..."
    kubectl --kubeconfig=/etc/kubernetes/kubelet.conf annotate node "$node_name" "${annotate_args[@]}" --overwrite || \
      log "WARNING: Could not apply optional annotations via kubelet.conf; node is still joined."
  fi

  log "Node '${node_name}' successfully joined the K2s cluster."
}

if [[ $JOIN_ONLY == false ]]; then
  prepare_node
fi
if [[ $PREPARE_ONLY == false ]]; then
  join_cluster
fi
