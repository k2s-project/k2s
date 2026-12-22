#!/bin/bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
#
# SPDX-License-Identifier: Apache-2.0

# Command-mocked tests of the image, registry and addon image handling of native Linux nodes, for
# both container runtimes. Never call the real nerdctl, ctr, buildah, crictl, systemctl, ssh or jq.
set -euo pipefail
exec 2>&1
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MODULES_DIR="$REPO_ROOT/lib/modules/linux"
IMAGE_DIR="$REPO_ROOT/lib/scripts/linux/debian/host/image"
ADDON_DIR="$REPO_ROOT/lib/scripts/linux/debian/host/addon"
TEST_DIR="$(mktemp -d)"
trap 'rm -rf -- "$TEST_DIR"' EXIT
trap 'printf "FAIL: check in line %s\n" "$LINENO"' ERR
passed=0
pass() { passed=$((passed + 1)); printf 'PASS: %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*"; exit 1; }
must_fail() {
    if "$@" > "$TEST_DIR/output" 2>&1; then
        fail "expected a failure of: $*"
    fi
}
# Fails unless the recorded calls are exactly the given lines.
expect_calls() {
    if ! diff <(printf '%s\n' "$@") "$CALLS"; then
        fail 'unexpected calls (expected <, recorded >)'
    fi
}

export K2S_INSTALL_DIR="$REPO_ROOT"
export K2S_LOG_FILE="$TEST_DIR/k2s.log"
export CALLS="$TEST_DIR/calls"
# the configuration of the node
NODE_DIR="$TEST_DIR/node"
export K2S_CONTAINERD_CONFIG_FILE="$NODE_DIR/containerd/config.toml"
export K2S_CONTAINERD_REGISTRIES_DIR="$NODE_DIR/containerd/certs.d"
export K2S_CONTAINERD_PROXY_DROP_IN="$NODE_DIR/containerd/http-proxy.conf"
export K2S_BUILDKIT_CONFIG_FILE="$NODE_DIR/buildkit/buildkitd.toml"
export K2S_CONTAINERS_REGISTRIES_DIR="$NODE_DIR/containers/registries.conf.d"
export K2S_CONTAINER_AUTH_DIR="$NODE_DIR/auth"
export K2S_CONTAINER_AUTH_FILE="$NODE_DIR/auth/auth.json"
# answers of the stand-ins
export nerdctl_result=0 ctr_import_result=0 image_tags='' setup_runtime='' stored_images='' incomplete_images='' ctr_images_before='' ctr_images_after='' archive_image_names=''
with_credentials=' (with the registry credentials of the node)'

# Stand-ins that record their calls. The scripts under test run in their own shell and get them from the environment.
systemctl() { printf 'systemctl %s\n' "$*" >> "$CALLS"; }
sync() { printf 'sync\n' >> "$CALLS"; }
# 'images check' reports an image of $incomplete_images as incomplete until nerdctl fetched its content.
ctr() {
    local image="${*: -1}"
    printf 'ctr %s\n' "$*" >> "$CALLS"
    image="${image#name==}"
    case " $* " in
        *' images check '*)
            if [[ " $incomplete_images " == *" $image "* && ! -e "$CALLS.fetched" ]]; then
                printf 'REF TYPE DIGEST STATUS SIZE UNPACKED\n%s index sha256:feed incomplete (1/2) 1.0 MiB/2.0 MiB true\n' "$image"
            else
                printf 'REF TYPE DIGEST STATUS SIZE UNPACKED\n%s index sha256:feed complete (2/2) 2.0 MiB/2.0 MiB true\n' "$image"
            fi ;;
        *' images ls -q '*)
            [[ "${ctr_list_result:-0}" -eq 0 ]] || return 1
            if [[ -e "$CALLS.imported" ]]; then
                [[ -z "$ctr_images_after" ]] || printf '%s\n' $ctr_images_after
            else
                [[ -z "$ctr_images_before" ]] || printf '%s\n' $ctr_images_before
            fi ;;
        *' images ls '*) printf 'REF TYPE DIGEST SIZE PLATFORMS LABELS\n%s index sha256:feed 2.0 MiB linux/amd64 -\n' "$image" ;;
        *' images import '*)
            : > "$CALLS.imported"
            return "$ctr_import_result" ;;
    esac
}
dpkg() { printf 'amd64\n'; }
# Also records whether it got the registry credentials and the proxy of the node, and the input of a login.
nerdctl() {
    local credentials=''
    if [[ "${DOCKER_CONFIG:-}" == "$K2S_CONTAINER_AUTH_DIR" ]]; then
        credentials=' (with the registry credentials of the node)'
    fi
    printf 'nerdctl %s%s%s\n' "$*" "$credentials" "${HTTPS_PROXY:+ (through $HTTPS_PROXY, not for $NO_PROXY)}" >> "$CALLS"
    # 'image inspect' finds the images that the test put into the store
    case " $* " in *' image inspect '*) [[ " $stored_images " == *" ${*: -1} "* ]]; return ;; esac
    case " $* " in *' login '*) printf 'input: %s\n' "$(cat)" >> "$CALLS" ;; esac
    # a pull without unpacking brings the content that an image lacks
    case " $* " in *' pull --unpack=false '*) [[ "$nerdctl_result" -ne 0 ]] || : > "$CALLS.fetched" ;; esac
    return "$nerdctl_result"
}
buildah() {
    printf 'buildah %s\n' "$*" >> "$CALLS"
    case "$1" in
        images) printf '[]\n' ;;
        login) printf 'input: %s\n' "$(cat)" >> "$CALLS" ;;
        pull) printf 'Getting image source signatures\n0123456789ab\n' ;;
    esac
}
# 'inspecti' finds an image if the test gave it names.
crictl() {
    printf 'crictl %s\n' "$*" >> "$CALLS"
    if [[ "$1" == inspecti && -n "$image_tags" ]]; then
        printf 'image status\n'
    fi
}
# Answers the queries of the scripts: the fields of an image status from $image_tags, the runtime of a setup from $setup_runtime.
jq() {
    # a query without a file reads its input
    [[ -f "${*: -1}" ]] || cat > /dev/null
    case "$*" in
        *'.status.id'*) printf 'sha256:0123456789ab\n' ;;
        *'.status.repoTags[0]'*) printf '%s\n' "${image_tags%% *}" ;;
        *'.status.repoTags[]?'*) printf '%s\n' $image_tags ;;
        *'.LinuxContainerRuntime'*) printf '%s\n' "$setup_runtime" ;;
        # the names of the OCI index of an archive come from $archive_image_names
        *'io.containerd.image.name'*) [[ -z "$archive_image_names" ]] || printf '%s\n' $archive_image_names ;;
        *) printf 'jq stand-in: unexpected query: %s\n' "$*" >&2; return 1 ;;
    esac
}
export -f systemctl sync ctr dpkg nerdctl buildah crictl jq

