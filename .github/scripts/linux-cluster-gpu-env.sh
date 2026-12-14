# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0
#
# Sourced by the steps of ci-e2e-linux-cluster-node-gpu.yml.
#
# The runner itself is the worker: a self-hosted Debian 13 amd64 machine with a native NVIDIA driver. A GPU cannot be
# handed to a nested guest, so only the control plane runs as a guest (KVM) on the runner's bridge:
#   cp_vm      control plane: Debian 13 amd64 guest with KVM, runs K2s (linux-only install); 4 GB RAM
#   GPU_HOST_IP the runner on the bridge (10.10.0.1): the address that 'k2s node add' joins as worker
# The runner routes and NATs for the guest, like in the arm64 workflow.

CP_VM_DIR="${CP_VM_DIR:-$RUNNER_TEMP/vm-cp-${GITHUB_RUN_ID:-local}-${GITHUB_RUN_ATTEMPT:-1}}"
CP_IP=10.10.0.10
GPU_HOST_IP=10.10.0.1
GPU_SUBNET=10.10.0.0/24
GPU_BRIDGE=k2s-br0
GPU_CP_TAP=k2s-tap-cp
GPU_NETWORK_OWNERSHIP_FILE="$CP_VM_DIR/host-network-ownership"

cp_vm() {
  VM_DIR="$CP_VM_DIR" VM_NAME=k2s-linux-cp VM_CPUS=2 VM_MEMORY_MB=4096 \
    VM_NET_MODE=bridge VM_NET_IP="$CP_IP" VM_TAP="$GPU_CP_TAP" VM_BRIDGE="$GPU_BRIDGE" \
    VM_NETWORK_OWNERSHIP_FILE="$GPU_NETWORK_OWNERSHIP_FILE" \
    bash .github/scripts/linux-cluster-vm.sh "$@"
}

# Name the node gets in the cluster: the host name of the runner, as K2s derives it (lower case).
gpu_node_name() {
  hostname | tr '[:upper:]' '[:lower:]'
}

# Number of GPUs the NVIDIA driver reports on the runner.
gpu_host_count() {
  nvidia-smi -L 2>/dev/null | grep -c '^GPU ' || true
}

# The runner is a long-lived machine that becomes a cluster node during the run. Refuse to start when it is not
# in a state that the run can restore, instead of damaging a machine that is used for something else.
gpu_preflight() {
  local failures=0
  fail() { echo "::error::$*"; failures=$((failures + 1)); }

  uname -m | grep -qx x86_64 || fail "The runner is not amd64: $(uname -m)."
  # shellcheck disable=SC1091
  . /etc/os-release
  { [ "${ID:-}" = debian ] && [ "${VERSION_ID:-}" = 13 ]; } \
    || fail "The runner must run Debian 13 (K2s refuses other hosts); found ${PRETTY_NAME:-unknown}."

  if ! command -v nvidia-smi >/dev/null 2>&1; then
    fail 'nvidia-smi is missing: the runner needs the native NVIDIA driver.'
  elif [ "$(gpu_host_count)" -lt 1 ]; then
    fail 'nvidia-smi reports no GPU: the NVIDIA driver is not working on the runner.'
  fi

  if [ ! -e /dev/kvm ] || ! { test -r /dev/kvm && test -w /dev/kvm; }; then
    fail 'NO_KVM: /dev/kvm is missing or not usable by the runner user; the control-plane guest needs KVM.'
  fi
  sudo -n true 2>/dev/null || fail 'The runner user needs passwordless sudo.'
  systemctl is-active --quiet ssh || fail 'sshd is not running on the runner: the control plane joins the runner over SSH.'

  # What K2s adds to a worker must not be there yet, or the test cannot tell what K2s did.
  local tool
  for tool in kubelet kubeadm crio; do
    command -v "$tool" >/dev/null 2>&1 && fail "$tool is already installed on the runner; it is not a clean worker."
  done
  [ ! -e /etc/kubernetes/kubelet.conf ] || fail '/etc/kubernetes/kubelet.conf exists; the runner already is a cluster node.'
  [ ! -e /var/lib/k2s-gpu ] || fail '/var/lib/k2s-gpu exists: a previous K2s GPU setup was not removed.'
  ! ip link show "$GPU_BRIDGE" >/dev/null 2>&1 || fail "Network bridge $GPU_BRIDGE exists: a previous run did not clean up."
  ! ip link show "$GPU_CP_TAP" >/dev/null 2>&1 || fail "Tap device $GPU_CP_TAP exists: a previous run did not clean up."
  # The guest network must not compete with a network the runner is already connected to.
  local overlap
  overlap=$({ ip -4 route show root "$GPU_SUBNET"; ip -4 route show to match "$GPU_HOST_IP" | grep -v '^default' || true; } 2>/dev/null)
  [ -z "$overlap" ] || fail "The runner already has routes that overlap the guest network $GPU_SUBNET: $(echo "$overlap" | tr '\n' ';')"
  ! ip -o -4 addr show 2>/dev/null | grep -qE "[[:space:]]inet ${GPU_HOST_IP//./\\.}/" \
    || fail "The address $GPU_HOST_IP is already assigned on the runner."
  [ ! -s "$GPU_NETWORK_OWNERSHIP_FILE" ] || fail 'A host-network ownership record exists; a previous run did not clean up.'

  return "$failures"
}

