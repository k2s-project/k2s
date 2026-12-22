#!/bin/bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

# Command-mocked tests of the container runtime handling of native Linux nodes.
# Never call the real systemctl, crictl, ssh, jq or kubeadm.
set -euo pipefail
exec 2>&1
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MODULES_DIR="$REPO_ROOT/lib/modules/linux"
TEST_DIR="$(mktemp -d)"
trap 'rm -rf -- "$TEST_DIR"' EXIT
passed=0
pass() { passed=$((passed + 1)); printf 'PASS: %s\n' "$*"; }
must_fail() {
    if "$@" > "$TEST_DIR/output" 2>&1; then
        printf 'FAIL: expected a failure of: %s\n' "$*"
        exit 1
    fi
}
# Fails unless the recorded calls are exactly the given lines.
expect_calls() {
    if ! diff <(printf '%s\n' "$@") "$CALLS"; then
        printf 'FAIL: unexpected calls (expected <, recorded >)\n'
        exit 1
    fi
}

export K2S_INSTALL_DIR="$REPO_ROOT"
export K2S_LOG_FILE="$TEST_DIR/k2s.log"
export K2S_CONTAINERD_CONFIG_FILE="$TEST_DIR/containerd-config.toml"
export K2S_CRICTL_CONFIG_FILE="$TEST_DIR/crictl.yaml"
export CALLS="$TEST_DIR/calls"
export installed_units='' active_units='' running_containers='' pods='' cri_failures=0

# Stand-ins that record their calls. Their answers come from the variables above.
k2s_log() { printf '%s\n' "$*"; }
k2s_log_output() { cat; }
systemctl() {
    printf 'systemctl %s\n' "$*" >> "$CALLS"
    case "$1" in
        cat) [[ " $installed_units " == *" ${2%.service} "* ]] ;;
        is-active) [[ " $active_units " == *" ${*: -1} "* ]] ;;
    esac
}
crictl() {
    printf 'crictl %s\n' "$*" >> "$CALLS"
    case " $* " in
        *' ps -q '*) printf '%s\n' $running_containers ;;
        *' pods -q '*) printf '%s\n' $pods ;;
        *' version '*) [[ "$(grep -c ' version$' "$CALLS")" -gt "$cri_failures" ]] ;;
    esac
}
sleep() { :; }
export -f systemctl crictl sleep

containerd_socket='unix:///run/containerd/containerd.sock'
crio_socket='unix:///run/crio/crio.sock'
mark_containerd_as_managed() { printf '# Managed by K2s\nversion = 2\n' > "$K2S_CONTAINERD_CONFIG_FILE"; }

# --- node/runtime.sh ----------------------------------------------------------------------------
source "$MODULES_DIR/node/runtime.sh"

unset K2S_LINUX_RUNTIME
[[ "$(k2s_runtime_name)" == crio && "$(k2s_runtime_cri_socket)" == "$crio_socket" ]]
K2S_LINUX_RUNTIME=containerd
[[ "$(k2s_runtime_service)" == containerd && "$(k2s_runtime_cri_socket)" == "$containerd_socket" ]]
[[ "$(k2s_runtime_services | paste -sd ' ')" == 'containerd buildkit' ]]
[[ "$(k2s_runtime_services crio)" == crio && "$(k2s_runtime_cri_socket crio)" == "$crio_socket" ]]
must_fail k2s_runtime_service docker
pass 'answers service and socket of the cluster runtime, and CRI-O for a setup without a recorded runtime'

