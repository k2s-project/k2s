#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

if [[ -n ${K2S_WINDOWS_WORKER_SH_LOADED:-} ]]; then
  return 0
fi
readonly K2S_WINDOWS_WORKER_SH_LOADED=1

readonly K2S_WINDOWS_WORKER_NAME='k2s-win-worker'
readonly K2S_WINDOWS_WORKER_NETWORK='k2s-switch'
readonly K2S_WINDOWS_WORKER_BRIDGE='kubeswitch'
readonly K2S_WINDOWS_WORKER_MAC='52:54:00:25:57:01'
k2s_windows_worker_state_file() { printf '%s/windows-worker.json' "$K2S_CONFIG_DIR"; }
k2s_windows_worker_vm_dir() { printf '%s' '/var/lib/libvirt/images/k2s'; }
k2s_windows_worker_gateway() { k2s_cfg '.smallsetup.kubeSwitch'; }
# Pod subnet of the Windows worker; corresponds to the -PodSubnetworkNumber '1'
# passed to Add-WindowsWorkerNodeOnWindowsHost in k2s_windows_worker_join_cluster.
k2s_windows_worker_pod_subnet() { k2s_cfg '.smallsetup.podNetworkWorkerCIDR'; }
k2s_windows_worker_network_cidr() { k2s_cfg '.smallsetup.masterNetworkCIDR'; }
k2s_windows_worker_ip() {
  local gateway
  gateway=$(k2s_windows_worker_gateway) || return 1
  printf '%s.101\n' "${gateway%.*}"
}

k2s_windows_worker_install_host_dependencies() {
  local package
  local packages='qemu-system-x86 qemu-utils util-linux libvirt-daemon-system libvirt-daemon-driver-qemu libvirt-daemon-config-network libvirt-clients dnsmasq-base ovmf openssh-client sshpass'
  k2s_log INFO 'Installing KVM Windows worker host dependencies.'
  k2s_wait_for_dpkg_lock || return 1
  k2s_run env DEBIAN_FRONTEND=noninteractive apt-get update || return 1
  k2s_run env DEBIAN_FRONTEND=noninteractive apt-get install -y $packages || return 1
  k2s_run systemd-sysusers || return 1
  for package in $packages; do
    if ! dpkg-query -W -f='${Status}' "$package" 2>/dev/null | grep -Fq 'install ok installed'; then
      k2s_log ERROR "KVM Windows worker dependency was not installed: $package"
      return 1
    fi
  done
  k2s_windows_worker_start_libvirt
}

k2s_windows_worker_start_libvirt() {
  if systemctl cat libvirtd.service >/dev/null 2>&1; then
    k2s_run systemctl enable --now libvirtd || return 1
  elif systemctl cat virtqemud.socket >/dev/null 2>&1; then
    k2s_run systemctl enable --now virtqemud.socket || return 1
    if systemctl cat virtnetworkd.socket >/dev/null 2>&1; then
      k2s_run systemctl enable --now virtnetworkd.socket || return 1
    elif systemctl cat virtnetworkd.service >/dev/null 2>&1; then
      k2s_run systemctl enable --now virtnetworkd || return 1
    else
      k2s_log ERROR 'Modular libvirt is installed but virtnetworkd is unavailable.'
      return 1
    fi
  elif systemctl cat virtqemud.service >/dev/null 2>&1; then
    k2s_run systemctl enable --now virtqemud || return 1
    if systemctl cat virtnetworkd.service >/dev/null 2>&1; then
      k2s_run systemctl enable --now virtnetworkd || return 1
    elif systemctl cat virtnetworkd.socket >/dev/null 2>&1; then
      k2s_run systemctl enable --now virtnetworkd.socket || return 1
    else
      k2s_log ERROR 'Modular libvirt is installed but virtnetworkd is unavailable.'
      return 1
    fi
  else
    k2s_log ERROR 'Neither libvirtd.service, virtqemud.socket, nor virtqemud.service is available after libvirt installation.'
    return 1
  fi
  if ! virsh -c qemu:///system uri >/dev/null 2>&1; then
    k2s_log ERROR 'libvirt is installed but qemu:///system is unavailable. Check libvirtd or virtqemud logs.'
    return 1
  fi
}

k2s_windows_worker_memory_mb() {
  [[ "$K2S_WORKER_MEMORY" =~ ^([2-9]|[1-9][0-9]+)(GB|G)$ ]] || { k2s_log_prereq_failure "Invalid --worker-memory value: $K2S_WORKER_MEMORY"; return 2; }
  printf '%s\n' "$(( ${BASH_REMATCH[1]} * 1024 ))"
}

k2s_windows_worker_disk_gb() {
  [[ "$K2S_WORKER_DISK_SIZE" =~ ^([2-9][0-9]|[1-9][0-9]{2,})(GB|G)$ ]] || { k2s_log_prereq_failure "Invalid --worker-disk value: $K2S_WORKER_DISK_SIZE"; return 2; }
  printf '%s\n' "${BASH_REMATCH[1]}"
}

k2s_windows_worker_disk_path() { printf '%s/%s.qcow2' "$(k2s_windows_worker_vm_dir)" "$K2S_WINDOWS_WORKER_NAME"; }
k2s_windows_worker_cache_path() { printf '%s/WindowsWorker-Base.qcow2' "$(k2s_windows_worker_vm_dir)"; }

# A prepared base image is only needed while neither the worker disk nor the cached base image exists.
k2s_windows_worker_image_needed() {
  [[ ! -f "$(k2s_windows_worker_disk_path)" && ! -f "$(k2s_windows_worker_cache_path)" ]]
}

# The preflight is split in two phases so that the install can fail before it changes the host.
# Phase 1 needs no tooling and runs before any package is installed.
k2s_windows_worker_preflight_host() {
  local memory_mb available_mb total_mb disk_gb available_gb disk_check_dir
  [[ -r /dev/kvm && -c /dev/kvm ]] || { k2s_log_prereq_failure 'KVM is unavailable. Enable nested virtualization and expose /dev/kvm to the Debian host.'; return 3; }
  [[ "$K2S_WORKER_CPU_COUNT" =~ ^[1-9][0-9]*$ ]] || { k2s_log_prereq_failure "Invalid --worker-cpus value: $K2S_WORKER_CPU_COUNT"; return 2; }
  k2s_windows_worker_nic_model >/dev/null || return $?
  k2s_windows_worker_disk_bus >/dev/null || return $?
  memory_mb=$(k2s_windows_worker_memory_mb) || return $?
  disk_gb=$(k2s_windows_worker_disk_gb) || return $?
  available_mb=$(awk '/MemAvailable:/ {print int($2 / 1024)}' /proc/meminfo)
  total_mb=$(awk '/MemTotal:/ {print int($2 / 1024)}' /proc/meminfo)
  (( memory_mb * 4 <= total_mb * 3 )) || { k2s_log_prereq_failure "Windows worker memory (${memory_mb} MB) must not exceed 75% of host memory (${total_mb} MB). Lower --worker-memory."; return 3; }
  (( available_mb >= memory_mb + 2048 )) || { k2s_log_prereq_failure "Windows worker needs ${memory_mb} MB plus 2048 MB headroom for the host, but only ${available_mb} MB of host memory is available (total: ${total_mb} MB). Free up memory or lower --worker-memory."; return 3; }
  disk_check_dir=$(k2s_windows_worker_vm_dir)
  while [[ ! -d "$disk_check_dir" ]]; do disk_check_dir=$(dirname "$disk_check_dir"); done
  available_gb=$(df -BG --output=avail "$disk_check_dir" | tail -1 | tr -dc '0-9')
  (( available_gb - disk_gb >= 20 )) || { k2s_log_prereq_failure "Windows worker needs ${disk_gb} GB plus 20 GB headroom for the host, but only ${available_gb} GB of disk space is available in '${disk_check_dir}'. Free up disk space or lower --worker-disk."; return 3; }
  if k2s_windows_worker_image_needed; then
    [[ -f "$K2S_WORKER_IMAGE_PATH" ]] || { k2s_log_prereq_failure 'A cached Windows worker base image or --worker-image is required.'; return 2; }
  fi
}

# Phase 2 needs the tooling installed by k2s_windows_worker_install_host_dependencies, but still runs
# before the cluster is created.
k2s_windows_worker_preflight_tools() {
  local command source_format
  for command in virsh qemu-img sfdisk ssh scp ssh-keyscan ssh-keygen sshpass tar; do
    command -v "$command" >/dev/null 2>&1 || { k2s_log_prereq_failure "Required command is not available: $command"; return 4; }
  done
  getent passwd libvirt-qemu >/dev/null || { k2s_log_prereq_failure 'The libvirt-qemu service account is missing. Reinstall libvirt-daemon-system.'; return 3; }
  getent passwd dnsmasq >/dev/null || { k2s_log_prereq_failure 'The dnsmasq service account is missing. Install dnsmasq-base.'; return 3; }
  k2s_windows_worker_start_libvirt || { k2s_log_prereq_failure 'libvirt is not available.'; return 3; }
  if k2s_windows_worker_image_needed; then
    source_format=$(qemu-img info --output=json "$K2S_WORKER_IMAGE_PATH" | jq -r '.format') || return 1
    [[ "$source_format" == 'qcow2' ]] || { k2s_log_prereq_failure "Windows worker image must use QCOW2 format, found: $source_format"; return 2; }
  fi
}

# libvirt's NAT network lets only traffic of its own subnet cross the KubeSwitch bridge: its FORWARD rules
# (LIBVIRT_FWI/FWO) accept packets from/to 172.19.1.0/24 and REJECT everything else. Pod traffic is routed
# over the bridge with the pod addresses (host-gw): Linux pods to Windows pods, Windows pods to Linux pods
# and to the internet. Without these rules all of it is rejected with 'icmp-port-unreachable' (curl exit 7
# or a timeout), while the host itself still reaches the Windows pods because that is not forwarded. The
# rules go to the top of FORWARD, before libvirt's jumps, and are re-applied after every network start,
# as libvirt rebuilds its own chains then. NAT of the worker itself and of pods stays as it is.
readonly K2S_WINDOWS_WORKER_FORWARD_COMMENT='k2s-pod-forward'

k2s_windows_worker_forward_specs() {
  local pod_cidr
  pod_cidr=$(k2s_cfg '.smallsetup.podNetworkCIDR') || return 1
  printf '%s\n' "-i $K2S_WINDOWS_WORKER_BRIDGE -s $pod_cidr" "-o $K2S_WINDOWS_WORKER_BRIDGE -d $pod_cidr" "-o $K2S_WINDOWS_WORKER_BRIDGE -s $pod_cidr"
}

# libvirt's native nftables backend keeps its REJECT rules in the 'forward' chain of the 'inet libvirt_network'
# table, which iptables ACCEPT rules cannot override. In that case the allowances go to that chain.
readonly K2S_WINDOWS_WORKER_NFT_TABLE='libvirt_network'

k2s_windows_worker_nft_backend() {
  command -v nft >/dev/null 2>&1 && nft list chain inet "$K2S_WINDOWS_WORKER_NFT_TABLE" forward >/dev/null 2>&1
}

# Turns an iptables spec ('-i <bridge> -s <cidr>') into the equivalent nft match.
k2s_windows_worker_nft_match() {
  local direction interface selector address
  read -r direction interface selector address <<< "$1"
  local iface_match='iifname' addr_match='ip saddr'
  [[ $direction == -o ]] && iface_match='oifname'
  [[ $selector == -d ]] && addr_match='ip daddr'
  printf '%s "%s" %s %s' "$iface_match" "$interface" "$addr_match" "$address"
}

k2s_windows_worker_forward_rules_remove() {
  local spec specs handle
  specs=$(k2s_windows_worker_forward_specs) || return 0
  if k2s_windows_worker_nft_backend; then
    while read -r handle; do
      nft delete rule inet "$K2S_WINDOWS_WORKER_NFT_TABLE" forward handle "$handle" 2>/dev/null || true
    done < <(nft -a list chain inet "$K2S_WINDOWS_WORKER_NFT_TABLE" forward 2>/dev/null | sed -n "s/.*comment \"$K2S_WINDOWS_WORKER_FORWARD_COMMENT\".* # handle \([0-9]\+\)\$/\1/p")
  fi
  while IFS= read -r spec; do
    # shellcheck disable=SC2086
    while iptables -D FORWARD $spec -m comment --comment "$K2S_WINDOWS_WORKER_FORWARD_COMMENT" -j ACCEPT 2>/dev/null; do :; done
  done <<< "$specs"
}

k2s_windows_worker_allow_pod_forwarding() {
  local spec specs
  specs=$(k2s_windows_worker_forward_specs) || return 1
  k2s_windows_worker_forward_rules_remove
  while IFS= read -r spec; do
    if k2s_windows_worker_nft_backend; then
      # shellcheck disable=SC2046
      nft insert rule inet "$K2S_WINDOWS_WORKER_NFT_TABLE" forward $(k2s_windows_worker_nft_match "$spec") counter accept comment "\"$K2S_WINDOWS_WORKER_FORWARD_COMMENT\"" || { k2s_log ERROR "Could not allow pod traffic over the KubeSwitch bridge: nft $spec"; return 1; }
    else
      # shellcheck disable=SC2086
      iptables -I FORWARD 1 $spec -m comment --comment "$K2S_WINDOWS_WORKER_FORWARD_COMMENT" -j ACCEPT || { k2s_log ERROR "Could not allow pod traffic over the KubeSwitch bridge: iptables $spec"; return 1; }
    fi
  done <<< "$specs"
  k2s_log INFO "Allowed pod traffic over the KubeSwitch bridge '$K2S_WINDOWS_WORKER_BRIDGE'."
}