installed_config=$'# Managed by K2s\nversion = 2\n  [plugins."io.containerd.grpc.v1.cri".registry.configs."preinstalled.example".auth]\n    auth = "installed"'
installed_buildkit_config=$'# Managed by K2s\n[worker.containerd]\n  enabled = true'
# Gives the node the configuration files of a fresh installation.
reset_node() {
    rm -rf "$NODE_DIR"
    mkdir -p "$K2S_CONTAINERD_REGISTRIES_DIR" "$(dirname "$K2S_BUILDKIT_CONFIG_FILE")"
    printf '%s\n' "$installed_config" > "$K2S_CONTAINERD_CONFIG_FILE"
    printf '%s\n' "$installed_buildkit_config" > "$K2S_BUILDKIT_CONFIG_FILE"
    : > "$CALLS"
}
# Prints a configuration file without its blank lines.
settings_of() { grep -v '^$' "$1"; }
# Runs an image script of a cluster with the given runtime, which has to succeed.
run_script() {
    local runtime="$1" script="$2"
    shift 2
    : > "$CALLS"
    if ! K2S_LINUX_RUNTIME="$runtime" bash "$IMAGE_DIR/$script" "$@" > "$TEST_DIR/output" 2>&1; then
        cat "$TEST_DIR/output"
        fail "$script failed on a $runtime cluster"
    fi
}