jq() { printf '%s\n' "$setup_runtime"; }
setup_dir="$TEST_DIR/config"
mkdir -p "$setup_dir"
printf '{}\n' > "$setup_dir/setup.json"
unset K2S_LINUX_RUNTIME
setup_runtime=containerd
k2s_runtime_load "$setup_dir"
[[ "$K2S_LINUX_RUNTIME" == containerd ]]
unset K2S_LINUX_RUNTIME
setup_runtime=''
k2s_runtime_load "$setup_dir"
[[ "$K2S_LINUX_RUNTIME" == crio ]]
unset K2S_LINUX_RUNTIME
k2s_runtime_load "$TEST_DIR/no-setup"
[[ "$K2S_LINUX_RUNTIME" == crio ]]
K2S_LINUX_RUNTIME=containerd
setup_runtime=crio
k2s_runtime_load "$setup_dir"
[[ "$K2S_LINUX_RUNTIME" == containerd ]]
unset K2S_LINUX_RUNTIME
setup_runtime=docker
must_fail k2s_runtime_load "$setup_dir"
grep -Fq 'Unsupported Linux container runtime: docker' "$TEST_DIR/output"
unset -f jq
pass 'takes the runtime from the setup of the cluster unless the caller named one'

unset K2S_LINUX_RUNTIME
jq() { return 2; }
must_fail k2s_runtime_load "$setup_dir"
grep -Fq "Cannot read the Linux container runtime from $setup_dir/setup.json" "$TEST_DIR/output"
unset -f jq
pass 'does not take a setup that cannot be read for a setup without a runtime'

K2S_LINUX_RUNTIME=containerd
installed_units='containerd crio'
mark_containerd_as_managed
: > "$CALLS"
k2s_runtime_select
expect_calls \
    'systemctl cat containerd.service' \
    'systemctl disable --now crio' \
    'systemctl is-active --quiet crio' \
    'systemctl daemon-reload' \
    'systemctl enable --now containerd' \
    "crictl --runtime-endpoint $containerd_socket version"
[[ "$(cat "$K2S_CRICTL_CONFIG_FILE")" == "runtime-endpoint: $containerd_socket"$'\n'"image-endpoint: $containerd_socket"$'\n''timeout: 30' ]]
pass 'selects containerd: CRI-O off, crictl pointed to containerd, containerd on and answering'

K2S_LINUX_RUNTIME=crio
: > "$CALLS"
k2s_runtime_select
expect_calls \
    'systemctl cat crio.service' \
    'systemctl disable --now buildkit' \
    'systemctl disable --now containerd' \
    'systemctl is-active --quiet containerd' \
    'systemctl daemon-reload' \
    'systemctl enable --now crio' \
    "crictl --runtime-endpoint $crio_socket version"
grep -Fxq "runtime-endpoint: $crio_socket" "$K2S_CRICTL_CONFIG_FILE"
pass 'selects CRI-O: BuildKit and the containerd of K2s off, CRI-O on'

printf 'disabled_plugins = ["cri"]\n' > "$K2S_CONTAINERD_CONFIG_FILE"
active_units='containerd'
: > "$CALLS"
k2s_runtime_select
if grep -Eq 'containerd|buildkit' "$CALLS"; then exit 1; fi
rm "$K2S_CONTAINERD_CONFIG_FILE"
: > "$CALLS"
k2s_runtime_select
if grep -Eq 'containerd|buildkit' "$CALLS"; then exit 1; fi
active_units=''
pass 'leaves a containerd alone that came with the machine'

K2S_LINUX_RUNTIME=containerd
installed_units='crio'
: > "$CALLS"
must_fail k2s_runtime_select
grep -Fq "The container runtime 'containerd' is not installed on this node." "$TEST_DIR/output"
expect_calls 'systemctl cat containerd.service'
installed_units='containerd crio'
pass 'refuses a runtime that is not installed before it changes anything'

active_units='crio'
: > "$CALLS"
must_fail k2s_runtime_select
grep -Fq "The container runtime 'crio' is still active." "$TEST_DIR/output"
if grep -q 'enable' "$CALLS"; then exit 1; fi
active_units=''
pass 'does not start the selected runtime while the other one is still active'

cri_failures=3
: > "$CALLS"
k2s_runtime_wait_ready containerd
[[ "$(wc -l < "$CALLS")" -eq 4 ]]
cri_failures=100
: > "$CALLS"
must_fail k2s_runtime_wait_ready containerd
[[ "$(wc -l < "$CALLS")" -eq 11 ]]
cri_failures=0
pass 'waits for the runtime to answer CRI requests and gives up after ten attempts'