k2s_windows_worker_network_create() {
  local gateway network_cidr worker_ip prefix network_xml result existing_xml pod_subnet
  gateway=$(k2s_windows_worker_gateway) || return 1
  network_cidr=$(k2s_windows_worker_network_cidr) || return 1
  worker_ip=$(k2s_windows_worker_ip) || return 1
  pod_subnet=$(k2s_windows_worker_pod_subnet) || return 1
  prefix=${network_cidr#*/}
  [[ "$prefix" == '24' ]] || { k2s_log ERROR "Managed KubeSwitch requires a /24 masterNetworkCIDR, found: $network_cidr"; return 2; }
  if virsh net-info "$K2S_WINDOWS_WORKER_NETWORK" >/dev/null 2>&1; then
    existing_xml=$(virsh net-dumpxml "$K2S_WINDOWS_WORKER_NETWORK") || return 1
    # A network defined before DNS was disabled still runs a dnsmasq holding
    # port 53 on the gateway, which the K2s DNS proxy needs. Redefine it.
    if ! printf '%s' "$existing_xml" | grep -Fq "bridge name='$K2S_WINDOWS_WORKER_BRIDGE'" || ! printf '%s' "$existing_xml" | grep -Fq "address='$gateway'" || ! printf '%s' "$existing_xml" | grep -Fq "<dns enable='no'/>"; then
      k2s_log INFO 'Replacing a prior K2s-managed libvirt network definition with the configured KubeSwitch network.'
      virsh net-destroy "$K2S_WINDOWS_WORKER_NETWORK" 2>/dev/null || true
      virsh net-undefine "$K2S_WINDOWS_WORKER_NETWORK" || return 1
    else
      virsh net-start "$K2S_WINDOWS_WORKER_NETWORK" 2>/dev/null || true
      virsh net-autostart "$K2S_WINDOWS_WORKER_NETWORK" || return 1
      ip route replace "$pod_subnet" via "$worker_ip"
      k2s_windows_worker_allow_pod_forwarding || return $?
      return 0
    fi
  fi
  network_xml=$(mktemp)
  cat > "$network_xml" <<EOF
<network><name>$K2S_WINDOWS_WORKER_NETWORK</name><forward mode='nat'/><bridge name='$K2S_WINDOWS_WORKER_BRIDGE' stp='on' delay='0'/><dns enable='no'/><ip address='$gateway' netmask='255.255.255.0'><dhcp><range start='${gateway%.*}.100' end='${gateway%.*}.199'/><host mac='$K2S_WINDOWS_WORKER_MAC' name='$K2S_WINDOWS_WORKER_NAME' ip='$worker_ip'/></dhcp></ip></network>
EOF
  virsh net-define "$network_xml" && virsh net-start "$K2S_WINDOWS_WORKER_NETWORK" && virsh net-autostart "$K2S_WINDOWS_WORKER_NETWORK"
  result=$?; rm -f "$network_xml"
  (( result == 0 )) || return "$result"
  ip route replace "$pod_subnet" via "$worker_ip"
  k2s_windows_worker_allow_pod_forwarding || return $?
}

k2s_windows_worker_prepare_image() {
  local vm_dir disk disk_gb
  vm_dir=$(k2s_windows_worker_vm_dir)
  disk=$(k2s_windows_worker_disk_path)
  disk_gb=$(k2s_windows_worker_disk_gb) || return $?
  install -d -m 0711 "$vm_dir" || return 1
  [[ ! -e "$disk" ]] || { printf '%s\n' "$disk"; return 0; }
  local cache
  cache=$(k2s_windows_worker_cache_path)
  [[ -f "$cache" ]] || k2s_windows_worker_import_qcow2 "$cache" >&2 || return $?
  k2s_windows_worker_create_overlay "$cache" "$disk" "$disk_gb" >&2 || return $?
  printf '%s\n' "$disk"
}

# A QCOW2 overlay cannot be smaller than the image it is backed by, so
# --worker-disk is an "at least" request: it grows the worker disk beyond the
# prepared base image, and is capped at the base image size when it is smaller.
k2s_windows_worker_create_overlay() {
  local cache="$1" disk="$2" disk_gb="$3" backing_bytes backing_gb
  backing_bytes=$(qemu-img info --output=json "$cache" | jq -r '.["virtual-size"]') || return 1
  backing_gb=$(( (backing_bytes + 1073741823) / 1073741824 ))
  if (( disk_gb <= backing_gb )); then
    (( disk_gb == backing_gb )) || k2s_log WARN "--worker-disk ${disk_gb}GB is smaller than the prepared base image (${backing_gb}GB); using ${backing_gb}GB."
    qemu-img create -f qcow2 -F qcow2 -b "$cache" "$disk" >&2
  else
    k2s_log INFO "Growing the Windows worker disk from the ${backing_gb}GB base image to ${disk_gb}GB." >&2
    qemu-img create -f qcow2 -F qcow2 -b "$cache" "$disk" "${disk_gb}G" >&2
  fi
}

k2s_windows_worker_import_qcow2() {
  local cache="$1" temporary_cache
  temporary_cache="$cache.tmp"
  rm -f "$temporary_cache"
  k2s_log INFO "Importing prepared Windows worker QCOW2 image: $K2S_WORKER_IMAGE_PATH"
  qemu-img convert -f qcow2 -O qcow2 -o compat=1.1 "$K2S_WORKER_IMAGE_PATH" "$temporary_cache" || return 1
  qemu-img check "$temporary_cache" || { rm -f "$temporary_cache"; return 1; }
  chmod 0644 "$temporary_cache" || { rm -f "$temporary_cache"; return 1; }
  mv "$temporary_cache" "$cache"
}

k2s_windows_worker_detect_boot_mode() {
  local disk="$1" partition_table boot_sector
  boot_sector=$(mktemp) || return 1
  # Copying 2 MiB gives sfdisk the MBR and GPT header without attaching an NBD device.
  # sfdisk rejects the GPT on this truncated copy and reports the protective MBR
  # (type ee) as dos, so treat a protective MBR as GPT.
  qemu-img dd -f qcow2 "if=$disk" "of=$boot_sector" bs=1M count=2 >/dev/null 2>&1 || { rm -f "$boot_sector"; return 1; }
  partition_table=$(sfdisk --json "$boot_sector" 2>/dev/null | jq -r '.partitiontable | if .label == "dos" and any(.partitions[]?; .type == "ee") then "gpt" else .label // empty end')
  rm -f "$boot_sector"
  case "$partition_table" in
    dos)
      k2s_log INFO 'Detected MBR partition table; booting the Windows worker with BIOS.' >&2
      printf '%s\n' bios
      ;;
    gpt)
      k2s_log INFO 'Detected GPT partition table; booting the Windows worker with UEFI.' >&2
      printf '%s\n' uefi
      ;;
    *)
      k2s_log ERROR "Cannot detect a supported Windows worker partition table (found: ${partition_table:-none})."
      return 2
      ;;
  esac
}

k2s_windows_worker_known_hosts() { printf '%s/ssh/windows-worker.known_hosts' "$K2S_CONFIG_DIR"; }

# ServerAlive* bounds how long a session hangs after the worker's networking drops out
# from under it, which happens whenever HNS rebinds the NIC. Without it ssh waits for
# the TCP timeout, roughly 20 minutes.
k2s_windows_worker_ssh_args() {
  local -n ssh_args_ref="$1"
  ssh_args_ref=(-i "$(k2s_ssh_private_key)" -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile="$(k2s_windows_worker_known_hosts)" -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=4 "remote@$(k2s_windows_worker_ip)")
}

k2s_windows_worker_ssh() {
  local ssh_args
  k2s_windows_worker_ssh_args ssh_args
  ssh "${ssh_args[@]}" "$@"
}

# Bounds the whole SSH session; exits with 124 when the time is up.
k2s_windows_worker_ssh_within() {
  local seconds="$1" ssh_args
  shift
  k2s_windows_worker_ssh_args ssh_args
  timeout --kill-after=5 "$seconds" ssh "${ssh_args[@]}" "$@"
}

# A positive $1 bounds the whole SSH call like k2s_windows_worker_ssh_within; 0 means unbounded.
# Keepalives only detect a dead connection; they do not end a remote command that hangs
# while sshd still answers.
k2s_windows_worker_ssh_with_timeout() {
  local limit="$1"; shift
  if (( limit > 0 )); then
    k2s_windows_worker_ssh_within "$limit" "$@"
  else
    k2s_windows_worker_ssh "$@"
  fi
}

k2s_windows_worker_prefix_output() { sed -u -e 's/\r$//' -e 's/^/[windows-worker] /'; }

# Runs a script from C:\ProgramData\K2s on the worker and marks its output as worker output.
# LogLevel=ERROR hides the client's keepalive notice when the worker drops the session while
# reconfiguring its network; the caller handles that exit status (255).
k2s_windows_worker_run_script() {
  local -
  set -o pipefail
  local script="$1" timeout_seconds="${2:-}" ssh_args
  k2s_windows_worker_ssh_args ssh_args
  local command=(ssh -o LogLevel=ERROR "${ssh_args[@]}" "powershell.exe -NoProfile -ExecutionPolicy Bypass -File C:\\ProgramData\\K2s\\$script")
  [[ -z "$timeout_seconds" ]] || command=(timeout --kill-after=5 "$timeout_seconds" "${command[@]}")
  # Prefixes stdout and stderr separately; with pipefail the pipeline returns the command's status.
  { "${command[@]}" 2>&1 1>&3 3>&- | k2s_windows_worker_prefix_output >&2 3>&-; } 3>&1 | k2s_windows_worker_prefix_output
}

k2s_windows_worker_log_dropped_session() {
  k2s_log INFO 'The SSH session to the Windows worker ended while it reconfigured its network (expected); reading the result from the worker.'
}

k2s_windows_worker_password() { printf '%s' "${K2S_WINDOWS_WORKER_PASSWORD:-admin}"; }

k2s_windows_worker_password_ssh() {
  # ServerAlive* matters here as much as on k2s_windows_worker_ssh: observed directly, this
  # call (icacls/Copy-Item against C:\ProgramData\ssh, which Windows Defender's real-time
  # scanner intercepts) can go idle mid-command under nested virtualization. ConnectTimeout
  # alone does not bound that -- it only covers the initial TCP connect.
  SSHPASS=$(k2s_windows_worker_password) sshpass -e ssh -o BatchMode=no -o PreferredAuthentications=password -o PubkeyAuthentication=no -o StrictHostKeyChecking=yes -o UserKnownHostsFile="$(k2s_windows_worker_known_hosts)" -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=4 "remote@$(k2s_windows_worker_ip)" "$@"
}

k2s_windows_worker_password_scp() {
  SSHPASS=$(k2s_windows_worker_password) sshpass -e scp -o BatchMode=no -o PreferredAuthentications=password -o PubkeyAuthentication=no -o StrictHostKeyChecking=yes -o UserKnownHostsFile="$(k2s_windows_worker_known_hosts)" -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=4 "$(k2s_ssh_private_key).pub" "remote@$(k2s_windows_worker_ip):windows-worker.pub"
}

# sshd reads administrators_authorized_keys on every authentication, so the key takes
# effect without restarting the service. Restarting it would tear down the very session
# running this command and can leave port 22 unreachable while the guest is still busy
# with its first boot.
k2s_windows_worker_bootstrap_ssh_key() {
  k2s_windows_worker_password_scp || return $?
  k2s_windows_worker_password_ssh 'powershell.exe -NoProfile -Command "New-Item -ItemType Directory -Path C:\ProgramData\ssh -Force | Out-Null; Copy-Item -Path C:\Users\remote\windows-worker.pub -Destination C:\ProgramData\ssh\administrators_authorized_keys -Force; icacls C:\ProgramData\ssh\administrators_authorized_keys /inheritance:r /grant \"Administrators:F\" /grant \"SYSTEM:F\" | Out-Null; Remove-Item C:\Users\remote\windows-worker.pub -Force"'
}

k2s_windows_worker_wait_for_ssh() {
  local known_hosts worker_ip deadline attempt=0
  k2s_ssh_require_key || return 1
  known_hosts=$(k2s_windows_worker_known_hosts)
  worker_ip=$(k2s_windows_worker_ip) || return 1
  install -d -m 0700 "$(dirname "$known_hosts")" || return 1
  : > "$known_hosts"; chmod 600 "$known_hosts"
  k2s_log INFO "Waiting for the Windows worker to answer SSH on $worker_ip."
  deadline=$((SECONDS + 900))
  while ! ssh-keyscan -T 10 -H "$worker_ip" >> "$known_hosts" 2>/dev/null; do
    if (( SECONDS >= deadline )); then
      k2s_windows_worker_log_ssh_diagnostics "$worker_ip"
      k2s_log ERROR 'Timed out waiting for Windows worker SSH host key.'
      return 1
    fi
    sleep 10
  done
  k2s_log INFO 'Windows worker SSH host key retrieved; installing the generated key.'
  # The guest is still settling during its first boot, so the bootstrap itself can fail
  # transiently. Retry it instead of only polling for its result.
  # Under nested virtualization a single SSH auth attempt can itself legitimately take
  # upward of 15-20 minutes (observed) instead of failing fast, because the guest is slow
  # to schedule sshd rather than unreachable; ConnectTimeout does not bound that. Budget
  # generously so one slow attempt cannot consume the whole deadline before it even retries.
  deadline=$((SECONDS + 2400))
  until k2s_windows_worker_ssh 'exit 0' 2>/dev/null; do
    if (( SECONDS >= deadline )); then
      k2s_log ERROR 'Windows worker SSH key authentication never succeeded. Last attempt:'
      k2s_windows_worker_ssh 'exit 0' || true
      k2s_windows_worker_log_ssh_diagnostics "$worker_ip"
      k2s_log ERROR "Timed out waiting for Windows worker SSH key authentication after $attempt attempts."
      return 1
    fi
    attempt=$((attempt + 1))
    k2s_log INFO "Installing the Windows worker SSH key through temporary password authentication (attempt $attempt)."
    k2s_windows_worker_bootstrap_ssh_key || k2s_log WARN 'SSH key installation attempt failed; the guest is probably still booting.'
    sleep 10
  done
  k2s_log INFO "Windows worker SSH key authentication established after $attempt attempt(s)."
}