# Records what the runner already had, so that the cleanup check can tell what K2s must remove again.
gpu_record_baseline() {
  mkdir -p "$CP_VM_DIR"
  : > "$GPU_NETWORK_OWNERSHIP_FILE"
  local toolkit=absent
  dpkg-query -W -f='${Status}' nvidia-container-toolkit 2>/dev/null | grep -q 'install ok installed' && toolkit=present
  local nvidia_repo=absent cdi_spec=absent
  [ -e /etc/apt/sources.list.d/nvidia-container-toolkit.list ] && nvidia_repo=present
  [ -e /etc/cdi/nvidia.yaml ] && cdi_spec=present
  {
    echo "GPU_TOOLKIT_BASELINE=$toolkit"
    echo "GPU_APT_REPO_BASELINE=$nvidia_repo"
    echo "GPU_CDI_BASELINE=$cdi_spec"
  } >> "$GITHUB_ENV"
  echo "GPU_COUNT=$(gpu_host_count)" >> "$GITHUB_ENV"
  echo "GPU_NODE_NAME=$(gpu_node_name)" >> "$GITHUB_ENV"
  echo "Baseline: nvidia-container-toolkit $toolkit; $(gpu_host_count) GPU(s); node name $(gpu_node_name)"
  nvidia-smi -L
  ip -br addr
  ip route
}

# After 'k2s node remove' the runner has to be as it was: nothing of the Kubernetes worker is left, the NVIDIA
# container toolkit, its apt repository and the CDI specification are only gone if K2s (and not the runner's owner)
# put them there, and the NVIDIA driver still works. Needs the baseline of gpu_record_baseline.
gpu_check_worker_cleaned() {
  local failures=0 tool file
  fail() { echo "::error::$*"; failures=$((failures + 1)); }

  for tool in kubelet kubeadm crio; do
    command -v "$tool" >/dev/null 2>&1 && fail "$tool is still installed on the runner"
  done
  for file in /etc/kubernetes/kubelet.conf /etc/apt/sources.list.d/kubernetes.list /etc/apt/sources.list.d/cri-o.list     /etc/crio/crio.conf.d/99-nvidia-gpu.conf /var/lib/k2s-gpu; do
    [ ! -e "$file" ] || fail "$file is still on the runner"
  done

  local toolkit=absent
  dpkg-query -W -f='${Status}' nvidia-container-toolkit 2>/dev/null | grep -q 'install ok installed' && toolkit=present
  [ "$toolkit" = "$GPU_TOOLKIT_BASELINE" ]     || fail "nvidia-container-toolkit is $toolkit after the node removal; it was $GPU_TOOLKIT_BASELINE before the run"
  if [ "$GPU_TOOLKIT_BASELINE" = absent ]; then
    [ "$GPU_APT_REPO_BASELINE" = present ] || [ ! -e /etc/apt/sources.list.d/nvidia-container-toolkit.list ]       || fail 'the NVIDIA container toolkit apt repository that K2s added is still configured'
    [ "$GPU_CDI_BASELINE" = present ] || [ ! -e /etc/cdi/nvidia.yaml ]       || fail '/etc/cdi/nvidia.yaml that K2s generated is still on the runner'
  fi

  nvidia-smi -L >/dev/null 2>&1 || fail 'nvidia-smi does not work after the node removal: the NVIDIA driver was damaged'
  [ "$(gpu_host_count)" = "$GPU_COUNT" ] || fail "nvidia-smi reports $(gpu_host_count) GPU(s) after the removal, $GPU_COUNT before"
  return "$failures"
}

# Removes only resources recorded as created or changed by this run. The workflow also gates this on successful
# preflight, so a rejected runner is never modified by cleanup.
gpu_host_network_cleanup() {
  if [ ! -f "$GPU_NETWORK_OWNERSHIP_FILE" ]; then
    echo 'No host-network ownership record; skipping network cleanup.'
    return 0
  fi

  cp_vm stop || true
  sleep 2
  while IFS= read -r resource; do
    case "$resource" in
      tap) sudo ip link delete "$GPU_CP_TAP" 2>/dev/null || true ;;
      forward-out-rule) sudo iptables -D FORWARD -o "$GPU_BRIDGE" -j ACCEPT 2>/dev/null || true ;;
      forward-in-rule) sudo iptables -D FORWARD -i "$GPU_BRIDGE" -j ACCEPT 2>/dev/null || true ;;
      nat-rule) sudo iptables -t nat -D POSTROUTING -s 10.10.0.0/24 ! -d 10.10.0.0/24 -j MASQUERADE 2>/dev/null || true ;;
      ip-forward:*)
        if [ "$(sysctl -n net.ipv4.ip_forward)" = 1 ]; then
          sudo sysctl -q -w "net.ipv4.ip_forward=${resource#ip-forward:}" || true
        fi
        ;;
      bridge) sudo ip link delete "$GPU_BRIDGE" 2>/dev/null || true ;;
    esac
  done < <(tac "$GPU_NETWORK_OWNERSHIP_FILE")
  rm -f "$GPU_NETWORK_OWNERSHIP_FILE"
}
