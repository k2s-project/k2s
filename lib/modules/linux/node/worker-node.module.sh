#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0
#
# Adds a Debian 13 worker node to a K2s cluster that runs on this Linux host. Used by
# lib/scripts/linux/debian/worker/bare-metal/Add.sh; follows Add-LinuxWorkerNode in
# lib/modules/windows/node/k2s.node.module/linuxnode/setup/worker-node.module.psm1.
#
# The worker is reached with the K2s SSH key pair (see infra/ssh.sh); its public key must already be
# authorized for the worker user. Host keys are trusted on first use and then pinned in known_hosts.

if [[ -n ${K2S_WORKER_NODE_MODULE_LOADED:-} ]]; then
  return 0
fi
readonly K2S_WORKER_NODE_MODULE_LOADED=1

readonly K2S_NODE_REMOTE_DIR='/tmp/k2s-node'
readonly K2S_NODE_KUBECONFIG='/etc/kubernetes/admin.conf'
readonly K2S_NODE_CRI_SOCKET='unix:///run/crio/crio.sock'
# Must match the nodeScriptExit* constants in internal/provider/node_linux.go.
readonly K2S_NODE_EXIT_NOT_SUPPORTED=3
readonly K2S_NODE_EXIT_ALREADY_EXISTS=4
readonly K2S_NODE_EXIT_NOT_FOUND=5

# Set by k2s_node_configure before any remote call.
K2S_NODE_USER=''
K2S_NODE_IP=''
K2S_NODE_KEY=''

k2s_node_valid_ssh_user() {
  [[ ${1:-} =~ ^[a-zA-Z0-9._][a-zA-Z0-9._-]*$ ]]
}

k2s_node_sanitize_proxy() {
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

k2s_node_configure() {
  if ! k2s_node_valid_ssh_user "$1"; then
    k2s_log ERROR "Invalid SSH username: $1"
    return 1
  fi
  K2S_NODE_USER="$1"
  K2S_NODE_IP="$2"
  K2S_NODE_KEY="$3"
}

k2s_node_ssh_options() {
  printf '%s\n' \
    -i "$K2S_NODE_KEY" \
    -o IdentitiesOnly=yes \
    -o BatchMode=yes \
    -o StrictHostKeyChecking=yes \
    -o ConnectTimeout=10 \
    -o ServerAliveInterval=30
}

# Runs a command on the worker. The command is passed as one argument, so it is evaluated remotely.
k2s_node_ssh() {
  local -a opts
  mapfile -t opts < <(k2s_node_ssh_options)
  ssh "${opts[@]}" -- "$K2S_NODE_USER@$K2S_NODE_IP" "$@"
}

# Trust on first use: the worker's host key is recorded once and must match on every later call.
k2s_node_trust_host() {
  local known_hosts="$HOME/.ssh/known_hosts"
  mkdir -p "$HOME/.ssh"
  chmod 700 "$HOME/.ssh"
  touch "$known_hosts"
  chmod 600 "$known_hosts"
  if ssh-keygen -F "$K2S_NODE_IP" -f "$known_hosts" >/dev/null 2>&1; then
    return 0
  fi
  local host_key
  host_key="$(ssh-keyscan -T 15 "$K2S_NODE_IP" 2>/dev/null || true)"
  if [[ -z $host_key ]]; then
    k2s_log ERROR "Could not read the SSH host key of $K2S_NODE_IP. Is the node reachable on port 22?"
    return 1
  fi
  k2s_log INFO "Recording the SSH host key of $K2S_NODE_IP (trust on first use)."
  printf '%s\n' "$host_key" >> "$known_hosts"
}

k2s_node_check_prerequisites() {
  local arch os_id os_version swap_lines
  k2s_node_ssh true || { k2s_log ERROR "Cannot log in to $K2S_NODE_USER@$K2S_NODE_IP with the K2s SSH key. Authorize its public key on the node first."; return 1; }
  k2s_node_ssh 'sudo -n true' || { k2s_log ERROR "User $K2S_NODE_USER on $K2S_NODE_IP needs passwordless sudo."; return 1; }

  os_id=$(k2s_node_ssh '. /etc/os-release && printf %s "$ID"') || return 1
  os_version=$(k2s_node_ssh '. /etc/os-release && printf %s "$VERSION_ID"') || return 1
  if [[ $os_id != debian || $os_version != 13* ]]; then
    k2s_log ERROR "The node runs $os_id $os_version. Worker nodes must run Debian 13."
    return "$K2S_NODE_EXIT_NOT_SUPPORTED"
  fi

  arch=$(k2s_node_ssh 'dpkg --print-architecture') || return 1
  case "$arch" in
    amd64|arm64) ;;
    *) k2s_log ERROR "Unsupported worker architecture '$arch' (supported: amd64, arm64)."; return "$K2S_NODE_EXIT_NOT_SUPPORTED" ;;
  esac

  swap_lines=$(k2s_node_ssh 'wc -l < /proc/swaps') || return 1
  if [[ $swap_lines -gt 1 ]]; then
    k2s_log ERROR "Swap is enabled on the node. Disable it before adding the node."
    return 1
  fi
  k2s_log INFO "Node $K2S_NODE_IP is Debian 13 ($arch), passwordless sudo is available, swap is off."
}

# The package architecture must match the node. The kubeadm package carries it in its control file.
k2s_node_check_package_architecture() {
  local kubeadm_deb="$1" package_arch node_arch
  package_arch=$(dpkg-deb -f "$kubeadm_deb" Architecture) || return 1
  node_arch=$(k2s_node_ssh 'dpkg --print-architecture') || return 1
  if [[ $package_arch != "$node_arch" ]]; then
    k2s_log ERROR "The node package is for $package_arch but the node is $node_arch."
    return 1
  fi
}