# <clock offset='localtime'> and, measured directly, even offset='variable'/'utc' did not
# reliably land the guest on the correct wall-clock time in this environment (observed up to
# an hour of skew), which fails kubeadm join's TLS validation ("certificate ... is not yet
# valid"). Rather than depend on QEMU/libvirt clock plumbing, set the guest's time directly
# over the SSH channel we already have, using the Linux host's own (NTP-synced) clock as the
# source of truth. The guest lags by at most the SSH round trip (mostly powershell.exe startup,
# several seconds on a fresh guest). Up to 30 seconds are harmless: the Kubernetes certificate
# signer backdates NotBefore by 5 minutes.
k2s_windows_worker_sync_clock() {
  local now_utc started_at finished_at elapsed_ms max_lag_ms=30000 deadline=$((SECONDS + 300))
  # A single unprotected SSH call here is exactly as exposed to the worker's occasional
  # multi-minute connectivity blips (see k2s_windows_worker_wait_for_ssh) as any other; retry
  # instead of letting one transient hiccup abort the whole install.
  while (( SECONDS < deadline )); do
    started_at=$(date -u +%s%3N) || return 1
    now_utc=$(date -u -d "@$((started_at / 1000))" +'%Y-%m-%d %H:%M:%S') || return 1
    if k2s_windows_worker_ssh "powershell.exe -NoProfile -Command \"Set-TimeZone -Id 'UTC'; Set-Date -Date ([DateTimeOffset]::FromUnixTimeMilliseconds($started_at).UtcDateTime)\""; then
      finished_at=$(date -u +%s%3N) || return 1
      elapsed_ms=$((finished_at - started_at))
      if (( elapsed_ms <= max_lag_ms )); then
        k2s_log INFO "Set the Windows worker's clock to UTC ($now_utc; SSH round trip ${elapsed_ms}ms)."
        return 0
      fi
      k2s_log WARN "Windows worker clock sync took ${elapsed_ms}ms, exceeding the ${max_lag_ms}ms skew bound; retrying with a fresh timestamp."
    else
      k2s_log WARN 'Setting the Windows worker clock failed; retrying.'
    fi
    if (( SECONDS >= deadline )); then
      k2s_log ERROR 'Timed out setting the Windows worker clock.'
      return 1
    fi
    sleep 10
  done
  k2s_log ERROR 'Timed out setting the Windows worker clock.'
  return 1
}

# Runs PowerShell on the worker. The remote shell is cmd.exe, so the script is passed as
# -EncodedCommand (base64 of UTF-16LE) instead of fighting cmd.exe quoting.
k2s_windows_worker_powershell() {
  local encoded
  encoded=$(printf '%s' "$1" | iconv -f UTF-8 -t UTF-16LE | base64 -w0) || return 1
  k2s_windows_worker_ssh "powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -EncodedCommand $encoded"
}

# The worker image is a Windows *evaluation* build. When its evaluation period has expired,
# wlms.exe shuts the OS down about an hour after every boot ("The license period for this
# installation of Windows has expired"), which silently kills any run that outlasts that hour.
# Detect this up front, re-arm the evaluation timer (slmgr /rearm, effective after a restart)
# and fail with a clear message if the worker still would not survive the run. The worker disk
# is an overlay on the base image, so re-arming never touches the shared base image, and the
# base image's re-arm count is not consumed.
#   K2S_WINDOWS_WORKER_LICENSE_MIN_MINUTES  remaining evaluation time that is considered healthy (default 240)
#   K2S_WINDOWS_WORKER_LICENSE_REARM        false = only report, never re-arm (default true)
k2s_windows_worker_license_query() {
  local script
  script=$(cat <<'POWERSHELL'
$ErrorActionPreference = 'Stop'
try {
  $p = Get-CimInstance -ClassName SoftwareLicensingProduct -Filter "ApplicationId='55c92734-d682-4d71-983e-d6ec3f16059f' AND PartialProductKey IS NOT NULL" | Select-Object -First 1
  $s = Get-CimInstance -ClassName SoftwareLicensingService
  if (-not $p) { 'LICENSE|unknown'; exit 0 }
  $eval = [int](($p.Description -match 'EVAL') -or ($p.Name -match 'Evaluation'))
  'LICENSE|{0}|{1}|{2}|{3}' -f $p.LicenseStatus, [int64]$p.GracePeriodRemaining, $eval, $s.RemainingWindowsReArmCount
} catch { 'LICENSE|unknown' }
POWERSHELL
)
  k2s_windows_worker_powershell "$script" 2>/dev/null | tr -d '\r' | grep -a '^LICENSE|' | tail -n 1
}

# Succeeds (0) when the worker's licence allows it to run long enough; 1 when it does not;
# 2 when the state could not be determined (never blocks the install).
k2s_windows_worker_license_state() {
  local line status grace is_eval rearms min_minutes=${K2S_WINDOWS_WORKER_LICENSE_MIN_MINUTES:-240}
  line=$(k2s_windows_worker_license_query) || line=''
  IFS='|' read -r _ status grace is_eval rearms <<<"$line"
  if [[ -z $line || $status == unknown || -z $grace ]]; then
    k2s_log WARN 'Could not determine the Windows worker licence state; continuing.'
    return 2
  fi
  if [[ $is_eval != 1 ]]; then
    k2s_log INFO 'The Windows worker is not an evaluation installation; no licence expiry to guard against.'
    return 0
  fi
  if [[ $status == 1 ]] && (( grace >= min_minutes )); then
    k2s_log INFO "The Windows worker evaluation licence is valid for another $grace minutes."
    return 0
  fi
  K2S_WINDOWS_WORKER_LICENSE_GRACE=$grace
  K2S_WINDOWS_WORKER_LICENSE_STATUS=$status
  K2S_WINDOWS_WORKER_LICENSE_REARMS=$rearms
  return 1
}

k2s_windows_worker_ensure_license() {
  K2S_WINDOWS_WORKER_LICENSE_GRACE=0 K2S_WINDOWS_WORKER_LICENSE_STATUS='' K2S_WINDOWS_WORKER_LICENSE_REARMS=''
  k2s_windows_worker_license_state
  case $? in 0|2) return 0 ;; esac
  local min_minutes=${K2S_WINDOWS_WORKER_LICENSE_MIN_MINUTES:-240}
  k2s_log WARN "The Windows worker evaluation licence is short or expired (status ${K2S_WINDOWS_WORKER_LICENSE_STATUS}, ${K2S_WINDOWS_WORKER_LICENSE_GRACE} minutes left, ${K2S_WINDOWS_WORKER_LICENSE_REARMS:-?} re-arms left; healthy is >= $min_minutes minutes). An expired evaluation shuts the worker down about an hour after each boot."
  if [[ ${K2S_WINDOWS_WORKER_LICENSE_REARM:-true} == true ]] && [[ ${K2S_WINDOWS_WORKER_LICENSE_REARMS:-1} != 0 ]]; then
    k2s_log INFO 'Re-arming the Windows worker evaluation licence (slmgr /rearm) and restarting the worker.'
    local output
    output=$(k2s_windows_worker_ssh 'cscript //nologo %windir%\system32\slmgr.vbs /rearm' 2>&1 | tr -d '\r') || true
    k2s_log INFO "slmgr /rearm: ${output//$'\n'/ }"
    # The new evaluation period only takes effect after a restart. The SSH session dies with it.
    k2s_windows_worker_ssh 'shutdown /r /t 5 /c "K2s: licence re-arm"' >/dev/null 2>&1 || true
    sleep 45
    k2s_windows_worker_wait_for_ssh || return $?
    k2s_windows_worker_sync_clock || return $?
    K2S_WINDOWS_WORKER_LICENSE_GRACE=0 K2S_WINDOWS_WORKER_LICENSE_STATUS='' K2S_WINDOWS_WORKER_LICENSE_REARMS=''
    k2s_windows_worker_license_state
    case $? in 0|2) k2s_log INFO 'Windows worker evaluation licence re-armed.'; return 0 ;; esac
    k2s_log WARN "After re-arming, the licence still has only ${K2S_WINDOWS_WORKER_LICENSE_GRACE} minutes left."
  else
    k2s_log WARN 'Not re-arming (disabled, or no re-arms left).'
  fi
  # Less than an hour left (or an expired licence) means the worker is shut down mid-run.
  if [[ ${K2S_WINDOWS_WORKER_LICENSE_STATUS} != 1 ]] || (( K2S_WINDOWS_WORKER_LICENSE_GRACE < 60 )); then
    k2s_log ERROR 'The Windows worker image has an expired evaluation licence that cannot be re-armed; it would be shut down by Windows during the run. Provide a licensed or freshly built worker image (see docs/op-manual/preparing-windows-worker-qcow2.md).'
    return 1
  fi
  k2s_log WARN "Continuing: ${K2S_WINDOWS_WORKER_LICENSE_GRACE} minutes of evaluation time remain."
  return 0
}

k2s_windows_worker_log_ssh_diagnostics() {
  local worker_ip="$1"
  k2s_log ERROR "Windows worker SSH diagnostics for $worker_ip"
  virsh domstate "$K2S_WINDOWS_WORKER_NAME" 2>&1 | k2s_log_output || true
  virsh dominfo "$K2S_WINDOWS_WORKER_NAME" 2>&1 | k2s_log_output || true
  virsh domifaddr "$K2S_WINDOWS_WORKER_NAME" 2>&1 | k2s_log_output || true
  virsh net-dhcp-leases "$K2S_WINDOWS_WORKER_NETWORK" 2>&1 | k2s_log_output || true
  ip -4 neigh show "$worker_ip" 2>&1 | k2s_log_output || true
  virsh vncdisplay "$K2S_WINDOWS_WORKER_NAME" 2>&1 | k2s_log_output || true
  if virsh screenshot "$K2S_WINDOWS_WORKER_NAME" "$K2S_CONFIG_DIR/${K2S_WINDOWS_WORKER_NAME}-console.png" >/dev/null 2>&1; then
    k2s_log ERROR "Windows worker console screenshot: $K2S_CONFIG_DIR/${K2S_WINDOWS_WORKER_NAME}-console.png"
  fi
  tail -n 100 "/var/log/libvirt/qemu/${K2S_WINDOWS_WORKER_NAME}.log" 2>&1 | k2s_log_output || true
}

k2s_windows_worker_copy_runtime() {
  local archive result
  local runtime_paths=(VERSION cfg lib smallsetup bin)
  [[ -d "$K2S_INSTALL_DIR/LocalHooks" ]] && runtime_paths+=(LocalHooks)
  archive=$(mktemp --suffix=.tar) || return 1
  k2s_log INFO 'Copying K2s runtime files to the Windows worker.'
  tar -C "$K2S_INSTALL_DIR" \
    --exclude='bin/*.iso' \
    --exclude='bin/*.qcow2' \
    --exclude='bin/*.vhdx' \
    -cf "$archive" "${runtime_paths[@]}" || { rm -f "$archive"; return 1; }
  k2s_windows_worker_ssh 'powershell.exe -NoProfile -Command "New-Item -ItemType Directory -Path C:\ProgramData\K2s -Force | Out-Null"' || { rm -f "$archive"; return 1; }
  scp -i "$(k2s_ssh_private_key)" -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile="$(k2s_windows_worker_known_hosts)" -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=4 "$archive" "remote@$(k2s_windows_worker_ip):C:/ProgramData/K2s/k2s-runtime.tar"
  result=$?
  rm -f "$archive"
  (( result == 0 )) || return "$result"
  k2s_windows_worker_ssh 'powershell.exe -NoProfile -Command "New-Item -ItemType Directory -Path C:\k2s -Force | Out-Null; tar.exe -xf C:\ProgramData\K2s\k2s-runtime.tar -C C:\k2s; Remove-Item C:\ProgramData\K2s\k2s-runtime.tar -Force"'
}

# Mirrors the ZScaler import for Linux VMs (download-k8s-packages.sh); without it the
# worker's Schannel curl rejects downloads that ZScaler intercepts.
k2s_windows_worker_trust_zscaler_root() {
  [[ "${K2S_DISABLE_ZSCALER_CERT_IMPORT:-false}" == true ]] && return 0
  k2s_log INFO 'Adding the ZScaler Root CA certificate to the Windows worker trust store.'
  k2s_windows_worker_ssh 'powershell.exe -NoProfile -Command "Import-Certificate -FilePath C:\k2s\lib\modules\windows\node\k2s.node.module\linuxnode\setup\certificate\ZScalerRootCA.crt -CertStoreLocation Cert:\LocalMachine\Root | Out-Null"'
}