pods='pod-a pod-b' running_containers='container-a' active_units='containerd'
mark_containerd_as_managed
: > "$CALLS"
k2s_runtime_stop
expect_calls \
    'systemctl is-active --quiet containerd' \
    "crictl --runtime-endpoint $containerd_socket ps -q" \
    "crictl --runtime-endpoint $containerd_socket stop --timeout 30 container-a" \
    "crictl --runtime-endpoint $containerd_socket pods -q" \
    "crictl --runtime-endpoint $containerd_socket stopp pod-a" \
    "crictl --runtime-endpoint $containerd_socket stopp pod-b" \
    'systemctl stop buildkit' \
    'systemctl stop containerd'
pass 'gives the containers of containerd time to end before it stops the pods, BuildKit and containerd'

active_units=''
: > "$CALLS"
k2s_runtime_stop
expect_calls 'systemctl is-active --quiet containerd' 'systemctl stop buildkit' 'systemctl stop containerd'
pass 'asks a containerd that does not run for no containers'

printf 'disabled_plugins = ["cri"]\n' > "$K2S_CONTAINERD_CONFIG_FILE"
active_units='containerd'
: > "$CALLS"
k2s_runtime_stop > "$TEST_DIR/output"
[[ ! -s "$CALLS" ]]
grep -Fq 'was not installed by K2s and is left running' "$TEST_DIR/output"
active_units='' running_containers=''
mark_containerd_as_managed
pass 'leaves the containers and the service of a containerd alone that came with the machine'

K2S_LINUX_RUNTIME=crio
pods='pod-a pod-b' active_units='crio'
: > "$CALLS"
k2s_runtime_stop
expect_calls \
    'systemctl is-active --quiet crio' \
    "crictl --runtime-endpoint $crio_socket pods -q" \
    "crictl --runtime-endpoint $crio_socket stopp pod-a" \
    "crictl --runtime-endpoint $crio_socket stopp pod-b" \
    'systemctl stop crio'
pods='' active_units=''
pass 'stops the pods of CRI-O before CRI-O, whose conmon processes outlive its service'

[[ "$(k2s_runtime_image_import_command /tmp/pause.tar)" == 'buildah pull oci-archive:/tmp/pause.tar' ]]
K2S_LINUX_RUNTIME=containerd
[[ "$(k2s_runtime_image_import_command /tmp/pause.tar)" == 'ctr -n k8s.io images import --local --sync-fs /tmp/pause.tar && sync' ]]
sync() { printf 'sync\n' >> "$CALLS"; }
: > "$CALLS"
k2s_runtime_sync_image_store
expect_calls 'sync'
K2S_LINUX_RUNTIME=crio
: > "$CALLS"
k2s_runtime_sync_image_store
[[ ! -s "$CALLS" ]]
K2S_LINUX_RUNTIME=containerd
unset -f sync
pass 'imports image archives into the image store that the kubelet reads, and writes an image of containerd to the disk'

# --- cluster/lifecycle.sh -----------------------------------------------------------------------
source "$MODULES_DIR/cluster/lifecycle.sh"
k2s_dns_stop() { :; }
ss() { :; }
K2S_LINUX_ONLY=true
mark_containerd_as_managed

pods='pod-a' active_units='containerd'
: > "$CALLS"
k2s_stop_cluster
expect_calls \
    'systemctl stop kubelet' \
    'systemctl is-active --quiet containerd' \
    "crictl --runtime-endpoint $containerd_socket ps -q" \
    "crictl --runtime-endpoint $containerd_socket pods -q" \
    "crictl --runtime-endpoint $containerd_socket stopp pod-a" \
    'systemctl stop buildkit' \
    'systemctl stop containerd' \
    'systemctl stop k2s-httpproxy k2s-proxy-network'
active_units=''
pass 'stops a containerd cluster: kubelet, pods, BuildKit, containerd, proxy'