k2s_node_check_not_in_cluster() {
  local node_name="$1" cluster_config="$2" nodes
  nodes=$(KUBECONFIG="$K2S_NODE_KUBECONFIG" kubectl get nodes -o jsonpath='{.items[*].metadata.name}') \
    || { k2s_log ERROR 'Could not list the cluster nodes.'; return 1; }
  if [[ " $nodes " == *" $node_name "* ]]; then
    k2s_log ERROR "Node $node_name is already part of the cluster."
    return "$K2S_NODE_EXIT_ALREADY_EXISTS"
  fi
  if [[ -f $cluster_config ]] && jq -e --arg name "$node_name" '.nodes // [] | any(.Name == $name)' "$cluster_config" >/dev/null; then
    k2s_log ERROR "Node $node_name is already configured in $cluster_config. Run 'k2s node remove --name $node_name' first."
    return "$K2S_NODE_EXIT_ALREADY_EXISTS"
  fi
}

# Runs a command while holding '<file>.lock', the cross-process lock shared with the Go
# (internal/os.WithFileLock) and PowerShell (Invoke-WithFileLock) writers of the same file.
# A lock file older than 60 seconds is treated as left behind by a crashed writer.
k2s_node_with_config_lock() {
  local file="$1" lock="$1.lock" deadline result=0 mtime
  shift
  deadline=$((SECONDS + 30))
  until (set -o noclobber; : > "$lock") 2>/dev/null; do
    mtime=$(stat -c %Y "$lock" 2>/dev/null || echo "")
    if [[ -n $mtime ]] && (($(date +%s) - mtime > 60)); then
      rm -f "$lock"
      continue
    fi
    if ((SECONDS >= deadline)); then
      k2s_log ERROR "Timed out waiting for lock file $lock."
      return 1
    fi
    sleep 0.1
  done
  "$@" || result=$?
  rm -f "$lock"
  return "$result"
}

# Same entry as Add-NodeConfig on a Windows host (schema: internal/core/clusterconfig).
k2s_node_config_add() {
  k2s_node_with_config_lock "$1" k2s_node_config_add_locked "$@"
}

k2s_node_config_add_locked() {
  local cluster_config="$1" node_name="$2" temp_file
  temp_file=$(mktemp "$cluster_config.XXXXXX") || return 1
  if ! { if [[ -f $cluster_config ]]; then cat "$cluster_config"; else printf '{}'; fi; } \
    | jq --arg name "$node_name" --arg ip "$K2S_NODE_IP" --arg user "$K2S_NODE_USER" \
      '.nodes = ((.nodes // []) + [{Name: $name, IpAddress: $ip, Username: $user, NodeType: "HOST", Role: "worker", OS: "linux", Proxy: "", PodCIDR: ""}])' \
      > "$temp_file"; then
    rm -f "$temp_file"
    k2s_log ERROR "Could not add node $node_name to $cluster_config."
    return 1
  fi
  chmod 644 "$temp_file" && mv "$temp_file" "$cluster_config" || { rm -f "$temp_file"; return 1; }
  k2s_log INFO "Node $node_name added to $cluster_config."
}

