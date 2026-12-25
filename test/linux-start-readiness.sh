#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

# Unit tests for the native Linux start readiness waits (control-plane pods, Windows worker node).
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT
export K2S_LOG_FILE="$scratch/k2s.log"

source "$repo_root/lib/modules/linux/common/logging.sh"
source "$repo_root/lib/modules/linux/node/windows-worker.sh"
source "$repo_root/lib/modules/linux/cluster/lifecycle.sh"

kubectl_calls="$scratch/kubectl.calls"
missing_pods=0
not_ready_pod=''
node_ready=true
expire_on_lookup=false
wait_hangs=false

sleep() { :; }
k2s_windows_worker_node_name() { printf '%s' 'win-node'; }
k2s_kubectl() {
  printf '%s\n' "$*" >> "$kubectl_calls"
  case "$1 $2" in
    'get pod'|'get node')
      (( missing_pods == 0 )) || { missing_pods=$((missing_pods - 1)); return 1; }
      [[ "$expire_on_lookup" != true ]] || SECONDS=$((SECONDS + 100000))
      ;;
    'wait --timeout='*)
      [[ "$*" != *"pod/$not_ready_pod"* || -z "$not_ready_pod" ]] || { echo 'timed out waiting for the condition'; return 1; }
      ;;
    'wait --for=condition=Ready')
      [[ "$node_ready" == true ]] || return 1
      ;;
  esac
  return 0
}

# Records the bound and simulates coreutils timeout (exit 124) for a hanging wait.
k2s_kubectl_within() {
  printf 'within %s\n' "$1" >> "$kubectl_calls"
  if [[ "$wait_hangs" == true ]]; then
    printf 'within %s timed out\n' "$1" >> "$kubectl_calls"
    return 124
  fi
  shift
  k2s_kubectl "$@"
}

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
reset() { : > "$kubectl_calls"; missing_pods=0; not_ready_pod=''; node_ready=true; expire_on_lookup=false; wait_hangs=false; : > "$K2S_LOG_FILE"; }
called() { grep -qF -- "$1" "$kubectl_calls"; }

K2S_CONTROL_PLANE_HOSTNAME='Debian-Dev'

reset
missing_pods=2
k2s_wait_for_control_plane_pods 300 || fail 'control-plane wait failed although all pods become Ready'
for pod in etcd kube-apiserver kube-controller-manager kube-scheduler; do
  called "-n kube-system pod/$pod-debian-dev" || fail "pod $pod-debian-dev was not awaited"
done
called 'get pod -n kube-system etcd-debian-dev --request-timeout=10s' || fail 'pod lookup is not bounded by a request timeout'
called 'within 300' || called 'within 299' || fail 'pod wait is not bounded by the remaining time'

reset
wait_hangs=true
if k2s_wait_for_control_plane_pods 300; then fail 'control-plane wait succeeded although kubectl wait hung'; fi
called 'describe pod -n kube-system etcd-debian-dev' || fail 'no diagnostics after a hanging pod wait'

reset
expire_on_lookup=true
if k2s_wait_for_control_plane_pods 300; then fail 'control-plane wait succeeded after the deadline was used up'; fi
called 'wait --timeout=' && fail 'control-plane wait started kubectl wait without time left'

reset
not_ready_pod='kube-scheduler-debian-dev'
if k2s_wait_for_control_plane_pods 300; then fail 'control-plane wait succeeded with a pod that is not Ready'; fi
called 'describe pod -n kube-system kube-scheduler-debian-dev' || fail 'no diagnostics for the pod that is not Ready'
grep -q "Control-plane pod 'kube-scheduler-debian-dev' did not become Ready" "$K2S_LOG_FILE" || fail 'missing timeout error'

reset
missing_pods=1000000
if k2s_wait_for_control_plane_pods 0; then fail 'control-plane wait succeeded without the pod'; fi
grep -q "Control-plane pod 'etcd-debian-dev' was not found" "$K2S_LOG_FILE" || fail 'missing not-found error'

reset
k2s_windows_worker_wait_for_node 300 >/dev/null || fail 'worker node wait failed although the node is Ready'
called 'wait --for=condition=Ready node/win-node --timeout=300s' || called 'wait --for=condition=Ready node/win-node --timeout=299s' || fail 'start wait does not use the shared deadline'

reset
k2s_windows_worker_wait_for_node >/dev/null || fail 'install wait failed although the node is Ready'
called 'wait --for=condition=Ready node/win-node --timeout=600s' || fail 'install wait does not keep its 10 minute Ready timeout'

reset
k2s_windows_worker_wait_for_node 300 >/dev/null || fail 'worker node wait failed although the node is Ready'
called 'get node win-node --request-timeout=10s' || fail 'node lookup is not bounded by a request timeout'

reset
expire_on_lookup=true
if k2s_windows_worker_wait_for_node 300 >/dev/null; then fail 'worker node wait succeeded after the deadline was used up'; fi
called 'wait --for=condition=Ready' && fail 'worker node wait started kubectl wait without time left'

reset
wait_hangs=true
if k2s_windows_worker_wait_for_node 300 >/dev/null; then fail 'worker node wait succeeded although kubectl wait hung'; fi

reset
k2s_windows_worker_wait_for_node >/dev/null || fail 'install wait failed although the node is Ready'
called 'within 600' || fail 'install wait is not bounded by its 10 minute Ready timeout'

reset
node_ready=false
if k2s_windows_worker_wait_for_node 300 >/dev/null; then fail 'worker node wait succeeded for a NotReady node'; fi

mkdir -p "$scratch/install/lib/modules/linux/node"
cat > "$scratch/install/lib/modules/linux/node/worker-node.module.sh" <<'EOF'
k2s_node_sync_host_routes() { :; }
k2s_node_host_routes_watch_start() { :; }
k2s_node_publish_cluster_info() { echo publish >> "$start_calls"; }
k2s_node_migrate_legacy_config() { printf 'migrate %s\n' "$1" >> "$start_calls"; }
EOF
K2S_INSTALL_DIR="$scratch/install"
K2S_CONFIG_DIR="$scratch/config"
K2S_LINUX_ONLY=true
start_calls="$scratch/start.calls"
systemctl() { :; }
k2s_dns_start() { :; }
k2s_wait_for_api_server() { :; }
k2s_wait_for_control_plane_pods() { echo readiness >> "$start_calls"; return "$readiness_status"; }

readiness_status=0
k2s_start_cluster || fail 'cluster start failed when readiness succeeded'
[[ $(cat "$start_calls") == "$(printf 'publish\nmigrate %s/cluster.json\nreadiness' "$K2S_CONFIG_DIR")" ]] || fail 'cluster start did not publish and migrate before waiting for readiness'

: > "$start_calls"
readiness_status=1
if k2s_start_cluster; then fail 'cluster start succeeded when readiness failed'; fi
called_start=$(cat "$start_calls")
[[ "$called_start" == "$(printf 'publish\nmigrate %s/cluster.json\nreadiness' "$K2S_CONFIG_DIR")" ]] || fail 'cluster start skipped publication or migration when readiness failed'

echo 'Linux start readiness tests passed.'
