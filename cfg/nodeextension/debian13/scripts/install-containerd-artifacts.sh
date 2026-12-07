#!/bin/bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0
#
# install-containerd-artifacts.sh <source path> [proxy] [no proxy]
# install-containerd-artifacts.sh --binaries-only <source path>
#
# Installs the containerd runtime from the artifacts fetched by download-containerd-artifacts.sh:
# containerd, runc, nerdctl and BuildKit with their systemd units and configuration. The services
# are neither enabled nor started: a node runs exactly one container runtime, which is enabled when
# it is selected for the node.
#
# With --binaries-only the script upgrades a containerd that K2s installed: it replaces only the
# binaries and keeps units and configuration, including the registry settings added later. The
# caller restarts the services.
#
# Has to run after the Kubernetes packages are installed: it takes over the registry credential and
# the pause image from that installation.

set -euo pipefail

CHECKSUM_FILE='SHA256SUMS'
CONTAINERD_SOCKET='/run/containerd/containerd.sock'
CONTAINERD_CONFIG_FILE='/etc/containerd/config.toml'
REGISTRY_CONFIG_DIR='/etc/containerd/certs.d'
BUILDKIT_CONFIG_FILE='/etc/buildkit/buildkitd.toml'
K2S_REGISTRY='shsk2s.azurecr.io'
# written by the Kubernetes package installation (install-k8s-packages.sh)
REGISTRY_AUTH_FILE='/root/.config/containers/auth.json'
# K2s calls nerdctl with DOCKER_CONFIG set to the directory of this link, so that a node has one record of registry credentials
NERDCTL_CONFIG_LINK='/root/.config/containers/config.json'
DEFAULT_NO_PROXY='localhost,127.0.0.1,::1,172.20.0.0/16,172.21.0.0/16,.cluster.local,.svc'

log() { printf '[InstallContainerd] %s\n' "$*"; }
fail() { log "ERROR: $*" >&2; return 1; }

node_architecture() {
    local machine
    machine="$(uname -m)"
    case "$machine" in
        x86_64) printf 'amd64\n' ;;
        aarch64) printf 'arm64\n' ;;
        *) fail "Unsupported CPU architecture '$machine'" ;;
    esac
}

# Detects artifacts that are missing or were damaged while being copied to this node.
verify_artifacts() {
    local source_path="$1"
    if [[ ! -f "$source_path/$CHECKSUM_FILE" ]]; then
        fail "'$source_path' has no $CHECKSUM_FILE: the containerd artifacts are missing or incomplete"
        return 1
    fi
    if ! (cd "$source_path" && sha256sum --check --quiet "$CHECKSUM_FILE"); then
        fail "The containerd artifacts in '$source_path' do not match $CHECKSUM_FILE"
        return 1
    fi
}

# Prints the name of the downloaded artifact that matches the pattern.
artifact_name() {
    local source_path="$1" pattern="$2" name
    name="$(awk '{ print $2 }' "$source_path/$CHECKSUM_FILE" | grep -E -m 1 "$pattern" || true)"
    if [[ -z "$name" ]]; then
        fail "No artifact matching '$pattern' is listed in '$source_path/$CHECKSUM_FILE'"
        return 1
    fi
    printf '%s\n' "$name"
}

install_extracted_binaries() {
    local source_path="$1" arch="$2" root="$3" staging="$4" containerd runc nerdctl buildkit
    containerd="$(artifact_name "$source_path" "^containerd-.*-linux-${arch}\.tar\.gz$")" || return 1
    runc="$(artifact_name "$source_path" "^runc\.${arch}$")" || return 1
    nerdctl="$(artifact_name "$source_path" "^nerdctl-.*-linux-${arch}\.tar\.gz$")" || return 1
    buildkit="$(artifact_name "$source_path" "^buildkit-.*\.linux-${arch}\.tar\.gz$")" || return 1

    mkdir -p "$staging/containerd" "$staging/nerdctl" "$staging/buildkit" || return 1
    tar -xzf "$source_path/$containerd" -C "$staging/containerd" || return 1
    tar -xzf "$source_path/$nerdctl" -C "$staging/nerdctl" || return 1
    tar -xzf "$source_path/$buildkit" -C "$staging/buildkit" || return 1

    sudo install -D -m 0755 "$staging/containerd/bin/containerd" "$root/usr/local/bin/containerd" || return 1
    sudo install -D -m 0755 "$staging/containerd/bin/containerd-shim-runc-v2" "$root/usr/local/bin/containerd-shim-runc-v2" || return 1
    sudo install -D -m 0755 "$staging/containerd/bin/ctr" "$root/usr/local/bin/ctr" || return 1
    sudo install -D -m 0755 "$source_path/$runc" "$root/usr/local/sbin/runc" || return 1
    sudo install -D -m 0755 "$staging/nerdctl/nerdctl" "$root/usr/local/bin/nerdctl" || return 1
    sudo install -D -m 0755 "$staging/buildkit/bin/buildkitd" "$root/usr/local/bin/buildkitd" || return 1
    sudo install -D -m 0755 "$staging/buildkit/bin/buildctl" "$root/usr/local/bin/buildctl" || return 1
}

