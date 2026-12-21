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

sleep() { :; }
k2s_windows_worker_node_name() { printf '%s' 'win-node'; }
k2s_kubectl() {
  printf '%s\n' "$*" >> "$kubectl_calls"
  case "$1 $2" in
    'get pod')
      (( missing_pods == 0 )) || { missing_pods=$((missing_pods - 1)); return 1; }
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

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
reset() { : > "$kubectl_calls"; missing_pods=0; not_ready_pod=''; node_ready=true; : > "$K2S_LOG_FILE"; }
called() { grep -qF -- "$1" "$kubectl_calls"; }

K2S_CONTROL_PLANE_HOSTNAME='Debian-Dev'

reset
missing_pods=2
k2s_wait_for_control_plane_pods 300 || fail 'control-plane wait failed although all pods become Ready'
for pod in etcd kube-apiserver kube-controller-manager kube-scheduler; do
  called "-n kube-system pod/$pod-debian-dev" || fail "pod $pod-debian-dev was not awaited"
done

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
node_ready=false
if k2s_windows_worker_wait_for_node 300 >/dev/null; then fail 'worker node wait succeeded for a NotReady node'; fi

echo 'Linux start readiness tests passed.'