: > "$CALLS"
k2s_stop_cluster_for_uninstall
expect_calls \
    'systemctl disable --now kubelet' \
    "crictl --runtime-endpoint $containerd_socket ps -q" \
    "crictl --runtime-endpoint $containerd_socket rm -fa" \
    "crictl --runtime-endpoint $containerd_socket rmp -fa" \
    'systemctl disable --now buildkit' \
    'systemctl disable --now containerd' \
    'systemctl is-active --quiet containerd' \
    'systemctl stop k2s-httpproxy k2s-proxy-network'
pass 'removes the containers of containerd and disables it when the cluster is uninstalled'

printf 'disabled_plugins = ["cri"]\n' > "$K2S_CONTAINERD_CONFIG_FILE"
: > "$CALLS"
k2s_stop_cluster_for_uninstall
expect_calls 'systemctl disable --now kubelet' 'systemctl stop k2s-httpproxy k2s-proxy-network'
pass 'uninstalls without touching a containerd that came with the machine'

k2s_require_host() { :; }
mkdir -p "$TEST_DIR/config"
: > "$CALLS"
K2S_CONFIG_DIR="$TEST_DIR/config" must_fail k2s_install_cluster
grep -Fq 'This machine has a containerd that K2s did not install' "$TEST_DIR/output"
[[ ! -e "$TEST_DIR/config/linux-runtime" && ! -s "$CALLS" ]]
unset -f k2s_require_host
mark_containerd_as_managed
pass 'refuses a machine with a containerd of its own before anything is changed or recorded'

K2S_LINUX_RUNTIME=crio
: > "$CALLS"
k2s_stop_cluster_for_uninstall
if grep -Eq 'containerd|buildkit' "$CALLS"; then exit 1; fi
grep -Fxq "crictl --runtime-endpoint $crio_socket rmp -fa" "$CALLS"
grep -Fxq 'systemctl disable --now crio' "$CALLS"
pass 'uninstalls a CRI-O cluster without touching containerd'

source "$MODULES_DIR/node/containerd.sh"
k2s_log() { printf '%s\n' "$*"; }
k2s_log_output() { cat; }
K2S_CONTAINERD_REGISTRIES_DIR="$TEST_DIR/certs.d"
K2S_BUILDKIT_CONFIG_FILE="$TEST_DIR/buildkitd.toml"
printf '[worker.containerd]\n  enabled = true\n' > "$K2S_BUILDKIT_CONFIG_FILE"
jq() { printf 'docker.io mirror.example\n'; }
K2S_LINUX_RUNTIME=containerd
mark_containerd_as_managed
: > "$CALLS"
k2s_configure_mirror_registries
grep -Fq 'server = "https://registry-1.docker.io"' "$K2S_CONTAINERD_REGISTRIES_DIR/docker.io/hosts.toml"
grep -Fq '[host."https://mirror.example"]' "$K2S_CONTAINERD_REGISTRIES_DIR/docker.io/hosts.toml"
grep -Fq 'mirrors = ["mirror.example"]' "$K2S_BUILDKIT_CONFIG_FILE"
grep -Fxq 'systemctl try-restart buildkit' "$CALLS"
if grep -Fq 'crio' "$CALLS"; then exit 1; fi
k2s_remove_mirror_registries
[[ ! -e "$K2S_CONTAINERD_REGISTRIES_DIR/docker.io" ]]
if grep -Fq 'mirror.example' "$K2S_BUILDKIT_CONFIG_FILE"; then exit 1; fi
# two registries with one mirror, which serves below a path: BuildKit gets one table of the mirror host
jq() { printf 'docker.io mirror.example:5000/proxy\nquay.io mirror.example:5000/proxy\n'; }
k2s_configure_mirror_registries
[[ "$(grep -Fxc '[registry."mirror.example:5000"]' "$K2S_BUILDKIT_CONFIG_FILE")" -eq 1 ]]
grep -Fxq '  mirrors = ["mirror.example:5000/proxy"]' "$K2S_BUILDKIT_CONFIG_FILE"
if grep -Fq '[registry."mirror.example:5000/proxy"]' "$K2S_BUILDKIT_CONFIG_FILE"; then exit 1; fi
# removing one of the registries keeps the table of the mirror host, which the other registry uses
k2s_containerd_remove_registry docker.io
grep -Fxq '[registry."mirror.example:5000"]' "$K2S_BUILDKIT_CONFIG_FILE"
grep -Fxq '[registry."quay.io"]' "$K2S_BUILDKIT_CONFIG_FILE"
k2s_remove_mirror_registries
if grep -Fq 'mirror.example' "$K2S_BUILDKIT_CONFIG_FILE"; then exit 1; fi
unset -f jq
pass 'configures and removes containerd mirror registries on native Linux without touching CRI-O, one BuildKit table per mirror host'
unset -f k2s_dns_stop ss