install_binaries() {
    local source_path="$1" arch="$2" root="${3:-}" staging status=0
    staging="$(mktemp -d)"
    install_extracted_binaries "$source_path" "$arch" "$root" "$staging" || status=$?
    rm -rf "$staging"
    return "$status"
}

render_containerd_unit() {
    cat <<'EOF'
[Unit]
Description=containerd container runtime
Documentation=https://containerd.io
After=network.target local-fs.target dbus.service

[Service]
ExecStartPre=-/sbin/modprobe overlay
ExecStart=/usr/local/bin/containerd
Type=notify
Delegate=yes
KillMode=process
Restart=always
RestartSec=5
LimitNPROC=infinity
LimitCORE=infinity
TasksMax=infinity
OOMScoreAdjust=-999

[Install]
WantedBy=multi-user.target
EOF
}

# BuildKit builds into the image store of containerd, so it runs and stops together with it.
render_buildkit_unit() {
    cat <<EOF
[Unit]
Description=BuildKit image builder
Documentation=https://github.com/moby/buildkit
Requires=containerd.service
After=containerd.service

[Service]
Type=notify
ExecStart=/usr/local/bin/buildkitd --config $BUILDKIT_CONFIG_FILE

[Install]
WantedBy=multi-user.target
EOF
}

render_containerd_config() {
    local pause_image="$1" registry_token="$2"
    printf '# Managed by K2s\nversion = 2\n\n[plugins."io.containerd.grpc.v1.cri"]\n'
    if [[ -n "$pause_image" ]]; then
        printf '  sandbox_image = "%s"\n' "$pause_image"
    fi
    # Without it the files of a pulled image stay in the page cache: after a power loss the image
    # is listed, but no container can start from it.
    printf '  image_pull_with_sync_fs = true\n'
    cat <<EOF

  [plugins."io.containerd.grpc.v1.cri".cni]
    bin_dir = "/opt/cni/bin"
    conf_dir = "/etc/cni/net.d"

  [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc]
    runtime_type = "io.containerd.runc.v2"

    [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc.options]
      SystemdCgroup = true

  [plugins."io.containerd.grpc.v1.cri".registry]
    config_path = "$REGISTRY_CONFIG_DIR"

    [plugins."io.containerd.grpc.v1.cri".registry.configs."$K2S_REGISTRY".auth]
      auth = "$registry_token"
EOF
}

# Builds use the image store of the kubelet, so that pods can run a built image without an import.
render_buildkit_config() {
    cat <<EOF
# Managed by K2s
[worker.oci]
  enabled = false

[worker.containerd]
  enabled = true
  address = "$CONTAINERD_SOCKET"
  namespace = "k8s.io"
EOF
}

render_proxy_drop_in() {
    local proxy="$1" no_proxy="$2"
    cat <<EOF
[Service]
Environment='HTTP_PROXY=$proxy'
Environment='HTTPS_PROXY=$proxy'
Environment='http_proxy=$proxy'
Environment='https_proxy=$proxy'
Environment='NO_PROXY=$no_proxy'
Environment='no_proxy=$no_proxy'
EOF
}

# Prints the pause image of the installed kubeadm; nothing if it cannot be resolved.
kubeadm_pause_image() {
    local version
    command -v kubeadm >/dev/null 2>&1 || return 0
    version="$(kubeadm version -o short 2>/dev/null)" || return 0
    kubeadm config images list --kubernetes-version "$version" 2>/dev/null | grep '/pause:' | tail -n 1 || true
}

# Prints the credential of the K2s registry stored on this node. It is read here instead of being
# passed as an argument, so that it never shows up in a command line or a log.
registry_credential() {
    local auth_file="${1:-$REGISTRY_AUTH_FILE}" registry_pattern="${K2S_REGISTRY//./\\.}" credential
    credential="$(sudo cat "$auth_file" 2>/dev/null | tr -d '\r\n' \
        | sed -n "s/.*\"$registry_pattern\"[[:space:]]*:[[:space:]]*{[[:space:]]*\"auth\"[[:space:]]*:[[:space:]]*\"\([^\"]*\)\".*/\1/p" || true)"
    if [[ -z "$credential" ]]; then
        fail "No credential for $K2S_REGISTRY in '$auth_file': install the Kubernetes packages first"
        return 1
    fi
    printf '%s\n' "$credential"
}

