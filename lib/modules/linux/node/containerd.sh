#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0
#
# Images and registries of a node that runs containerd. nerdctl and BuildKit work on the image store
# that the kubelet reads. A registry is made known to containerd, nerdctl and BuildKit.

if [[ -n ${K2S_CONTAINERD_SH_LOADED:-} ]]; then
  return 0
fi
readonly K2S_CONTAINERD_SH_LOADED=1

if [[ -z "${K2S_INSTALL_DIR:-}" ]]; then
  containerd_module_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
  export K2S_INSTALL_DIR="$(cd "$containerd_module_dir/../../../.." && pwd)"
fi

source "${K2S_INSTALL_DIR}/lib/modules/linux/common/logging.sh"
source "${K2S_INSTALL_DIR}/lib/modules/linux/node/runtime.sh"

: "${K2S_CONTAINERD_REGISTRIES_DIR:=/etc/containerd/certs.d}"
: "${K2S_BUILDKIT_CONFIG_FILE:=/etc/buildkit/buildkitd.toml}"
# The registry credentials of a node are in one file, the auth file of Buildah. nerdctl reads and writes
# it through the link 'config.json' that install-containerd-artifacts.sh creates in the directory of that file.
: "${K2S_CONTAINER_AUTH_DIR:=/root/.config/containers}"
# proxy settings that K2s gives the containerd service of a node
: "${K2S_CONTAINERD_PROXY_DROP_IN:=/etc/systemd/system/containerd.service.d/http-proxy.conf}"
# first words of the marker lines around the settings that K2s adds for a registry to a configuration file
readonly K2S_CONTAINERD_REGISTRY_AUTH_MARKER='K2s registry auth'
readonly K2S_BUILDKIT_REGISTRY_MARKER='K2s registry'

# Prints the proxy settings of the containerd service of this node, one assignment per line.
# Nothing is printed for a node without a proxy.
k2s_containerd_proxy_env() {
  [[ -r "$K2S_CONTAINERD_PROXY_DROP_IN" ]] || return 0
  sed -n "s/^Environment='\(.*\)'\$/\1/p" "$K2S_CONTAINERD_PROXY_DROP_IN" | grep -iE '^(https?|no)_proxy=' || true
}

# Runs nerdctl on the images that the kubelet uses, with the registry credentials of the node and the
# proxy of its containerd service. nerdctl login and nerdctl build (for registry access tokens) contact
# a registry from the nerdctl process itself and read no proxy setting of the node; pull and push go
# through the containerd service, which uses its own proxy drop-in.
k2s_containerd_nerdctl() (
  while IFS= read -r proxy_assignment; do
    export "$proxy_assignment"
  done < <(k2s_containerd_proxy_env)
  DOCKER_CONFIG="$K2S_CONTAINER_AUTH_DIR" nerdctl -n "$K2S_CONTAINERD_NAMESPACE" "$@"
)

# Succeeds if the image store has all content of an image.
k2s_containerd_image_content_is_complete() {
  ctr -n "$K2S_CONTAINERD_NAMESPACE" images check "name==$1" 2>/dev/null | grep '[[:space:]]complete[[:space:]]' >/dev/null
}

# Fetches the content that an image lacks. containerd does not download a layer whose files it already
# has from another image, so an image can run without all of its content; an export needs all of it.
# The content is fetched by the digest of the image, so that a tag that moved in the registry does not
# change the image of the node. Succeeds if the content is complete afterwards.
k2s_containerd_complete_image_content() {
  local image="$1" digest repository
  if k2s_containerd_image_content_is_complete "$image"; then
    return 0
  fi
  digest="$(ctr -n "$K2S_CONTAINERD_NAMESPACE" images ls "name==$image" 2>/dev/null | awk 'NR==2 { print $3 }')" || return 1
  [[ -n "$digest" ]] || return 1
  # the repository of the image is its name without a digest and without the tag of its last path component
  repository="${image%%@*}"
  [[ "${repository##*/}" != *:* ]] || repository="${repository%:*}"
  k2s_log INFO "Fetching the content that image $image lacks on this node"
  k2s_containerd_nerdctl pull --unpack=false -q "$repository@$digest" >/dev/null 2>&1 || true
  k2s_containerd_image_content_is_complete "$image"
}