# --- node/worker-node.module.sh -----------------------------------------------------------------
source "$MODULES_DIR/node/worker-node.module.sh"
k2s_node_configure worker 192.0.2.10 /dev/null
# Records the remote command; keeps the input of the commands that read a script or a configuration.
k2s_node_ssh() {
    printf '%s\n' "$*" >> "$TEST_DIR/remote-commands"
    case "$1" in
        'sudo bash -s' | *'kubeadm join'*) cat > "$TEST_DIR/remote-input" ;;
        ls\ *) printf '/tmp/k2s-node/images/pause.tar\n' ;;
    esac
}

K2S_LINUX_RUNTIME=containerd
: > "$TEST_DIR/remote-commands"
k2s_node_select_runtime > /dev/null
grep -Fxq 'sudo bash -s' "$TEST_DIR/remote-commands"
# the worker runs what it received: here with the stand-ins in place of its system commands
: > "$CALLS"
rm -f "$K2S_CRICTL_CONFIG_FILE"
bash "$TEST_DIR/remote-input"
expect_calls \
    'systemctl cat containerd.service' \
    'systemctl disable --now crio' \
    'systemctl is-active --quiet crio' \
    'systemctl daemon-reload' \
    'systemctl enable --now containerd' \
    "crictl --runtime-endpoint $containerd_socket version"
grep -Fxq "runtime-endpoint: $containerd_socket" "$K2S_CRICTL_CONFIG_FILE"
installed_units='crio'
if bash "$TEST_DIR/remote-input" > "$TEST_DIR/output" 2>&1; then exit 1; fi
grep -Fq "The container runtime 'containerd' is not installed on this node." "$TEST_DIR/output"
installed_units='containerd crio'
pass 'selects the runtime on a worker with the steps of the host, and reports a failure of them'

: > "$TEST_DIR/remote-commands"
k2s_node_install_packages 'http://192.0.2.1:8181' 'localhost,.local' > /dev/null
# buildah, Kubernetes packages, then containerd, which gets the proxy for the images of the pods
[[ "$(wc -l < "$TEST_DIR/remote-commands")" -eq 3 ]]
[[ "$(tail -n 1 "$TEST_DIR/remote-commands")" == "sudo bash /tmp/k2s-node/scripts/install-containerd-artifacts.sh /tmp/k2s-node/packages/debian13/containerd $(printf '%q %q' 'http://192.0.2.1:8181' 'localhost,.local')" ]]
k2s_node_import_images > /dev/null
grep -Fxq 'sudo ctr -n k8s.io images import --local --sync-fs /tmp/k2s-node/images/pause.tar && sync' "$TEST_DIR/remote-commands"
pass 'installs containerd with the proxy on the worker of a containerd cluster and imports the images into its store'

kubeadm() { printf 'kubeadm join 192.0.2.1:6443 --token abcdef.0123456789abcdef --discovery-token-ca-cert-hash sha256:0123\n'; }
jq() { printf '"%s"\n' "$4"; }
k2s_node_join > /dev/null
grep -Fxq "  criSocket: $containerd_socket" "$TEST_DIR/remote-input"
K2S_LINUX_RUNTIME=crio
k2s_node_join > /dev/null
grep -Fxq "  criSocket: $crio_socket" "$TEST_DIR/remote-input"
pass 'joins the worker with the socket of the cluster runtime'