# --- node/containerd.sh -------------------------------------------------------------------------
source "$MODULES_DIR/node/containerd.sh"
registry='registry.example:5000'
hosts_file="$K2S_CONTAINERD_REGISTRIES_DIR/$registry/hosts.toml"
buildkit_entry_begin=$'\n# K2s registry registry.example:5000 begin\n[registry."registry.example:5000"]\n'
buildkit_entry_end=$'\n# K2s registry registry.example:5000 end'

reset_node
k2s_containerd_add_registry "$registry" true false
[[ "$(cat "$hosts_file")" == $'[host."http://registry.example:5000"]\n  capabilities = ["pull", "resolve", "push"]\n  skip_verify = false\n  plain_http = true' ]]
[[ "$(settings_of "$K2S_BUILDKIT_CONFIG_FILE")" == "$installed_buildkit_config$buildkit_entry_begin"$'  http = true\n  insecure = false'"$buildkit_entry_end" ]]
expect_calls 'systemctl try-restart buildkit'
pass 'makes a registry known to containerd, nerdctl and BuildKit'

k2s_containerd_add_registry "$registry" false true
[[ "$(cat "$hosts_file")" == $'[host."https://registry.example:5000"]\n  capabilities = ["pull", "resolve", "push"]\n  skip_verify = true\n  plain_http = false' ]]
[[ "$(settings_of "$K2S_BUILDKIT_CONFIG_FILE")" == "$installed_buildkit_config$buildkit_entry_begin"$'  http = false\n  insecure = true'"$buildkit_entry_end" ]]
pass 'replaces the settings of a registry that is added again'

: > "$CALLS"
k2s_containerd_login "$registry" user 'p@ss w"ord$1' true
expect_calls "nerdctl -n k8s.io --insecure-registry login -u user --password-stdin $registry$with_credentials" 'input: p@ss w"ord$1'
nerdctl_result=1
must_fail k2s_containerd_login "$registry" user wrong false
grep -Fq "nerdctl login to '$registry' failed" "$TEST_DIR/output"
nerdctl_result=0
pass 'logs in with the credentials file of the node and the password on standard input'

: > "$CALLS"
k2s_containerd_set_registry_auth "$registry" user first
k2s_containerd_set_registry_auth "$registry" user second
auth_entry=$'\n# K2s registry auth registry.example:5000 begin\n[plugins."io.containerd.grpc.v1.cri".registry.configs."registry.example:5000".auth]\n  auth = "'"$(printf 'user:second' | base64)"$'"\n# K2s registry auth registry.example:5000 end'
[[ "$(settings_of "$K2S_CONTAINERD_CONFIG_FILE")" == "$installed_config$auth_entry" ]]
expect_calls 'systemctl restart containerd' 'systemctl restart containerd'
pass 'gives containerd the credentials of a registry once, for the image pulls of the kubelet'

: > "$CALLS"
k2s_containerd_set_registry_auth preinstalled.example user other
[[ ! -s "$CALLS" ]]
[[ "$(settings_of "$K2S_CONTAINERD_CONFIG_FILE")" == "$installed_config$auth_entry" ]]
pass 'keeps the credentials that a registry got with the installation: a second table would stop containerd'

