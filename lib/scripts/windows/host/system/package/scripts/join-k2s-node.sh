#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0
#
# Self-join bootstrap script shipped inside K2s node packages ('k2s system package --node-package').
# Prepares a Linux worker node offline and joins it to a K2s cluster using only a kubeadm join token,
# without requiring any k2s command or SSH access from the K2s host.
#
# Usage:
#   sudo ./join-k2s-node.sh \
#     --api-server <ip:6443> \
#     --token <kubeadm-token> \
#     --discovery-token-ca-cert-hash <sha256:...> \
#     [--host-ip <k2s-host-ip>] \
#     [--control-plane-cidr 172.19.1.0/24] \
#     [--pod-cidr 172.20.0.0/16] \
#     [--node-type HOST] \
#     [--ssh-user <user>] \
#     [--proxy <http://...>] \
#     [--skip-packages] [--skip-images]

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

API_SERVER=""
TOKEN=""
CA_CERT_HASH=""
HOST_IP=""
CONTROL_PLANE_CIDR=""
POD_CIDR=""
NODE_TYPE="HOST"
SSH_USER=""
PROXY_URL=""
SKIP_PACKAGES=false
SKIP_IMAGES=false

usage() {
  cat >&2 <<EOF
Usage: sudo $0 --api-server <host:port> --token <token> --discovery-token-ca-cert-hash <sha256:...> [options]

Options:
  --host-ip <ip>                  K2s host IP used as gateway for cluster routes
  --control-plane-cidr <cidr>     Control plane CIDR (default: read from kube-public/k2s-cluster-info or 172.19.1.0/24)
  --pod-cidr <cidr>               Cluster pod CIDR (default: read from kube-public/k2s-cluster-info or 172.20.0.0/16)
  --node-type <HOST|VM-EXISTING>  K2s node type label (default: HOST)
  --ssh-user <user>               Optional SSH username annotation (k2s.io/ssh-user)
  --proxy <url>                   Optional HTTP proxy annotation (k2s.io/proxy)
  --skip-packages                 Skip installing .deb packages from ./packages
  --skip-images                   Skip loading container images from ./images
EOF
  exit 2
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --api-server) API_SERVER="${2:-}"; shift 2 ;;
    --token) TOKEN="${2:-}"; shift 2 ;;
    --discovery-token-ca-cert-hash) CA_CERT_HASH="${2:-}"; shift 2 ;;
    --host-ip) HOST_IP="${2:-}"; shift 2 ;;
    --control-plane-cidr) CONTROL_PLANE_CIDR="${2:-}"; shift 2 ;;
    --pod-cidr) POD_CIDR="${2:-}"; shift 2 ;;
    --node-type) NODE_TYPE="${2:-}"; shift 2 ;;
    --ssh-user) SSH_USER="${2:-}"; shift 2 ;;
    --proxy) PROXY_URL="${2:-}"; shift 2 ;;
    --skip-packages) SKIP_PACKAGES=true; shift ;;
    --skip-images) SKIP_IMAGES=true; shift ;;
    -h|--help) usage ;;
    *) echo "[K2sJoin] Unknown argument: $1" >&2; usage ;;
  esac
done

[[ ${EUID} -eq 0 ]] || { echo "[K2sJoin] ERROR: Must be run as root (sudo)." >&2; exit 1; }
[[ -n $API_SERVER && -n $TOKEN && -n $CA_CERT_HASH ]] || usage
[[ $NODE_TYPE == "HOST" || $NODE_TYPE == "VM-EXISTING" ]] || { echo "[K2sJoin] ERROR: --node-type must be HOST or VM-EXISTING." >&2; exit 1; }

log() {
  echo "[K2sJoin] $*"
}

# 1. Disable swap (required by kubelet)
log "Disabling swap..."
swapoff -a || true
sed -i.bak '/\sswap\s/s/^/#/' /etc/fstab || true

