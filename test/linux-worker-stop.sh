#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

# Unit tests for the graceful stop of the managed Windows worker on a Linux host.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT
export K2S_LOG_FILE="$scratch/k2s.log"

source "$repo_root/lib/modules/linux/common/logging.sh"
source "$repo_root/lib/modules/linux/node/windows-worker.sh"

calls="$scratch/calls"
vm_state='running'
shutdown_works=true
script_exit=0
result_content='OK'

k2s_ssh_private_key() { printf '%s' /key; }
k2s_windows_worker_known_hosts() { printf '%s' /known_hosts; }
k2s_windows_worker_ip() { printf '%s' 172.19.1.101; }
sleep() { SECONDS=$((SECONDS + ${1%s})); }
timeout() {
  printf 'timeout %s\n' "$2" >> "$calls"
  shift 2
  "$@"
}
scp() { printf 'scp %s\n' "${*: -1}" >> "$calls"; }
virsh() {
  printf 'virsh %s\n' "$*" >> "$calls"
  case "$1" in
    domstate) printf '%s\n' "$vm_state" ;;
    shutdown) [[ "$shutdown_works" != true ]] || vm_state='shut off' ;;
    destroy) vm_state='shut off' ;;
  esac
}
ssh() {
  local remote="${*: -1}"
  printf 'ssh %s\n' "$*" >> "$calls"
  case "$remote" in
    *StopWorker.ps1) printf "Stopping service 'kubelet'\r\n"; return "$script_exit" ;;
    *Get-Content*) printf '%s\r\n' "$result_content" ;;
  esac
}

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
reset() { : > "$calls"; : > "$K2S_LOG_FILE"; vm_state='running'; shutdown_works=true; script_exit=0; result_content='OK'; }
called() { grep -qF -- "$1" "$calls"; }
logged() { grep -qF -- "$1" "$K2S_LOG_FILE"; }
line_of() { grep -nF -- "$1" "$calls" | head -1 | cut -d: -f1; }

reset
k2s_windows_worker_stop_gracefully > "$scratch/out" 2>/dev/null || fail 'graceful stop failed'
grep -qxF "[windows-worker] Stopping service 'kubelet'" "$scratch/out" || fail 'worker output is not marked as worker output'
called 'ssh -o LogLevel=ERROR' || fail 'the SSH keepalive notice is not hidden for the stop script'
called 'scp remote@172.19.1.101:C:/ProgramData/K2s/StopWorker.ps1' || fail 'stop script was not copied'
script_timeout=$(grep -B1 -F -- '-File C:\ProgramData\K2s\StopWorker.ps1' "$calls" | sed -n 's/^timeout //p' | head -1)
(( script_timeout > 0 && script_timeout <= 300 - 35 )) || fail "stop script timeout ${script_timeout}s leaves no time for a result check"
logged 'Kubernetes services stopped on the Windows worker.' || fail 'missing stop confirmation'
(( $(line_of 'StopWorker.ps1') < $(line_of 'shutdown.exe') )) || fail 'VM was shut down before the K2s services were stopped'
called 'virsh destroy' && fail 'VM was destroyed although it shut down'

reset
script_exit=255
k2s_windows_worker_stop_gracefully 2>/dev/null || fail 'graceful stop failed after a dropped SSH session'
logged 'Kubernetes services stopped on the Windows worker.' || fail 'result was not read after a dropped SSH session'
logged 'WARN' && fail 'dropped SSH session was reported as a failure'
logged 'The SSH session to the Windows worker ended while it reconfigured its network (expected)' || fail 'dropped SSH session was not explained'

reset
result_content='FAILED: hns'
k2s_windows_worker_stop_gracefully 2>/dev/null || fail 'graceful stop failed when the worker reported a failure'
logged 'reported: FAILED: hns' || fail 'worker failure was not logged'
logged 'shutting the VM down anyway' || fail 'missing warning for a failed service stop'
[[ "$vm_state" == 'shut off' ]] || fail 'VM was not shut down after a failed service stop'

reset
script_exit=124
result_content=''
k2s_windows_worker_stop_gracefully 2>/dev/null || fail 'graceful stop failed when the stop script hung'
logged 'Timed out waiting for the Windows worker to report the result of its stop.' || fail 'missing timeout error'
logged 'shutting the VM down anyway' || fail 'missing warning after a hanging stop script'
[[ "$vm_state" == 'shut off' ]] || fail 'VM was not shut down after a hanging stop script'

reset
script_exit=124
k2s_windows_worker_stop_gracefully 2>/dev/null || fail 'graceful stop failed when the stop script timed out after finishing'
logged 'Kubernetes services stopped on the Windows worker.' || fail 'result was not read after the stop script timed out'
logged 'WARN' && fail 'a timed-out stop script that reported OK was treated as a failure'

reset
script_exit=1
k2s_windows_worker_stop_gracefully 2>/dev/null || fail 'graceful stop failed when the stop script failed'
logged 'Windows worker stop script exited with status 1.' || fail 'stop script failure was not logged'
called 'Get-Content' && fail 'result was polled after a definitive script failure'
[[ "$vm_state" == 'shut off' ]] || fail 'VM was not shut down after a failed stop script'

reset
vm_state='shut off'
k2s_windows_worker_stop_gracefully 2>/dev/null || fail 'graceful stop failed for a stopped VM'
called 'ssh' && fail 'a stopped VM was contacted over SSH'

reset
shutdown_works=false
k2s_windows_worker_stop_gracefully 2>/dev/null || fail 'graceful stop failed when the VM ignored the shutdown'
called 'virsh destroy' || fail 'VM was not destroyed after the shutdown timeout'
logged 'forcing termination' || fail 'missing warning for the forced termination'

reset
k2s_windows_worker_stop 2>/dev/null || fail 'plain stop failed'
called 'StopWorker.ps1' && fail 'plain stop (uninstall) ran the graceful stop script'

echo 'Windows worker stop tests passed.'