# a registry whose name is the start of the name of the other one
k2s_containerd_add_registry registry.example false false
: > "$CALLS"
k2s_containerd_remove_registry "$registry"
[[ ! -e "$K2S_CONTAINERD_REGISTRIES_DIR/$registry" ]]
[[ "$(settings_of "$K2S_CONTAINERD_CONFIG_FILE")" == "$installed_config" ]]
[[ "$(settings_of "$K2S_BUILDKIT_CONFIG_FILE")" == "$installed_buildkit_config"$'\n# K2s registry registry.example begin\n[registry."registry.example"]\n  http = false\n  insecure = false\n# K2s registry registry.example end' ]]
expect_calls 'systemctl try-restart buildkit' 'systemctl restart containerd'
[[ "$(k2s_containerd_list_registries)" == registry.example ]]
: > "$CALLS"
k2s_containerd_remove_registry "$registry"
expect_calls 'systemctl try-restart buildkit'
pass 'removes a registry with its credentials, leaves other registries alone and restarts containerd only for credentials'

for name in 'registry.example/path' 'registry.example; reboot' '../etc' ''; do
    must_fail k2s_containerd_add_registry "$name"
    must_fail k2s_containerd_remove_registry "$name"
    must_fail k2s_containerd_set_registry_auth "$name" user secret
done
[[ "$(k2s_containerd_list_registries)" == registry.example ]]
pass 'rejects a registry name that is no host name with an optional port'

# --- image scripts of a containerd cluster ------------------------------------------------------
reset_node
run_script containerd Push-Image.sh -n k2s.registry.local/app:1
expect_calls "nerdctl -n k8s.io push k2s.registry.local/app:1$with_credentials"
run_script containerd Tag-Image.sh -n app:1 -t k2s.registry.local/app:1
expect_calls "nerdctl -n k8s.io tag app:1 k2s.registry.local/app:1$with_credentials"
pass 'pushes and tags the images of containerd with nerdctl, although Buildah is installed'

# nerdctl knows an image by its names, not by the ID that the image list of the node shows
image_tags='docker.io/library/app:1 k2s.registry.local/app:1'
run_script containerd Tag-Image.sh -i 0123456789ab -t app:2
expect_calls 'crictl inspecti 0123456789ab' "nerdctl -n k8s.io tag docker.io/library/app:1 app:2$with_credentials"
image_tags=''
: > "$CALLS"
must_fail env K2S_LINUX_RUNTIME=containerd bash "$IMAGE_DIR/Tag-Image.sh" -i 0123456789ab -t app:2
grep -Fq 'No image with ID 0123456789ab was found on this node' "$TEST_DIR/output"
expect_calls 'crictl inspecti 0123456789ab'
pass 'tags a containerd image given by its ID under its first name, and reports an unknown ID'

image_tags='k2s.registry.local/app:1 docker.io/library/app:1'
run_script containerd Push-Image.sh -i 0123456789ab
expect_calls 'crictl inspecti 0123456789ab' "nerdctl -n k8s.io push k2s.registry.local/app:1$with_credentials"
image_tags=''
: > "$CALLS"
must_fail env K2S_LINUX_RUNTIME=containerd bash "$IMAGE_DIR/Push-Image.sh" -i 0123456789ab
grep -Fq 'No image with ID 0123456789ab and a name to push it to was found on this node' "$TEST_DIR/output"
expect_calls 'crictl inspecti 0123456789ab'
pass 'pushes a containerd image given by its ID under its first name, and reports an unknown ID'

context="$TEST_DIR/context"
mkdir -p "$context"
printf 'FROM scratch\n' > "$context/Dockerfile"
run_script containerd Build-Image.sh -d "$context" -n app -t 1 --build-arg A=1 --push
expect_calls 'systemctl start buildkit' \
    "nerdctl -n k8s.io build -f $context/Dockerfile -t app:1 --build-arg A=1 $context$with_credentials" \
    'sync' \
    "nerdctl -n k8s.io push app:1$with_credentials"
pass 'builds on a containerd node with nerdctl after starting BuildKit, writes the built image to the disk and pushes it'