# 2. Install offline .deb packages if bundled
if [[ $SKIP_PACKAGES == false && -d "$SCRIPT_DIR/packages" ]]; then
  os_dir="$(find "$SCRIPT_DIR/packages" -mindepth 1 -maxdepth 1 -type d | head -n 1 || true)"
  if [[ -n $os_dir ]]; then
    for subdir in kubernetes buildah nvidia-gpu; do
      if [[ -d "$os_dir/$subdir" ]] && compgen -G "$os_dir/$subdir/*.deb" >/dev/null; then
        log "Installing offline packages from $os_dir/$subdir..."
        dpkg -i --force-confdef --force-confold "$os_dir/$subdir"/*.deb || apt-get install -f -y --no-download || true
      fi
    done
  fi
fi

# 3. Kernel modules and sysctl for Kubernetes networking
modprobe overlay || true
modprobe br_netfilter || true
cat >/etc/sysctl.d/99-k2s-kubernetes.conf <<'EOF'
net.bridge.bridge-nf-call-iptables  = 1
net.bridge.bridge-nf-call-ip6tables = 1
net.ipv4.ip_forward                 = 1
EOF
sysctl --system >/dev/null 2>&1 || true

# 4. Ensure CRI-O is running and load bundled offline images
systemctl enable --now crio || true
if [[ $SKIP_IMAGES == false && -d "$SCRIPT_DIR/images" ]] && compgen -G "$SCRIPT_DIR/images/*.tar" >/dev/null; then
  log "Loading offline container images into CRI-O..."
  for tar_file in "$SCRIPT_DIR/images"/*.tar; do
    if command -v buildah >/dev/null 2>&1; then
      buildah pull "oci-archive:$tar_file" >/dev/null 2>&1 || true
    elif command -v podman >/dev/null 2>&1; then
      podman load -i "$tar_file" >/dev/null 2>&1 || true
    fi
  done
fi

# 5. Fetch non-secret cluster info from kube-public/k2s-cluster-info if available
fetch_cluster_info() {
  local info_json=""
  if command -v curl >/dev/null 2>&1; then
    info_json="$(curl -sk --connect-timeout 5 "https://${API_SERVER}/api/v1/namespaces/kube-public/configmaps/k2s-cluster-info" 2>/dev/null || true)"
  fi
  if [[ -n $info_json ]] && command -v jq >/dev/null 2>&1; then
    [[ -n $HOST_IP ]] || HOST_IP="$(jq -r '.data.hostIP // empty' <<<"$info_json" 2>/dev/null || true)"
    [[ -n $CONTROL_PLANE_CIDR ]] || CONTROL_PLANE_CIDR="$(jq -r '.data.controlPlaneCIDR // empty' <<<"$info_json" 2>/dev/null || true)"
    [[ -n $POD_CIDR ]] || POD_CIDR="$(jq -r '.data.clusterPodCIDR // empty' <<<"$info_json" 2>/dev/null || true)"

    local mirrors_json=""
    mirrors_json="$(jq -r '.data.mirrorRegistries // empty' <<<"$info_json" 2>/dev/null || true)"
    if [[ -n $mirrors_json && $mirrors_json != "[]" ]]; then
      mkdir -p /etc/containers/registries.conf.d
      jq -c '.[]' <<<"$mirrors_json" 2>/dev/null | while IFS= read -r entry; do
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

# 6. Configure persistent routes via K2s host if HOST_IP is known (or before join if API is behind host)
configure_routes() {
  local cp_cidr="${CONTROL_PLANE_CIDR:-172.19.1.0/24}"
  local pod_cidr="${POD_CIDR:-172.20.0.0/16}"
  [[ -n $HOST_IP ]] || return 0

  log "Configuring persistent K2s routes via host $HOST_IP ($cp_cidr, $pod_cidr)..."
  ip route replace "$cp_cidr" via "$HOST_IP" || true
  ip route replace "$pod_cidr" via "$HOST_IP" || true

  cat >/etc/systemd/system/k2s-routes.service <<EOF
[Unit]
Description=K2s persistent cluster routes
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/sbin/ip route replace ${cp_cidr} via ${HOST_IP}
ExecStart=/sbin/ip route replace ${pod_cidr} via ${HOST_IP}

[Install]
WantedBy=multi-user.target
EOF
  systemctl daemon-reload
  systemctl enable k2s-routes.service
}

# If --host-ip was provided, install routes first so API_SERVER (e.g. 172.19.1.100:6443) is reachable.
if [[ -n $HOST_IP ]]; then
  configure_routes
fi
fetch_cluster_info
if [[ -n $HOST_IP ]]; then
  configure_routes
fi

# 7. Join the cluster with k2s.io/managed=true and k2s.io/node-type=<NODE_TYPE>
JOIN_CFG="$(mktemp /tmp/k2s-join-config.XXXXXX.yaml)"
trap 'rm -f "$JOIN_CFG"' EXIT

cat >"$JOIN_CFG" <<EOF
apiVersion: kubeadm.k8s.io/v1beta4
kind: JoinConfiguration
discovery:
  bootstrapToken:
    apiServerEndpoint: "${API_SERVER}"
    token: "${TOKEN}"
    caCertHashes:
      - "${CA_CERT_HASH}"
nodeRegistration:
  criSocket: "unix:///var/run/crio/crio.sock"
  kubeletExtraArgs:
    - name: node-labels
      value: "k2s.io/managed=true,k2s.io/node-type=${NODE_TYPE}"
EOF

log "Joining K2s cluster at ${API_SERVER}..."
kubeadm join --config "$JOIN_CFG"

# 8. Apply optional k2s.io annotations using the node's own kubelet.conf (allowed by NodeRestriction)
NODE_NAME="$(hostname | tr '[:upper:]' '[:lower:]')"
ANNOTATE_ARGS=()
[[ -n $SSH_USER ]] && ANNOTATE_ARGS+=("k2s.io/ssh-user=${SSH_USER}")
[[ -n $PROXY_URL ]] && ANNOTATE_ARGS+=("k2s.io/proxy=${PROXY_URL}")

if [[ ${#ANNOTATE_ARGS[@]} -gt 0 && -f /etc/kubernetes/kubelet.conf ]] && command -v kubectl >/dev/null 2>&1; then
  log "Applying K2s node annotations to '${NODE_NAME}'..."
  kubectl --kubeconfig=/etc/kubernetes/kubelet.conf annotate node "$NODE_NAME" "${ANNOTATE_ARGS[@]}" --overwrite || \
    log "WARNING: Could not apply optional annotations via kubelet.conf; node is still joined."
fi

log "Node '${NODE_NAME}' successfully joined the K2s cluster."
