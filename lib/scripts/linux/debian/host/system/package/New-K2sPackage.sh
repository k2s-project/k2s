#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

# Creates an offline installation package (zip) of K2s on a Linux host.
# Options: --profile Dev|Lite (Lite omits build metadata and the rootfs tarball), --addons-list (comma-separated
# addon names, e.g. "ingress nginx,monitoring"; "none" excludes all addons; default: all addons),
# --for-offline-installation (bundle Debian packages and container images for an install without internet; like Windows, off by default),
# --k8s-bins (directory with locally built Linux kubeadm, kubelet and kubectl that replace the packaged binaries).
# Contents: the repository tree (except .git, .vscode, .gitignore and large cloud images), the offline artifacts archive bin/LinuxNodeArtifacts.zip
# (packages/debian13/{kubernetes,buildah,prereqs} Debian packages, tools/ with yq, helm and krew, and images/ container images as OCI archives), plus package-manifest.json and checksums.

set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export K2S_INSTALL_DIR="${K2S_INSTALL_DIR:-$(cd "$script_dir/../../../../../../.." && pwd)}"
export K2S_LOG_FILE="${K2S_LOG_FILE:-/tmp/k2s-package.log}"

source "$K2S_INSTALL_DIR/lib/modules/linux/common/logging.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/common/validation.sh"

target_dir=""
package_name=""
proxy="${K2S_PACKAGE_PROXY:-}"
include_gpu=false
os_name="debian13"
profile="Dev"
addons_list=""
k8s_bins=""
offline=false
certificate=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    -d|--target-dir) target_dir="$2"; shift 2 ;;
    -n|--name) package_name="$2"; shift 2 ;;
    -p|--proxy) proxy="$2"; shift 2 ;;
    --os) os_name="$2"; shift 2 ;;
    --include-gpu) include_gpu=true; shift ;;
    --profile) profile="$2"; shift 2 ;;
    --addons-list) addons_list="$2"; shift 2 ;;
    --k8s-bins) k8s_bins="$2"; shift 2 ;;
    --for-offline-installation) offline=true; shift ;;
    --certificate) certificate="$2"; shift 2 ;;
    -h|--help)
      echo "Usage: New-K2sPackage.sh -d <target-dir> -n <name.zip> [-p <proxy>] [--os <debian13>] [--include-gpu] [--profile Dev|Lite] [--addons-list <list|none>] [--k8s-bins <dir>] [--for-offline-installation] [--certificate <file.pfx>]"
      exit 0 ;;
    *) k2s_log ERROR "[Package] Unknown option: $1"; exit 1 ;;
  esac
done

[[ -n "$target_dir" ]] || { k2s_log ERROR "[Package] --target-dir is required"; exit 1; }
[[ -n "$package_name" ]] || { k2s_log ERROR "[Package] --name is required"; exit 1; }
case "${profile,,}" in
  dev) profile="Dev" ;;
  lite) profile="Lite" ;;
  *) k2s_log ERROR "[Package] --profile must be Dev or Lite (got '$profile')"; exit 1 ;;
