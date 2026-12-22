#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

# Changes the proxy settings of a native Linux K2s installation without a reinstall.
# Invoked by 'k2s system proxy set|reset|override add|override delete'.
#
# Usage: Update-Proxy.sh <set|reset|add-overrides|delete-overrides> --config-dir <dir>
#          [--linux-only=true|false] [--proxy-file <file>] [-- <override>...]
#
# The proxy URI is read from a 0600 --proxy-file because it may contain credentials.

set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export K2S_INSTALL_DIR="${K2S_INSTALL_DIR:-$(cd "$script_dir/../../../../../../.." && pwd)}"
export K2S_LOG_FILE="${K2S_LOG_FILE:-/var/log/k2s.log}"

source "$K2S_INSTALL_DIR/lib/modules/linux/common/logging.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/common/paths.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/common/validation.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/common/command.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/infra/ssh.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/infra/proxy.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/node/runtime.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/node/windows-worker.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/networking/dns.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/cluster/lifecycle.sh"

usage() {
  printf '%s\n' 'Usage: Update-Proxy.sh <set|reset|add-overrides|delete-overrides> --config-dir <dir> [--linux-only=true|false] [--proxy-file <file>] [-- <override>...]' >&2
}

action="${1:-}"
[[ $# -gt 0 ]] && shift
config_dir=''
linux_only=true
proxy_file=''
overrides=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    --config-dir) config_dir="${2:-}"; shift 2 ;;
    --linux-only=*) linux_only="${1#*=}"; shift ;;
    --proxy-file) proxy_file="${2:-}"; shift 2 ;;
    --) shift; overrides=("$@"); break ;;
    *) usage; exit 2 ;;
  esac
done

case "$action" in
  set) [[ -f $proxy_file ]] || { usage; exit 2; } ;;
  reset) ;;
  add-overrides|delete-overrides) [[ ${#overrides[@]} -gt 0 ]] || { usage; exit 2; } ;;
  *) usage; exit 2 ;;
esac
[[ -n $config_dir && ( $linux_only == true || $linux_only == false ) ]] || { usage; exit 2; }

export K2S_CONFIG_DIR="$config_dir" K2S_LINUX_ONLY="$linux_only"

k2s_proxy_validate_uri() {
  [[ $1 =~ ^https?://[^[:space:]]+$ && $1 != *[\"\'\\\`\$\;]* ]]
}

k2s_proxy_validate_no_proxy_entry() {
  local pattern='^[][A-Za-z0-9*._:/-]+$'
  [[ $1 =~ $pattern ]]
}

# Removes the entries given as arguments from the comma-separated K2S_NO_PROXY.
k2s_proxy_no_proxy_remove() {
  local entry kept=() current=()
  IFS=',' read -r -a current <<<"$K2S_NO_PROXY"
  for entry in "${current[@]}"; do
    [[ -n $entry ]] || continue
    if ! printf '%s\n' "$@" | grep -Fxq -- "$entry"; then
      kept+=("$entry")
    fi
  done
  K2S_NO_PROXY=$(IFS=','; printf '%s' "${kept[*]}")
}

k2s_proxy_update() {
  local entry worker_state defaults=() removable=()
  K2S_PROXY=$(k2s_proxy_config_http "$K2S_CONFIG_DIR")
  K2S_NO_PROXY=$(k2s_proxy_config_no_proxy "$K2S_CONFIG_DIR")

  for entry in "${overrides[@]}"; do
    k2s_proxy_validate_no_proxy_entry "$entry" || { k2s_log ERROR "Invalid proxy override '$entry': expected a host name, domain, IP address or CIDR."; return 2; }
  done

  case "$action" in
    set)
      K2S_PROXY=$(head -n 1 "$proxy_file" | tr -d '\r')
      k2s_proxy_validate_uri "$K2S_PROXY" || { k2s_log ERROR 'Invalid proxy URI: expected an absolute http or https URI without whitespace, quotes or shell metacharacters.'; return 2; }
      k2s_log INFO '[Proxy] Setting the upstream proxy'
      ;;
    reset)
      K2S_PROXY=''
      K2S_NO_PROXY=''
      k2s_log INFO '[Proxy] Resetting the proxy settings'
      ;;
    add-overrides)
      K2S_NO_PROXY=$(IFS=','; printf '%s' "$K2S_NO_PROXY${K2S_NO_PROXY:+,}${overrides[*]}")
      k2s_log INFO "[Proxy] Adding proxy overrides: ${overrides[*]}"
      ;;
    delete-overrides)
      # The K2s defaults are required for cluster-internal traffic and cannot be deleted.
      K2S_NO_PROXY=''
      k2s_merge_no_proxy || return 1
      IFS=',' read -r -a defaults <<<"$K2S_NO_PROXY"
      for entry in "${overrides[@]}"; do
        if printf '%s\n' "${defaults[@]}" | grep -Fxq -- "$entry"; then
          k2s_log WARN "[Proxy] '$entry' is required by K2s and stays in the no-proxy list."
        else
          removable+=("$entry")
        fi
      done
      K2S_NO_PROXY=$(k2s_proxy_config_no_proxy "$K2S_CONFIG_DIR")
      [[ ${#removable[@]} -eq 0 ]] || k2s_proxy_no_proxy_remove "${removable[@]}"
      k2s_log INFO "[Proxy] Deleting proxy overrides: ${overrides[*]}"
      ;;
  esac

  k2s_merge_no_proxy || return 1
  export K2S_PROXY
  k2s_proxy_apply || { k2s_log ERROR '[Proxy] Applying the proxy settings to the host services failed.'; return 1; }

  if [[ $K2S_LINUX_ONLY != true ]]; then
    if ! worker_state=$(k2s_windows_worker_domain_state); then
      k2s_log ERROR '[Proxy] Cannot determine the state of the Windows worker; its no-proxy list was not updated. Run the command again once libvirt is available.'
      return 1
    fi
    if [[ $worker_state == running ]]; then
      k2s_log INFO '[Proxy] Updating the no-proxy list of the Windows worker'
      k2s_windows_worker_update_no_proxy "$K2S_NO_PROXY" || { k2s_log ERROR '[Proxy] Updating the no-proxy list of the Windows worker failed; it is retried at the next k2s start.'; return 1; }
    else
      k2s_log INFO '[Proxy] The Windows worker is not running; its no-proxy list is updated at the next k2s start.'
    fi
  fi
  k2s_log INFO '[Proxy] Proxy settings updated'
}

# Sourcing the script (unit tests) only defines the functions.
if [[ ${BASH_SOURCE[0]} == "$0" ]]; then
  k2s_require_root
  k2s_initialize_logging --capture
  k2s_lock_and_run k2s_proxy_update
fi