printf "[Service]\nEnvironment='HTTPS_PROXY=http://172.19.1.1:8181'\nEnvironment='https_proxy=http://172.19.1.1:8181'\nEnvironment='NO_PROXY=localhost,.svc'\n" > "$K2S_CONTAINERD_PROXY_DROP_IN"
through_proxy=' (through http://172.19.1.1:8181, not for localhost,.svc)'
run_script containerd Build-Image.sh -d "$context" -n app -t 1 --build-arg A=1 --push
expect_calls 'systemctl start buildkit' \
    "nerdctl -n k8s.io build -f $context/Dockerfile -t app:1 --build-arg HTTPS_PROXY=http://172.19.1.1:8181 --build-arg https_proxy=http://172.19.1.1:8181 --build-arg NO_PROXY=localhost,.svc --build-arg A=1 $context$with_credentials$through_proxy" \
    'sync' \
    "nerdctl -n k8s.io push app:1$with_credentials$through_proxy"
rm "$K2S_CONTAINERD_PROXY_DROP_IN"
pass 'gives nerdctl and the steps of a build the proxy of the containerd service'

archive="$TEST_DIR/export/app.tar"
image_tags='docker.io/library/app:1 k2s.registry.local/app:1'
run_script containerd Export-Image.sh -n k2s.registry.local/app:1 -t "$archive" --docker-archive
expect_calls 'crictl inspecti k2s.registry.local/app:1' 'ctr -n k8s.io images check name==k2s.registry.local/app:1' \
    "ctr -n k8s.io images export --platform linux/amd64 $archive k2s.registry.local/app:1"
run_script containerd Export-Image.sh -n app:1 -t "$archive"
expect_calls 'crictl inspecti app:1' 'ctr -n k8s.io images check name==docker.io/library/app:1' \
    "ctr -n k8s.io images export --platform linux/amd64 $archive docker.io/library/app:1"
run_script containerd Export-Image.sh -i 0123456789ab -t "$archive"
expect_calls 'crictl inspecti 0123456789ab' 'ctr -n k8s.io images check name==docker.io/library/app:1' \
    "ctr -n k8s.io images export --platform linux/amd64 $archive docker.io/library/app:1"
image_tags='registry.example/team/app:1 docker.io/library/app:1'
run_script containerd Export-Image.sh -n app:1 -t "$archive"
expect_calls 'crictl inspecti app:1' 'ctr -n k8s.io images check name==docker.io/library/app:1' \
    "ctr -n k8s.io images export --platform linux/amd64 $archive docker.io/library/app:1"
image_tags='registry.example/team/app:1'
run_script containerd Export-Image.sh -n app:1 -t "$archive"
expect_calls 'crictl inspecti app:1' 'ctr -n k8s.io images check name==registry.example/team/app:1' \
    "ctr -n k8s.io images export --platform linux/amd64 $archive registry.example/team/app:1"
pass 'exports an image of containerd by its name: the requested one of several names, the first one for an ID'

# containerd does not download a layer whose files it has from another image; the export needs it
image_tags='registry.example:5000/team/app:1'
incomplete_images='registry.example:5000/team/app:1'
run_script containerd Export-Image.sh -n registry.example:5000/team/app:1 -t "$archive"
expect_calls 'crictl inspecti registry.example:5000/team/app:1' \
    'ctr -n k8s.io images check name==registry.example:5000/team/app:1' \
    'ctr -n k8s.io images ls name==registry.example:5000/team/app:1' \
    "nerdctl -n k8s.io pull --unpack=false -q registry.example:5000/team/app@sha256:feed$with_credentials" \
    'ctr -n k8s.io images check name==registry.example:5000/team/app:1' \
    "ctr -n k8s.io images export --platform linux/amd64 $archive registry.example:5000/team/app:1"
if grep -Fq 'is not complete on this node' "$TEST_DIR/output"; then
    fail 'an image whose content was fetched is reported as incomplete'
fi
rm -f "$CALLS.fetched"
nerdctl_result=1
run_script containerd Export-Image.sh -n registry.example:5000/team/app:1 -t "$archive"
grep -Fq 'The content of image registry.example:5000/team/app:1 is not complete on this node and could not be fetched from its registry' "$TEST_DIR/output"
nerdctl_result=0 image_tags='' incomplete_images=''
pass 'fetches the content that a containerd image lacks by its digest before the export, and names the image when that fails'