esac
[[ "$package_name" == *.zip ]] || { k2s_log ERROR "[Package] package name must end with .zip"; exit 1; }
[[ "$package_name" != */* ]] || { k2s_log ERROR "[Package] package name must not contain path separators"; exit 1; }

# Signing tools (openssl, osslsigncode, zip, unzip, python3) are checked first and never installed by K2s
if [[ -n "$certificate" ]]; then
  source "$script_dir/Sign-K2sPackage.sh"
  k2s_initialize_signing || exit 1
fi

# Required tools and the Debian package providing each of them
declare -A tool_packages=([zip]=zip [ctr]=containerd [sha256sum]=coreutils [apt-get]=apt [dpkg-query]=dpkg [dpkg-deb]=dpkg [gpg]=gpg [curl]=curl)
required_tools=(zip sha256sum apt-get dpkg-query dpkg-deb ctr)
# The Kubernetes/CRI-O repository setup runs in download-only mode and needs gpg and curl installed on this host
[[ "$offline" == true ]] && required_tools+=(gpg curl)
find_missing_tools() {
  missing_cmds=()
  local cmd
  for cmd in "${required_tools[@]}"; do
    command -v "$cmd" >/dev/null 2>&1 || missing_cmds+=("$cmd")
  done
}

find_missing_tools
if (( ${#missing_cmds[@]} > 0 )); then
  missing_pkgs=()
  for cmd in "${missing_cmds[@]}"; do
    k2s_log WARN "[Package] Required tool '$cmd' is missing (Debian package '${tool_packages[$cmd]}')"
    missing_pkgs+=("${tool_packages[$cmd]}")
  done
  if command -v apt-get >/dev/null 2>&1 && [[ "$(id -u)" -eq 0 ]]; then
    mapfile -t missing_pkgs < <(printf '%s\n' "${missing_pkgs[@]}" | sort -u)
    k2s_log INFO "[Package] Trying to install the missing package(s) online: ${missing_pkgs[*]}"
    apt_opts=(-o Acquire::Retries=2)
    [[ -n "$proxy" ]] && apt_opts+=(-o "Acquire::http::Proxy=$proxy" -o "Acquire::https::Proxy=$proxy")
    if DEBIAN_FRONTEND=noninteractive apt-get "${apt_opts[@]}" update -qq \
      && DEBIAN_FRONTEND=noninteractive apt-get "${apt_opts[@]}" install -y "${missing_pkgs[@]}"; then
      k2s_log INFO "[Package] Installation finished, re-checking required tools"
    else
      k2s_log ERROR "[Package] Online installation of the missing package(s) failed"
    fi
    find_missing_tools
  else
    k2s_log WARN "[Package] Cannot install automatically (apt-get unavailable or not running as root)"
  fi
  if (( ${#missing_cmds[@]} > 0 )); then
    k2s_log ERROR "[Package] Required command(s) still not available: ${missing_cmds[*]}"
    k2s_log ERROR "[Package] Install them manually, e.g.: sudo apt-get install -y ${missing_pkgs[*]:-zip containerd gpg curl}"
    exit 1
  fi
fi
nodeext_scripts="$K2S_INSTALL_DIR/cfg/nodeextension/$os_name/scripts"
[[ -d "$nodeext_scripts" ]] || { k2s_log ERROR "[Package] unsupported OS '$os_name' (no $nodeext_scripts)"; exit 1; }
[[ -x "$K2S_INSTALL_DIR/k2s" ]] || { k2s_log ERROR "[Package] k2s binary not found in $K2S_INSTALL_DIR; build it first"; exit 1; }

if [[ -n "$k8s_bins" ]]; then
  [[ "$offline" == true ]] || { k2s_log ERROR "[Package] --k8s-bins requires --for-offline-installation (the binaries are placed into the packaged .deb files)"; exit 1; }
  [[ -d "$k8s_bins" ]] || { k2s_log ERROR "[Package] --k8s-bins directory not found: $k8s_bins"; exit 1; }
  k8s_bins="$(cd "$k8s_bins" && pwd)"
  for tool in kubeadm kubelet kubectl; do
    [[ -f "$k8s_bins/$tool" ]] || { k2s_log ERROR "[Package] --k8s-bins is missing $tool in $k8s_bins"; exit 1; }
    [[ "$(head -c 4 "$k8s_bins/$tool" | od -An -c | tr -d " ")" == "177ELF" ]] \
      || { k2s_log ERROR "[Package] $k8s_bins/$tool is not a Linux (ELF) binary"; exit 1; }
  done
fi

mkdir -p "$target_dir"
target_dir="$(cd "$target_dir" && pwd)"
zip_path="$target_dir/$package_name"
if [[ -n "$certificate" ]]; then
  k2s_check_signing_output "$zip_path" || exit 1
fi
stage="$(mktemp -d "${TMPDIR:-/tmp}/k2s-package.XXXXXX")"
trap 'rm -rf "$stage"' EXIT

k2s_log INFO "[Package] Staging in $stage"

# Like the Windows package, the whole repository is packaged except for an exclusion list
tar_excludes=(--exclude=./.git --exclude=./.vscode --exclude=./.gitignore
  --exclude='./bin/*genericcloud*.qcow2')  # Large guest cloud images are not needed in the package (both profiles)
if [[ "$target_dir" == "$K2S_INSTALL_DIR"/* ]]; then
  tar_excludes+=("--exclude=./${target_dir#"$K2S_INSTALL_DIR"/}")  # never package the output directory
fi
(cd "$K2S_INSTALL_DIR" && tar -cf - "${tar_excludes[@]}" .) | tar -xf - -C "$stage"
if [[ -n "$certificate" ]]; then
  staged_link="$(find "$stage" -type l -print -quit)" \
    || { k2s_log ERROR '[Signing] Could not inspect the package tree for symbolic links.'; exit 1; }
  if [[ -n "$staged_link" ]]; then
    k2s_log ERROR '[Signing] Symbolic links in the package tree are not supported for signed packages.'
    exit 1
  fi
fi

if [[ "$profile" == "Lite" ]]; then
  k2s_log INFO "[Profile] Lite: omitting build metadata and the rootfs tarball"
  rm -rf "$stage/build"
  rm -f "$stage/bin/Kubemaster-Base.rootfs.tar.gz"
fi

# Addon selection (same semantics as the Windows package):
# - no list: all addons; "none": no addon, shared modules and addons/common stay
# - list: addon names, multi-implementation addons as "<addon> <implementation>" (e.g. "ingress nginx")
included_addons=()
select_addons() {
  local root="$stage/addons" dir name impl key item found_impl
  [[ -d "$root" ]] || return 0
  declare -A all_paths=() selected=()
  for dir in "$root"/*/; do
    name="$(basename "$dir")"
    [[ "$name" != "common" && -f "${dir}addon.manifest.yaml" ]] || continue
    found_impl=false
    for impl in "$dir"*/; do
      [[ -f "${impl}Enable.ps1" ]] || continue
      found_impl=true
      all_paths["$name $(basename "$impl")"]="addons/$name/$(basename "$impl")"
    done
    if [[ "$found_impl" == false && -f "${dir}Enable.ps1" ]]; then
      all_paths["$name"]="addons/$name"
    fi
  done

  if [[ "${addons_list,,}" == "none" ]]; then
    k2s_log INFO "[Addons] Excluding all addons (shared modules and addons/common are kept)"
    for dir in "$root"/*/; do
      [[ "$(basename "$dir")" == "common" ]] || rm -rf "$dir"
    done
    return 0
  fi

  if [[ -z "$addons_list" ]]; then
    for key in "${!all_paths[@]}"; do included_addons+=("$key"); done
    k2s_log INFO "[Addons] Including all ${#all_paths[@]} addon implementations"
    return 0
  fi

  IFS="," read -ra items <<< "$addons_list"
  for item in "${items[@]}"; do
    item="$(echo "$item" | xargs)"
    [[ -n "$item" ]] || continue
    if [[ -n "${all_paths[$item]+x}" ]]; then
      selected["$item"]=1
    else
      k2s_log WARN "[Addons] Unknown addon '$item' ignored"
    fi
  done

  # Remove unselected implementations; drop addon folders without any selected implementation
  for dir in "$root"/*/; do
    name="$(basename "$dir")"
    [[ "$name" != "common" && -f "${dir}addon.manifest.yaml" ]] || continue
    found_impl=false
    for impl in "$dir"*/; do
      [[ -f "${impl}Enable.ps1" ]] || continue
      found_impl=true
      [[ -n "${selected["$name $(basename "$impl")"]+x}" ]] || rm -rf "$impl"
    done
    if [[ "$found_impl" == false ]]; then
      [[ -n "${selected[$name]+x}" ]] || rm -rf "$dir"
    else
      compgen -G "$dir*/Enable.ps1" >/dev/null || rm -rf "$dir"
    fi
  done

  for key in "${!selected[@]}"; do included_addons+=("$key"); done
  k2s_log INFO "[Addons] Included: ${included_addons[*]:-<none>}"
}
select_addons

# Debian packages
config_rel="lib/modules/windows/infra/k2s.infra.module/config/config.module.psm1"
repo_root="$(cd "$script_dir/../../../../../../.." && pwd)"
k8s_version=""
for root in "$K2S_INSTALL_DIR" "$repo_root"; do
  [[ -f "$root/$config_rel" ]] || continue
  k8s_version="$(sed -n '/function Get-DefaultK8sVersion/,/^}/p' "$root/$config_rel" \
    | grep -Eo "v[0-9]+\.[0-9]+\.[0-9]+" | head -n1 || true)"
  [[ -z "$k8s_version" ]] || break
done
[[ -n "$k8s_version" ]] || { k2s_log ERROR "[Package] cannot resolve default Kubernetes version from '$K2S_INSTALL_DIR/$config_rel' or '$repo_root/$config_rel'"; exit 1; }

# Offline artifacts are staged outside the package tree and shipped as one archive (like WindowsNodeArtifacts.zip on Windows)
artifacts_dir="$(mktemp -d "${TMPDIR:-/tmp}/k2s-linuxnode-artifacts.XXXXXX")"
signing_work=""
kubeadm_dir=""
apt_snapshot_dir=""
apt_snapshot_manifest=""
apt_state_dir=""
apt_lock_acquired=false
restore_host_apt_files() {
  [[ -n "$apt_snapshot_manifest" ]] || return 0
  while read -r state path; do
    if [[ "$state" == "1" ]]; then
      mkdir -p "$(dirname "$path")"
      cp -a -- "$apt_snapshot_dir$path" "$path"
    else
      rm -f -- "$path"
    fi
  done < "$apt_snapshot_manifest"
}
trap 'restore_host_apt_files; [[ "$apt_lock_acquired" == true ]] && flock -u 9 2>/dev/null || true; exec 9>&-; rm -rf "$stage" "$artifacts_dir"; [[ -z "$signing_work" ]] || rm -rf "$signing_work"; [[ -z "$kubeadm_dir" ]] || rm -rf "$kubeadm_dir"; [[ -z "$apt_snapshot_dir" ]] || rm -rf "$apt_snapshot_dir"; [[ -z "$apt_state_dir" ]] || rm -rf "$apt_state_dir"' EXIT
if [[ -n "$certificate" ]]; then
  signing_work="$(mktemp -d "${TMPDIR:-/tmp}/k2s-signing.XXXXXX")"
  k2s_prepare_signing_verification "$signing_work" || exit 1
fi
artifacts_zip_rel="bin/LinuxNodeArtifacts.zip"
pkg_dir="$artifacts_dir/packages/$os_name"
download_offline_artifacts() {
mkdir -p "$pkg_dir/kubernetes" "$pkg_dir/buildah" "$artifacts_dir/images"
export K2S_PACKAGE_DOWNLOAD_ONLY=true

# Package creation must not change the host APT configuration: the files the downloaders touch are restored on exit.
k2s_require_command flock
exec 9>/run/lock/k2s-node-package.lock
flock -x 9
apt_lock_acquired=true
apt_snapshot_dir="$(mktemp -d "${TMPDIR:-/tmp}/k2s-apt-snapshot.XXXXXX")"
apt_snapshot_manifest="$apt_snapshot_dir/manifest"
: > "$apt_snapshot_manifest"
for apt_path in \
  /etc/apt/apt.conf.d/10sandbox-for-k2s \
  /etc/apt/apt.conf.d/90k2s-proxy \
  /etc/apt/apt.conf.d/95k2s-proxy \
  /etc/apt/sources.list.d/kubernetes.list \
  /etc/apt/sources.list.d/cri-o.list \
  /etc/apt/sources.list.d/nvidia-container-toolkit.list \
  /usr/share/keyrings/kubernetes-apt-keyring.gpg \
  /usr/share/keyrings/cri-o-apt-keyring.gpg \
  /usr/share/keyrings/nvidia-container-toolkit-keyring.gpg; do
  if [[ -e "$apt_path" || -L "$apt_path" ]]; then
    mkdir -p "$apt_snapshot_dir$(dirname "$apt_path")"
    cp -a -- "$apt_path" "$apt_snapshot_dir$apt_path"
    printf '1 %s\n' "$apt_path" >> "$apt_snapshot_manifest"
  else
    printf '0 %s\n' "$apt_path" >> "$apt_snapshot_manifest"
  fi
done

# Dependencies are resolved against an empty package database, like for the node package, so the bundle holds the
# complete dependency set and does not depend on what is installed on this host. The target host is not upgraded by
# that: install-k8s-packages.sh and install-buildah-packages.sh keep installed packages and add only missing ones.
apt_state_dir="$(mktemp -d "${TMPDIR:-/tmp}/k2s-apt-state.XXXXXX")"
mkdir -p "$apt_state_dir/lists/partial" "$apt_state_dir/cache/archives/partial"
: > "$apt_state_dir/status"
printf 'Dir::State::status "%s";\nDir::State::extended_states "%s";\nDir::State::lists "%s";\nDir::Cache "%s";\nDir::Cache::archives "%s";\n' \
  "$apt_state_dir/status" \
  "$apt_state_dir/extended_states" \
  "$apt_state_dir/lists" \
  "$apt_state_dir/cache" \
  "$apt_state_dir/cache/archives" > "$apt_state_dir/apt.conf"
chmod 600 "$apt_state_dir/apt.conf"
export APT_CONFIG="$apt_state_dir/apt.conf"
export K2S_APT_CONFIG="$apt_state_dir/apt.conf"

k2s_log INFO "[Package] Downloading Kubernetes packages ($k8s_version)"
bash "$nodeext_scripts/download-k8s-packages.sh" "$pkg_dir/kubernetes" "$k8s_version" "$proxy"
k2s_log INFO "[Package] Downloading buildah packages"
bash "$nodeext_scripts/download-buildah-packages.sh" "$pkg_dir/buildah" "$proxy"

# CLI tools (yq, helm, krew) that 'k2s install' otherwise downloads; versions come from the install script
k2s_log INFO "[Package] Downloading CLI tools"
tools_dir="$artifacts_dir/tools"
cli_script="$K2S_INSTALL_DIR/lib/modules/windows/node/k2s.node.module/linuxnode/distros/scripts/install-cli-tools.sh"
cli_version() { sed -n "s/^[[:space:]]*$1=\"\(.*\)\"/\1/p" "$cli_script" | head -n 1; }
yq_version="$(cli_version YQ_VERSION)"; helm_version="$(cli_version HELM_VERSION)"; krew_version="$(cli_version KREW_VERSION)"
[[ -n "$yq_version" && -n "$helm_version" && -n "$krew_version" ]] || { k2s_log ERROR "[Package] cannot resolve tool versions from $cli_script"; exit 1; }
tool_arch="$(dpkg --print-architecture)"
mkdir -p "$tools_dir"
curl_opts=(-fL --silent --show-error --retry 3)
[[ -n "$proxy" ]] && curl_opts+=(--proxy "$proxy")
curl "${curl_opts[@]}" -o "$tools_dir/yq_linux_${tool_arch}" "https://github.com/mikefarah/yq/releases/download/${yq_version}/yq_linux_${tool_arch}"
curl "${curl_opts[@]}" -o "$tools_dir/helm-${helm_version}-linux-${tool_arch}.tar.gz" "https://get.helm.sh/helm-${helm_version}-linux-${tool_arch}.tar.gz"
curl "${curl_opts[@]}" -o "$tools_dir/krew-linux_${tool_arch}.tar.gz" "https://github.com/kubernetes-sigs/krew/releases/download/${krew_version}/krew-linux_${tool_arch}.tar.gz"

# Basic host tools required by 'k2s install' before it starts (jq, unzip, ssh, flock, ip, ss, ...);
# BootstrapPrerequisites.sh installs them from the package when they are missing on the host
k2s_log INFO "[Package] Downloading host prerequisite packages"
bash "$nodeext_scripts/download-prereq-packages.sh" "$pkg_dir/prereqs" "$proxy"

# Local Kubernetes binaries replace the ones inside the downloaded .deb files (same effect as --k8s-bins on Windows,
# which swaps the exes inside the node artifacts). Must run after the download, which recreates its target folder.
replace_deb_binary() {
  local deb="$1" tool="$2" work
  work="$(mktemp -d "${TMPDIR:-/tmp}/k2s-deb.XXXXXX")"
  dpkg-deb -R "$deb" "$work"
  [[ -f "$work/usr/bin/$tool" ]] || { rm -rf "$work"; k2s_log ERROR "[Package] $(basename "$deb") has no /usr/bin/$tool"; return 1; }
  install -m 755 "$k8s_bins/$tool" "$work/usr/bin/$tool"
  rm -f "$work/DEBIAN/md5sums"
  dpkg-deb --root-owner-group -b "$work" "$deb.new" >/dev/null
  mv -f "$deb.new" "$deb"
  rm -rf "$work"
}
if [[ -n "$k8s_bins" ]]; then
  k2s_require_command dpkg-deb
  for tool in kubeadm kubelet kubectl; do
    deb="$(find "$pkg_dir/kubernetes" -maxdepth 1 -name "${tool}_*.deb" | head -n 1)"
    [[ -n "$deb" ]] || { k2s_log ERROR "[Package] no $tool .deb found to replace"; exit 1; }
    k2s_log INFO "[Package] Replacing $tool in $(basename "$deb") with local build from $k8s_bins"
    replace_deb_binary "$deb" "$tool"
  done
  if ! "$k8s_bins/kubeadm" version -o short 2>/dev/null | grep -qx "$k8s_version"; then
    k2s_log WARN "[Package] Local kubeadm does not report version $k8s_version; install checks the packaged version"
  fi
fi

# Credentials (user:password) for shsk2s.azurecr.io: environment overrides the base64 token in bin/registry.dat that K2s uses for the same registry
registry_credentials=""
if [[ -n "${K2S_PACKAGE_REGISTRY_USER:-}" && -n "${K2S_PACKAGE_REGISTRY_PASSWORD:-}" ]]; then
  registry_credentials="$K2S_PACKAGE_REGISTRY_USER:$K2S_PACKAGE_REGISTRY_PASSWORD"
elif [[ -f "$K2S_INSTALL_DIR/bin/registry.dat" ]]; then
  registry_credentials="$(sed '1s/^\xEF\xBB\xBF//' "$K2S_INSTALL_DIR/bin/registry.dat" | tr -d '\r\n[:space:]' | base64 -d 2>/dev/null || true)"
fi
# Container images as OCI archives
export_images() {
  local ref archive platform
  local -a pull_opts
  k2s_require_command ctr
  [[ -n "$proxy" ]] && export HTTPS_PROXY="$proxy" HTTP_PROXY="$proxy"
  platform="linux/$(dpkg --print-architecture)"
  while IFS= read -r ref; do
    [[ -n "$ref" ]] || continue
    archive="$artifacts_dir/images/$(echo "$ref" | sed -e 's#/#_#g' -e 's#:#__#g').tar"
    k2s_log INFO "[Package] Exporting image $ref"
    pull_opts=(--platform "$platform")
    # shsk2s.azurecr.io does not allow anonymous pulls (401); use the registry token K2s ships for it
    if [[ "$ref" == shsk2s.azurecr.io/* ]]; then
      if [[ -n "$registry_credentials" ]]; then
        pull_opts+=(--user "$registry_credentials")
      else
        k2s_log WARN "[Package] No registry credentials available (bin/registry.dat or K2S_PACKAGE_REGISTRY_USER/_PASSWORD); pulling $ref anonymously will fail with 401"
      fi
    fi
    ctr -n k2s-package images pull "${pull_opts[@]}" "$ref" || { k2s_log ERROR "[Package] Could not pull image $ref"; return 1; }
    ctr -n k2s-package images export --platform "$platform" "$archive" "$ref"
    ctr -n k2s-package images rm "$ref" >/dev/null || k2s_log WARN "[Package] could not remove temporary image $ref"
  done
}

# kubeadm lists the control-plane images; when it is not installed on the packaging host, use the one from the downloaded .deb
kubeadm_cmd="$(command -v kubeadm || true)"
if [[ -z "$kubeadm_cmd" ]]; then
  kubeadm_deb="$(find "$pkg_dir/kubernetes" -maxdepth 1 -name 'kubeadm_*.deb' | head -n 1)"
  [[ -n "$kubeadm_deb" ]] || { k2s_log ERROR "[Package] kubeadm not found on host and no kubeadm .deb downloaded; cannot determine Kubernetes images"; exit 1; }
  k2s_require_command dpkg-deb
  kubeadm_dir="$(mktemp -d "${TMPDIR:-/tmp}/k2s-kubeadm.XXXXXX")"
  dpkg-deb -x "$kubeadm_deb" "$kubeadm_dir"
  kubeadm_cmd="$kubeadm_dir/usr/bin/kubeadm"
fi
images="$("$kubeadm_cmd" config images list --kubernetes-version "$k8s_version" | grep -E '^[^[:space:]]+/[^[:space:]]+:[^[:space:]]+$')" \
  || { k2s_log ERROR "[Package] could not determine Kubernetes images with $kubeadm_cmd"; exit 1; }
# Flannel images are taken from the cluster manifest so the package always matches what the cluster runs
flannel_manifest="$K2S_INSTALL_DIR/lib/modules/windows/node/k2s.node.module/linuxnode/distros/containernetwork/masternode/flannel.template.yml"
flannel_images="$(grep -Eo 'docker\.io/flannel/[A-Za-z0-9_./-]+:[A-Za-z0-9_.-]+' "$flannel_manifest" | sort -u)"
[[ -n "$flannel_images" ]] || { k2s_log ERROR "[Package] no flannel images found in $flannel_manifest"; exit 1; }
images+=$'\n'"$flannel_images"
# The ClusterIP webhook is deployed during install, so its image must be bundled for offline installs
webhook_manifest="$K2S_INSTALL_DIR/lib/manifests/clusterip-webhook/deployment.yaml"
webhook_images="$(grep -Eo 'ghcr\.io/k2s-project/k2s-clusterip-webhook:[A-Za-z0-9_.-]+' "$webhook_manifest" | sort -u || true)"
[[ -n "$webhook_images" ]] || { k2s_log ERROR "[Package] no clusterip-webhook image found in $webhook_manifest"; exit 1; }
images+=$'\n'"$webhook_images"
if [[ "$include_gpu" == true && -f "$K2S_INSTALL_DIR/addons/gpu-node/addon.manifest.yaml" ]]; then
  images+=$'\n'"$(grep -Eo 'nvcr\.io/nvidia/[A-Za-z0-9_./-]+:[A-Za-z0-9_.-]+' "$K2S_INSTALL_DIR/addons/gpu-node/addon.manifest.yaml" | sort -u)"
fi
printf '%s\n' "$images" | sort -u | export_images

if [[ -n "$certificate" ]]; then
  k2s_sign_linux_files "$artifacts_dir" "$signing_work" || exit 1
fi
k2s_log INFO "[Package] Creating $artifacts_zip_rel"
mkdir -p "$stage/bin"
rm -f "$stage/$artifacts_zip_rel"
(cd "$artifacts_dir" && zip -qr "$stage/$artifacts_zip_rel" .)
}

if [[ "$offline" == true ]]; then
  download_offline_artifacts
else
  k2s_log INFO "[Package] Skipping Debian packages and container images (use --for-offline-installation to bundle them)"
fi

if [[ -n "$certificate" ]]; then
  k2s_sign_windows_files "$stage" "$signing_work" || exit 1
  k2s_sign_windows_artifacts "$stage/bin/WindowsNodeArtifacts.zip" "$signing_work" || exit 1
  if [[ "$offline" != true ]]; then
    k2s_sign_linux_artifacts "$stage/bin/LinuxNodeArtifacts.zip" "$signing_work" || exit 1
  fi
  k2s_sign_linux_files "$stage" "$signing_work" || exit 1
fi

# Manifest and checksums
addons_json() {
  local first=true a
  for a in "${included_addons[@]:-}"; do
    [[ -n "$a" ]] || continue
    $first || printf ","
    first=false
    printf "\"%s\"" "$a"
  done
}
cat > "$stage/package-manifest.json" <<EOF
{
  "kind": "$([[ "$offline" == true ]] && echo k2s-linux-offline-package || echo k2s-linux-package)",
  "forOfflineInstallation": $offline,
  "artifactsArchive": $([[ "$offline" == true ]] && echo "\"$artifacts_zip_rel\"" || echo null),
  "os": "$os_name",
  "architecture": "$(dpkg --print-architecture)",
  "kubernetesVersion": "$k8s_version",
  "includesGpu": $include_gpu,
  "profile": "$profile",
  "localK8sBins": $([[ -n "$k8s_bins" ]] && echo true || echo false),
  "addons": [$(addons_json)],
  "createdAt": "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
}
EOF
rm -f "$stage/SHA256SUMS.p7s"
(cd "$stage" && find . -type f ! -path ./SHA256SUMS -print0 | sort -z | xargs -0 sha256sum > SHA256SUMS)

if [[ -e "$zip_path.p7s" ]]; then
  k2s_log WARN "[Package] Existing $zip_path.p7s is not updated and does not authenticate the new package."
fi

rm -f "$zip_path"
if ! (cd "$stage" && zip -qr "$zip_path" .); then
  rm -f "$zip_path"
  k2s_log ERROR "[Package] Could not create $zip_path."
  exit 1
fi
if [[ -n "$certificate" ]]; then
  unset pfx_password
fi
k2s_log INFO "[Package] Created $zip_path"