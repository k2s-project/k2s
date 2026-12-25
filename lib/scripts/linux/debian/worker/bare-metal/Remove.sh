#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0
#
# Removes a worker node added with Add.sh from the K2s cluster that runs on this Linux host.
# Counterpart of lib/scripts/windows/worker/linux/bare-metal/Remove.ps1. Invoked by 'k2s node remove'.
#
# Usage: sudo Remove.sh --name <node> [--install-dir <dir>] [--config-dir <dir>]

set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export K2S_INSTALL_DIR="${K2S_INSTALL_DIR:-$(cd "$script_dir/../../../../../../" && pwd)}"
export K2S_LOG_FILE="${K2S_LOG_FILE:-/var/log/k2s.log}"

source "$K2S_INSTALL_DIR/lib/modules/linux/common/logging.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/infra/ssh.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/node/worker-node.module.sh"

node_name=''
ip_address=''
user_name=''
config_dir='/var/lib/k2s'

usage() {
  echo "Usage: sudo $0 --name <node> [--ip-address <ip>] [--user <name>] [--install-dir <dir>] [--config-dir <dir>]" >&2
  exit 2
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --name) node_name="${2:-}"; shift 2 ;;
    --ip-address) ip_address="${2:-}"; shift 2 ;;
    --user) user_name="${2:-}"; shift 2 ;;
    --install-dir) K2S_INSTALL_DIR="${2:-}"; shift 2 ;;
    --config-dir) config_dir="${2:-}"; shift 2 ;;
    -h|--help) usage ;;
    *) echo "Unknown argument: $1" >&2; usage ;;
  esac
done

[[ -n $node_name && -n $config_dir ]] || usage
[[ ${EUID} -eq 0 ]] || { k2s_log ERROR 'Removing a node must be run as root (sudo).'; exit 1; }
for tool in ssh ssh-keygen jq kubectl; do
  command -v "$tool" >/dev/null 2>&1 || { k2s_log ERROR "Required command is not available: $tool"; exit 1; }
done

node_name="${node_name,,}"
cluster_config="$config_dir/cluster.json"
ownership="$(k2s_node_ownership "$cluster_config" "$node_name")"
if [[ $ownership == 'Unmanaged' ]]; then
  k2s_log ERROR "Refusing to remove node $node_name: it is not a K2s-managed additional worker node."
  exit 1
fi

entry="$(k2s_node_config_get "$cluster_config" "$node_name" || true)"
read -r cfg_ip cfg_user <<< "$entry"
ip_address="${ip_address:-${cfg_ip:-}}"
user_name="${user_name:-${cfg_user:-}}"

if [[ $ownership == 'NotFound' && ( -z $ip_address || -z $user_name ) ]]; then
  k2s_log ERROR "Node $node_name was not found in the cluster API or $cluster_config."
  exit "$K2S_NODE_EXIT_NOT_FOUND"
fi

reachable=false
if [[ -n $ip_address && -n $user_name ]]; then
  k2s_ssh_require_key || exit 1
  k2s_node_configure "$user_name" "$ip_address" "$(k2s_ssh_private_key)"
  k2s_log INFO "[NodeRemove] Removing worker node $node_name ($K2S_NODE_USER@$K2S_NODE_IP)."
  if k2s_node_ssh true 2>/dev/null; then
    reachable=true
    actual_name="$(k2s_node_hostname)"
    if [[ $actual_name != "$node_name" ]]; then
      k2s_log ERROR "The node with IP address $K2S_NODE_IP is $actual_name, not $node_name."
      exit 1
    fi
  else
    k2s_log WARN "Cannot reach $K2S_NODE_USER@$K2S_NODE_IP. Removing $node_name from the cluster and the configuration only."
  fi
else
  k2s_log INFO "[NodeRemove] Removing worker node $node_name without SSH credentials (cluster-side cleanup only)."
fi

node_uid="$(KUBECONFIG="$K2S_NODE_KUBECONFIG" kubectl get node "$node_name" -o jsonpath='{.metadata.uid}' 2>/dev/null || true)"
pod_cidr=$(KUBECONFIG="$K2S_NODE_KUBECONFIG" kubectl get node "$node_name" --ignore-not-found -o jsonpath='{.spec.podCIDR}' 2>/dev/null || true)
k2s_node_remove_from_cluster "$node_name"
k2s_node_remove_host_route "$pod_cidr"
cleanup_complete=$reachable
if [[ $reachable == true ]]; then
  k2s_node_reset || { cleanup_complete=false; k2s_log WARN "Removing Kubernetes from $K2S_NODE_IP did not complete; see $K2S_LOG_FILE."; }
fi
k2s_node_config_remove "$cluster_config" "$node_name" "$node_uid"
if [[ -n ${K2S_NODE_IP:-} ]]; then
  k2s_node_forget_host
fi

if [[ $cleanup_complete == true ]]; then
  k2s_log INFO "[NodeRemove] Worker node $node_name ($K2S_NODE_IP) removed from the cluster."
else
  k2s_log WARN "[NodeRemove] Worker node $node_name ($K2S_NODE_IP) removed from the cluster; the cleanup on the node is incomplete."
fi
