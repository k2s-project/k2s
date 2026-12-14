#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

repo_root="$(git rev-parse --show-toplevel)"
cd "$repo_root"

scratch=".gpu-network-test.$$"
if [[ -e "$scratch" ]]; then
  echo "Refusing to overwrite $scratch" >&2
  exit 1
fi
mkdir -p "$scratch"
trap 'rm -rf "$scratch"' EXIT

RUNNER_TEMP="$PWD/$scratch/runner"
GITHUB_RUN_ID=ownership-test
GITHUB_RUN_ATTEMPT=1
source .github/scripts/linux-cluster-gpu-env.sh

cleanup_calls=()
cp_vm() { cleanup_calls+=("cp_vm $*"); }
sleep() { :; }
sudo() { cleanup_calls+=("$*"); }
sysctl() { echo 1; }

gpu_host_network_cleanup
[[ ${#cleanup_calls[@]} -eq 0 ]] || {
  echo 'Cleanup touched the host without an ownership record.' >&2
  exit 1
}

mkdir -p "$CP_VM_DIR"
printf '%s\n' bridge ip-forward:0 nat-rule tap > "$GPU_NETWORK_OWNERSHIP_FILE"
gpu_host_network_cleanup
expected_cleanup=(
  "cp_vm stop"
  "ip link delete $GPU_CP_TAP"
  'iptables -t nat -D POSTROUTING -s 10.10.0.0/24 ! -d 10.10.0.0/24 -j MASQUERADE'
  'sysctl -q -w net.ipv4.ip_forward=0'
  "ip link delete $GPU_BRIDGE"
)
[[ "${cleanup_calls[*]}" == "${expected_cleanup[*]}" ]] || {
  printf 'Unexpected owned-resource cleanup:\n%s\n' "${cleanup_calls[*]}" >&2
  exit 1
}
[[ ! -e "$GPU_NETWORK_OWNERSHIP_FILE" ]]

grep -Fq "if: \${{ always() && steps.preflight.outcome == 'success' }}" \
  .github/workflows/ci-e2e-linux-cluster-node-gpu.yml || {
  echo 'Cleanup is not gated on successful preflight.' >&2
  exit 1
}
[[ "$(grep -Fc "if: \${{ always() && steps.preflight.outcome == 'success' }}" \
  .github/workflows/ci-e2e-linux-cluster-node-gpu.yml)" -ge 2 ]] || {
  echo 'Both cleanup steps must be gated on successful preflight.' >&2
  exit 1
}

(
  source <(sed '/^case "${1:-}"/,$d' .github/scripts/linux-cluster-vm.sh)
  VM_BRIDGE=test-bridge
  VM_TAP=test-tap
  VM_BRIDGE_ADDR=''
  VM_BRIDGE_SUBNET=10.10.0.0/24
  VM_BRIDGE_GATEWAY=yes
  VM_NETWORK_OWNERSHIP_FILE="$PWD/$scratch/vm-owned"
  TEST_SUDO_LOG="$PWD/$scratch/sudo.log"
  : > "$VM_NETWORK_OWNERSHIP_FILE"
  : > "$TEST_SUDO_LOG"

  ip() {
    if [[ "$1 $2" == 'link show' ]]; then
      [[ "${TEST_EXISTING_BRIDGE:-}" == 1 && "$3" == "$VM_BRIDGE" ]] && return 0
      [[ "${TEST_EXISTING_TAP:-}" == 1 && "$3" == "$VM_TAP" ]] && return 0
      return 1
    fi
    return 1
  }
  sysctl() { [[ "$1" != -n ]] || echo 0; }
  sudo() {
    printf '%s\n' "$*" >> "$TEST_SUDO_LOG"
    [[ "$1" != iptables || " $* " != *' -C '* ]]
  }
  id() { echo test-user; }

  network_up
  expected_ownership=$'bridge\nip-forward:0\nnat-rule\nforward-in-rule\nforward-out-rule\ntap'
  [[ "$(cat "$VM_NETWORK_OWNERSHIP_FILE")" == "$expected_ownership" ]] || {
    echo 'Network setup did not record exactly the resources it created.' >&2
    exit 1
  }

  : > "$VM_NETWORK_OWNERSHIP_FILE"
  : > "$TEST_SUDO_LOG"
  if ( TEST_EXISTING_BRIDGE=1; network_up ) >/dev/null 2>&1; then
    echo 'Network setup accepted a pre-existing bridge.' >&2
    exit 1
  fi
  [[ ! -s "$TEST_SUDO_LOG" && ! -s "$VM_NETWORK_OWNERSHIP_FILE" ]] || {
    echo 'A pre-existing bridge was modified before the ownership check.' >&2
    exit 1
  }

  : > "$VM_NETWORK_OWNERSHIP_FILE"
  : > "$TEST_SUDO_LOG"
  if ( TEST_EXISTING_TAP=1; network_up ) >/dev/null 2>&1; then
    echo 'Network setup accepted a pre-existing tap device.' >&2
    exit 1
  fi
  ! grep -Fxq tap "$VM_NETWORK_OWNERSHIP_FILE" || {
    echo 'A pre-existing tap device was recorded as owned.' >&2
    exit 1
  }
)

echo 'GPU host-network ownership regression tests passed.'