# an image named by a digest is fetched from its repository, without the digest of its name
rm -f "$CALLS.fetched"
image_tags='registry.example:5000/team/app@sha256:0ld'
incomplete_images='registry.example:5000/team/app@sha256:0ld'
run_script containerd Export-Image.sh -n registry.example:5000/team/app@sha256:0ld -t "$archive"
grep -Fxq "nerdctl -n k8s.io pull --unpack=false -q registry.example:5000/team/app@sha256:feed$with_credentials" "$CALLS"
rm -f "$CALLS.fetched"
image_tags='' incomplete_images=''
pass 'fetches the content of a containerd image named by a digest from its repository'

printf 'layer' > "$TEST_DIR/blob"
printf '{}' > "$TEST_DIR/index.json"
tar -cf "$TEST_DIR/oci.tar" -C "$TEST_DIR" blob index.json
rm -f "$CALLS.imported"
run_script containerd Import-Image.sh -t "$TEST_DIR/oci.tar"
expect_calls 'ctr -n k8s.io images ls -q' "ctr -n k8s.io images import --local --sync-fs $TEST_DIR/oci.tar" 'sync'
rm -f "$CALLS.imported"
# the index names one image fully and one by a tag only, which ctr stores as 'import-<date>:<tag>'; coredns came from elsewhere
ctr_import_result=1 ctr_images_before='registry.k8s.io/pause:3.10' archive_image_names='k2s.local/broken:v1 v2' \
  ctr_images_after='registry.k8s.io/pause:3.10 k2s.local/broken:v1 import-2026-12-22:v2 registry.k8s.io/coredns:v1.12.0'
: > "$CALLS"
must_fail env K2S_LINUX_RUNTIME=containerd bash "$IMAGE_DIR/Import-Image.sh" -t "$TEST_DIR/oci.tar"
expect_calls 'ctr -n k8s.io images ls -q' "ctr -n k8s.io images import --local --sync-fs $TEST_DIR/oci.tar" 'ctr -n k8s.io images ls -q' 'ctr -n k8s.io images rm k2s.local/broken:v1 import-2026-12-22:v2'
grep -Fq 'Keeping 1 image record(s) that were added during the failed import but are not named by' "$TEST_DIR/output" "$K2S_LOG_FILE"
ctr_import_result=0 ctr_images_before='' ctr_images_after='' archive_image_names=''
rm -f "$TEST_DIR/index.json"
# without the image names of the node a failed import could not tell the names of the archive from those of the node
rm -f "$CALLS.imported"
: > "$CALLS"
must_fail env K2S_LINUX_RUNTIME=containerd ctr_list_result=1 bash "$IMAGE_DIR/Import-Image.sh" -t "$TEST_DIR/oci.tar"
grep -Fq 'The images of this node cannot be listed' "$TEST_DIR/output"
expect_calls 'ctr -n k8s.io images ls -q'
rm -f "$CALLS.imported"
printf 'no archive' > "$TEST_DIR/broken.tar"
: > "$CALLS"
must_fail env K2S_LINUX_RUNTIME=containerd bash "$IMAGE_DIR/Import-Image.sh" -t "$TEST_DIR/broken.tar"
grep -Fq 'could not be read as a tar archive' "$TEST_DIR/output"
[[ ! -s "$CALLS" ]]
pass 'imports an archive into containerd with one ctr import, removes only the records of the archive on a failed unpack, and rejects non-archives'

run_script containerd Remove-Image.sh -n app:1
expect_calls 'crictl inspecti app:1' 'crictl inspecti localhost/app:1' "nerdctl -n k8s.io rmi app:1$with_credentials"
image_tags='docker.io/library/app:1 k2s.registry.local/app:1'
run_script containerd Remove-Image.sh -n app:1
expect_calls 'crictl inspecti app:1' "nerdctl -n k8s.io rmi app:1$with_credentials"
image_tags='docker.io/library/app:1'
run_script containerd Remove-Image.sh -n app:1
expect_calls 'crictl inspecti app:1' 'crictl rmi sha256:0123456789ab'
image_tags=''
run_script containerd Remove-Image.sh -i 0123456789ab
expect_calls 'crictl rmi 0123456789ab'
run_script containerd Clean-Images.sh
expect_calls 'crictl images -o json'
pass 'removes one of several names of a containerd image with nerdctl, the image with its last name or by its ID, and cleans in the store of containerd only'