: > "$TEST_DIR/remote-commands"
k2s_node_install_packages '' '' > /dev/null
k2s_node_import_images > /dev/null
if grep -q 'containerd' "$TEST_DIR/remote-commands"; then exit 1; fi
grep -Fxq 'sudo buildah pull oci-archive:/tmp/k2s-node/images/pause.tar' "$TEST_DIR/remote-commands"
pass 'keeps the worker of a CRI-O cluster free of containerd'

# the worker is this machine; its containerd configuration is the one of the test
k2s_node_ssh() { bash -s; }
K2S_LINUX_RUNTIME=containerd
printf 'version = 2\n' > "$K2S_CONTAINERD_CONFIG_FILE"
if k2s_node_check_runtime_ownership > "$TEST_DIR/output" 2>&1; then exit 1; fi
grep -Fq 'has a containerd that K2s did not install' "$TEST_DIR/output"
mark_containerd_as_managed
k2s_node_check_runtime_ownership > /dev/null
K2S_LINUX_RUNTIME=crio
k2s_node_ssh() { return 1; }
k2s_node_check_runtime_ownership
pass 'rejects a worker of a containerd cluster that has a containerd of its own, and asks a CRI-O worker nothing'

# the worker runs the received reset script with the stand-ins; its containerd configuration is the one of the test
jq() {
    case "$2" in
        .smallsetup.masterNetworkCIDR) printf '10.0.0.0/24\n' ;;
        .smallsetup.podNetworkCIDR) printf '10.1.0.0/16\n' ;;
    esac
}
k2s_node_ssh() {
    printf '%s\n' "${1#sudo bash -s -- }" > "$TEST_DIR/reset-arguments"
    sed "s#/etc/containerd/config.toml#$K2S_CONTAINERD_CONFIG_FILE#" > "$TEST_DIR/reset.sh"
}
run_node_reset() {
    k2s_node_reset > /dev/null
    : > "$CALLS"
    (
        kubeadm() { :; }
        ip() { return 1; }
        dpkg() { :; }
        sysctl() { :; }
        apt-get() { :; }
        rm() { printf 'rm %s\n' "$*" >> "$CALLS"; }
        export -f kubeadm ip dpkg sysctl apt-get rm
        eval "set -- $(cat "$TEST_DIR/reset-arguments")"
        bash "$TEST_DIR/reset.sh" "$@" > /dev/null 2>&1
    )
}
K2S_LINUX_RUNTIME=containerd
printf 'version = 2\n' > "$K2S_CONTAINERD_CONFIG_FILE"
run_node_reset
grep -Fxq 'systemctl disable --now kubelet' "$CALLS"
if grep -E 'systemctl disable --now .*(containerd|buildkit)|^rm .*/usr/local/bin/containerd' "$CALLS"; then exit 1; fi
mark_containerd_as_managed
run_node_reset
grep -Fxq 'systemctl disable --now buildkit containerd' "$CALLS"
grep -Eq '^rm -rf /etc/containerd .*/etc/systemd/system/containerd\.service .*/usr/local/bin/containerd .*/usr/local/sbin/runc$' "$CALLS"
rm -f "$K2S_CONTAINERD_CONFIG_FILE"
K2S_LINUX_RUNTIME=crio
run_node_reset
grep -Fxq 'systemctl disable --now crio' "$CALLS"
pass 'a node reset stops and removes containerd only where K2s installed it, with its binaries and units'
unset -f kubeadm jq k2s_node_ssh

# --- infra/proxy.sh ------------------------------------------------------------------------------
export K2S_ETC_DIR="$TEST_DIR/etc"
source "$MODULES_DIR/infra/proxy.sh"
k2s_cfg() { printf '172.19.1.1\n'; }
for service in containerd buildkit; do
    mkdir -p "$K2S_ETC_DIR/systemd/system/$service.service.d"
    printf '[Service]\nEnvironment=old\n' > "$K2S_ETC_DIR/systemd/system/$service.service.d/http-proxy.conf"
done
# a containerd that K2s did not install, e.g. of Docker, keeps its drop-ins and keeps running
printf 'version = 2\n' > "$K2S_CONTAINERD_CONFIG_FILE"
K2S_NO_PROXY='localhost,.local' k2s_proxy_runtime_dropins_write
for service in containerd buildkit; do
    grep -Fxq 'Environment=old' "$K2S_ETC_DIR/systemd/system/$service.service.d/http-proxy.conf"