# kubectl on the worker is invoked without --kubeconfig during the join. On a Windows
# host the control-plane install fetches the config from the control plane (see
# Copy-KubeConfigFromControlPlaneNode); there is no Windows control plane here, so the
# host pushes it to the location the Windows node modules expect.
k2s_windows_worker_copy_kubeconfig() {
  local kubeconfig result
  k2s_log INFO 'Copying the cluster kubeconfig to the Windows worker.'
  kubeconfig=$(mktemp) || return 1
  cp /etc/kubernetes/admin.conf "$kubeconfig" || { rm -f "$kubeconfig"; return 1; }
  scp -i "$(k2s_ssh_private_key)" -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile="$(k2s_windows_worker_known_hosts)" -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=4 "$kubeconfig" "remote@$(k2s_windows_worker_ip):C:/k2s/config"
  result=$?
  rm -f "$kubeconfig"
  return "$result"
}

# The Kubernetes node registers under the worker's Windows computer name, which comes
# from the prepared QCOW2 image and is unrelated to the libvirt domain name.
k2s_windows_worker_node_name() {
  k2s_windows_worker_ssh 'powershell.exe -NoProfile -Command "$env:COMPUTERNAME.ToLower()"' | tr -d '[:space:]'
}

# The generated scripts run over SSH, so only what PowerShell writes to stderr reaches
# the host log; everything Write-Log produces stays on the worker. Pull that log back
# on failure, otherwise a worker-side error surfaces here as a bare exception.
k2s_windows_worker_collect_logs() {
  local log_dir log
  log_dir=$(k2s_cfg '.configDir.logs') || return 0
  log_dir=${log_dir//\\//}
  log=$(mktemp) || return 0
  k2s_log ERROR "Retrieving the Windows worker K2s log from $log_dir/k2s.log"
  if scp -i "$(k2s_ssh_private_key)" -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile="$(k2s_windows_worker_known_hosts)" -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=4 "remote@$(k2s_windows_worker_ip):$log_dir/k2s.log" "$log" >/dev/null 2>&1; then
    printf '===== Windows worker K2s log (last 300 lines) =====\n'
    tail -n 300 "$log" | tr -d '\r'
    printf '===== end of Windows worker K2s log =====\n'
  else
    k2s_log ERROR 'Could not retrieve the Windows worker K2s log.'
  fi
  rm -f "$log"
}

# Cluster-side view of why the worker is not ready. The worker-side view comes from
# k2s_windows_worker_collect_logs.
k2s_windows_worker_diagnose_node() {
  local node_name
  node_name=$(k2s_windows_worker_node_name)
  printf '===== Windows worker node diagnostics =====\n'
  local request_timeout="--request-timeout=${K2S_KUBECTL_REQUEST_TIMEOUT_SECONDS}s"
  k2s_kubectl get nodes -o wide "$request_timeout" || true
  [[ -z "$node_name" ]] || k2s_kubectl describe "node/$node_name" "$request_timeout" || true
  k2s_kubectl -n kube-flannel get pods -o wide "$request_timeout" || true
  k2s_windows_worker_ssh 'powershell.exe -NoProfile -Command "Get-Service containerd,kubelet,kubeproxy,flanneld,httpproxy -ErrorAction SilentlyContinue | Format-Table Name,Status,StartType -AutoSize | Out-String"' || true
  printf '===== end of Windows worker node diagnostics =====\n'
}

k2s_windows_worker_join_result_file() { printf '%s' 'C:\ProgramData\K2s\JoinWorker.result'; }

k2s_windows_worker_join_cluster() {
  local join_command join_script escaped_join gateway worker_ip result_file control_plane_endpoint no_proxy_hosts
  join_command=$(kubeadm token create --ttl 30m --print-join-command) || return 1
  escaped_join=${join_command//\'/\'\'}
  gateway=$(k2s_windows_worker_gateway) || return 1
  worker_ip=$(k2s_windows_worker_ip) || return 1
  # The worker's kubelet, kube-proxy and flanneld run with HTTP_PROXY=http://<gateway>:8181, so every
  # address they use to reach the API server must be in their NO_PROXY, or the proxy answers
  # '502 Bad Gateway' and the node never registers. The worker derives NO_PROXY from the control plane
  # IP in its cfg\config.json, which is the VM of a Windows host and does not exist here. The API server
  # is the host itself: reachable on the gateway, and under the endpoint of the join command
  # ('kubeadm join <host>:<port> ...'), which is the host's own address on its primary NIC.
  no_proxy_hosts=$gateway
  control_plane_endpoint=$(awk '{print $3}' <<<"$join_command")
  control_plane_endpoint=${control_plane_endpoint%:*}
  if [[ $control_plane_endpoint =~ ^[A-Za-z0-9._-]+$ ]]; then
    no_proxy_hosts+=",$control_plane_endpoint"
  else
    k2s_log WARN "Could not determine the API server host from the join command ('$control_plane_endpoint'); only the gateway $gateway is excluded from the worker's proxy."
  fi
  result_file=$(k2s_windows_worker_join_result_file)
  join_script=$(mktemp)
  cat > "$join_script" <<EOF
Import-Module 'C:\\k2s\\lib\\modules\\windows\\infra\\k2s.infra.module\\k2s.infra.module.psm1' -Force
Import-Module 'C:\\k2s\\lib\\modules\\windows\\node\\k2s.node.module\\k2s.node.module.psm1' -Force
Import-Module 'C:\\k2s\\lib\\modules\\windows\\cluster\\k2s.cluster.module\\k2s.cluster.module.psm1' -Force

# -ShowLogs mirrors every Write-Log to the console. The script runs over SSH, so this
# is what makes the worker's progress visible in the host log as it happens, instead
# of only in the worker's own log file.
Initialize-Logging -ShowLogs

# Mirror lib/scripts/windows/worker/windows-host/Install.ps1: the Windows node
# modules are written and tested against 'Continue'. Forcing 'Stop' here turns
# their benign non-terminating errors into fatal ones.
\$ErrorActionPreference = 'Continue'

# Whatever inside Add-WindowsWorkerNodeOnWindowsHost rebinds the worker's NIC (loopback
# adapter install, VFP rules, HNS) can drop this SSH session the same way starting the
# node does. Record the outcome so the host can pick it up after reconnecting instead of
# depending on the SSH exit status.
try {

\$installationPath = Get-KubePath
Set-Location \$installationPath

# Mirror lib/scripts/control-plane/Install.ps1: on a Windows host the control-plane
# install seeds these before any worker setup runs. There is no Windows control plane
# here, so the worker has to do it for itself.
Set-ConfigProductVersion -Value (Get-ProductVersion)
Set-ConfigInstallFolder -Value \$installationPath

# Must be in place before any service is installed: Get-K2sHosts feeds their NO_PROXY (see the
# host-side comment on no_proxy_hosts).
Set-ConfigAdditionalNoProxy -Value '$no_proxy_hosts'
# The worker has no VFP rules and no need for K2s' VFP-aware bridge plugin; the flannel delegate
# uses the upstream win-bridge plugin (see Install-WinContainerd). Must be set before the join
# writes the CNI config.
Set-ConfigCniBridgePlugin -Value 'win-bridge'
try {
    Set-ConfigLogRoot -Value (Get-ConfiguredLogDirectory)
    Update-LogFilePathFromConfig -Force
}
catch {
    Write-Log "Could not persist resolved log root: \$_"
}

# This worker is a dedicated VM, so the l2 bridge is built on its own Ethernet NIC
# instead of the loopback adapter the Windows-host setup creates to avoid taking
# over the user's NIC. Resolve the adapter by IP; Windows may name it 'Ethernet 2'.
\$ipConfig = Get-NetIPAddress -AddressFamily IPv4 -IPAddress '$worker_ip' -ErrorAction Stop
\$adapter = Get-NetAdapter -InterfaceIndex \$ipConfig.InterfaceIndex -ErrorAction Stop
Write-Log "Building the l2 bridge on network adapter '\$(\$adapter.Name)'"
Set-ConfigL2BridgeAdapterName -Value \$adapter.Name

# Puts \$installationPath\bin\kube on PATH. The kubeadm join preflight shells out to
# 'kubelet --version' and fails fatally with ERROR KubeletVersion when it is missing;
# that check is not covered by the --ignore-preflight-errors the join already passes.
# On a Windows host this is done by the control-plane setup, which does not run here.
Set-EnvVars

# Populates C:\k2s\bin\windowsnode, which Initialize-WinNode consumes but never fills.
# Real-time scanning of the ~1 GB of artifacts being downloaded, deployed and moved is what
# stalls this nested-virtualization guest for minutes at a time (observed: sshd unresponsive
# long enough to trip the SSH keepalive). Exclude only the K2s directory; unlike
# Add-K2sToDefenderExclusion this leaves real-time and behavior monitoring enabled for the
# rest of the worker. Failing to add the exclusion only makes the join slower, so it is not fatal.
try {
    Add-MpPreference -ExclusionPath \$installationPath -ErrorAction Stop
}
catch {
    Write-Log "Could not add '\$installationPath' to the Microsoft Defender exclusions: \$_"
}

# Without a staged WindowsNodeArtifacts.zip (copied with bin by k2s_windows_worker_copy_runtime),
# -SkipArchive moves the downloaded artifacts into place instead of compressing them into the
# zip and expanding that again, which took over 20 minutes under nested virtualization. A staged
# zip is always reused, because -SkipArchive would discard it and force a download.
\$skipArchive = !(Test-Path -Path (Get-WindowsNodeArtifactsZipFilePath))
Invoke-DeployWinArtifacts -KubernetesVersion (Get-DefaultK8sVersion) -Proxy 'http://$gateway:8181' -SkipArchive \$skipArchive

# The host put the kubeconfig at \$installationPath\config. Publish it the way
# Add-K8sContext would, which cannot run yet because it needs kubectl.exe and that is
# only deployed later by Add-WindowsWorkerNodeOnWindowsHost.
Set-InstalledClusterName -Value '$K2S_CLUSTER_NAME'
# Wait-ForNodesReady watches for this node to go Ready so it can stop the kubeadm join,
# which otherwise blocks on a TLS bootstrap that never completes. Unset, it falls back
# to 'kubemaster' and never matches the native Debian host.
Set-ConfigControlPlaneNodeHostname '$K2S_CONTROL_PLANE_HOSTNAME'
\$kubeConfigDir = Get-ConfiguredKubeConfigDir
if (!(Test-Path \$kubeConfigDir)) {
    New-Item -ItemType Directory -Path \$kubeConfigDir -Force | Out-Null
}
Copy-Item "\$installationPath\config" -Destination "\$kubeConfigDir\config" -Force
\$env:KUBECONFIG = "\$installationPath\config"
[Environment]::SetEnvironmentVariable('KUBECONFIG', "\$installationPath\config", [System.EnvironmentVariableTarget]::Machine)

# Add-WindowsWorkerNodeOnWindowsHost requires this path (it reads kubeletOverrides.windowsWorker
# from it). The native Linux control-plane install does not stage an effective-install-config.json
# anywhere the worker could fetch it, so provide an empty one: Get-K2sKubeletOverrideContent treats
# a config with no 'kubeletOverrides' key as "no overrides" rather than an error. Per-worker kubelet
# overrides are therefore not yet supported for a managed KVM Windows worker.
\$effectiveInstallConfigPath = 'C:\ProgramData\K2s\effective-install-config.json'
if (!(Test-Path \$effectiveInstallConfigPath)) {
    '{}' | Set-Content -Path \$effectiveInstallConfigPath -Encoding ascii
}

\$workerNodeParams = @{
    Proxy                      = 'http://$gateway:8181'
    PodSubnetworkNumber        = '1'
    JoinCommand                = '$escaped_join'
    EffectiveInstallConfigPath = \$effectiveInstallConfigPath
}
Add-WindowsWorkerNodeOnWindowsHost @workerNodeParams

# Mirror lib/scripts/control-plane/Install.ps1: pods use the cbr0 next hop as their first
# nameserver, which Start-WindowsWorkerNodeOnWindowsHost adds to this dnsproxy. The host's
# dnsproxy on the gateway already forwards cluster zones to CoreDNS.
Invoke-DeployDnsProxyArtifacts (Get-WindowsArtifactsDirectory)
Install-WinDnsProxy -ListenIpAddresses @('$worker_ip') -UpstreamIpAddressForCluster '$gateway' -UpstreamIpAddressesForNonCluster @('$gateway')

# Mirror lib/scripts/windows/worker/windows-host/Install.ps1 for the local containerd only;
# the host configures its own CRI-O mirrors.
Write-Log 'Adding mirror registries'
foreach (\$registry in (Get-MirrorRegistries)) {
    Set-ContainerdRegistry -Name \$registry.registry -Https -SkipVerify -Mirror \$registry.mirror -Server \$registry.server
}
    'OK' | Set-Content -Path '$result_file' -Encoding ascii
}
catch {
    "FAILED: \$_" | Set-Content -Path '$result_file' -Encoding ascii
    throw
}
EOF
  scp -i "$(k2s_ssh_private_key)" -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile="$(k2s_windows_worker_known_hosts)" -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=4 "$join_script" "remote@$(k2s_windows_worker_ip):C:/ProgramData/K2s/JoinWorker.ps1"
  local result=$?; rm -f "$join_script"; (( result == 0 )) || return "$result"
  # The worker disk may be reused after a failed provisioning attempt. Do not launch the
  # join unless the previous result marker is confirmed absent.
  k2s_windows_worker_ssh "powershell.exe -NoProfile -Command \"if (Test-Path '$result_file') { Remove-Item -Path '$result_file' -Force -ErrorAction Stop }\"" || return $?
  # The SSH session may die mid-run if the worker's NIC gets rebound; that is expected.
  # The phase deadline starts here, so it also bounds this initial SSH execution.
  local phase_started=$SECONDS
  k2s_windows_worker_run_script JoinWorker.ps1 "${K2S_WINDOWS_WORKER_PHASE_TIMEOUT_SECONDS:-3600}"
  local result=$?
  if (( result == 124 || result == 137 )); then
    k2s_log ERROR "Timed out after $((SECONDS - phase_started)) s waiting for the Windows worker join script."
    return 1
  fi
  if (( result != 0 && result != 255 )); then
    k2s_log ERROR "Windows worker join script exited with status $result."
    return "$result"
  fi
  (( result != 255 )) || k2s_windows_worker_log_dropped_session
  k2s_windows_worker_wait_for_join_result "$phase_started"
}

# Path of the worker's K2s log as PowerShell and scp both accept it (forward slashes). It is
# resolved on the worker with Get-ConfiguredLogDirectory, which honors K2S_LOG_ROOT, setup.json's
# LogRoot and environment variables exactly as the worker's own logging does.
k2s_windows_worker_guest_log_file() {
  local log_dir
  log_dir=$(k2s_windows_worker_ssh_with_timeout 120 "powershell.exe -NoProfile -Command \"Import-Module 'C:\\k2s\\lib\\modules\\windows\\infra\\k2s.infra.module\\k2s.infra.module.psm1' -DisableNameChecking; Get-ConfiguredLogDirectory\"" 2>/dev/null | tr -d '\r' | tail -n 1) || true
  [[ $log_dir =~ ^[A-Za-z]:[\\/] ]] || log_dir=$(k2s_cfg '.configDir.logs') || return 1
  printf '%s/k2s.log' "${log_dir//\\//}"
}

# One SSH round trip that reports, in this order: the worker's log from byte $offset on,
# how many copies of the script are still running, and the script's result marker.
#   OFFSET=<new offset>
#   <new log text>
#   @@ALIVE@@<count>
#   @@RESULT@@<marker content or empty>
# A negative $offset means "the last 4 KB", for the first call. Only single quotes are used
# inside the command because it travels through cmd.exe in a double-quoted powershell.exe
# argument. The poll excludes its own PID, since its command line mentions the script name.
k2s_windows_worker_poll_command() {
  local log_file="$1" script_name="$2" result_file="$3" offset="$4"
  printf '%s' "powershell.exe -NoProfile -Command \"\$o=$offset; \$s=''; \$p='$log_file'; if (Test-Path \$p) { \$f=[IO.File]::Open(\$p,'Open','Read','ReadWrite'); try { \$l=\$f.Length; if (\$o -lt 0) { \$o=[Math]::Max(0,\$l-4096) } elseif (\$o -gt \$l) { \$o=0 }; \$null=\$f.Seek(\$o,'Begin'); \$b=New-Object byte[] (\$l-\$o); \$n=\$f.Read(\$b,0,\$b.Length); \$s=[Text.Encoding]::UTF8.GetString(\$b,0,\$n); \$o+=\$n } finally { \$f.Dispose() } } else { \$o=0 }; 'OFFSET='+\$o; \$s; '@@ALIVE@@'+@(Get-CimInstance Win32_Process | Where-Object { \$_.Name -eq 'powershell.exe' -and \$_.ProcessId -ne \$PID -and \$_.CommandLine -like '*$script_name*' }).Count; '@@RESULT@@'; if (Test-Path '$result_file') { (Get-Content -Path '$result_file' -Raw).Trim() }\""
}

# Waits for the result marker a worker script (JoinWorker.ps1, StartWorker.ps1) writes, and
# makes the worker's progress visible while it does.
#
# The scripts run in an SSH session that does not survive: the worker's NIC is rebound, or the
# guest stalls long enough to trip ServerAliveInterval (it does under nested virtualization,
# e.g. during a large Compress-Archive). The script keeps going on the worker, but everything it
# writes with -ShowLogs went down with the session. So each poll also fetches whatever the
# worker's own K2s log gained since the previous poll and prints it here.
#
# Failing early instead of waiting out a fixed deadline:
#  - the marker says FAILED, or the script is gone without ever writing a marker (an SSH
#    session that dies can take its processes with it), seen on two polls in a row;
#  - the libvirt domain is no longer running;
#  - the worker's log has not grown for K2S_WINDOWS_WORKER_IDLE_TIMEOUT_SECONDS (default 1800;
#    slow guests have been silent for over 20 minutes during a single step), or the whole phase
#    exceeds K2S_WINDOWS_WORKER_PHASE_TIMEOUT_SECONDS (default 3600). The CI workflow polls the
#    install for 9000 s in total, so keep both phases within that.
#
# Each poll's own SSH call can itself stall for many minutes under nested virtualization
# (see k2s_windows_worker_wait_for_ssh), hence the generous limits.
k2s_windows_worker_wait_for_script_result() {
  local label="$1" script_name="$2" result_file="$3" success_message="$4" failure_message="$5"
  local phase_started="${6:-$SECONDS}"
  local idle_limit=${K2S_WINDOWS_WORKER_IDLE_TIMEOUT_SECONDS:-1800}
  local phase_limit=${K2S_WINDOWS_WORKER_PHASE_TIMEOUT_SECONDS:-3600}
  local started=$phase_started last_progress=$SECONDS last_report=$SECONDS
  local offset=-1 gone_polls=0 followed=false
  local log_file raw clean rest new_offset log_part alive outcome reachable state poll_limit
  log_file=$(k2s_windows_worker_guest_log_file) || log_file='C:/var/log/k2s.log'
  while :; do
    # Bound the poll itself by whatever is left of the idle and phase budgets; otherwise a
    # remote command that hangs while sshd still answers never reaches the deadline checks.
    poll_limit=$(( idle_limit - (SECONDS - last_progress) ))
    (( phase_limit - (SECONDS - started) < poll_limit )) && poll_limit=$(( phase_limit - (SECONDS - started) ))
    (( poll_limit < 1 )) && poll_limit=1
    raw=$(k2s_windows_worker_ssh_with_timeout "$poll_limit" "$(k2s_windows_worker_poll_command "$log_file" "$script_name" "$result_file" "$offset")" 2>/dev/null) || raw=''
    clean=${raw//$'\r'/}
    reachable=false
    outcome=''
    if [[ $clean == OFFSET=* && $clean == *'@@ALIVE@@'* && $clean == *'@@RESULT@@'* ]]; then
      new_offset=${clean%%$'\n'*}
      new_offset=${new_offset#OFFSET=}
      rest=${clean#*$'\n'}
      outcome=${rest##*@@RESULT@@}
      outcome=${outcome//$'\n'/}
      rest=${rest%@@RESULT@@*}
      alive=${rest##*@@ALIVE@@}
      alive=${alive%%$'\n'*}
      log_part=${rest%@@ALIVE@@*}
      if [[ $new_offset =~ ^[0-9]+$ && $alive =~ ^[0-9]+$ ]]; then
        reachable=true
      fi
    fi
    if [[ $reachable == true ]]; then
      case "$outcome" in
        OK)
          k2s_log INFO "$success_message"
          return 0
          ;;
        FAILED*)
          k2s_log ERROR "$failure_message $outcome"
          return 1
          ;;
      esac
      if [[ $followed == false ]]; then
        k2s_log INFO "The SSH session to the Windows worker ended before it finished; following its K2s log '$log_file' instead."
        followed=true
      fi
      if [[ -n ${log_part//[[:space:]]/} ]]; then
        printf '%s\n' "${log_part%$'\n'}"
        last_progress=$SECONDS
      fi
      offset=$new_offset
      if (( alive == 0 )); then
        gone_polls=$((gone_polls + 1))
        if (( gone_polls >= 2 )); then
          k2s_log ERROR "$script_name is no longer running on the Windows worker and did not write its result marker '$result_file'. The script was most likely killed together with its SSH session."
          return 1
        fi
      else
        gone_polls=0
      fi
    else
      state=$(k2s_windows_worker_domain_state | tr -d '\r\n')
      if [[ -n $state && $state != running ]]; then
        k2s_log ERROR "The Windows worker domain '$K2S_WINDOWS_WORKER_NAME' is '$state' while waiting for it to $label."
        k2s_windows_worker_log_ssh_diagnostics "$(k2s_windows_worker_ip)"
        return 1
      fi
    fi
    if (( SECONDS - last_progress >= idle_limit )); then
      k2s_log ERROR "The Windows worker's K2s log did not grow for $((SECONDS - last_progress)) s while waiting for it to $label (limit ${idle_limit} s)."
      return 1
    fi
    if (( SECONDS - started >= phase_limit )); then
      k2s_log ERROR "Timed out after $((SECONDS - started)) s waiting for the Windows worker to $label (limit ${phase_limit} s)."
      return 1
    fi
    if (( SECONDS - last_report >= 300 )); then
      k2s_log INFO "Still waiting for the Windows worker to $label: $((SECONDS - started)) s elapsed, $((SECONDS - last_progress)) s since its K2s log last grew, reachable over SSH: $reachable."
      last_report=$SECONDS
    fi
    sleep 15
  done
}

# Polls for the marker JoinWorker.ps1 writes, reconnecting as needed while the worker's
# networking settles after a NIC rebind. See k2s_windows_worker_wait_for_script_result.
k2s_windows_worker_wait_for_join_result() {
  k2s_windows_worker_wait_for_script_result 'join the cluster' 'JoinWorker.ps1' "$(k2s_windows_worker_join_result_file)" \
    'Windows worker joined the cluster.' 'Joining the Windows worker reported:' "${1:-$SECONDS}"
}

# Mirrors lib/scripts/windows/worker/windows-host/Start.ps1. Installing the worker
# only registers the services; this is what creates the cbr0 l2 bridge and starts
# containerd, flanneld, kubelet and kubeproxy, so the node can become Ready.
k2s_windows_worker_start_result_file() { printf '%s' 'C:\ProgramData\K2s\StartWorker.result'; }

# Hook run by Start-WindowsWorkerNode right after the l2 bridge (cbr0) has been created, still
# before the long wait for the API server. If the new host vNIC ('vEthernet (<NIC>)') did not
# take over the worker's address, set it again. It runs inside StartWorker.ps1 and reads
# the $global:K2sWorker* values defined there.
k2s_windows_worker_address_hook_script() {
  cat <<'POWERSHELL'
$workerIp = $global:K2sWorkerIp
$gateway = $global:K2sWorkerGateway
# The alias captured at start can already be a host vNIC ('vEthernet (Ethernet)') from an
# earlier start, so resolve the underlying adapter the l2 bridge is built on instead.
$nic = $null
try { $nic = Get-L2BridgeName } catch { Write-Log "Could not resolve the l2 bridge adapter name: $_" }
if (-not $nic) { $nic = $global:K2sWorkerNicAlias }
if (-not $workerIp -or -not $nic) { return }
$vnic = 'vEthernet (' + $nic + ')'
$address = Get-NetIPAddress -IPAddress $workerIp -AddressFamily IPv4 -ErrorAction SilentlyContinue | Select-Object -First 1
if ($address) {
    Write-Log "The worker address $workerIp is on '$($address.InterfaceAlias)' after the l2 bridge was created."
    return
}
if (-not (Get-NetAdapter -Name $vnic -ErrorAction SilentlyContinue)) {
    Write-Log "[WARNING] The worker address $workerIp is missing and there is no adapter '$vnic' to restore it on."
    return
}
Write-Log "[WARNING] '$vnic' lost the worker address $workerIp after the l2 bridge was created; setting it statically."
netsh interface ip set address ('name=' + $vnic) source=static ('addr=' + $workerIp) mask=255.255.255.0 ('gateway=' + $gateway) gwmetric=1 | Out-String | Write-Log
netsh interface ip set dnsservers ('name=' + $vnic) source=static ('address=' + $gateway) validate=no | Out-String | Write-Log
for ($attempt = 0; $attempt -lt 60; $attempt++) {
    $restored = Get-NetIPAddress -IPAddress $workerIp -AddressFamily IPv4 -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($restored -and $restored.AddressState -eq 'Preferred') { break }
    Start-Sleep -Milliseconds 500
}
POWERSHELL
}

k2s_windows_worker_start_node() {
  local start_script gateway result_file worker_ip subnet_prefix
  gateway=$(k2s_windows_worker_gateway) || return 1
  subnet_prefix="${gateway%.*}.0/24"
  worker_ip=$(k2s_windows_worker_ip) || return 1
  result_file=$(k2s_windows_worker_start_result_file)
  start_script=$(mktemp)
  cat > "$start_script" <<EOF
Import-Module 'C:\\k2s\\lib\\modules\\windows\\infra\\k2s.infra.module\\k2s.infra.module.psm1' -Force
Import-Module 'C:\\k2s\\lib\\modules\\windows\\node\\k2s.node.module\\k2s.node.module.psm1' -Force
Import-Module 'C:\\k2s\\lib\\modules\\windows\\cluster\\k2s.cluster.module\\k2s.cluster.module.psm1' -Force

# -ShowLogs mirrors every Write-Log to the console. The script runs over SSH, so this
# is what makes the worker's progress visible in the host log as it happens, instead
# of only in the worker's own log file.
Initialize-Logging -ShowLogs

# Mirror lib/scripts/windows/worker/windows-host/Install.ps1: the Windows node
# modules are written and tested against 'Continue'. Forcing 'Stop' here turns
# their benign non-terminating errors into fatal ones.
\$ErrorActionPreference = 'Continue'
\$ProgressPreference = 'SilentlyContinue'

Set-Location (Get-KubePath)

# sshd caches its environment block, so a new SSH session does not pick up the PATH the
# join wrote to the registry. Re-apply it; Update-SystemPath de-duplicates.
Set-EnvVars

\$workerNodeStartParams = @{
    PodSubnetworkNumber = '1'
    DnsServers          = '$gateway'
    SkipHeaderDisplay   = \$true
    AdditionalHooksDir  = 'C:\\ProgramData\\K2s\\hooks'
}

# The l2 bridge moves the NIC's IP configuration to a new host vNIC. With a DHCP lease the
# vNIC has to win a fresh DHCP exchange, and that was observed to stall (DISCOVER/OFFER, but
# never a REQUEST), leaving the worker without any network. The address is reserved on the
# host (libvirt maps the worker's MAC to it), so make it static first: a static configuration
# migrates with the NIC and needs no DHCP. netsh changes DHCP to static in place, so the SSH
# session running this script survives.
\$global:K2sWorkerIp = '$worker_ip'
\$global:K2sWorkerGateway = '$gateway'
\$global:K2sWorkerNicAlias = ''
\$workerAddress = Get-NetIPAddress -IPAddress \$global:K2sWorkerIp -AddressFamily IPv4 -ErrorAction SilentlyContinue | Select-Object -First 1
if (\$workerAddress) {
    \$global:K2sWorkerNicAlias = \$workerAddress.InterfaceAlias
    if (\$workerAddress.PrefixOrigin -ne 'Manual') {
        Write-Log "Making the DHCP address \$global:K2sWorkerIp of '\$global:K2sWorkerNicAlias' static before the l2 bridge is created."
        netsh interface ip set address ('name=' + \$global:K2sWorkerNicAlias) source=static ('addr=' + \$global:K2sWorkerIp) mask=255.255.255.0 ('gateway=' + \$global:K2sWorkerGateway) gwmetric=1 | Out-String | Write-Log
        netsh interface ip set dnsservers ('name=' + \$global:K2sWorkerNicAlias) source=static ('address=' + \$global:K2sWorkerGateway) validate=no | Out-String | Write-Log
        # A static IPv4 address is 'Tentative' for about three seconds (duplicate address detection)
        # and has no on-link route until it is 'Preferred'. The steps that follow look that route up
        # (Get-ControlPlaneRouteInterfaceIndex) and fail without it, so wait for it.
        \$workerAddressReady = \$false
        for (\$attempt = 0; \$attempt -lt 120 -and -not \$workerAddressReady; \$attempt++) {
            \$readyAddress = Get-NetIPAddress -IPAddress \$global:K2sWorkerIp -AddressFamily IPv4 -ErrorAction SilentlyContinue | Select-Object -First 1
            if (\$readyAddress -and \$readyAddress.AddressState -eq 'Preferred' -and \$readyAddress.PrefixOrigin -eq 'Manual') {
                \$workerAddressReady = @(Get-NetRoute -PolicyStore ActiveStore -ErrorAction SilentlyContinue | Where-Object { \$_.DestinationPrefix -eq '$subnet_prefix' -and \$_.NextHop -eq '0.0.0.0' -and \$_.InterfaceIndex -eq \$readyAddress.InterfaceIndex }).Count -gt 0
            }
            if (-not \$workerAddressReady) { Start-Sleep -Milliseconds 500 }
        }
        if (\$workerAddressReady) { Write-Log "The static address \$global:K2sWorkerIp is preferred and its on-link route $subnet_prefix is active." }
        else { Write-Log "[WARNING] The static address \$global:K2sWorkerIp did not become preferred within 60 seconds." }
    }
}
else {
    Write-Log "[WARNING] No IPv4 address \$global:K2sWorkerIp found on the worker; leaving its network configuration unchanged."
}

# Creating the cbr0 l2 bridge rebinds the worker's only NIC and drops the SSH session
# running this script, while the script itself keeps going. Record the outcome so the
# host can pick it up after reconnecting instead of depending on the SSH exit status.
try {
    # Mirror lib/scripts/control-plane/Start.ps1. A failed or forced stop skips
    # Stop-WindowsWorkerNodeOnWindowsHost, so drop the cbr0 listen address it would remove;
    # it cannot be bound until the l2 bridge exists and is added back afterwards.
    Remove-WinDnsProxyListenAddress -IpAddress (Get-ConfiguredClusterCIDRNextHop -PodSubnetworkNumber '1')
    Start-WinDnsProxy
    Start-WindowsWorkerNodeOnWindowsHost @workerNodeStartParams
    'OK' | Set-Content -Path '$result_file' -Encoding ascii
}
catch {
    "FAILED: \$_" | Set-Content -Path '$result_file' -Encoding ascii
    throw
}
EOF
  scp -i "$(k2s_ssh_private_key)" -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile="$(k2s_windows_worker_known_hosts)" -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=4 "$start_script" "remote@$(k2s_windows_worker_ip):C:/ProgramData/K2s/StartWorker.ps1"
  local result=$?; rm -f "$start_script"; (( result == 0 )) || return "$result"
  local hook_script result
  hook_script=$(mktemp)
  k2s_windows_worker_address_hook_script > "$hook_script"
  k2s_windows_worker_ssh "powershell.exe -NoProfile -Command \"New-Item -ItemType Directory -Path 'C:\ProgramData\K2s\hooks' -Force | Out-Null\"" || { rm -f "$hook_script"; return 1; }
  scp -i "$(k2s_ssh_private_key)" -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile="$(k2s_windows_worker_known_hosts)" -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=4 "$hook_script" "remote@$(k2s_windows_worker_ip):C:/ProgramData/K2s/hooks/EnsureWorkerAddress.BeforeStartK8sNetwork.ps1"
  result=$?; rm -f "$hook_script"; (( result == 0 )) || return "$result"
  # The worker disk persists across stop/start, so remove any previous result before launching.
  k2s_windows_worker_ssh "powershell.exe -NoProfile -Command \"if (Test-Path '$result_file') { Remove-Item -Path '$result_file' -Force -ErrorAction Stop }\"" || return 1
  # A transport error (255) is ambiguous because the worker may have disconnected after
  # starting the script; poll its marker in that case, but propagate definitive remote errors.
  # The phase deadline starts here, so it also bounds this initial SSH execution.
  local phase_started=$SECONDS
  k2s_windows_worker_run_script StartWorker.ps1 "${K2S_WINDOWS_WORKER_PHASE_TIMEOUT_SECONDS:-3600}"
  local result=$?
  if (( result == 124 || result == 137 )); then
    k2s_log ERROR "Timed out after $((SECONDS - phase_started)) s waiting for the Windows worker start script."
    return 1
  fi
  if (( result != 0 && result != 255 )); then
    k2s_log ERROR "Windows worker start script exited with status $result."
    return "$result"
  fi
  (( result != 255 )) || k2s_windows_worker_log_dropped_session
  k2s_windows_worker_wait_for_start_result "$phase_started"
}

# Polls for the marker StartWorker.ps1 writes, reconnecting as needed while the worker's
# networking settles after the l2 bridge is created. See k2s_windows_worker_wait_for_script_result
# for why the limits are this generous.
k2s_windows_worker_wait_for_start_result() {
  k2s_windows_worker_wait_for_script_result 'start its Kubernetes services' 'StartWorker.ps1' "$(k2s_windows_worker_start_result_file)" \
    'Kubernetes services started on the Windows worker.' 'Starting Kubernetes services on the Windows worker reported:' "${1:-$SECONDS}"
}

k2s_windows_worker_stop_result_file() { printf '%s' 'C:\ProgramData\K2s\StopWorker.result'; }

# Mirrors lib/scripts/windows/worker/windows-host/Stop.ps1: stops the K2s services and removes
# the dnsproxy listen address, the l2 bridge, routes and VFP rules before the VM is shut down.
k2s_windows_worker_stop_node() {
  local stop_script result_file timeout_seconds=300 step_timeout_seconds=30 deadline
  deadline=$((SECONDS + timeout_seconds))
  result_file=$(k2s_windows_worker_stop_result_file)
  stop_script=$(mktemp)
  cat > "$stop_script" <<EOF
Import-Module 'C:\\k2s\\lib\\modules\\windows\\infra\\k2s.infra.module\\k2s.infra.module.psm1' -Force
Import-Module 'C:\\k2s\\lib\\modules\\windows\\node\\k2s.node.module\\k2s.node.module.psm1' -Force
Import-Module 'C:\\k2s\\lib\\modules\\windows\\cluster\\k2s.cluster.module\\k2s.cluster.module.psm1' -Force

Initialize-Logging -ShowLogs

# The Windows node modules are written and tested against 'Continue'; see StartWorker.ps1.
\$ErrorActionPreference = 'Continue'
\$ProgressPreference = 'SilentlyContinue'

Set-Location (Get-KubePath)
Set-EnvVars

# Removing the l2 bridge rebinds the worker's only NIC and can drop this SSH session,
# so the host reads the outcome from the result file.
try {
    Stop-WindowsWorkerNodeOnWindowsHost -PodSubnetworkNumber '1' -SkipHeaderDisplay
    'OK' | Set-Content -Path '$result_file' -Encoding ascii
}
catch {
    "FAILED: \$_" | Set-Content -Path '$result_file' -Encoding ascii
    throw
}
EOF
  timeout --kill-after=5 "$step_timeout_seconds" scp -i "$(k2s_ssh_private_key)" -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile="$(k2s_windows_worker_known_hosts)" -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=4 "$stop_script" "remote@$(k2s_windows_worker_ip):C:/ProgramData/K2s/StopWorker.ps1"
  local result=$?; rm -f "$stop_script"; (( result == 0 )) || return "$result"
  k2s_windows_worker_ssh_within "$step_timeout_seconds" "powershell.exe -NoProfile -Command \"if (Test-Path '$result_file') { Remove-Item -Path '$result_file' -Force -ErrorAction Stop }\"" || return 1
  k2s_log INFO 'Stopping Kubernetes services on the Windows worker.'
  # The steps above are bounded well below the deadline. The script leaves time for one result
  # check (its timeout plus the 5s kill delay), so an OK written before a hung session is still read.
  # 255 (dropped connection) and 124 (time limit) are ambiguous; the result file decides.
  local result_check_reserve_seconds=$((step_timeout_seconds + 5))
  k2s_windows_worker_run_script StopWorker.ps1 $((deadline - SECONDS - result_check_reserve_seconds))
  result=$?
  if (( result != 0 && result != 124 && result != 255 )); then
    k2s_log ERROR "Windows worker stop script exited with status $result."
    return "$result"
  fi
  (( result != 255 )) || k2s_windows_worker_log_dropped_session
  k2s_windows_worker_wait_for_result "$result_file" "$deadline" stop
}

# Polls for the marker the start or stop script writes, reconnecting as needed while the
# worker's networking settles after the l2 bridge is created or removed.
k2s_windows_worker_wait_for_result() {
  local result_file="$1" deadline="$2" operation="$3" outcome completed remaining
  case "$operation" in
    start) completed='started' ;;
    stop) completed='stopped' ;;
    *) k2s_log ERROR "Unknown Windows worker operation '$operation'."; return 1 ;;
  esac
  while :; do
    remaining=$((deadline - SECONDS))
    if (( remaining <= 0 )); then
      k2s_log ERROR "Timed out waiting for the Windows worker to report the result of its $operation."
      return 1
    fi
    outcome=$(k2s_windows_worker_ssh_within "$remaining" "powershell.exe -NoProfile -Command \"if (Test-Path '$result_file') { Get-Content -Path '$result_file' -Raw }\"" 2>/dev/null | tr -d '\r\n')
    case "$outcome" in
      OK)
        k2s_log INFO "Kubernetes services $completed on the Windows worker."
        return 0
        ;;
      FAILED*)
        k2s_log ERROR "The Windows worker $operation of Kubernetes services reported: $outcome"
        return 1
        ;;
    esac
    sleep 15
  done
}

# Without an argument, install timeouts apply (20 min to register, 10 min to become Ready).
# With a timeout in seconds, one deadline covers both.
k2s_windows_worker_wait_for_node() {
  local timeout_seconds="${1:-}" node_name deadline ready_seconds=600
  node_name=$(k2s_windows_worker_node_name) || return 1
  [[ -n "$node_name" ]] || { k2s_log ERROR 'Could not determine the Windows worker computer name.'; return 1; }
  k2s_log INFO "Waiting for the Windows worker to register as Kubernetes node '$node_name'."
  deadline=$((SECONDS + ${timeout_seconds:-1200}))
  while ! k2s_kubectl get node "$node_name" --request-timeout="$(k2s_kubectl_poll_timeout "$deadline")" >/dev/null 2>&1; do
    (( SECONDS < deadline )) || { k2s_log ERROR "Timed out waiting for the Windows worker Kubernetes node '$node_name'."; return 1; }
    sleep 10
  done
  if [[ -n "$timeout_seconds" ]]; then
    ready_seconds=$((deadline - SECONDS))
    if (( ready_seconds <= 0 )); then
      k2s_log ERROR "Timed out waiting for Kubernetes node '$node_name' to be Ready."
      return 1
    fi
  fi
  k2s_log INFO "Waiting for Kubernetes node '$node_name' to be Ready (${ready_seconds}s remaining)."
  k2s_kubectl_within "$ready_seconds" wait --for=condition=Ready "node/$node_name" --timeout="${ready_seconds}s"
}

# Device models of the worker. The defaults (emulated e1000 NIC, SATA disk) work with every
# Windows image because Windows ships the drivers. virtio is much cheaper to emulate, which
# matters under nested virtualization (the guest was observed spending ~40% of its CPU on
# interrupts), but it only boots/networks if the image was built with the virtio drivers
# (see -VirtioDrivers in windows-provisioning.module.psm1). Hence opt-in:
#   K2S_WINDOWS_WORKER_NIC_MODEL = e1000 (default) | e1000e | virtio
#   K2S_WINDOWS_WORKER_DISK_BUS  = sata (default) | virtio
k2s_windows_worker_nic_model() {
  local model=${K2S_WINDOWS_WORKER_NIC_MODEL:-e1000}
  case "$model" in
    e1000|e1000e|virtio) printf '%s' "$model" ;;
    *) k2s_log_prereq_failure "Invalid K2S_WINDOWS_WORKER_NIC_MODEL '$model'. Use e1000, e1000e or virtio."; return 2 ;;
  esac
}

k2s_windows_worker_disk_bus() {
  local bus=${K2S_WINDOWS_WORKER_DISK_BUS:-sata}
  case "$bus" in
    sata|virtio) printf '%s' "$bus" ;;
    *) k2s_log_prereq_failure "Invalid K2S_WINDOWS_WORKER_DISK_BUS '$bus'. Use sata or virtio."; return 2 ;;
  esac
}