# K2s manages only the containerd that it installed, which is marked in its configuration. A containerd
# that came with the machine, for example as part of Docker, would lose its configuration here.
refuse_foreign_containerd() {
    local root="${1:-}" path
    if sudo grep -qs '^# Managed by K2s' "$root$CONTAINERD_CONFIG_FILE"; then
        return 0
    fi
    for path in "$CONTAINERD_CONFIG_FILE" /usr/bin/containerd /usr/local/bin/containerd \
        /etc/systemd/system/containerd.service /usr/lib/systemd/system/containerd.service /lib/systemd/system/containerd.service; do
        if sudo test -e "$root$path"; then
            fail "This machine has a containerd that K2s did not install ('$root$path'). Remove it, or run the cluster with the CRI-O runtime"
            return 1
        fi
    done
}

require_managed_containerd() {
    local root="${1:-}"
    if ! sudo grep -qs '^# Managed by K2s' "$root$CONTAINERD_CONFIG_FILE"; then
        fail "The containerd of this machine was not installed by K2s ('$root$CONTAINERD_CONFIG_FILE'), so its binaries cannot be upgraded"
        return 1
    fi
}

# Writes stdin to a root-owned file. The mode is set before the content is written.
write_root_file() {
    local path="$1" mode="$2"
    sudo mkdir -p "$(dirname "$path")"
    sudo install -m "$mode" /dev/null "$path"
    sudo tee "$path" > /dev/null
}

configure_runtime() {
    local registry_token="$1" proxy="$2" no_proxy="$3" root="${4:-}" pause_image service drop_in
    pause_image="$(kubeadm_pause_image)"
    if [[ -z "$pause_image" ]]; then
        log 'WARNING: Could not resolve the pause image from kubeadm; keeping the containerd default'
    fi

    # written first: its header marks the containerd of this machine as managed by K2s; mode 0600 for the registry credential
    render_containerd_config "$pause_image" "$registry_token" | write_root_file "$root$CONTAINERD_CONFIG_FILE" 0600
    render_containerd_unit | write_root_file "$root/etc/systemd/system/containerd.service" 0644
    render_buildkit_unit | write_root_file "$root/etc/systemd/system/buildkit.service" 0644
    sudo mkdir -p "$root$REGISTRY_CONFIG_DIR"
    render_buildkit_config | write_root_file "$root$BUILDKIT_CONFIG_FILE" 0644
    sudo mkdir -p "$(dirname "$root$NERDCTL_CONFIG_LINK")"
    sudo ln -sfn "$REGISTRY_AUTH_FILE" "$root$NERDCTL_CONFIG_LINK"

    for service in containerd buildkit; do
        drop_in="$root/etc/systemd/system/$service.service.d/http-proxy.conf"
        if [[ -n "$proxy" ]]; then
            render_proxy_drop_in "$proxy" "$no_proxy" | write_root_file "$drop_in" 0644
        else
            sudo rm -f "$drop_in"
        fi
    done
}

main() {
    if [[ "${1:-}" == --binaries-only ]]; then
        shift
        upgrade_binaries "$@"
        return
    fi
    local source_path="${1:?Argument missing: SourcePath}" proxy="${2:-}" no_proxy="${3:-$DEFAULT_NO_PROXY}"
    local arch registry_token
    arch="$(node_architecture)"

    log "Installing the containerd runtime for '$arch' from '$source_path'"
    verify_artifacts "$source_path"
    refuse_foreign_containerd
    registry_token="$(registry_credential)"
    # the configuration comes first: once it marks containerd as managed by K2s, a repeated run continues
    configure_runtime "$registry_token" "$proxy" "$no_proxy"
    install_binaries "$source_path" "$arch"
    sudo systemctl daemon-reload

    log 'containerd and BuildKit are installed; their services stay disabled until the runtime is selected'
}

upgrade_binaries() {
    local source_path="${1:?Argument missing: SourcePath}" root="${2:-}" arch
    arch="$(node_architecture)" || return 1

    log "Upgrading the containerd runtime binaries for '$arch' from '$source_path'"
    verify_artifacts "$source_path" || return 1
    require_managed_containerd "$root" || return 1
    install_binaries "$source_path" "$arch" "$root" || return 1
    sudo systemctl daemon-reload || return 1

    log 'The containerd runtime binaries are upgraded; restart containerd and BuildKit to use them'
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then main "$@"; fi
