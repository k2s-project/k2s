#!/bin/bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

# configure-nvidia-crio.sh
#
# Configures CRI-O of a node for NVIDIA GPUs:
#   - enables CDI (device injection by the NVIDIA device plugin, DEVICE_LIST_STRATEGY=cdi-annotations)
#   - defines the 'nvidia' runtime handler that the RuntimeClass 'k2s-nvidia' refers to. The device plugin of
#     nodes with a native NVIDIA driver runs with that RuntimeClass, so that the NVIDIA container runtime
#     injects the driver libraries (NVML) into it.
#
# Requires the NVIDIA container toolkit (see install-nvidia-gpu-packages.sh). Usage: bash configure-nvidia-crio.sh
#
# Everything is written to one drop-in. CRI-O does not merge the definition of a runtime handler across files,
# so the script stops if another file already defines the 'nvidia' handler. A configuration that keeps CRI-O
# from starting is rolled back. An existing drop-in of that name that K2s did not write is not modified; the script
# stops instead. The CDI directories that CRI-O already uses are kept.

set -euo pipefail

# The locations can be overridden for tests; the defaults are the ones of a node.
CRIO_CONF_DIR="${K2S_CRIO_CONF_DIR:-/etc/crio}"
CDI_DIR="${K2S_CDI_DIR:-/etc/cdi}"
STATE_DIR="${K2S_GPU_STATE_DIR:-/var/lib/k2s-gpu}"
DROPIN_DIR="$CRIO_CONF_DIR/crio.conf.d"
DROPIN_FILE="$DROPIN_DIR/99-nvidia-gpu.conf"
CDI_SPEC="$CDI_DIR/nvidia.yaml"
DROPIN_MARKER="$STATE_DIR/crio-dropin"

log() { echo "[GpuCrio] $*"; }
fail() { echo "[GpuCrio] ERROR: $*" >&2; exit 1; }

first_executable() {
    local candidate
    for candidate in "$@"; do
        if [ -x "$candidate" ]; then
            echo "$candidate"
            return 0
        fi
    done
    return 1
}

runtime_path="$(command -v nvidia-container-runtime || true)"
[ -n "$runtime_path" ] || runtime_path="$(first_executable /usr/bin/nvidia-container-runtime /usr/local/nvidia/toolkit/nvidia-container-runtime || true)"
[ -n "$runtime_path" ] || fail 'nvidia-container-runtime was not found. Install the NVIDIA container toolkit first.'

# Without monitor_path CRI-O looks up 'conmon' in $PATH for this handler and refuses to start if it is not found there.
conmon_path="$(first_executable /usr/libexec/crio/conmon /usr/bin/conmon /usr/local/bin/conmon || true)"
[ -n "$conmon_path" ] || conmon_path="$(command -v conmon || true)"
[ -n "$conmon_path" ] || fail 'conmon was not found; it is needed as monitor_path of the nvidia runtime handler.'