k2s_windows_worker_define() {
  local disk="$1" memory_mb domain_xml boot_mode firmware variables nvram firmware_xml nic_model disk_bus disk_dev cpu_features
  memory_mb=$(k2s_windows_worker_memory_mb) || return $?
  nic_model=$(k2s_windows_worker_nic_model) || return $?
  disk_bus=$(k2s_windows_worker_disk_bus) || return $?
  disk_dev=sda
  [[ "$disk_bus" == virtio ]] && disk_dev=vda
  boot_mode=$(k2s_windows_worker_detect_boot_mode "$disk") || return $?
  firmware_xml=''
  if [[ "$boot_mode" == uefi ]]; then
    firmware=/usr/share/OVMF/OVMF_CODE_4M.fd
    variables=/usr/share/OVMF/OVMF_VARS_4M.fd
    [[ -r "$firmware" && -r "$variables" ]] || { k2s_log ERROR 'UEFI boot requires standard OVMF firmware and variables from the ovmf package.'; return 1; }
    nvram="/var/lib/libvirt/qemu/nvram/${K2S_WINDOWS_WORKER_NAME}_VARS.fd"
    firmware_xml="<loader readonly='yes' secure='no' type='pflash'>$firmware</loader><nvram template='$variables'>$nvram</nvram>"
  fi
  # The worker only runs process-isolated Windows containers and never needs a hypervisor of its
  # own. If the guest sees svm/vmx and its image has the Hyper-V role, Windows starts Hyper-V and
  # runs as a third nesting level (VMI -> KVM -> Hyper-V), which is far slower than two. Hide the
  # extensions unless explicitly asked not to.
  cpu_features="<feature policy='disable' name='svm'/><feature policy='disable' name='vmx'/>"
  [[ "${K2S_WINDOWS_WORKER_EXPOSE_VIRTUALIZATION:-false}" == true ]] && cpu_features=''
  domain_xml=$(mktemp)
  # Enlightenments: reset, frequencies, tlbflush and ipi are paravirtual TLB shootdowns/IPIs and
  # TSC/APIC frequency reporting, which avoid VM exits that are especially expensive when nested.
  # Timers: rtc catchup and pit delay are libvirt's recommended Windows settings and avoid lost-tick
  # compensation storms; hypervclock stays the preferred clocksource.
  cat > "$domain_xml" <<EOF
<domain type='kvm'>
  <name>$K2S_WINDOWS_WORKER_NAME</name>
  <memory unit='MiB'>$memory_mb</memory>
  <currentMemory unit='MiB'>$memory_mb</currentMemory>
  <vcpu placement='static'>$K2S_WORKER_CPU_COUNT</vcpu>
  <os><type arch='x86_64' machine='q35'>hvm</type>$firmware_xml<boot dev='hd'/></os>
  <features>
    <acpi/><apic/>
    <hyperv mode='custom'>
      <relaxed state='on'/><vapic state='on'/><spinlocks state='on' retries='8191'/><vpindex state='on'/>
      <runtime state='on'/><synic state='on'/><stimer state='on'/><reset state='on'/>
      <frequencies state='on'/><tlbflush state='on'/><ipi state='on'/>
    </hyperv>
  </features>
  <cpu mode='host-passthrough' check='none'>$cpu_features</cpu>
  <clock offset='utc'>
    <timer name='rtc' tickpolicy='catchup'/>
    <timer name='pit' tickpolicy='delay'/>
    <timer name='hpet' present='no'/>
    <timer name='hypervclock' present='yes'/>
  </clock>
  <devices>
    <disk type='file' device='disk'>
      <driver name='qemu' type='qcow2' discard='unmap'/>
      <source file='$disk'/>
      <target dev='$disk_dev' bus='$disk_bus'/>
    </disk>
    <interface type='network'>
      <mac address='$K2S_WINDOWS_WORKER_MAC'/>
      <source network='$K2S_WINDOWS_WORKER_NETWORK'/>
      <model type='$nic_model'/>
    </interface>
    <serial type='pty'/>
    <console type='pty'/>
    <graphics type='vnc' autoport='yes' listen='127.0.0.1'><listen type='address' address='127.0.0.1'/></graphics>
    <video><model type='vga' vram='16384' heads='1' primary='yes'/></video>
    <rng model='virtio'><backend model='random'>/dev/urandom</backend></rng>
    <memballoon model='virtio'/>
  </devices>
</domain>
EOF
  virsh define "$domain_xml"; local result=$?; rm -f "$domain_xml"; return "$result"
}