k2s_node_config_get() {
  local cluster_config="$1" node_name="$2" api_json="" api_entry="" cfg_ip="" cfg_user=""
  if command -v kubectl >/dev/null 2>&1; then
    if api_json=$(KUBECONFIG="$K2S_NODE_KUBECONFIG" kubectl get node "$node_name" -o json 2>/dev/null); then
      api_entry=$(jq -r '
        if (.metadata.labels["k2s.io/managed"] // "") == "true" then
          ([(.status.addresses // [])[] | select(.type == "InternalIP") | .address] | first // "") as $ip
          | (.metadata.annotations["k2s.io/ssh-user"] // "") as $user
          | if $ip != "" then "\($ip) \($user)" else empty end
        else empty end
      ' <<< "$api_json" 2>/dev/null || true)
      if [[ -n $api_entry ]]; then
        read -r cfg_ip cfg_user <<< "$api_entry"
        if [[ -n ${cfg_user:-} ]] && ! k2s_node_valid_ssh_user "$cfg_user"; then
          k2s_log WARN "[ClusterConfig] Ignoring invalid k2s.io/ssh-user annotation on node $node_name."
          cfg_user=""
        fi
        printf '%s %s\n' "$cfg_ip" "${cfg_user:-}"
        return 0
      fi
    fi
  fi

  [[ -f $cluster_config ]] || return 0
  jq -r --arg name "$node_name" \
    '[(.nodes // [])[] | select((.Name // "" | ascii_downcase) == $name)] | last // empty | "\(.IpAddress // "") \(.Username // "")"' \
    "$cluster_config" || { k2s_log ERROR "Could not read $cluster_config."; return 1; }
}

k2s_node_ownership() {
  local cluster_config="$1" node_name="$2" cached_entry="" cached_uid="" api_json="" managed="" is_cp="" node_os=""
  if [[ -f $cluster_config ]]; then
    cached_entry="$(jq -c --arg name "$node_name" '[(.nodes // [])[] | select((.Name // "" | ascii_downcase) == $name)] | last // empty' "$cluster_config" 2>/dev/null || true)"
    if [[ -n $cached_entry ]]; then
      cached_uid="$(jq -r '.Uid // ""' <<< "$cached_entry" 2>/dev/null || true)"
    fi
  fi

  if command -v kubectl >/dev/null 2>&1; then
    if api_json=$(KUBECONFIG="$K2S_NODE_KUBECONFIG" kubectl get node "$node_name" -o json 2>/dev/null); then
      managed="$(jq -r '.metadata.labels["k2s.io/managed"] // ""' <<< "$api_json" 2>/dev/null || true)"
      if [[ $managed == "true" ]]; then
        echo "Managed"
        return 0
      fi
      is_cp="$(jq -r 'if .metadata.labels | has("node-role.kubernetes.io/control-plane") then "true" else "" end' <<< "$api_json" 2>/dev/null || true)"
      node_os="$(jq -r '(.metadata.labels["kubernetes.io/os"] // "") | ascii_downcase' <<< "$api_json" 2>/dev/null || true)"
      if [[ $is_cp == "true" || $node_os == "windows" ]]; then
        echo "Unmanaged"
        return 0
      fi
      if [[ -n $cached_entry && -z $cached_uid ]]; then
        echo "Legacy"
      else
        echo "Unmanaged"
      fi
      return 0
    fi
  fi

  if [[ -n $cached_entry ]]; then
    echo "LegacyAbsent"
  else
    echo "NotFound"
  fi
}

k2s_node_set_metadata() {
  local node_name="$1" node_type="${2:-HOST}" ssh_user="${3:-}" proxy="${4:-}"
  KUBECONFIG="$K2S_NODE_KUBECONFIG" kubectl label node "$node_name" \
    "k2s.io/managed=true" "k2s.io/node-type=$node_type" --overwrite >/dev/null 2>&1 || return 1
  local annotate_args=()
  if [[ -n $ssh_user ]] && k2s_node_valid_ssh_user "$ssh_user"; then
    annotate_args+=("k2s.io/ssh-user=$ssh_user")
  fi
  local sanitized_proxy=""
  sanitized_proxy="$(k2s_node_sanitize_proxy "$proxy")"
  [[ -n $sanitized_proxy ]] && annotate_args+=("k2s.io/proxy=$sanitized_proxy")
  if [[ ${#annotate_args[@]} -gt 0 ]]; then
    KUBECONFIG="$K2S_NODE_KUBECONFIG" kubectl annotate node "$node_name" \
      "${annotate_args[@]}" --overwrite >/dev/null 2>&1 || return 1
  fi
}

k2s_node_publish_cluster_info() {
  local cfg_file="$K2S_INSTALL_DIR/cfg/config.json"
  [[ -f $cfg_file ]] || return 0
  command -v kubectl >/dev/null 2>&1 && command -v jq >/dev/null 2>&1 || return 0

  local cp_cidr pod_cidr svc_cidr mirrors_json flannel_backend host_ip
  cp_cidr="$(jq -r '.smallsetup.masterNetworkCIDR // empty' "$cfg_file")"
  pod_cidr="$(jq -r '.smallsetup.podNetworkCIDR // empty' "$cfg_file")"
  svc_cidr="$(jq -r '.smallsetup.servicesCIDR // empty' "$cfg_file")"
  mirrors_json="$(jq -c '.smallsetup.mirrorRegistries // []' "$cfg_file")"
  flannel_backend="$(k2s_node_flannel_backend 2>/dev/null || echo 'vxlan')"
  host_ip="$(ip -4 route get 1.1.1.1 2>/dev/null | awk '{ for (i = 1; i < NF; i++) if ($i == "src") { print $(i + 1); exit } }' || true)"

  local args=(create configmap k2s-cluster-info -n kube-public --dry-run=client -o yaml)
  [[ -n $host_ip ]] && args+=(--from-literal="hostIP=$host_ip")
  [[ -n $cp_cidr ]] && args+=(--from-literal="controlPlaneCIDR=$cp_cidr")
  [[ -n $pod_cidr ]] && args+=(--from-literal="clusterPodCIDR=$pod_cidr")
  [[ -n $svc_cidr ]] && args+=(--from-literal="servicesCIDR=$svc_cidr")
  [[ -n $flannel_backend ]] && args+=(--from-literal="flannelBackend=$flannel_backend")
  [[ -n $mirrors_json ]] && args+=(--from-literal="mirrorRegistries=$mirrors_json")

  KUBECONFIG="$K2S_NODE_KUBECONFIG" kubectl "${args[@]}" 2>/dev/null \
    | KUBECONFIG="$K2S_NODE_KUBECONFIG" kubectl apply -f - >/dev/null 2>&1 || return 0

  KUBECONFIG="$K2S_NODE_KUBECONFIG" kubectl apply -f - >/dev/null 2>&1 <<'EOF' || true
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: k2s:bootstrap-cluster-info
  namespace: kube-public
rules:
- apiGroups: [""]
  resources: ["configmaps"]
  resourceNames: ["k2s-cluster-info"]
  verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: k2s:bootstrap-cluster-info
  namespace: kube-public
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: k2s:bootstrap-cluster-info
subjects:
- kind: User
  name: system:anonymous
  apiGroup: rbac.authorization.k8s.io
- kind: Group
  name: system:unauthenticated
  apiGroup: rbac.authorization.k8s.io
- kind: Group
  name: system:bootstrappers:kubeadm:default-node-token
  apiGroup: rbac.authorization.k8s.io
EOF
  k2s_log INFO "[ClusterConfig] Published kube-public/k2s-cluster-info ConfigMap for self-joining nodes."
}

k2s_node_migrate_legacy_config() {
  local cluster_config="$1"
  [[ -f $cluster_config ]] || return 0
  command -v kubectl >/dev/null 2>&1 && command -v jq >/dev/null 2>&1 || return 0

  local entry name node_type user proxy recorded_uid node_json live_uid is_cp node_os existing_managed existing_user
  while IFS= read -r entry; do
    [[ -n $entry ]] || continue
    name="$(jq -r '(.Name // "") | ascii_downcase' <<<"$entry")"
    [[ -n $name ]] || continue
    recorded_uid="$(jq -r '.Uid // ""' <<<"$entry")"
    node_json="$(KUBECONFIG="$K2S_NODE_KUBECONFIG" kubectl get node "$name" -o json 2>/dev/null || true)"
    [[ -n $node_json ]] || continue
    live_uid="$(jq -r '.metadata.uid // ""' <<<"$node_json")"
    is_cp="$(jq -r 'if .metadata.labels | has("node-role.kubernetes.io/control-plane") then "true" else "" end' <<<"$node_json")"
    node_os="$(jq -r '(.metadata.labels["kubernetes.io/os"] // "") | ascii_downcase' <<<"$node_json")"
    if [[ $is_cp == "true" || $node_os == "windows" || ( -n $recorded_uid && $recorded_uid != "$live_uid" ) ]]; then
      continue
    fi
    node_type="$(jq -r '.NodeType // "HOST"' <<<"$entry")"
    user="$(jq -r '.Username // ""' <<<"$entry")"
    proxy="$(jq -r '.Proxy // ""' <<<"$entry")"
    existing_managed="$(jq -r '.metadata.labels["k2s.io/managed"] // ""' <<<"$node_json")"
    existing_user="$(jq -r '.metadata.annotations["k2s.io/ssh-user"] // ""' <<<"$node_json")"
    if [[ $existing_managed == 'true' && ( -z $user || -n $existing_user ) ]]; then
      continue
    fi
    if k2s_node_set_metadata "$name" "$node_type" "$user" "$proxy"; then
      k2s_log INFO "[ClusterConfig] Migrated legacy cluster.json metadata for node '$name' to Kubernetes Node labels/annotations."
    fi
  done < <(jq -c '(.nodes // [])[]' "$cluster_config" 2>/dev/null || true)
}

# Removes the node's entry and tombstones its UIDs (the optional live UID captured before the node
# was deleted, and the cached one) in removedUids, so a racing cache refresh cannot reinsert it.
k2s_node_config_remove() {
  # Without a descriptor there is nothing to remove, but a captured live UID is still tombstoned so a
  # cache created later from a pre-deletion API snapshot cannot contain the removed node.
  if [[ ! -f $1 ]] && { [[ -z ${3:-} ]] || [[ ! -d $(dirname "$1") ]]; }; then
    return 0
  fi
  k2s_node_with_config_lock "$1" k2s_node_config_remove_locked "$@"
}

k2s_node_config_remove_locked() {
  local cluster_config="$1" node_name="$2" live_uid="${3:-}" temp_file
  temp_file=$(mktemp "$cluster_config.XXXXXX") || return 1
  if ! { if [[ -f $cluster_config ]]; then cat "$cluster_config"; else printf '{}'; fi; } \
    | jq --arg name "$node_name" --arg uid "$live_uid" '
    ([(.nodes // [])[] | select((.Name // "" | ascii_downcase) == $name) | .Uid // empty] + [$uid]) as $uids
    | .removedUids = (((.removedUids // []) + [$uids[] | select(. != "")]) | reduce .[] as $u ([]; if index([$u]) then . else . + [$u] end) | .[-50:])
    | if (.removedUids | length) == 0 then del(.removedUids) else . end
    | .nodes = [(.nodes // [])[] | select((.Name // "" | ascii_downcase) != $name)]' \
    > "$temp_file"; then
    rm -f "$temp_file"
    k2s_log ERROR "Could not remove node $node_name from $cluster_config."
    return 1
  fi
  chmod 644 "$temp_file" && mv "$temp_file" "$cluster_config" || { rm -f "$temp_file"; return 1; }
  k2s_log INFO "Node $node_name removed from $cluster_config."
}

# Configures the remote calls for the node's entry; fails with K2S_NODE_EXIT_NOT_FOUND if there is none.
k2s_node_configure_from_config() {
  local cluster_config="$1" node_name="$2" entry ip user key
  entry=$(k2s_node_config_get "$cluster_config" "$node_name") || return 1
  read -r ip user <<< "$entry"
  if [[ -z ${ip:-} || -z ${user:-} ]]; then
    k2s_log ERROR "Node $node_name was not added with 'k2s node add': it has no entry with IP address and user in $cluster_config."
    return "$K2S_NODE_EXIT_NOT_FOUND"
  fi
  k2s_ssh_require_key || return 1
  key=$(k2s_ssh_private_key) || return 1
  k2s_node_configure "$user" "$ip" "$key"
}

k2s_node_flannel_backend() {
  KUBECONFIG="$K2S_NODE_KUBECONFIG" kubectl -n kube-flannel get configmap kube-flannel-cfg -o jsonpath='{.data.net-conf\.json}' \
    | jq -er '.Backend.Type // empty' || { k2s_log ERROR 'Could not read the Flannel backend from kube-flannel-cfg.'; return 1; }
}

# Prints this host's address in the node's subnet.
k2s_node_host_ip() {
  local route host_ip
  route=$(ip -4 route get "$K2S_NODE_IP") || { k2s_log ERROR "No route from this host to $K2S_NODE_IP."; return 1; }
  if [[ $route == *" via "* ]]; then
    k2s_log ERROR "Node $K2S_NODE_IP is not in a subnet directly connected to this host. Flannel host-gw requires host and node in the same layer-2 network."
    return 1
  fi
  host_ip=$(awk '{ for (i = 1; i < NF; i++) if ($i == "src") { print $(i + 1); exit } }' <<< "$route")
  [[ -n $host_ip ]] || { k2s_log ERROR "Could not determine this host's address towards $K2S_NODE_IP."; return 1; }
  printf '%s\n' "$host_ip"
}

# Same entries as Get-KubenodeNoProxy on a Windows host: the configured list (with the cluster CIDRs) plus the local
# names and this host's address.
k2s_node_no_proxy() {
  local configured="$1" host_ip="$2"
  printf '%s\n' "${configured//,/$'\n'}" localhost 127.0.0.1 ::1 .local .cluster.local .svc "$host_ip" \
    | awk 'NF && !seen[$0]++' | paste -sd, -
}

# Copies the packages, the images, and the node-extension scripts to the worker staging directory.
# Directories are streamed through tar, which keeps permissions and avoids one scp per file.
#
# With skip_gpu=true the GPU packages and images of a node package (--include-gpu) are left out; they are not needed on
# a node without NVIDIA GPU. Needs node/gpu-worker.module.sh for that.
k2s_node_copy_artifacts() {
  local package_dir="$1" scripts_dir="$2" skip_gpu="${3:-false}"
  local -a tar_excludes=()
  if [[ $skip_gpu == true ]]; then
    mapfile -t tar_excludes < <(k2s_node_gpu_package_excludes)
  fi
  k2s_log INFO "Copying the node-extension scripts${package_dir:+ and the node package} to $K2S_NODE_IP."
  k2s_node_ssh "rm -rf $K2S_NODE_REMOTE_DIR && mkdir -p $K2S_NODE_REMOTE_DIR/packages/debian13/kubernetes $K2S_NODE_REMOTE_DIR/packages/debian13/buildah $K2S_NODE_REMOTE_DIR/images $K2S_NODE_REMOTE_DIR/scripts" || return 1
  if [[ -n $package_dir ]]; then
    tar -C "$package_dir" "${tar_excludes[@]}" -cf - packages images | k2s_node_ssh "tar -C $K2S_NODE_REMOTE_DIR -xf -" || return 1
  fi
  tar -C "$scripts_dir" -cf - . | k2s_node_ssh "tar -C $K2S_NODE_REMOTE_DIR/scripts -xf -" || return 1
}

# Online: the node downloads the packages for its own architecture, like the Windows cross-architecture path.
k2s_node_download_packages() {
  local k8s_version="$1" proxy="$2" packages_dir="$K2S_NODE_REMOTE_DIR/packages/debian13"
  k2s_log INFO "Downloading Kubernetes $k8s_version and buildah packages on $K2S_NODE_IP."
  k2s_node_ssh "sudo bash $K2S_NODE_REMOTE_DIR/scripts/download-k8s-packages.sh $packages_dir/kubernetes $(printf '%q %q' "$k8s_version" "$proxy") && sudo bash $K2S_NODE_REMOTE_DIR/scripts/download-buildah-packages.sh $packages_dir/buildah $(printf '%q' "$proxy")" 2>&1 \
    | k2s_node_mask_proxy "$proxy" | k2s_log_output \
    || { k2s_log ERROR "Downloading the packages failed on $K2S_NODE_IP."; return 1; }
}

# Masks the credentials of a proxy URL in the output passed through.
k2s_node_mask_proxy() {
  local proxy="$1" scheme='' masked line
  if [[ $proxy != *@* ]]; then
    cat
    return
  fi
  [[ $proxy == *://* ]] && scheme="${proxy%%://*}://"
  masked="${scheme}***@${proxy##*@}"
  while IFS= read -r line || [[ -n $line ]]; do
    printf '%s\n' "${line//"$proxy"/"$masked"}"
  done
}

# Installs buildah first (the image import needs it), then the Kubernetes packages. The scripts are the
# node-extension scripts of cfg/nodeextension/debian13: they only install packages the node does not have.
k2s_node_install_packages() {
  local proxy="$1" no_proxy="$2"
  k2s_log INFO "Installing buildah packages on $K2S_NODE_IP."
  k2s_node_ssh "sudo bash $K2S_NODE_REMOTE_DIR/scripts/install-buildah-packages.sh $K2S_NODE_REMOTE_DIR/packages/debian13/buildah" 2>&1 | k2s_log_output \
    || { k2s_log ERROR "Installing the buildah packages failed on $K2S_NODE_IP."; return 1; }
  k2s_log INFO "Installing Kubernetes packages on $K2S_NODE_IP."
  k2s_node_ssh "sudo bash $K2S_NODE_REMOTE_DIR/scripts/install-k8s-packages.sh $K2S_NODE_REMOTE_DIR/packages/debian13/kubernetes $(printf '%q' "$proxy") false $(printf '%q' "$no_proxy") false" </dev/null 2>&1 \
    | k2s_node_mask_proxy "$proxy" | k2s_log_output \
    || { k2s_log ERROR "Installing the Kubernetes packages failed on $K2S_NODE_IP."; return 1; }
}

# Imports every image archive into the container storage that CRI-O uses.
k2s_node_import_images() {
  local archive count=0
  while IFS= read -r archive; do
    k2s_log INFO "Importing image $(basename "$archive")."
    k2s_node_ssh "sudo buildah pull oci-archive:$archive" </dev/null >/dev/null || { k2s_log ERROR "Could not import $(basename "$archive") on $K2S_NODE_IP."; return 1; }
    count=$((count + 1))
  done < <(k2s_node_ssh "ls $K2S_NODE_REMOTE_DIR/images/*.tar")
  [[ $count -gt 0 ]] || { k2s_log ERROR "No image archives were found in the node package."; return 1; }
  k2s_log INFO "Imported $count images on $K2S_NODE_IP."
}

k2s_node_harden() {
  local stage="$1"
  k2s_log INFO "Running the Debian 13 node hardening ($stage) on $K2S_NODE_IP."
  k2s_node_ssh "sudo bash $K2S_NODE_REMOTE_DIR/scripts/harden-node.sh $stage" 2>&1 | k2s_log_output \
    || { k2s_log ERROR "Node hardening ($stage) failed on $K2S_NODE_IP."; return 1; }
}

# Same drop-ins as Add-LinuxWorkerNodeRegistryMirrors on a Windows host.
k2s_node_configure_registry_mirrors() {
  local mirrors registry mirror
  mirrors=$(k2s_crio_mirror_registries) || return 1
  [[ -n $mirrors ]] || return 0
  k2s_log INFO "Configuring CRI-O registry mirrors on $K2S_NODE_IP."
  k2s_node_ssh 'sudo mkdir -p /etc/containers/registries.conf.d' || return 1
  while read -r registry mirror; do
    k2s_crio_mirror_dropin "$registry" "$mirror" \
      | k2s_node_ssh "sudo tee $(printf %q "/etc/containers/registries.conf.d/${registry//:/}.conf") >/dev/null" || return 1
  done <<< "$mirrors"
  k2s_node_ssh 'sudo systemctl restart crio' || { k2s_log ERROR "Could not restart CRI-O on $K2S_NODE_IP."; return 1; }
}

# Same k2s-routes.service as Add-PersistentLinuxWorkerNodeRoutes on a Windows host.
k2s_node_add_routes() {
  local host_ip="$1" switch_cidr pod_cidr
  switch_cidr=$(jq -er '.smallsetup.masterNetworkCIDR' "$K2S_INSTALL_DIR/cfg/config.json") || return 1
  pod_cidr=$(jq -er '.smallsetup.podNetworkCIDR' "$K2S_INSTALL_DIR/cfg/config.json") || return 1
  k2s_log INFO "Routing $switch_cidr and $pod_cidr on $K2S_NODE_IP via $host_ip."
  k2s_node_ssh 'sudo tee /etc/systemd/system/k2s-routes.service >/dev/null' <<EOF || return 1
[Unit]
Description=K2s Kubernetes Routes
After=network-online.target systemd-networkd.service
Wants=network-online.target
PartOf=systemd-networkd.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh -c 'for i in 1 2 3 4 5 6 7 8 9 10; do ping -c 1 -W 2 $host_ip >/dev/null 2>&1 && break; sleep 2; done; ip route replace $switch_cidr via $host_ip; ip route replace $pod_cidr via $host_ip'

[Install]
WantedBy=multi-user.target
EOF
  k2s_node_ssh 'sudo systemctl daemon-reload && sudo systemctl enable k2s-routes.service && sudo systemctl restart k2s-routes.service' \
    || { k2s_log ERROR "Could not enable k2s-routes.service on $K2S_NODE_IP."; return 1; }
}

# Flannel on the control plane is pinned to the K2s switch (see k2s_install_cluster), so it cannot install the
# host-gw pod-subnet routes of nodes on the host's LAN. Route them through the interface that reaches each of
# them. Nodes behind the K2s switch (the Windows worker) and this host itself are left to Flannel and the
# switch setup.
k2s_node_sync_host_routes() {
  local nodes ip pod_cidr route dev
  nodes=$(KUBECONFIG="$K2S_NODE_KUBECONFIG" kubectl get nodes -o json 2>/dev/null \
    | jq -r '.items[] | [(.status.addresses[] | select(.type == "InternalIP") | .address), (.spec.podCIDR // "")] | @tsv') || return 0
  while IFS=$'\t' read -r ip pod_cidr; do
    [[ -n $ip && -n $pod_cidr ]] || continue
    route=$(ip -4 route get "$ip" 2>/dev/null | head -n 1) || continue
    [[ $route == local* || $route == *" via "* ]] && continue
    dev=$(awk '{ for (i = 1; i < NF; i++) if ($i == "dev") { print $(i + 1); exit } }' <<< "$route")
    [[ -n $dev && $dev != kubeswitch ]] || continue
    k2s_log INFO "Routing pod subnet $pod_cidr via $ip on $dev."
    ip route replace "$pod_cidr" via "$ip" dev "$dev" || k2s_log WARN "Could not route pod subnet $pod_cidr via $ip on $dev."
  done <<< "$nodes"
}

# Flannel replays its leases when the control-plane Flannel pod restarts and then replaces the routes above with
# ones over the K2s switch. A transient systemd timer re-applies them until the cluster is stopped.
k2s_node_host_routes_watch_start() {
  systemctl is-active --quiet k2s-host-routes.timer 2>/dev/null && return 0
  systemd-run --quiet --unit=k2s-host-routes --on-active=30s --on-unit-active=30s \
    --setenv=K2S_INSTALL_DIR="$K2S_INSTALL_DIR" /bin/bash -c \
    'source "$K2S_INSTALL_DIR/lib/modules/linux/common/logging.sh"; source "$K2S_INSTALL_DIR/lib/modules/linux/common/paths.sh"; source "$K2S_INSTALL_DIR/lib/modules/linux/node/worker-node.module.sh"; k2s_node_sync_host_routes >/dev/null 2>&1' \
    || k2s_log WARN 'Could not start the periodic reconciliation of pod subnet routes.'
}

# Removes the route that k2s_node_sync_host_routes added for the node.
k2s_node_remove_host_route() {
  local pod_cidr="$1"
  [[ -n $pod_cidr ]] || return 0
  ip -4 route show root "$pod_cidr" | grep -v 'proto kernel' | while read -r route; do ip route delete $route; done || true
}

# Joins the worker with a fresh token from the control plane. The control plane is this host.
k2s_node_join() {
  local join_command command api_server_endpoint token ca_cert_hash quoted_endpoint quoted_token quoted_hash quoted_node_ip join_config
  join_command=$(KUBECONFIG="$K2S_NODE_KUBECONFIG" kubeadm token create --print-join-command) || { k2s_log ERROR "Could not create a join token."; return 1; }
  read -r command _ api_server_endpoint _ token _ ca_cert_hash <<< "$join_command"
  if [[ "$command" != kubeadm || -z "$api_server_endpoint" || -z "$token" || -z "$ca_cert_hash" ]]; then
    k2s_log ERROR "Could not parse the kubeadm join command."
    return 1
  fi
  quoted_endpoint="$(jq -Rn --arg value "$api_server_endpoint" '$value')" || return 1
  quoted_token="$(jq -Rn --arg value "$token" '$value')" || return 1
  quoted_hash="$(jq -Rn --arg value "$ca_cert_hash" '$value')" || return 1
  quoted_node_ip="$(jq -Rn --arg value "$K2S_NODE_IP" '$value')" || return 1
  join_config="$(cat <<EOF
apiVersion: kubeadm.k8s.io/v1beta4
kind: JoinConfiguration
discovery:
  bootstrapToken:
    apiServerEndpoint: $quoted_endpoint
    token: $quoted_token
    caCertHashes:
      - $quoted_hash
nodeRegistration:
  criSocket: $K2S_NODE_CRI_SOCKET
  kubeletExtraArgs:
    - name: node-ip
      value: $quoted_node_ip
    - name: config-dir
      value: /etc/kubernetes/kubelet.conf.d
EOF
)" || return 1
  k2s_log INFO "Joining $K2S_NODE_IP to the cluster."
  # The kubelet drop-in directory must exist before the join (the Windows path creates it the same way).
  # The config file is created by root: a file made by the SSH user in /tmp cannot be written by sudo tee.
  k2s_node_ssh "sudo mkdir -p /etc/kubernetes/kubelet.conf.d && config=\$(sudo mktemp) && sudo tee \"\$config\" >/dev/null && sudo kubeadm join --config=\"\$config\"; result=\$?; sudo rm -f \"\$config\"; exit \"\$result\"" <<< "$join_config" 2>&1 | k2s_log_output \
    || { k2s_log ERROR "kubeadm join failed on $K2S_NODE_IP."; return 1; }
}

# kubeadm join can return before the kubelet has registered the Node object (slow nodes, e.g. arm64 under TCG).
k2s_node_wait_registered() {
  local node_name="$1" timeout="${2:-300}" interval="${3:-2}" waited=0
  while (( waited < timeout )); do
    if [[ -n $(KUBECONFIG="$K2S_NODE_KUBECONFIG" kubectl get node "$node_name" --ignore-not-found -o name 2>/dev/null || true) ]]; then
      return 0
    fi
    sleep "$interval"
    waited=$((waited + interval))
  done
  k2s_log ERROR "Node $node_name was not registered in the cluster within $timeout seconds after the join."
  return 1
}

# The controller assigns spec.podCIDR after the node registered; routing the node's pod subnet needs it.
k2s_node_wait_pod_cidr() {
  local node_name="$1" timeout="${2:-120}" interval="${3:-2}" waited=0
  while (( waited < timeout )); do
    if [[ -n $(KUBECONFIG="$K2S_NODE_KUBECONFIG" kubectl get node "$node_name" -o jsonpath='{.spec.podCIDR}' 2>/dev/null || true) ]]; then
      return 0
    fi
    sleep "$interval"
    waited=$((waited + interval))
  done
  k2s_log WARN "Node $node_name has no pod CIDR after $timeout seconds; its pod subnet is routed later by the periodic route reconciliation."
  return 0
}

# Same label as Join-LinuxNode on a Windows host; kubectl shows it as role.
k2s_node_label_worker() {
  local node_name="$1"
  KUBECONFIG="$K2S_NODE_KUBECONFIG" kubectl label node "$node_name" kubernetes.io/role=worker --overwrite 2>&1 | k2s_log_output \
    || { k2s_log ERROR "Could not label node $node_name as worker."; return 1; }
}

# Waits until the node's Ready condition is the wanted status (True or not True); polls every interval seconds.
k2s_node_wait_ready() {
  local node_name="$1" want="${2:-True}" timeout="${3:-900}" interval="${4:-15}" waited=0 ready label=Ready
  [[ $want == True ]] || label=NotReady
  while (( waited < timeout )); do
    ready=$(KUBECONFIG="$K2S_NODE_KUBECONFIG" kubectl get node "$node_name" \
      -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true)
    if [[ $want == True && $ready == True ]] || [[ $want != True && -n $ready && $ready != True ]]; then
      k2s_log INFO "Node $node_name is $label."
      return 0
    fi
    sleep "$interval"
    waited=$((waited + interval))
  done
  k2s_log ERROR "Node $node_name did not become $label within $timeout seconds."
  return 1
}

k2s_node_wait_reachable() {
  local attempt
  for attempt in $(seq 1 12); do
    k2s_node_ssh true 2>/dev/null && return 0
    if [[ $attempt == 1 ]]; then
      k2s_log INFO "Waiting for the SSH connection to $K2S_NODE_IP."
    fi
    sleep 5
  done
  k2s_log ERROR "Cannot connect to $K2S_NODE_USER@$K2S_NODE_IP over SSH."
  return 1
}

# Like Start-LinuxWorkerNodeServices on a Windows host; the routes service exists on host-gw clusters only.
k2s_node_start_services() {
  k2s_log INFO "Starting CRI-O and kubelet on $K2S_NODE_IP."
  k2s_node_ssh 'if systemctl cat k2s-routes.service >/dev/null 2>&1; then sudo systemctl restart k2s-routes.service; fi && sudo systemctl start crio kubelet' 2>&1 | k2s_log_output \
    || { k2s_log ERROR "Could not start CRI-O and kubelet on $K2S_NODE_IP."; return 1; }
}

# Pods keep running after CRI-O stops (see k2s_crio_stop_pods in node/crio.sh), so they are stopped in between.
k2s_node_stop_services() {
  k2s_log INFO "Stopping kubelet, pods and CRI-O on $K2S_NODE_IP."
  k2s_node_ssh 'sudo bash -s' <<EOF 2>&1 | k2s_log_output \
    || { k2s_log ERROR "Could not stop kubelet, pods and CRI-O on $K2S_NODE_IP."; return 1; }
set -euo pipefail
$(declare -f k2s_crictl k2s_crio_stop_pods)
systemctl stop kubelet
k2s_crio_stop_pods
systemctl stop crio
EOF
}

k2s_node_remove_staging() {
  k2s_node_ssh "sudo rm -rf $K2S_NODE_REMOTE_DIR" || true
}

k2s_node_hostname() {
  k2s_node_ssh 'hostname' | tr -d '[:space:]' | tr '[:upper:]' '[:lower:]'
}

k2s_node_collect_diagnostics() {
  local node_name="$1"
  k2s_log INFO "Collecting diagnostics of $node_name ($K2S_NODE_IP) into $K2S_LOG_FILE."
  k2s_node_ssh 'sudo journalctl -u kubelet -u crio --no-pager -n 200' 2>&1 | k2s_log_output || true
  KUBECONFIG="$K2S_NODE_KUBECONFIG" kubectl describe node "$node_name" 2>&1 | k2s_log_output || true
}

k2s_node_remove_from_cluster() {
  local node_name="$1" found
  found=$(KUBECONFIG="$K2S_NODE_KUBECONFIG" kubectl get node "$node_name" --ignore-not-found -o name 2>>"$K2S_LOG_FILE") \
    || { k2s_log ERROR "Could not look up node $node_name in the cluster."; return 1; }
  if [[ -z $found ]]; then
    k2s_log INFO "Node $node_name is not part of the cluster."
    return 0
  fi
  k2s_log INFO "Draining node $node_name."
  KUBECONFIG="$K2S_NODE_KUBECONFIG" kubectl drain "$node_name" --ignore-daemonsets --delete-emptydir-data --force --grace-period=0 --timeout=60s 2>&1 | k2s_log_output \
    || k2s_log WARN "Draining node $node_name did not complete; deleting it anyway."
  KUBECONFIG="$K2S_NODE_KUBECONFIG" kubectl delete node "$node_name" --ignore-not-found 2>&1 | k2s_log_output \
    || { k2s_log ERROR "Could not delete node $node_name from the cluster."; return 1; }
}

# Best effort, like Remove-LinuxNode and Remove-KubernetesArtifacts on a Windows host; fails if a required step failed.
k2s_node_reset() {
  local switch_cidr pod_cidr
  switch_cidr=$(jq -er '.smallsetup.masterNetworkCIDR' "$K2S_INSTALL_DIR/cfg/config.json") || return 1
  pod_cidr=$(jq -er '.smallsetup.podNetworkCIDR' "$K2S_INSTALL_DIR/cfg/config.json") || return 1
  k2s_log INFO "Removing Kubernetes from $K2S_NODE_IP."
  k2s_node_ssh "sudo bash -s -- $(printf '%q %q' "$switch_cidr" "$pod_cidr")" <<'SCRIPT' 2>&1 | k2s_log_output
switch_cidr=$1
pod_cidr=$2
result=0
failed() { echo "[NodeReset] $1 failed." >&2; result=1; }
if systemctl cat k2s-routes.service >/dev/null 2>&1; then
  systemctl disable --now k2s-routes.service
fi
rm -f /etc/systemd/system/k2s-routes.service
kubeadm reset --force || failed 'kubeadm reset'
systemctl disable --now kubelet crio
for cidr in "$switch_cidr" "$pod_cidr"; do
  ip -4 route show root "$cidr" | grep -v 'proto kernel' | while read -r route; do ip route delete $route; done
done
for link in cni0 flannel.1; do
  if ip link show "$link" >/dev/null 2>&1; then
    ip link delete "$link"
  fi
done
DEBIAN_FRONTEND=noninteractive dpkg -P kubeadm kubectl kubelet cri-tools cri-o buildah || failed 'Purging the Kubernetes packages'
for file in /etc/containers/registries.conf.d/*.conf; do
  grep -q '^[[:space:]]*\[\[registry\.mirror\]\]' "$file" 2>/dev/null && rm -f "$file"
done
rm -rf /etc/kubernetes /etc/cni /etc/crio /var/lib/crio/* /etc/crictl.yaml /etc/systemd/system/crio.service.d \
  /root/.config/containers /etc/containers/registries.conf /etc/containers/containers.conf.d/20-k2s-proxy.conf \
  /etc/sysctl.d/k8s.conf /etc/modules-load.d/k8s.conf /etc/cron.d/sharedmount /usr/local/sbin/k2s-crio-precheck \
  /etc/apt/apt.conf.d/90k2s-install-proxy /etc/apt/apt.conf.d/95k2s-proxy /tmp/k2s-node \
  /etc/apt/apt.conf.d/90k2s-proxy /etc/apt/apt.conf.d/10sandbox-for-k2s \
  /etc/apt/sources.list.d/kubernetes.list /etc/apt/sources.list.d/cri-o.list \
  /usr/share/keyrings/kubernetes-apt-keyring.gpg /usr/share/keyrings/cri-o-apt-keyring.gpg || failed 'Removing the K2s files'
# GPU support (see node/gpu-worker.module.sh): only packages recorded as K2s-owned before installation are purged.
# Older state without a per-package ownership record is left untouched rather than risking removal of pre-existing
# packages. The kernel driver is never touched, and a CDI spec that was there before the node was added stays.
if [ -d /var/lib/k2s-gpu ]; then
  if [ -f /var/lib/k2s-gpu/cdi-spec ]; then
    rm -f /etc/cdi/nvidia.yaml || failed 'Removing the NVIDIA CDI specification'
  fi
  if [ -f /var/lib/k2s-gpu/toolkit-packages ]; then
    toolkit_packages=()
    while IFS= read -r package; do
      case "$package" in
        nvidia-container-toolkit|nvidia-container-runtime|nvidia-container-toolkit-base|libnvidia-container-tools|libnvidia-container1) ;;
        *) continue ;;
      esac
      if dpkg -s "$package" >/dev/null 2>&1; then
        toolkit_packages+=("$package")
      fi
    done < /var/lib/k2s-gpu/toolkit-packages
    if [ "${#toolkit_packages[@]}" -gt 0 ]; then
      DEBIAN_FRONTEND=noninteractive dpkg -P "${toolkit_packages[@]}" || failed 'Purging the NVIDIA container toolkit'
    fi
  fi
  if [ -f /var/lib/k2s-gpu/apt-repository ]; then
    rm -f /etc/apt/sources.list.d/nvidia-container-toolkit.list || failed 'Removing the NVIDIA apt repository'
  fi
  if [ -f /var/lib/k2s-gpu/apt-keyring ]; then
    rm -f /usr/share/keyrings/nvidia-container-toolkit-keyring.gpg || failed 'Removing the NVIDIA apt keyring'
  fi
fi
sysctl --system >/dev/null
DEBIAN_FRONTEND=noninteractive apt-get --fix-broken install -y || failed 'apt-get --fix-broken install'
systemctl daemon-reload
if [ "$result" -eq 0 ] && [ -d /var/lib/k2s-gpu ]; then
  rm -rf /var/lib/k2s-gpu || failed 'Removing the GPU state of K2s'
fi
exit "$result"
SCRIPT
}

k2s_node_forget_host() {
  ssh-keygen -R "$K2S_NODE_IP" -f "$HOME/.ssh/known_hosts" >/dev/null 2>&1 || true
}