run_script containerd registry/Add-Registry.sh --registry "$registry" --username user --password secret --plain-http
grep -Fxq '  plain_http = true' "$hosts_file"
expect_calls 'systemctl try-restart buildkit' \
    "nerdctl -n k8s.io --insecure-registry login -u user --password-stdin $registry$with_credentials" 'input: secret' \
    'systemctl restart containerd'
[[ ! -e "$K2S_CONTAINERS_REGISTRIES_DIR" ]]
run_script containerd registry/List-Registries.sh
grep -Fxq " - $registry" "$TEST_DIR/output"
run_script containerd registry/Remove-Registry.sh --registry "$registry"
expect_calls 'systemctl try-restart buildkit' 'systemctl restart containerd' "nerdctl -n k8s.io logout $registry$with_credentials"
run_script containerd registry/List-Registries.sh
grep -Fq '(no custom registries configured)' "$TEST_DIR/output"
pass 'adds, lists and removes a registry of a containerd node without a restart of CRI-O'

# --- image scripts of a CRI-O cluster -----------------------------------------------------------
reset_node
run_script crio Push-Image.sh -n k2s.registry.local/app:1
expect_calls 'buildah inspect k2s.registry.local/app:1' 'buildah push k2s.registry.local/app:1'
run_script crio Tag-Image.sh -n app:1 -t k2s.registry.local/app:1
expect_calls 'buildah inspect app:1' 'buildah tag app:1 k2s.registry.local/app:1'
run_script crio Build-Image.sh -d "$context" -n app -t 1
expect_calls "buildah bud --layers -f $context/Dockerfile -t app:1 $context"
run_script crio Remove-Image.sh -n app:1
expect_calls 'buildah rmi app:1'
pass 'keeps Buildah for the images of a CRI-O cluster'

run_script crio registry/Add-Registry.sh --registry "$registry" --username user --password secret --skip-verify
expect_calls "buildah login --authfile $K2S_CONTAINER_AUTH_FILE --tls-verify=false -u user --password-stdin $registry" 'input: secret' \
    'systemctl daemon-reload' 'systemctl restart crio'
[[ -f "$K2S_CONTAINERS_REGISTRIES_DIR/registry.example%3A5000.conf" ]]
[[ ! -e "$K2S_CONTAINERD_REGISTRIES_DIR/$registry" ]]
[[ "$(settings_of "$K2S_BUILDKIT_CONFIG_FILE")" == "$installed_buildkit_config" ]]
pass 'keeps the registry settings of CRI-O on a CRI-O cluster and leaves containerd alone'

# --- runtime of the cluster ---------------------------------------------------------------------
config_dir="$TEST_DIR/config"
mkdir -p "$config_dir"
printf '{}\n' > "$config_dir/setup.json"
# Runs an image script without a runtime from the caller.
run_script_with_setup() {
    : > "$CALLS"
    if ! env -u K2S_LINUX_RUNTIME K2S_CONFIG_DIR="$config_dir" bash "$IMAGE_DIR/$1" "${@:2}" > "$TEST_DIR/output" 2>&1; then
        cat "$TEST_DIR/output"
        fail "$1 failed with the runtime '$setup_runtime' in the setup"
    fi
}
setup_runtime=containerd
run_script_with_setup Tag-Image.sh -n app:1 -t app:2
expect_calls "nerdctl -n k8s.io tag app:1 app:2$with_credentials"
setup_runtime=''
run_script_with_setup Tag-Image.sh -n app:1 -t app:2
expect_calls 'buildah inspect app:1' 'buildah tag app:1 app:2'
pass 'takes the runtime from the setup of the cluster when the caller names none, and CRI-O for a setup without one'