k2s_windows_worker_write_state() {
  local disk="$1" state gateway worker_ip
  state=$(k2s_windows_worker_state_file)
  gateway=$(k2s_windows_worker_gateway) || return 1
  worker_ip=$(k2s_windows_worker_ip) || return 1
  jq -n --arg name "$K2S_WINDOWS_WORKER_NAME" --arg network "$K2S_WINDOWS_WORKER_NETWORK" --arg ip "$worker_ip" --arg mac "$K2S_WINDOWS_WORKER_MAC" --arg disk "$disk" --arg proxy "http://$gateway:8181" '{name:$name,network:$network,ip:$ip,mac:$mac,disk:$disk,proxy:$proxy}' > "$state"
  chmod 600 "$state"
}

k2s_windows_worker_provision() {
  k2s_log INFO "Creating libvirt network '$K2S_WINDOWS_WORKER_NETWORK' on bridge '$K2S_WINDOWS_WORKER_BRIDGE'."
  k2s_windows_worker_network_create || return 1
  local disk
  disk=$(k2s_windows_worker_prepare_image) || return $?
  k2s_log INFO "Defining libvirt domain '$K2S_WINDOWS_WORKER_NAME' with ${K2S_WORKER_CPU_COUNT} vCPUs."
  k2s_windows_worker_define "$disk" || return 1
  k2s_windows_worker_write_state "$disk" || return 1
  k2s_log INFO "Starting the Windows worker and waiting for SSH on $(k2s_windows_worker_ip)."
  virsh start "$K2S_WINDOWS_WORKER_NAME" || return 1
  k2s_windows_worker_wait_for_ssh || return $?
  k2s_windows_worker_sync_clock || return $?
  k2s_windows_worker_ensure_license || return $?
  k2s_windows_worker_copy_runtime || return $?
  k2s_windows_worker_trust_zscaler_root || return $?
  k2s_windows_worker_copy_kubeconfig || return $?
  k2s_log INFO 'Joining the Windows worker to the cluster.'
  k2s_windows_worker_join_cluster || { k2s_log ERROR 'Joining the Windows worker failed.'; k2s_windows_worker_collect_logs; return 1; }
  k2s_log INFO 'Starting Kubernetes services on the Windows worker.'
  k2s_windows_worker_start_node || { k2s_log ERROR 'Starting the Windows worker node failed.'; k2s_windows_worker_collect_logs; return 1; }
  k2s_windows_worker_wait_for_node || { k2s_log ERROR 'The Windows worker did not become a ready Kubernetes node.'; k2s_windows_worker_diagnose_node; k2s_windows_worker_collect_logs; return 1; }
  k2s_log INFO 'Managed Windows worker is reachable through SSH and joined to the Kubernetes cluster.'
}

