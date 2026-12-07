#!/bin/bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

# Isolated filesystem and command-mocked tests of the containerd artifact scripts.
# Never execute main() of the scripts, a real download, sudo or systemctl.
set -euo pipefail
exec 2>&1
SCRIPTS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../cfg/nodeextension" && pwd)"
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

# --- download-containerd-artifacts.sh -----------------------------------------------------------
source "$SCRIPTS_DIR/debian13/scripts/download-containerd-artifacts.sh"

for arch in amd64 arm64; do
    [[ "$(artifact_urls "$arch" | wc -l)" -eq 4 ]]
    while IFS= read -r url; do
        [[ "$url" == https://github.com/*/releases/download/v*"$arch"* ]]
        pinned_checksum "$(basename "$url")" | grep -Eq '^[0-9a-f]{64}$'
    done < <(artifact_urls "$arch")
done
pass 'every artifact of both architectures has a pinned SHA-256'

uname() { printf '%s\n' "$fake_machine"; }
fake_machine=x86_64
[[ "$(node_architecture)" == amd64 ]]
fake_machine=aarch64
[[ "$(node_architecture)" == arm64 ]]
fake_machine=riscv64
must_fail node_architecture
grep -Fq "Unsupported CPU architecture 'riscv64'" "$TEST_DIR/output"
unset -f uname
pass 'maps the machine type to the artifact architecture and rejects unsupported ones'

# Records its arguments and writes $curl_content to the file given by -o.
curl() {
    local output=''
    printf '%s\n' "$*" >> "$TEST_DIR/curl-calls"
    while [[ $# -gt 0 ]]; do
        if [[ "$1" == -o ]]; then output="$2"; fi
        shift
    done
    [[ "$curl_result" -eq 0 ]] || return "$curl_result"
    printf '%s' "$curl_content" > "$output"
}
target="$TEST_DIR/download"
mkdir -p "$target"

curl_result=0
curl_content='tampered'
must_fail download_artifact 'https://example.invalid/runc.amd64' "$target" ''
grep -Fq "Checksum mismatch for 'runc.amd64'" "$TEST_DIR/output"
[[ ! -e "$target/runc.amd64" && ! -e "$target/runc.amd64.part" ]]
pass 'rejects and removes an artifact that does not match its pinned checksum'

must_fail download_artifact 'https://example.invalid/unknown.tar.gz' "$target" ''
grep -Fq "No checksum is pinned for 'unknown.tar.gz'" "$TEST_DIR/output"
[[ ! -e "$target/unknown.tar.gz" ]]
pass 'rejects an artifact without a pinned checksum'

curl_result=22
must_fail download_artifact 'https://example.invalid/runc.amd64' "$target" ''
grep -Fq 'Download failed: https://example.invalid/runc.amd64' "$TEST_DIR/output"
[[ ! -e "$target/runc.amd64" && ! -e "$target/runc.amd64.part" ]]
pass 'fails without leaving a partial file when the download fails'

curl_result=0
curl_content='artifact'
content_checksum="$(printf '%s' "$curl_content" | sha256sum | cut -d ' ' -f 1)"
pinned_checksum() { printf '%s\n' "$content_checksum"; }
: > "$TEST_DIR/curl-calls"
download_artifact 'https://example.invalid/runc.amd64' "$target" 'http://proxy:8080'
grep -Fq -- '--proxy http://proxy:8080' "$TEST_DIR/curl-calls"
download_artifact 'https://example.invalid/runc.amd64' "$target" ''
[[ "$(wc -l < "$TEST_DIR/curl-calls")" -eq 1 ]]
[[ "$(cat "$target/runc.amd64")" == artifact ]]
pass 'keeps a verified artifact, uses the proxy and does not download it twice'

write_checksum_file "$target" amd64
[[ "$(wc -l < "$target/SHA256SUMS")" -eq 4 ]]
grep -Fxq "$content_checksum  runc.amd64" "$target/SHA256SUMS"
if grep -q 'arm64' "$target/SHA256SUMS"; then exit 1; fi
pass 'lists exactly the artifacts of the node architecture in the checksum file'

write_versions_file "$target"
[[ "$(cat "$target/VERSIONS")" == "containerd $CONTAINERD_VERSION"$'\n'"runc $RUNC_VERSION"$'\n'"nerdctl $NERDCTL_VERSION"$'\n'"buildkit $BUILDKIT_VERSION" ]]
pass 'records the version of each component of the containerd stack'
unset -f curl pinned_checksum

# --- install-containerd-artifacts.sh ------------------------------------------------------------
source "$SCRIPTS_DIR/debian13/scripts/install-containerd-artifacts.sh"
sudo() { "$@"; }
systemctl() { printf 'FAIL: tests must never call systemctl\n'; exit 1; }

# fixtures in the layout of the upstream release archives
source_path="$TEST_DIR/artifacts"
fixture="$TEST_DIR/fixture"
mkdir -p "$source_path" "$fixture/containerd/bin" "$fixture/nerdctl" "$fixture/buildkit/bin"
for binary in containerd containerd-shim-runc-v2 ctr containerd-stress; do
    printf '%s\n' "$binary" > "$fixture/containerd/bin/$binary"
done
printf 'nerdctl\n' > "$fixture/nerdctl/nerdctl"
for binary in buildkitd buildctl buildkit-runc; do
    printf '%s\n' "$binary" > "$fixture/buildkit/bin/$binary"
done
tar -czf "$source_path/containerd-9.9.9-linux-amd64.tar.gz" -C "$fixture/containerd" bin
tar -czf "$source_path/nerdctl-9.9.9-linux-amd64.tar.gz" -C "$fixture/nerdctl" nerdctl
tar -czf "$source_path/buildkit-v9.9.9.linux-amd64.tar.gz" -C "$fixture/buildkit" bin
printf 'runc\n' > "$source_path/runc.amd64"
write_fixture_checksums() {
    local artifact
    : > "$source_path/SHA256SUMS"
    for artifact in containerd-9.9.9-linux-amd64.tar.gz runc.amd64 nerdctl-9.9.9-linux-amd64.tar.gz buildkit-v9.9.9.linux-amd64.tar.gz; do
        printf '%s  %s\n' "$(sha256sum "$source_path/$artifact" | cut -d ' ' -f 1)" "$artifact" >> "$source_path/SHA256SUMS"
    done
}
write_fixture_checksums

verify_artifacts "$source_path"
pass 'accepts intact artifacts'

root="$TEST_DIR/root"
install_binaries "$source_path" amd64 "$root"
for binary in bin/containerd bin/containerd-shim-runc-v2 bin/ctr bin/nerdctl bin/buildkitd bin/buildctl sbin/runc; do
    [[ "$(cat "$root/usr/local/$binary")" == "$(basename "$binary")" ]]
done
[[ ! -e "$root/usr/local/bin/containerd-stress" && ! -e "$root/usr/local/bin/buildkit-runc" ]]
pass 'installs the runtime binaries from the upstream archive layouts'

must_fail install_binaries "$source_path" arm64 "$root"
grep -Fq 'No artifact matching' "$TEST_DIR/output"
pass 'refuses artifacts of another architecture'

clean_root="$TEST_DIR/clean-root"
mkdir -p "$clean_root"
refuse_foreign_containerd "$clean_root"
pass 'accepts a machine without containerd'

foreign_root="$TEST_DIR/foreign-root"
mkdir -p "$foreign_root/usr/bin" "$foreign_root/etc/containerd"
printf 'containerd\n' > "$foreign_root/usr/bin/containerd"
must_fail refuse_foreign_containerd "$foreign_root"
grep -Fq "containerd that K2s did not install ('$foreign_root/usr/bin/containerd')" "$TEST_DIR/output"
printf 'disabled_plugins = ["cri"]\n' > "$foreign_root/etc/containerd/config.toml"
must_fail refuse_foreign_containerd "$foreign_root"
grep -Fq "containerd that K2s did not install ('$foreign_root/etc/containerd/config.toml')" "$TEST_DIR/output"
pass 'refuses to take over a containerd that came with the machine'

printf 'damaged\n' > "$source_path/runc.amd64"
must_fail verify_artifacts "$source_path"
grep -Fq 'do not match SHA256SUMS' "$TEST_DIR/output"
rm "$source_path/SHA256SUMS"
must_fail verify_artifacts "$source_path"
grep -Fq 'missing or incomplete' "$TEST_DIR/output"
pass 'rejects damaged or incomplete artifacts'

config="$(render_containerd_config 'registry.k8s.io/pause:3.10.1' 'dG9rZW4=')"
grep -Fxq '  sandbox_image = "registry.k8s.io/pause:3.10.1"' <<< "$config"
grep -Fxq '      SystemdCgroup = true' <<< "$config"
grep -Fxq '    bin_dir = "/opt/cni/bin"' <<< "$config"
grep -Fxq '    config_path = "/etc/containerd/certs.d"' <<< "$config"
grep -Fxq '    [plugins."io.containerd.grpc.v1.cri".registry.configs."shsk2s.azurecr.io".auth]' <<< "$config"
grep -Fxq '      auth = "dG9rZW4="' <<< "$config"
if render_containerd_config '' 'dG9rZW4=' | grep -q 'sandbox_image'; then exit 1; fi
pass 'configures containerd for the kubelet: systemd cgroups, pause image, registry directory and credential'

# the setting belongs to the table of the CRI plugin, so it stands before the first sub-table
[[ "$(render_containerd_config '' 'dG9rZW4=')" == *$'[plugins."io.containerd.grpc.v1.cri"]\n  image_pull_with_sync_fs = true\n\n  [plugins.'* ]]
[[ "$config" == *$'  sandbox_image = "registry.k8s.io/pause:3.10.1"\n  image_pull_with_sync_fs = true\n\n  [plugins.'* ]]
pass 'lets containerd write a pulled image to the disk, so that a power loss does not damage it'

buildkit_config="$(render_buildkit_config)"
[[ "$buildkit_config" == *$'[worker.oci]\n  enabled = false'* ]]
[[ "$buildkit_config" == *$'[worker.containerd]\n  enabled = true'* ]]
grep -Fxq '  address = "/run/containerd/containerd.sock"' <<< "$buildkit_config"
grep -Fxq '  namespace = "k8s.io"' <<< "$buildkit_config"
pass 'lets BuildKit build into the kubelet image store of containerd'

kubeadm() {
    case "$*" in
        'version -o short') printf 'v1.37.2\n' ;;
        'config images list --kubernetes-version v1.37.2') printf 'registry.k8s.io/kube-apiserver:v1.37.2\nregistry.k8s.io/pause:3.10.1\n' ;;
        *) return 1 ;;
    esac
}
# stand-in: a link to a file that does not exist cannot be created on every test machine
ln() { printf '%s\n' "$*" > "$TEST_DIR/ln-call"; }
configure_runtime 'dG9rZW4=' 'http://proxy:8080' 'localhost,.svc' "$root"
grep -Fxq '  sandbox_image = "registry.k8s.io/pause:3.10.1"' "$root/etc/containerd/config.toml"
[[ -d "$root/etc/containerd/certs.d" ]]
grep -Fxq 'ExecStart=/usr/local/bin/containerd' "$root/etc/systemd/system/containerd.service"
grep -Fxq 'Requires=containerd.service' "$root/etc/systemd/system/buildkit.service"
grep -Fxq 'ExecStart=/usr/local/bin/buildkitd --config /etc/buildkit/buildkitd.toml' "$root/etc/systemd/system/buildkit.service"
grep -Fxq '  namespace = "k8s.io"' "$root/etc/buildkit/buildkitd.toml"
for service in containerd buildkit; do
    grep -Fxq "Environment='HTTPS_PROXY=http://proxy:8080'" "$root/etc/systemd/system/$service.service.d/http-proxy.conf"
    grep -Fxq "Environment='NO_PROXY=localhost,.svc'" "$root/etc/systemd/system/$service.service.d/http-proxy.conf"
done
pass 'writes units, configuration and the proxy settings of both services'

[[ -d "$root/root/.config/containers" ]]
grep -Fxq -- "-sfn /root/.config/containers/auth.json $root/root/.config/containers/config.json" "$TEST_DIR/ln-call"
pass 'lets nerdctl use the registry credentials of the node'

refuse_foreign_containerd "$root"
pass 'continues on a machine whose containerd was installed by K2s'

configure_runtime 'dG9rZW4=' '' '' "$root"
for service in containerd buildkit; do
    [[ ! -e "$root/etc/systemd/system/$service.service.d/http-proxy.conf" ]]
done
pass 'removes the proxy settings when no proxy is used'

kubeadm() { return 1; }
configure_runtime 'dG9rZW4=' '' '' "$root" > "$TEST_DIR/output"
grep -Fq 'WARNING: Could not resolve the pause image' "$TEST_DIR/output"
if grep -q 'sandbox_image' "$root/etc/containerd/config.toml"; then exit 1; fi
pass 'keeps the containerd default pause image when kubeadm cannot name one'
unset -f kubeadm

auth_file="$TEST_DIR/auth.json"
printf '{\n  "auths": {\n    "shsk2s.azurecr.io": {\n      "auth": "cHJldHR5"\n    }\n  }\n}\n' > "$auth_file"
[[ "$(registry_credential "$auth_file")" == cHJldHR5 ]]
printf '{"auths":{"other.example":{"auth":"b3RoZXI="},"shsk2s.azurecr.io":{"auth":"Y29tcGFjdA=="}}}' > "$auth_file"
[[ "$(registry_credential "$auth_file")" == 'Y29tcGFjdA==' ]]
pass 'reads the registry credential stored by the Kubernetes package installation'

printf '{"auths":{"other.example":{"auth":"b3RoZXI="}}}' > "$auth_file"
must_fail registry_credential "$auth_file"
grep -Fq 'No credential for shsk2s.azurecr.io' "$TEST_DIR/output"
if grep -q 'b3RoZXI=' "$TEST_DIR/output"; then exit 1; fi
must_fail registry_credential "$TEST_DIR/missing.json"
grep -Fq 'install the Kubernetes packages first' "$TEST_DIR/output"
pass 'fails without a credential for the K2s registry and never uses the one of another registry'

# --- upgrade of the binaries --------------------------------------------------------------------
uname() { printf 'x86_64\n'; }
systemctl() { printf '%s\n' "$*" >> "$TEST_DIR/systemctl-calls"; }
printf 'runc\n' > "$source_path/runc.amd64"
write_fixture_checksums
printf '# K2s registry auth begin\n' >> "$root/etc/containerd/config.toml"
cp "$root/etc/containerd/config.toml" "$TEST_DIR/config-before"
rm -f "$root/usr/local/sbin/runc"
upgrade_binaries "$source_path" "$root"
[[ "$(cat "$root/usr/local/sbin/runc")" == runc ]]
cmp -s "$TEST_DIR/config-before" "$root/etc/containerd/config.toml"
[[ "$(cat "$TEST_DIR/systemctl-calls")" == daemon-reload ]]
pass 'upgrades only the binaries of a containerd installed by K2s and keeps its configuration'

must_fail upgrade_binaries "$source_path" "$clean_root"
grep -Fq 'was not installed by K2s' "$TEST_DIR/output"
[[ ! -e "$clean_root/usr/local/bin/containerd" ]]
pass 'refuses to upgrade the binaries of a containerd that K2s did not install'
unset -f uname systemctl

# --- invariants of the script files -------------------------------------------------------------
for script in download-containerd-artifacts.sh install-containerd-artifacts.sh; do
    cmp -s "$SCRIPTS_DIR/debian13/scripts/$script" "$SCRIPTS_DIR/debian12/scripts/$script"
done
pass 'Debian 12 and Debian 13 use identical scripts'

if grep -Eq 'systemctl[[:space:]]+(enable|start|restart)' "$SCRIPTS_DIR/debian13/scripts/install-containerd-artifacts.sh"; then exit 1; fi
pass 'the installation neither enables nor starts a service'

printf 'Passed=%s Failed=0 (isolated filesystem and command mocks; no node validation)\n' "$passed"