conflicts=''
for file in "$CRIO_CONF_DIR/crio.conf" "$DROPIN_DIR"/*; do
    [ -f "$file" ] || continue
    [ "$file" = "$DROPIN_FILE" ] && continue
    if grep -qE '^[[:space:]]*\[crio\.runtime\.runtimes\.nvidia\]' "$file" 2>/dev/null; then
        conflicts="$conflicts $file"
    fi
done
[ -z "$conflicts" ] || fail "The nvidia runtime handler is already defined in:$conflicts. Remove it there; K2s writes it to $DROPIN_FILE."

# A drop-in of that name without K2s ownership record is the user's and may contain further settings.
if { [ -e "$DROPIN_FILE" ] || [ -L "$DROPIN_FILE" ]; } && [ ! -f "$DROPIN_MARKER" ]; then
    fail "$DROPIN_FILE already exists and was not written by K2s. It is left unchanged; move its settings to another file and remove it, then run this script again."
fi

# CDI spec of the toolkit. A spec that was already there is not ours and is not removed again on node removal.
sudo mkdir -p "$CDI_DIR"
sudo chmod 755 "$CDI_DIR"
if command -v nvidia-ctk >/dev/null 2>&1; then
    if { [ -e "$CDI_SPEC" ] || [ -L "$CDI_SPEC" ]; } && [ ! -f "$STATE_DIR/cdi-spec" ]; then
        log "Keeping existing CDI specification $CDI_SPEC"
    else
        sudo mkdir -p "$STATE_DIR"
        sudo touch "$STATE_DIR/cdi-spec"
        log "Generating the CDI specification $CDI_SPEC"
        if ! sudo nvidia-ctk cdi generate --output="$CDI_SPEC" 2>&1; then
            log 'WARNING: generating the CDI specification failed; the device plugin writes its own specification.'
        fi
    fi
fi

# CRI-O replaces the whole cdi_spec_dirs list of a lower-priority file, so the directories that are in effect are kept.
cdi_dirs=()
add_cdi_dir() {
    local dir
    for dir in "${cdi_dirs[@]}"; do
        [ "$dir" != "$1" ] || return 0
    done
    cdi_dirs+=("$1")
}
while IFS= read -r dir; do
    [ -z "$dir" ] || add_cdi_dir "${dir//\"/}"
done < <(sudo crio config 2>/dev/null \
    | awk '/^[[:space:]]*cdi_spec_dirs[[:space:]]*=/ {on=1} on {print} on && /\]/ {exit}' \
    | grep -o '"[^"]*"' || true)
add_cdi_dir "$CDI_DIR"
add_cdi_dir /var/run/cdi
cdi_spec_dirs=''
for dir in "${cdi_dirs[@]}"; do
    cdi_spec_dirs="${cdi_spec_dirs:+$cdi_spec_dirs, }\"$dir\""
done

new_file="$(mktemp)"
backup_file=''
cleanup() {
    rm -f "$new_file"
    [ -z "$backup_file" ] || rm -f "$backup_file"
}
trap cleanup EXIT

cat > "$new_file" <<EOF
[crio.runtime]
enable_cdi = true
cdi_spec_dirs = [$cdi_spec_dirs]

# 'nvidia' runtime handler, referenced by the 'k2s-nvidia' RuntimeClass.
[crio.runtime.runtimes.nvidia]
runtime_path = "$runtime_path"
runtime_type = "oci"
monitor_path = "$conmon_path"
EOF

if [ -f "$DROPIN_FILE" ]; then
    backup_file="$(mktemp)"
    sudo cp -p "$DROPIN_FILE" "$backup_file"
fi

rollback() {
    if [ -n "$backup_file" ]; then
        sudo cp -p "$backup_file" "$DROPIN_FILE"
    else
        sudo rm -f "$DROPIN_FILE" "$DROPIN_MARKER"
    fi
    sudo systemctl restart crio || true
}

sudo mkdir -p "$DROPIN_DIR"
sudo install -m 0644 "$new_file" "$DROPIN_FILE"
sudo mkdir -p "$STATE_DIR"
sudo touch "$DROPIN_MARKER"
log "Written $DROPIN_FILE (nvidia runtime: $runtime_path, monitor: $conmon_path)"

if ! validation="$(sudo crio config 2>&1 >/dev/null)"; then
    rollback
    fail "CRI-O rejects the NVIDIA configuration; the previous configuration is restored. $(echo "$validation" | tail -n 3)"
fi

log 'Restarting CRI-O'
sudo systemctl restart crio || true
crio_active=false
for _ in $(seq 1 30); do
    if systemctl is-active --quiet crio; then
        crio_active=true
        break
    fi
    sleep 1
done
if [ "$crio_active" != true ]; then
    journal="$(sudo journalctl -u crio --no-pager -n 5 2>/dev/null | tail -n 3 || true)"
    rollback
    fail "CRI-O did not start with the NVIDIA configuration; the previous configuration is restored. $journal"
fi

if ! sudo crio config 2>/dev/null | grep -q 'runtimes.nvidia'; then
    log 'WARNING: CRI-O is running, but the nvidia runtime handler is not part of its configuration.'
fi

log 'Finished configuring CRI-O for NVIDIA GPUs'