# Propagates the host no-proxy list (comma-separated, e.g. from proxy.conf) to the Windows worker.
# The worker always uses the host's k2s-httpproxy (http://<kubeSwitch>:8181), so only NO_PROXY of
# its nssm services changes. Services whose environment changed are restarted if running.
k2s_windows_worker_update_no_proxy() {
  local no_proxy=$1 update_script entry pattern='^[][A-Za-z0-9*._:/-]+$'
  local -a entries=()
  IFS=',' read -r -a entries <<<"$no_proxy"
  for entry in "${entries[@]}"; do
    [[ -z $entry || $entry =~ $pattern ]] || { k2s_log ERROR "Invalid no-proxy entry: $entry"; return 2; }
  done
  update_script=$(mktemp)
  cat > "$update_script" <<EOF
Import-Module 'C:\\k2s\\lib\\modules\\windows\\infra\\k2s.infra.module\\k2s.infra.module.psm1' -Force
Import-Module 'C:\\k2s\\lib\\modules\\windows\\node\\k2s.node.module\\k2s.node.module.psm1' -Force
Initialize-Logging -ShowLogs
\$ErrorActionPreference = 'Stop'

\$hostNoProxy = '$no_proxy' -split ',' | ForEach-Object { \$_.Trim() } | Where-Object { \$_ }
\$noProxy = (@(Get-K2sHosts) + @(\$hostNoProxy) | Select-Object -Unique) -join ','
\$changed = @()
foreach (\$service in @('containerd', 'kubelet', 'kubeproxy', 'flanneld')) {
    \$key = "HKLM:\\SYSTEM\\CurrentControlSet\\Services\\\$service\\Parameters"
    if (!(Test-Path \$key)) { continue }
    \$current = @((Get-ItemProperty -Path \$key -Name AppEnvironmentExtra -ErrorAction SilentlyContinue).AppEnvironmentExtra)
    \$updated = @(\$current | Where-Object { \$_ -and \$_ -notmatch '^NO_PROXY=' }) + "NO_PROXY=\$noProxy"
    if ((\$current -join "\`n") -ceq (\$updated -join "\`n")) { continue }
    Set-ItemProperty -Path \$key -Name AppEnvironmentExtra -Value ([string[]]\$updated) -Type MultiString
    Write-Log "[Proxy] Updated NO_PROXY of service '\$service'"
    \$changed += \$service
}

# Only containerd and kubelet reach destinations outside the cluster; kube-proxy and flanneld
# pick up the new environment at their next restart without disrupting pod networking now.
\$restart = @(@('kubelet', 'containerd') | Where-Object { \$changed -contains \$_ -and (Get-Service -Name \$_ -ErrorAction SilentlyContinue).Status -eq 'Running' })
if ('containerd' -in \$restart -and 'kubelet' -notin \$restart -and (Get-Service -Name kubelet -ErrorAction SilentlyContinue).Status -eq 'Running') {
    \$restart = @('kubelet') + \$restart
}
if ('kubelet' -in \$restart -and (Get-Service -Name kubeproxy -ErrorAction SilentlyContinue).Status -eq 'Running') {
    \$restart = @('kubeproxy') + \$restart
}
# Services stopped by a failed earlier run stay recorded until they have been started again,
# so repeating the proxy command restores them even though their environment is up to date.
\$pendingFile = 'C:\\ProgramData\\K2s\\UpdateNoProxy.pending'
if (Test-Path \$pendingFile) {
    \$restart = @(@(Get-Content -Path \$pendingFile | Where-Object { \$_ }) + \$restart | Select-Object -Unique)
}
if (\$restart.Count -gt 0) { Set-Content -Path \$pendingFile -Value \$restart }
foreach (\$service in \$restart) { Stop-Service -Name \$service -Force }
[array]::Reverse(\$restart)
foreach (\$service in \$restart) { Start-Service -Name \$service; Write-Log "[Proxy] Restarted service '\$service'" }
Remove-Item -Path \$pendingFile -Force -ErrorAction SilentlyContinue
EOF
  scp -i "$(k2s_ssh_private_key)" -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile="$(k2s_windows_worker_known_hosts)" -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=4 "$update_script" "remote@$(k2s_windows_worker_ip):C:/ProgramData/K2s/UpdateNoProxy.ps1"
  local result=$?; rm -f "$update_script"; (( result == 0 )) || return "$result"
  k2s_windows_worker_run_script UpdateNoProxy.ps1
}

k2s_windows_worker_start() {
  k2s_windows_worker_compact_recover_domain || return $?
  virsh net-start "$K2S_WINDOWS_WORKER_NETWORK" 2>/dev/null || true
  k2s_windows_worker_allow_pod_forwarding || return $?
  virsh start "$K2S_WINDOWS_WORKER_NAME" 2>/dev/null || true
  k2s_windows_worker_wait_for_ssh || return $?
  k2s_windows_worker_sync_clock || return $?
  k2s_windows_worker_ensure_license || return $?
  # Applies proxy override changes made while the worker was stopped.
  k2s_windows_worker_update_no_proxy "$(k2s_proxy_config_no_proxy)" || k2s_log WARN '[Proxy] Could not update the no-proxy list of the Windows worker.'
  k2s_windows_worker_start_node || return $?
  local ready_timeout_seconds=300
  if ! k2s_windows_worker_wait_for_node "$ready_timeout_seconds"; then
    k2s_log ERROR "The Windows worker node did not become Ready within ${ready_timeout_seconds}s."
    k2s_windows_worker_diagnose_node
    return 1
  fi
}
# Used by k2s stop. Best effort like the Windows host: the VM is shut down even if
# stopping the services fails.
k2s_windows_worker_stop_gracefully() {
  local state
  state=$(k2s_windows_worker_domain_state) || return 0
  if [[ "$state" == running ]]; then
    k2s_windows_worker_stop_node || k2s_log WARN 'Stopping the Kubernetes services on the Windows worker failed; shutting the VM down anyway.'
  fi
  k2s_windows_worker_stop
}