# --- images of addons ---------------------------------------------------------------------------
(
    source "$ADDON_DIR/Export-Addon.sh"
    K2S_LINUX_RUNTIME=containerd
    : > "$CALLS"
    [[ "$(addon_export_pull registry.k8s.io/pause:3.10)" == registry.k8s.io/pause:3.10 ]]
    expect_calls "nerdctl -n k8s.io image inspect registry.k8s.io/pause:3.10$with_credentials" \
        "nerdctl -n k8s.io pull -q registry.k8s.io/pause:3.10$with_credentials" 'sync'
    stored_images='registry.k8s.io/pause:3.10'
    : > "$CALLS"
    [[ "$(addon_export_pull registry.k8s.io/pause:3.10)" == registry.k8s.io/pause:3.10 ]]
    expect_calls "nerdctl -n k8s.io image inspect registry.k8s.io/pause:3.10$with_credentials"
    K2S_LINUX_RUNTIME=crio
    : > "$CALLS"
    [[ "$(addon_export_pull registry.k8s.io/pause:3.10)" == 0123456789ab ]]
    expect_calls 'buildah pull -q registry.k8s.io/pause:3.10'
)
pass 'pulls the images of an addon export into the image store of the cluster runtime: containerd by name and only if missing, CRI-O by ID'

(
    source "$ADDON_DIR/Import-Addon.sh"
    ssh() { printf 'ssh %s\n' "${*: -1}" >> "$CALLS"; }
    scp() { printf 'scp %s\n' "${*: -1}" >> "$CALLS"; }
    ssh_key=/keys/id_rsa
    K2S_LINUX_RUNTIME=containerd
    : > "$CALLS"
    addon_import_image_on_worker 192.0.2.10 worker "$TEST_DIR/oci.tar"
    remote="$(sed -n 's/^scp worker@192[.]0[.]2[.]10://p' "$CALLS")"
    [[ "$remote" == /var/tmp/k2s-image-import-*.tar ]]
    expect_calls "scp worker@192.0.2.10:$remote" "ssh sudo ctr -n k8s.io images import --local --sync-fs $remote && sync 2>&1" "ssh sudo rm -f $remote"
    K2S_LINUX_RUNTIME=crio
    : > "$CALLS"
    addon_import_image_on_worker 192.0.2.10 worker "$TEST_DIR/oci.tar"
    remote="$(sed -n 's/^scp worker@192[.]0[.]2[.]10://p' "$CALLS")"
    expect_calls "scp worker@192.0.2.10:$remote" "ssh sudo buildah pull oci-archive:$remote 2>&1" "ssh sudo rm -f $remote"
)
pass 'loads the images of an addon import on a worker into the image store of the cluster runtime'

# --- invariants of the script files -------------------------------------------------------------
for script in "$MODULES_DIR/node/containerd.sh" "$IMAGE_DIR"/{Build,Export,Import,Push,Remove,Tag}-Image.sh "$IMAGE_DIR/Clean-Images.sh" \
    "$IMAGE_DIR"/registry/{Add,List,Remove}-Registr*.sh "$ADDON_DIR"/{Export,Import}-Addon.sh; do
    bash -n "$script"
done
pass 'the changed scripts are valid Bash'

# Buildah works on the image store of CRI-O, so no script may choose it without asking for the runtime of the cluster
for script in "$IMAGE_DIR"/*.sh "$IMAGE_DIR"/registry/*.sh "$ADDON_DIR"/*.sh; do
    if grep -q 'buildah' "$script" && ! grep -q 'k2s_runtime_load' "$script"; then
        fail "$script uses Buildah without the runtime of the cluster"
    fi
done
pass 'every script that can use Buildah asks for the runtime of the cluster'

printf 'Passed=%s Failed=0 (command stand-ins; no node validation)\n' "$passed"