done
: > "$CALLS"
k2s_proxy_runtime_restart
expect_calls 'systemctl try-restart crio'
mark_containerd_as_managed
K2S_NO_PROXY='localhost,.local' k2s_proxy_runtime_dropins_write
for service in containerd buildkit; do
    grep -Fxq "Environment='HTTPS_PROXY=http://172.19.1.1:8181'" "$K2S_ETC_DIR/systemd/system/$service.service.d/http-proxy.conf"
    grep -Fxq "Environment='NO_PROXY=localhost,.local'" "$K2S_ETC_DIR/systemd/system/$service.service.d/http-proxy.conf"
done
: > "$CALLS"
k2s_proxy_runtime_restart
expect_calls 'systemctl try-restart crio' 'systemctl try-restart containerd' 'systemctl try-restart buildkit'
rm -rf "$K2S_ETC_DIR/systemd/system/containerd.service.d" "$K2S_ETC_DIR/systemd/system/buildkit.service.d"
: > "$CALLS"
k2s_proxy_runtime_restart
expect_calls 'systemctl try-restart crio'
pass 'a proxy change rewrites the containerd and BuildKit drop-ins and restarts them only where they exist and K2s installed containerd'

# --- invariants of the script files -------------------------------------------------------------
add_script="$REPO_ROOT/lib/scripts/linux/debian/worker/bare-metal/Add.sh"
for script in "$MODULES_DIR/node/runtime.sh" "$MODULES_DIR/node/packages.sh" "$MODULES_DIR/node/worker-node.module.sh" \
    "$MODULES_DIR/cluster/lifecycle.sh" "$MODULES_DIR/infra/proxy.sh" "$add_script" "$REPO_ROOT"/lib/scripts/linux/debian/linuxonly/*.sh; do
    bash -n "$script"
done
pass 'the changed scripts are valid Bash'

# every runtime service and socket comes from node/runtime.sh
if grep -En 'cri-?o\.sock|containerd\.sock|systemctl[^|;&]*[[:space:]](crio|containerd)([[:space:]]|$)' \
    "$MODULES_DIR/cluster/lifecycle.sh" "$MODULES_DIR/node/packages.sh" "$MODULES_DIR/node/worker-node.module.sh" "$add_script"; then
    exit 1
fi
for script in Install Start Stop Uninstall; do
    grep -Fq 'lib/modules/linux/node/runtime.sh' "$REPO_ROOT/lib/scripts/linux/debian/linuxonly/$script.sh"
done
grep -Fq 'lib/modules/linux/node/runtime.sh' "$add_script"
pass 'lifecycle, packages and worker scripts name no runtime service or socket of their own'

[[ "$(grep -n '^k2s_node_select_runtime$' "$add_script" | cut -d: -f1)" -gt "$(grep -n '^k2s_node_install_packages ' "$add_script" | cut -d: -f1)" ]]
[[ "$(grep -n '^k2s_node_select_runtime$' "$add_script" | cut -d: -f1)" -lt "$(grep -n 'k2s_node_import_images$' "$add_script" | cut -d: -f1)" ]]
pass 'a worker gets its runtime selected after the packages and before the images'

[[ "$(grep -n '^k2s_node_check_runtime_ownership$' "$add_script" | cut -d: -f1)" -lt "$(grep -n '^k2s_node_config_add ' "$add_script" | cut -d: -f1)" ]]
pass 'a worker is checked for a containerd of its own before it is recorded or changed'

# the GPU setup configures CRI-O; a worker of another runtime is added without it, as on a Windows host
grep -Eq '^if \[\[ \$gpu_count -gt 0 && "\$\(k2s_runtime_name\)" != crio \]\]; then$' "$add_script"
pass 'a GPU worker of a cluster that does not run CRI-O is added without GPU support'

printf 'Passed=%s Failed=0 (command stand-ins; no node validation)\n' "$passed"