k2s_windows_worker_stop() {
  local deadline=$((SECONDS + 120)) state
  state=$(k2s_windows_worker_domain_state) || return 0
  [[ "$state" == 'shut off' ]] && return 0
  # Windows ignores the ACPI power button (virsh shutdown) without a logged-on user, so ask it over SSH first.
  k2s_windows_worker_ssh 'shutdown.exe /s /t 0 /f' >/dev/null 2>&1 || true
  virsh shutdown "$K2S_WINDOWS_WORKER_NAME" 2>/dev/null || true
  while :; do
    state=$(k2s_windows_worker_domain_state || true)
    [[ "$state" == 'shut off' ]] && return 0
    if (( SECONDS >= deadline )); then
      k2s_log WARN 'Windows worker did not shut down within 120 seconds; forcing termination.'
      virsh destroy "$K2S_WINDOWS_WORKER_NAME" 2>/dev/null || return 1
      return 0
    fi
    sleep 2
  done
}

k2s_windows_worker_domain_state() { LC_ALL=C virsh domstate "$K2S_WINDOWS_WORKER_NAME" 2>/dev/null; }

k2s_windows_worker_compact_domain_file() { printf '%s/windows-worker-domain.compact.xml' "$K2S_CONFIG_DIR"; }
k2s_windows_worker_compact_autostart_file() { printf '%s/windows-worker-domain.compact.autostart' "$K2S_CONFIG_DIR"; }

k2s_windows_worker_compact_recover_domain() {
  local domain_file autostart_file autostart
  domain_file=$(k2s_windows_worker_compact_domain_file)
  autostart_file=$(k2s_windows_worker_compact_autostart_file)
  [[ -f "$domain_file" ]] || return 0

  if ! virsh domstate "$K2S_WINDOWS_WORKER_NAME" >/dev/null 2>&1; then
    virsh define "$domain_file" || {
      k2s_log ERROR 'Cannot recover the Windows worker domain definition from an interrupted compaction.'
      return 1
    }
  fi
  autostart=$(cat "$autostart_file" 2>/dev/null || printf 'disable')
  case "$autostart" in
    enable) virsh autostart "$K2S_WINDOWS_WORKER_NAME" || return 1 ;;
    disable) virsh autostart "$K2S_WINDOWS_WORKER_NAME" --disable || return 1 ;;
    *)
      k2s_log ERROR 'The saved Windows worker autostart setting is invalid; refusing to discard recovery data.'
      return 1
      ;;
  esac
  rm -f -- "$domain_file" "$autostart_file" || {
    k2s_log ERROR 'Cannot remove the recovered Windows worker domain metadata.'
    return 1
  }
}

k2s_windows_worker_disk() {
  local state disk
  state=$(k2s_windows_worker_state_file)
  [[ -f "$state" ]] || { k2s_log ERROR "No managed Windows worker is installed ($state not found)."; return 2; }
  disk=$(jq -er '.disk' "$state") || { k2s_log ERROR "Cannot read the Windows worker disk from $state."; return 1; }
  printf '%s\n' "$disk"
}

# The domain uses discard='unmap', so blocks that Windows trims are released in
# the QCOW2 overlay before k2s_windows_worker_compact_disk rewrites it.
k2s_windows_worker_trim() {
  k2s_windows_worker_ssh 'powershell.exe -NoProfile -Command "Optimize-Volume -DriveLetter C -ReTrim"'
}

k2s_windows_worker_disk_usage() { du -B1 -- "$1" | cut -f1; }

k2s_windows_worker_format_gb() { awk -v bytes="$1" 'BEGIN { printf "%.2f", bytes / 1073741824 }'; }

# Runs before the cluster is stopped. -U reads the image even while the running
# worker holds its lock.
k2s_windows_worker_compact_preflight() {
  local disk="$1" info snapshots usage available
  [[ -f "$disk" ]] || { k2s_log ERROR "Windows worker disk not found: $disk"; return 1; }
  info=$(qemu-img info -U --output=json "$disk") || { k2s_log ERROR "Cannot inspect the Windows worker disk: $disk"; return 1; }
  snapshots=$(virsh snapshot-list --name "$K2S_WINDOWS_WORKER_NAME") || { k2s_log ERROR "Cannot list the snapshots of $K2S_WINDOWS_WORKER_NAME."; return 1; }
  if [[ -n "${snapshots//[[:space:]]/}" ]] || [[ $(jq '.snapshots // [] | length' <<< "$info") != 0 ]]; then
    k2s_log ERROR "The Windows worker has snapshots that the compaction would discard. Remove them first: virsh snapshot-list $K2S_WINDOWS_WORKER_NAME"
    return 1
  fi
  # A copy left behind by an interrupted run must not count against the free space.
  rm -f -- "$disk.compact" || { k2s_log ERROR "Cannot remove the stale copy $disk.compact."; return 1; }
  usage=$(k2s_windows_worker_disk_usage "$disk") || return 1
  available=$(df --output=avail -B1 -- "$(dirname "$disk")" | tail -n 1) || return 1
  k2s_log INFO "Disk usage: $(k2s_windows_worker_format_gb "$usage") GB (free on host: $(k2s_windows_worker_format_gb "$available") GB)"
  if (( available < usage )); then
    k2s_log ERROR "Insufficient host disk space. Need at least $(k2s_windows_worker_format_gb "$usage") GB free next to $disk."
    return 1
  fi
}

k2s_windows_worker_compact_block_domain() {
  local active_domains domain_file autostart_file domain_temp autostart_temp autostart_info
  domain_file=$(k2s_windows_worker_compact_domain_file)
  autostart_file=$(k2s_windows_worker_compact_autostart_file)
  domain_temp=$(mktemp "$K2S_CONFIG_DIR/.windows-worker-domain.XXXXXX") || return 1
  autostart_temp=$(mktemp "$K2S_CONFIG_DIR/.windows-worker-autostart.XXXXXX") || {
    rm -f -- "$domain_temp"
    return 1
  }
  autostart_info=$(LC_ALL=C virsh dominfo "$K2S_WINDOWS_WORKER_NAME") || {
    rm -f -- "$domain_temp" "$autostart_temp"
    k2s_log ERROR 'Cannot read the Windows worker autostart setting.'
    return 1
  }
  autostart_info=$(sed -n 's/^Autostart:[[:space:]]*//p' <<< "$autostart_info")
  [[ "$autostart_info" == enable || "$autostart_info" == disable ]] || {
    rm -f -- "$domain_temp" "$autostart_temp"
    k2s_log ERROR 'Cannot determine the Windows worker autostart setting.'
    return 1
  }
  printf '%s\n' "$autostart_info" > "$autostart_temp" &&
    chmod 600 "$autostart_temp" &&
    mv -f -- "$autostart_temp" "$autostart_file" || {
      rm -f -- "$domain_temp" "$autostart_temp"
      return 1
    }
  virsh dumpxml --inactive "$K2S_WINDOWS_WORKER_NAME" > "$domain_temp" || {
    rm -f -- "$domain_temp"
    k2s_log ERROR "Cannot save the Windows worker domain definition."
    return 1
  }
  chmod 600 "$domain_temp" && mv -f -- "$domain_temp" "$domain_file" || {
    rm -f -- "$domain_temp"
    return 1
  }
  K2S_COMPACT_DOMAIN_XML="$domain_file"
  K2S_COMPACT_DOMAIN_UNDEFINED=true
  virsh undefine "$K2S_WINDOWS_WORKER_NAME" --keep-nvram || {
    k2s_log ERROR "Cannot prevent the Windows worker from starting during disk replacement."
    return 1
  }
  active_domains=$(virsh list --name) || {
    k2s_log ERROR 'Cannot verify that the Windows worker is stopped before compaction.'
    return 1
  }
  if grep -Fxq "$K2S_WINDOWS_WORKER_NAME" <<< "$active_domains"; then
    k2s_log ERROR 'The Windows worker started during compaction setup; refusing to replace its disk.'
    return 1
  fi
}

k2s_windows_worker_compact_restore_domain() {
  [[ -n "$K2S_COMPACT_DOMAIN_XML" ]] || return 0
  k2s_windows_worker_compact_recover_domain || return 1
  K2S_COMPACT_DOMAIN_XML=
  K2S_COMPACT_DOMAIN_UNDEFINED=false
}

# Rewrites the stopped worker's QCOW2 overlay without unused clusters. The
# overlay keeps its backing base image: with -B, qemu-img only copies the data
# that the overlay holds on top of it.
k2s_windows_worker_compact_disk() {
  local disk="$1" info backing backing_format size_before size_after usage_before usage_after saved temporary_disk
  local -a backing_args=()
  info=$(qemu-img info --output=json "$disk") || { k2s_log ERROR "Cannot open $disk; make sure no other process uses it."; return 1; }
  backing=$(jq -r '.["full-backing-filename"] // empty' <<< "$info")
  if [[ -n "$backing" ]]; then
    backing_format=$(jq -r '.["backing-filename-format"] // "qcow2"' <<< "$info")
    backing_args=(-B "$backing" -F "$backing_format")
  fi
  size_before=$(stat -c %s -- "$disk") || return 1
  usage_before=$(k2s_windows_worker_disk_usage "$disk") || return 1
  temporary_disk="$disk.compact"
  K2S_COMPACT_TEMPORARY_DISK="$temporary_disk"
  rm -f -- "$temporary_disk" || return 1
  k2s_windows_worker_compact_block_domain || return 1
  k2s_log INFO 'Rewriting the Windows worker disk without unused clusters (this may take several minutes).'
  # The umask keeps the copy private while it is written; the mode of the original is restored afterwards.
  (umask 077; exec qemu-img convert -f qcow2 -O qcow2 -o compat=1.1 "${backing_args[@]}" "$disk" "$temporary_disk") &
  K2S_COMPACT_CONVERT_PID=$!
  if ! wait "$K2S_COMPACT_CONVERT_PID"; then
    K2S_COMPACT_CONVERT_PID=
    k2s_log ERROR "Compacting $disk failed; the original disk is unchanged."
    return 1
  fi
  K2S_COMPACT_CONVERT_PID=
  if ! qemu-img check -q "$temporary_disk" || ! sync -- "$temporary_disk"; then
    k2s_log ERROR "Compacting $disk failed; the original disk is unchanged."
    return 1
  fi
  if ! chown --reference="$disk" "$temporary_disk" || ! chmod --reference="$disk" "$temporary_disk" || ! mv -f "$temporary_disk" "$disk"; then
    k2s_log ERROR "Replacing $disk with the compacted copy failed; the original disk is unchanged."
    return 1
  fi
  K2S_COMPACT_TEMPORARY_DISK=
  size_after=$(stat -c %s -- "$disk") || return 1
  usage_after=$(k2s_windows_worker_disk_usage "$disk") || return 1
  saved=$(( usage_before > usage_after ? usage_before - usage_after : 0 ))
  k2s_log INFO "File size:  before $(k2s_windows_worker_format_gb "$size_before") GB, after $(k2s_windows_worker_format_gb "$size_after") GB"
  k2s_log INFO "Disk usage: before $(k2s_windows_worker_format_gb "$usage_before") GB, after $(k2s_windows_worker_format_gb "$usage_after") GB, saved $(k2s_windows_worker_format_gb "$saved") GB"
  if ! k2s_show_logs; then
    printf 'File size:  before %s GB, after %s GB\nDisk usage: before %s GB, after %s GB, saved %s GB\n' \
      "$(k2s_windows_worker_format_gb "$size_before")" \
      "$(k2s_windows_worker_format_gb "$size_after")" \
      "$(k2s_windows_worker_format_gb "$usage_before")" \
      "$(k2s_windows_worker_format_gb "$usage_after")" \
      "$(k2s_windows_worker_format_gb "$saved")" >&"$K2S_LOG_STDOUT_FD"
  fi
}

k2s_windows_worker_remove() {
  local vm_dir
  vm_dir=$(k2s_windows_worker_vm_dir)
  ip route del "$(k2s_windows_worker_pod_subnet)" 2>/dev/null || true
  k2s_windows_worker_forward_rules_remove
  virsh destroy "$K2S_WINDOWS_WORKER_NAME" 2>/dev/null || true
  virsh undefine "$K2S_WINDOWS_WORKER_NAME" --remove-all-storage --nvram 2>/dev/null || true
  rm -f "$vm_dir/$K2S_WINDOWS_WORKER_NAME.qcow2" "/var/lib/libvirt/qemu/nvram/${K2S_WINDOWS_WORKER_NAME}_VARS.fd"
  rm -f -- "$(k2s_windows_worker_compact_domain_file)" "$(k2s_windows_worker_compact_autostart_file)"
  virsh net-destroy "$K2S_WINDOWS_WORKER_NETWORK" 2>/dev/null || true
  virsh net-undefine "$K2S_WINDOWS_WORKER_NETWORK" 2>/dev/null || true
  rm -f "$(k2s_windows_worker_state_file)"
}
