#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0
#
# Self-join bootstrap script shipped inside K2s node packages ('k2s system package --node-package').
# Supports full prepare+join (default), --prepare-only (golden-image build), and --join-only (first-boot join).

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

JOIN_CFG=""
CA_CERT_FILE=""

cleanup_temp_files() {
  rm -f "${JOIN_CFG:-}" "${CA_CERT_FILE:-}"
}
trap cleanup_temp_files EXIT

usage() {
  cat >&2 <<EOF
Usage:
  # Full prepare + join:
  sudo bash $0 --api-server <host:port> --token <token> --discovery-token-ca-cert-hash <sha256:...> [options]

  # Phase 1 - Golden image / factory preparation (no cluster needed):
  sudo bash $0 --prepare-only [--with-gpu]

  # Phase 2 - Site / first-boot join on an already-prepared node:
  sudo bash $0 --join-only --api-server <host:port> --token <token> --discovery-token-ca-cert-hash <sha256:...> [options]

Options:
  --prepare-only                  Prepare OS, packages, CRI-O, and offline images only (do not join)
  --join-only                     Join an already-prepared node (skips package and image installation)
  --api-server <host:port>        Kubernetes API server endpoint (e.g. 172.19.1.100:6443)
  --token <token>                 kubeadm bootstrap token
  --discovery-token-ca-cert-hash  CA cert hash (sha256:...)
  --host-ip <ip>                  K2s host IP used as gateway for cluster routes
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

log() {
  echo "[K2sJoin] $*"
}

is_valid_ipv4() {
  local ip="${1:-}"
  [[ $ip =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || return 1
  local IFS='.'
  local -a octets
  read -r -a octets <<<"$ip"
  local o
  for o in "${octets[@]}"; do
    (( 10#$o >= 0 && 10#$o <= 255 )) || return 1
  done
  return 0
}

is_valid_cidr() {
  local cidr="${1:-}"
  [[ $cidr == */* ]] || return 1
  local ip="${cidr%/*}" prefix="${cidr#*/}"
  is_valid_ipv4 "$ip" || return 1
  [[ $prefix =~ ^[0-9]{1,2}$ ]] && (( 10#$prefix >= 0 && 10#$prefix <= 32 ))
}

is_valid_ssh_user() {
  [[ ${1:-} =~ ^[a-zA-Z0-9._][a-zA-Z0-9._-]*$ ]]
}

is_valid_registry_ref() {
  local ref="${1:-}"
  [[ -n $ref && $ref != *".."* && $ref =~ ^[a-zA-Z0-9._-]+(:[0-9]{1,5})?(/[a-zA-Z0-9._-]+)*$ ]]
}

sanitize_proxy_url() {
  local raw="${1:-}"
  [[ -n $raw ]] || return 0
  if [[ $raw == *"://"* ]]; then
    local scheme="${raw%%://*}" rest="${raw#*://}"
    if [[ $rest == *"@"* ]]; then
      printf '%s://%s\n' "$scheme" "${rest##*@}"
      return 0
    fi
  elif [[ $raw == *"@"* ]]; then
    printf '%s\n' "${raw##*@}"
    return 0
  fi
  printf '%s\n' "$raw"
}

[[ ${EUID} -eq 0 ]] || { echo "[K2sJoin] ERROR: Must be run as root (sudo)." >&2; exit 1; }
if [[ $PREPARE_ONLY == true && $JOIN_ONLY == true ]]; then
  echo "[K2sJoin] ERROR: --prepare-only and --join-only cannot be used together." >&2
  exit 2
fi
if [[ $PREPARE_ONLY == false ]]; then
  [[ -n $API_SERVER && -n $TOKEN && -n $CA_CERT_HASH ]] || usage
  [[ $NODE_TYPE == "HOST" || $NODE_TYPE == "VM-EXISTING" ]] || { echo "[K2sJoin] ERROR: --node-type must be HOST or VM-EXISTING." >&2; exit 1; }
  [[ -z $HOST_IP ]] || is_valid_ipv4 "$HOST_IP" || { echo "[K2sJoin] ERROR: Invalid --host-ip '$HOST_IP'." >&2; exit 1; }
  [[ -z $NODE_IP ]] || is_valid_ipv4 "$NODE_IP" || { echo "[K2sJoin] ERROR: Invalid --node-ip '$NODE_IP'." >&2; exit 1; }
  [[ -z $CONTROL_PLANE_CIDR ]] || is_valid_cidr "$CONTROL_PLANE_CIDR" || { echo "[K2sJoin] ERROR: Invalid --control-plane-cidr '$CONTROL_PLANE_CIDR'." >&2; exit 1; }
  [[ -z $POD_CIDR ]] || is_valid_cidr "$POD_CIDR" || { echo "[K2sJoin] ERROR: Invalid --pod-cidr '$POD_CIDR'." >&2; exit 1; }
  [[ -z $SSH_USER ]] || is_valid_ssh_user "$SSH_USER" || { echo "[K2sJoin] ERROR: Invalid --ssh-user '$SSH_USER'." >&2; exit 1; }
fi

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

has_nvidia_gpu_hardware() {
  local p
  for p in nvidia-smi /usr/bin/nvidia-smi /usr/local/bin/nvidia-smi; do
    if command -v "$p" >/dev/null 2>&1 && "$p" -L 2>/dev/null | grep -qE 'GPU [0-9]+:'; then
      return 0
    fi
  done
  return 1
}

detect_nvidia_gpu() {
  [[ $FORCE_GPU == true ]] && return 0
  has_nvidia_gpu_hardware
}

run_harden_stage() {
  local stage="$1"
  local harden_script="$SCRIPT_DIR/scripts/harden-node.sh"
  if [[ -f $harden_script ]]; then
    log "Running node hardening ($stage)..."
    # When the join runs from cloud-init (runcmd), hardening must not wait for cloud-init itself.
    if [[ ${K2S_INVOKED_FROM_CLOUD_INIT:-} != true ]] && grep -Eq 'cloud-(init|config|final)\.service' /proc/self/cgroup 2>/dev/null; then
      export K2S_INVOKED_FROM_CLOUD_INIT=true
    fi
    bash "$harden_script" "$stage"
  fi
}

# Links packages with an absent or incompatible installed version into a new directory and prints
# that directory (same rules as install-k8s-packages.sh). Kubernetes, runtime and NVIDIA packages
# use the bundled version exactly; other packages are kept when the installed version is at least
# as new as the bundled one, so newer host packages are never downgraded.
stage_missing_debs() {
  local source_dir="$1" target_dir deb package package_version installed_status installed_version
  target_dir="$(mktemp -d)"
  for deb in "$source_dir"/*.deb; do
    [[ -e $deb ]] || continue
    package="$(dpkg-deb -f "$deb" Package)"
    package_version="$(dpkg-deb -f "$deb" Version)"
    installed_status="$(dpkg-query -W -f='${Status}' "$package" 2>/dev/null || true)"
    if [[ $installed_status == 'install ok installed' ]]; then
      installed_version="$(dpkg-query -W -f='${Version}' "$package")"
      case "$package" in
        kubelet|kubeadm|kubectl|cri-o|cri-tools|buildah|crun|netavark|aardvark-dns|nvidia-container-toolkit*|libnvidia-container*)
          [[ $installed_version == "$package_version" ]] && continue
          ;;
        *)
          dpkg --compare-versions "$installed_version" ge "$package_version" && continue
          ;;
      esac
    fi
    ln -s "$(realpath "$deb")" "$target_dir/"
  done
  echo "$target_dir"
}

prepare_node() {
  log "Disabling swap..."
  swapoff -a || true
  sed -i.bak '/\sswap\s/s/^/#/' /etc/fstab || true

  run_harden_stage prepare

  local gpu_present=false
  if detect_nvidia_gpu; then
    gpu_present=true
    log "NVIDIA GPU detected (or --with-gpu set); GPU packages/images will be included if bundled."
  fi

  if [[ -f "$SCRIPT_DIR/scripts/configure-nvidia-crio.sh" ]]; then
    mkdir -p /usr/local/lib/k2s/scripts
    install -m 0755 "$SCRIPT_DIR/scripts/configure-nvidia-crio.sh" /usr/local/lib/k2s/scripts/configure-nvidia-crio.sh
  fi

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
          local staged_dir
          staged_dir="$(stage_missing_debs "$os_dir/$subdir")"
          if compgen -G "$staged_dir/*.deb" >/dev/null; then
            log "Installing offline packages from $os_dir/$subdir..."
            dpkg -i --force-confdef --force-confold "$staged_dir"/*.deb || \
              DEBIAN_FRONTEND=noninteractive apt-get install -f -y --no-download
          else
            log "Offline packages from $os_dir/$subdir are already installed."
          fi
          rm -rf "$staged_dir"
        fi
      done
    fi
  fi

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

  if [[ -f /etc/cni/net.d/10-crio-bridge.conf ]]; then
    mv /etc/cni/net.d/10-crio-bridge.conf /etc/cni/net.d/100-crio-bridge.conf
  fi

  mkdir -p /etc/containers
  if ! grep -q '^[[:space:]]*unqualified-search-registries[[:space:]]*=' /etc/containers/registries.conf 2>/dev/null; then
    echo 'unqualified-search-registries = ["docker.io", "quay.io"]' >> /etc/containers/registries.conf
  fi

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

# Fetches kube-public/cluster-info CA, ensures it contains a single certificate whose SPKI SHA-256
# matches --discovery-token-ca-cert-hash, and writes only that verified cert to CA_CERT_FILE.
verify_and_fetch_ca_cert() {
  command -v curl >/dev/null 2>&1 && command -v openssl >/dev/null 2>&1 || return 1

  local discovery_json="" ca_b64="" raw_pem="" cert_count=0
  discovery_json="$(curl -skf --connect-timeout 5 "https://${API_SERVER}/api/v1/namespaces/kube-public/configmaps/cluster-info" 2>/dev/null || true)"
  [[ -n $discovery_json ]] || return 1

  if command -v jq >/dev/null 2>&1; then
    ca_b64="$(jq -r '.data.kubeconfig // empty' <<<"$discovery_json" | awk '/certificate-authority-data:/ {print $2; exit}')"
  else
    ca_b64="$(grep -oE 'certificate-authority-data:[[:space:]]*[A-Za-z0-9+/=]+' <<<"$discovery_json" | head -n 1 | awk '{print $2}')"
  fi
  [[ -n $ca_b64 ]] || return 1

  raw_pem="$(printf '%s' "$ca_b64" | base64 -d 2>/dev/null || true)"
  [[ -n $raw_pem ]] || return 1

  cert_count="$(grep -c -- '-----BEGIN CERTIFICATE-----' <<<"$raw_pem" || true)"
  if [[ $cert_count -ne 1 ]]; then
    echo "[K2sJoin] ERROR: Expected exactly 1 CA certificate in kube-public/cluster-info (found ${cert_count}). Aborting bootstrap." >&2
    exit 1
  fi

  CA_CERT_FILE="$(mktemp /tmp/k2s-ca-cert.XXXXXX.pem)"
  chmod 600 "$CA_CERT_FILE"
  openssl x509 -out "$CA_CERT_FILE" <<<"$raw_pem" 2>/dev/null || {
    echo "[K2sJoin] ERROR: Failed to parse CA certificate from kube-public/cluster-info. Aborting bootstrap." >&2
    exit 1
  }

  local actual_hash expected_hash
  actual_hash="$(openssl x509 -pubkey -in "$CA_CERT_FILE" 2>/dev/null | openssl pkey -pubin -outform der 2>/dev/null | openssl dgst -sha256 -hex | awk '{print "sha256:" tolower($NF)}')"
  expected_hash="${CA_CERT_HASH,,}"
  if [[ -z $actual_hash || $actual_hash != "$expected_hash" ]]; then
    echo "[K2sJoin] ERROR: API server CA hash mismatch (got '${actual_hash:-none}', expected '${expected_hash}'). Aborting bootstrap." >&2
    exit 1
  fi
  return 0
}

extract_json_string_field() {
  local json="$1" key="$2"
  if command -v jq >/dev/null 2>&1; then
    jq -r --arg k "$key" '.data[$k] // empty' <<<"$json" 2>/dev/null || true
    return 0
  fi
  (grep -oE "\"${key}\"[[:space:]]*:[[:space:]]*\"[^\"]*\"" <<<"$json" | head -n 1 | sed -E 's/^"[^"]*"[[:space:]]*:[[:space:]]*"([^"]*)"$/\1/') || true
}

fetch_cluster_info() {
  if ! verify_and_fetch_ca_cert; then
    log "WARNING: Could not verify CA from kube-public/cluster-info; skipping automatic k2s-cluster-info discovery."
    return 0
  fi

  local info_json=""
  info_json="$(curl -sf --cacert "$CA_CERT_FILE" --connect-timeout 5 "https://${API_SERVER}/api/v1/namespaces/kube-public/configmaps/k2s-cluster-info" 2>/dev/null || true)"
  [[ -n $info_json ]] || return 0

  local val=""
  if [[ -z $CONTROL_PLANE_CIDR ]]; then
    val="$(extract_json_string_field "$info_json" controlPlaneCIDR)"
    if [[ -n $val ]] && is_valid_cidr "$val"; then
      CONTROL_PLANE_CIDR="$val"
    fi
  fi
  if [[ -z $POD_CIDR ]]; then
    val="$(extract_json_string_field "$info_json" clusterPodCIDR)"
    if [[ -n $val ]] && is_valid_cidr "$val"; then
      POD_CIDR="$val"
    fi
  fi
  if [[ -z $FLANNEL_BACKEND ]]; then
    FLANNEL_BACKEND="$(extract_json_string_field "$info_json" flannelBackend)"
  fi
  if [[ -z $HOST_IP ]]; then
    if [[ $NODE_TYPE == "VM-EXISTING" ]]; then
      val="$(extract_json_string_field "$info_json" kubeSwitchIP)"
      [[ -n $val ]] || val="$(extract_json_string_field "$info_json" hostIP)"
    elif [[ $FLANNEL_BACKEND != "vxlan" ]]; then
      val="$(extract_json_string_field "$info_json" hostIP)"
    fi
    if [[ -n $val ]] && is_valid_ipv4 "$val"; then
      HOST_IP="$val"
    fi
  fi

  if ! command -v jq >/dev/null 2>&1; then
    log "WARNING: 'jq' is not installed; skipping mirrorRegistries parsing from k2s-cluster-info."
    return 0
  fi

  local mirrors_json=""
  mirrors_json="$(jq -r '.data.mirrorRegistries // empty' <<<"$info_json" 2>/dev/null || true)"
  if [[ -n $mirrors_json && $mirrors_json != "[]" && $mirrors_json != "null" ]]; then
    mkdir -p /etc/containers/registries.conf.d
    local mirrors_written=false
    while IFS= read -r entry; do
      local reg mirror fname
      reg="$(jq -r '.registry // empty' <<<"$entry" 2>/dev/null || true)"
      mirror="$(jq -r '.mirror // empty' <<<"$entry" 2>/dev/null || true)"
      if ! is_valid_registry_ref "$reg" || ! is_valid_registry_ref "$mirror"; then
        log "WARNING: Skipping invalid mirror registry entry from k2s-cluster-info."
        continue
      fi
      fname="${reg//:/_}"
      fname="${fname//\//_}"
      cat >"/etc/containers/registries.conf.d/${fname}.conf" <<MIRROR_EOF
[[registry]]
location="${reg}"
insecure=true
[[registry.mirror]]
location="${mirror}"
insecure=true
MIRROR_EOF
      mirrors_written=true
    done < <(jq -c 'if type == "array" then .[] else . end' <<<"$mirrors_json" 2>/dev/null || true)
    if [[ $mirrors_written == true ]]; then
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
  # The proxy URL may contain credentials: keep the drop-in readable by root only.
  install -m 0600 /dev/null /etc/systemd/system/crio.service.d/http-proxy.conf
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

is_cidr_on_link() {
  local cidr="$1"
  local route_out
  route_out="$(ip -4 route show "$cidr" 2>/dev/null || true)"
  [[ -n $route_out && $route_out != *" via "* ]]
}

configure_bootstrap_api_route() {
  [[ -n $HOST_IP ]] || return 0
  local api_host="${API_SERVER%:*}"
  [[ -n $api_host ]] && is_valid_ipv4 "$api_host" || return 0
  if [[ $api_host != "$HOST_IP" ]]; then
    local route_info
    route_info="$(ip -4 route get "$api_host" 2>/dev/null || true)"
    if [[ $route_info != *" dev "* || $route_info == *" via "* ]]; then
      ip route replace "${api_host}/32" via "$HOST_IP"
    fi
  fi
}

# Without --host-ip the script learns the gateway from the API (k2s-cluster-info), so the API has to be reachable
# before any route exists. A node outside the control-plane network cannot do that and must get the gateway explicitly.
require_api_or_host_ip() {
  [[ -z $HOST_IP ]] || return 0
  local api_host="${API_SERVER%:*}" api_port="${API_SERVER##*:}"
  if timeout 10 bash -c 'exec 3<>"/dev/tcp/$1/$2"' _ "$api_host" "$api_port" 2>/dev/null; then
    return 0
  fi
  echo "[K2sJoin] ERROR: The API server ${API_SERVER} is not reachable from this node, and no --host-ip was given to reach it." >&2
  echo "[K2sJoin] ERROR: A node outside the control-plane network has to pass --host-ip <K2s host IP> (the Windows host's LAN IP, or 172.19.1.1 for a VM on KubeSwitch)." >&2
  exit 1
}

configure_routes() {
  local cp_cidr="${CONTROL_PLANE_CIDR:-172.19.1.0/24}"
  local pod_cidr="${POD_CIDR:-172.20.0.0/16}"
  [[ -n $HOST_IP ]] || return 0

  is_valid_ipv4 "$HOST_IP" || { echo "[K2sJoin] ERROR: Refusing to install routes with invalid host IP '$HOST_IP'." >&2; exit 1; }
  is_valid_cidr "$cp_cidr" && is_valid_cidr "$pod_cidr" || { echo "[K2sJoin] ERROR: Refusing to install routes with invalid CIDRs." >&2; exit 1; }

  local -a target_cidrs=()
  if ! is_cidr_on_link "$cp_cidr"; then
    target_cidrs+=("$cp_cidr")
  else
    log "Control-plane CIDR $cp_cidr is already directly connected; keeping on-link route."
  fi
  if ! is_cidr_on_link "$pod_cidr"; then
    target_cidrs+=("$pod_cidr")
  fi

  if [[ ${#target_cidrs[@]} -eq 0 ]]; then
    return 0
  fi

  log "Configuring persistent K2s routes via host $HOST_IP (${target_cidrs[*]})..."
  local cidr
  for cidr in "${target_cidrs[@]}"; do
    ip route replace "$cidr" via "$HOST_IP"
  done

  local api_host="${API_SERVER%:*}"
  if [[ -n $api_host && $api_host != "$HOST_IP" ]] && is_valid_ipv4 "$api_host"; then
    ip route delete "${api_host}/32" via "$HOST_IP" 2>/dev/null || true
  fi

  cat >/usr/local/sbin/k2s-apply-routes.sh <<EOF
#!/usr/bin/env bash
set -euo pipefail
HOST_IP='${HOST_IP}'
CIDRS=(${target_cidrs[*]})
for _ in 1 2 3 4 5 6 7 8 9 10; do
  ping -c 1 -W 2 "\$HOST_IP" >/dev/null 2>&1 && break
  sleep 2
done
for cidr in "\${CIDRS[@]}"; do
  route_out="\$(ip -4 route show "\$cidr" 2>/dev/null || true)"
  if [[ -n \$route_out && \$route_out != *" via "* ]]; then
    continue
  fi
  ip route replace "\$cidr" via "\$HOST_IP"
done
EOF
  chmod 755 /usr/local/sbin/k2s-apply-routes.sh

  cat >/etc/systemd/system/k2s-routes.service <<'EOF'
[Unit]
Description=K2s Kubernetes Routes
After=network-online.target systemd-networkd.service
Wants=network-online.target
PartOf=systemd-networkd.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/local/sbin/k2s-apply-routes.sh

[Install]
WantedBy=multi-user.target
EOF
  systemctl daemon-reload
  systemctl enable k2s-routes.service
}

configure_gpu_if_present() {
  has_nvidia_gpu_hardware || return 1
  local crio_gpu_script=""
  if [[ -f "$SCRIPT_DIR/scripts/configure-nvidia-crio.sh" ]]; then
    crio_gpu_script="$SCRIPT_DIR/scripts/configure-nvidia-crio.sh"
  elif [[ -f /usr/local/lib/k2s/scripts/configure-nvidia-crio.sh ]]; then
    crio_gpu_script="/usr/local/lib/k2s/scripts/configure-nvidia-crio.sh"
  fi
  if [[ -z $crio_gpu_script ]]; then
    log "WARNING: NVIDIA GPU detected but configure-nvidia-crio.sh not found; joining without GPU runtime."
    return 1
  fi
  log "Configuring CRI-O for NVIDIA GPU support..."
  if bash "$crio_gpu_script"; then
    return 0
  fi
  log "WARNING: CRI-O NVIDIA GPU configuration failed; joining without GPU labels."
  return 1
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
  require_api_or_host_ip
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

  local node_labels="k2s.io/managed=true,k2s.io/node-type=${NODE_TYPE}"
  if configure_gpu_if_present; then
    node_labels="${node_labels},gpu=true,accelerator=nvidia,gpu-platform=bare-metal"
  fi

  JOIN_CFG="$(mktemp /tmp/k2s-join-config.XXXXXX.yaml)"
  chmod 600 "$JOIN_CFG"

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
  criSocket: "unix:///run/crio/crio.sock"
  kubeletExtraArgs:
    - name: config-dir
      value: "/etc/kubernetes/kubelet.conf.d"
    - name: node-labels
      value: "${node_labels}"
EOF

  if [[ -n $NODE_IP ]]; then
    cat >>"$JOIN_CFG" <<EOF
    - name: node-ip
      value: "${NODE_IP}"
EOF
  fi

  cat >>"$JOIN_CFG" <<'EOF'
---
apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
failCgroupV1: false
EOF

  log "Joining K2s cluster at ${API_SERVER} (nodeType=${NODE_TYPE}${NODE_IP:+, nodeIP=${NODE_IP}})..."
  kubeadm join --config "$JOIN_CFG" --ignore-preflight-errors=IsPrivilegedUser,SystemVerification
  rm -f "$JOIN_CFG"
  JOIN_CFG=""

  local node_name
  node_name="$(hostname | tr '[:upper:]' '[:lower:]')"
  local -a annotate_args=()
  [[ -n $SSH_USER ]] && annotate_args+=("k2s.io/ssh-user=${SSH_USER}")
  local sanitized_proxy=""
  sanitized_proxy="$(sanitize_proxy_url "$PROXY_URL")"
  [[ -n $sanitized_proxy ]] && annotate_args+=("k2s.io/proxy=${sanitized_proxy}")

  if [[ ${#annotate_args[@]} -gt 0 && -f /etc/kubernetes/kubelet.conf ]] && command -v kubectl >/dev/null 2>&1; then
    log "Applying K2s node annotations to '${node_name}'..."
    # kubeadm join can return before the kubelet has registered its Node, so retry for a bounded time.
    local annotated=false attempt
    for attempt in $(seq 1 30); do
      if kubectl --kubeconfig=/etc/kubernetes/kubelet.conf annotate node "$node_name" "${annotate_args[@]}" --overwrite >/dev/null 2>&1; then
        annotated=true
        break
      fi
      sleep 2
    done
    [[ $annotated == true ]] || \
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