# Prints a registry name as a pattern for grep and sed. Only a host name with an optional port passes:
# the name becomes part of paths and patterns, and containerd configures registries per host.
k2s_containerd_registry_pattern() {
  local registry="${1:-}"
  if [[ ! "$registry" =~ ^[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?(:[0-9]{1,5})?$ ]]; then
    k2s_log ERROR "Invalid registry name '$registry': containerd needs a host name with an optional port"
    return 1
  fi
  printf '%s\n' "${registry//./[.]}"
}

# K2s keeps the settings of a registry in a configuration file as a block between two marker lines,
# to find them again. Removes the block of a registry.
k2s_containerd_remove_block() {
  local file="$1" marker="$2" pattern="$3"
  [[ -f "$file" ]] || return 0
  sed -i "/^# $marker $pattern begin\$/,/^# $marker $pattern end\$/d" "$file"
}

# Replaces the block of a registry in a configuration file by the given lines.
k2s_containerd_replace_block() {
  local file="$1" marker="$2" registry="$3" pattern="$4"
  shift 4
  k2s_containerd_remove_block "$file" "$marker" "$pattern" || return 1
  {
    printf '\n# %s %s begin\n' "$marker" "$registry"
    printf '%s\n' "$@"
    printf '# %s %s end\n' "$marker" "$registry"
  } >> "$file"
}

# Writes the hosts.toml of a registry, which containerd and nerdctl read on each pull and push, and the
# entry of the registry for BuildKit, which pulls the base images of a build itself.
k2s_containerd_add_registry() {
  local registry="${1:-}" plain_http="${2:-false}" skip_verify="${3:-false}" pattern scheme=https directory
  pattern="$(k2s_containerd_registry_pattern "$registry")" || return 1
  if [[ "$plain_http" == true ]]; then
    scheme=http
  else
    plain_http=false
  fi
  if [[ "$skip_verify" != true ]]; then
    skip_verify=false
  fi

  directory="$K2S_CONTAINERD_REGISTRIES_DIR/$registry"
  k2s_log INFO "Configuring registry '$registry' for containerd in $directory/hosts.toml (plain http=$plain_http, skip verify=$skip_verify)"
  mkdir -p "$directory" || return 1
  cat <<EOF > "$directory/hosts.toml" || return 1
[host."$scheme://$registry"]
  capabilities = ["pull", "resolve", "push"]
  skip_verify = $skip_verify
  plain_http = $plain_http
EOF
  chmod 644 "$directory/hosts.toml" || return 1

  k2s_containerd_replace_block "$K2S_BUILDKIT_CONFIG_FILE" "$K2S_BUILDKIT_REGISTRY_MARKER" "$registry" "$pattern" \
    "[registry.\"$registry\"]" "  http = $plain_http" "  insecure = $skip_verify" || return 1
  # a running BuildKit reads its configuration only at its start
  systemctl try-restart buildkit
}

# Logs in to a registry with nerdctl, which stores the credentials for pulls, pushes and builds. The
# password goes through standard input, so that it is neither an argument of a process nor in a log.
k2s_containerd_login() {
  local registry="${1:-}" user="${2:-}" password="${3:-}" insecure="${4:-false}" output
  local -a flags=()
  k2s_containerd_registry_pattern "$registry" >/dev/null || return 1
  if [[ "$insecure" == true ]]; then
    flags=(--insecure-registry)
  fi

  k2s_log INFO "Logging into registry '$registry' via nerdctl"
  if ! output="$(printf '%s' "$password" | k2s_containerd_nerdctl "${flags[@]}" login -u "$user" --password-stdin "$registry" 2>&1)"; then
    k2s_log ERROR "nerdctl login to '$registry' failed: $output"
    return 1
  fi
}

k2s_containerd_logout() {
  local registry="${1:-}" output
  k2s_containerd_registry_pattern "$registry" >/dev/null || return 1
  k2s_log INFO "Logging out of registry '$registry' via nerdctl"
  if ! output="$(k2s_containerd_nerdctl logout "$registry" 2>&1)"; then
    k2s_log WARN "nerdctl logout from '$registry' failed: $output"
  fi
}

# Gives containerd the credentials of a registry: with them the kubelet pulls the images of pods. They
# replace earlier credentials that K2s added for the registry. A registry that has credentials from the
# installation keeps them: a second table of the same registry would make the configuration invalid.
# containerd is restarted only if its configuration got the credentials.
k2s_containerd_set_registry_auth() {
  local registry="${1:-}" user="${2:-}" password="${3:-}" pattern auth
  pattern="$(k2s_containerd_registry_pattern "$registry")" || return 1
  k2s_containerd_remove_block "$K2S_CONTAINERD_CONFIG_FILE" "$K2S_CONTAINERD_REGISTRY_AUTH_MARKER" "$pattern" || return 1
  # the dots match the quotes around the name of the registry
  if grep -q "registry[.]configs[.].$pattern.[.]auth" "$K2S_CONTAINERD_CONFIG_FILE"; then
    k2s_log INFO "containerd keeps the credentials for '$registry' that it got with the installation"
    return 0
  fi

  auth="$(printf '%s:%s' "$user" "$password" | base64 | tr -d '\n')" || return 1
  k2s_log INFO "Adding the credentials for '$registry' to containerd"
  k2s_containerd_replace_block "$K2S_CONTAINERD_CONFIG_FILE" "$K2S_CONTAINERD_REGISTRY_AUTH_MARKER" "$registry" "$pattern" \
    "[plugins.\"io.containerd.grpc.v1.cri\".registry.configs.\"$registry\".auth]" "  auth = \"$auth\"" || return 1
  systemctl restart containerd
}

# Removes what k2s_containerd_add_registry and k2s_containerd_set_registry_auth added for a registry.
# containerd is restarted only if it had credentials for the registry.
k2s_containerd_remove_registry() {
  local registry="${1:-}" pattern
  pattern="$(k2s_containerd_registry_pattern "$registry")" || return 1

  k2s_log INFO "Removing registry '$registry' from containerd"
  rm -rf "${K2S_CONTAINERD_REGISTRIES_DIR:?}/$registry" || return 1
  k2s_containerd_remove_block "$K2S_BUILDKIT_CONFIG_FILE" "$K2S_BUILDKIT_REGISTRY_MARKER" "$pattern" || return 1
  systemctl try-restart buildkit || return 1

  if grep -qs "^# $K2S_CONTAINERD_REGISTRY_AUTH_MARKER $pattern begin\$" "$K2S_CONTAINERD_CONFIG_FILE"; then
    k2s_containerd_remove_block "$K2S_CONTAINERD_CONFIG_FILE" "$K2S_CONTAINERD_REGISTRY_AUTH_MARKER" "$pattern" || return 1
    systemctl restart containerd
  fi
}

# Prints the registries that are configured for containerd, one per line.
k2s_containerd_list_registries() {
  local hosts_file
  for hosts_file in "$K2S_CONTAINERD_REGISTRIES_DIR"/*/hosts.toml; do
    [[ -f "$hosts_file" ]] || continue
    basename "$(dirname "$hosts_file")"
  done
}

# Writes hosts.toml and BuildKit mirror entries for every mirror registry configured in cfg/config.json.
# BuildKit gets the mirror of a registry in the entry of the registry, and the setting of the mirror host in an entry of
# that host: a host has one table in the configuration, also when several registries use it as their mirror.
k2s_containerd_configure_mirror_registries() {
  local mirrors registry mirror server pattern directory mirror_host mirror_pattern
  mirrors=$(jq -r '.smallsetup.mirrorRegistries // [] | .[] | "\(.registry) \(.mirror)"' "$K2S_INSTALL_DIR/cfg/config.json") || return 1
  [[ -n $mirrors ]] || return 0
  while read -r registry mirror; do
    [[ -n $registry && -n $mirror ]] || continue
    pattern="$(k2s_containerd_registry_pattern "$registry")" || return 1
    # a mirror can serve its images below a path; the BuildKit entry of the mirror is that of its host
    mirror_host="${mirror%%/*}"
    mirror_pattern="$(k2s_containerd_registry_pattern "$mirror_host")" || return 1
    server="https://$registry"
    [[ "$registry" == 'docker.io' ]] && server='https://registry-1.docker.io'
    directory="$K2S_CONTAINERD_REGISTRIES_DIR/$registry"
    k2s_log INFO "Configuring containerd registry mirror '$mirror' for '$registry'."
    mkdir -p "$directory" || return 1
    cat <<EOF > "$directory/hosts.toml" || return 1
server = "$server"

[host."https://$mirror"]
  capabilities = ["pull", "resolve"]
  skip_verify = true

[host."$server"]
  capabilities = ["pull", "resolve"]
EOF
    chmod 644 "$directory/hosts.toml" || return 1
    if [[ -f "$K2S_BUILDKIT_CONFIG_FILE" ]]; then
      k2s_containerd_replace_block "$K2S_BUILDKIT_CONFIG_FILE" "$K2S_BUILDKIT_REGISTRY_MARKER" "$registry" "$pattern" \
        "[registry.\"$registry\"]" "  mirrors = [\"$mirror\"]" || return 1
      # the entry of the mirror host stays when the registry is removed: another registry can use the same mirror
      k2s_containerd_replace_block "$K2S_BUILDKIT_CONFIG_FILE" "$K2S_BUILDKIT_REGISTRY_MARKER" "$mirror_host" "$mirror_pattern" \
        "[registry.\"$mirror_host\"]" "  insecure = true" || return 1
    fi
  done <<< "$mirrors"
  systemctl try-restart buildkit 2>/dev/null || true
}

# Imports the image archives (<images dir>/*.tar, taken from the extracted LinuxNodeArtifacts.zip) into the
# image store of the kubelet, so that kubeadm and the cluster components do not pull them online.
# Without images (online installation) nothing is done.
k2s_containerd_import_offline_images() {
  local images_dir="${1:-}" archive count=0
  [[ -n "$images_dir" ]] && compgen -G "$images_dir/*.tar" >/dev/null || { k2s_log INFO '[Images] No offline images available; images will be pulled online.'; return 0; }
  for archive in "$images_dir"/*.tar; do
    k2s_log INFO "[Images] Importing $(basename "$archive")."
    # --sync-fs: see k2s_runtime_image_import_command
    ctr -n "$K2S_CONTAINERD_NAMESPACE" images import --local --sync-fs "$archive" >/dev/null || { k2s_log ERROR "[Images] Could not import $(basename "$archive")."; return 1; }
    count=$((count + 1))
  done
  k2s_runtime_sync_image_store
  k2s_log INFO "[Images] Imported $count offline images."
}

# Removes the containerd and BuildKit mirror entries configured by k2s_containerd_configure_mirror_registries,
# with the entries of the mirror hosts: all mirror registries go, so no registry uses them any more.
k2s_containerd_remove_mirror_registries() {
  k2s_runtime_containerd_is_managed || return 0
  local registry mirror pattern
  while read -r registry mirror; do
    [[ -n $registry ]] || continue
    pattern="$(k2s_containerd_registry_pattern "$registry" 2>/dev/null)" || continue
    rm -rf "${K2S_CONTAINERD_REGISTRIES_DIR:?}/$registry"
    k2s_containerd_remove_block "$K2S_BUILDKIT_CONFIG_FILE" "$K2S_BUILDKIT_REGISTRY_MARKER" "$pattern" || true
    pattern="$(k2s_containerd_registry_pattern "${mirror%%/*}" 2>/dev/null)" || continue
    k2s_containerd_remove_block "$K2S_BUILDKIT_CONFIG_FILE" "$K2S_BUILDKIT_REGISTRY_MARKER" "$pattern" || true
  done < <(jq -r '.smallsetup.mirrorRegistries // [] | .[] | "\(.registry) \(.mirror)"' "$K2S_INSTALL_DIR/cfg/config.json" 2>/dev/null)
  return 0
}
