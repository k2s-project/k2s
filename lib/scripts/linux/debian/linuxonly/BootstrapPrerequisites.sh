#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

# Installs the basic host tools needed before the K2s installation can start (jq, unzip, ssh, flock, ip, ss, ...)
# from the offline package (bin/LinuxNodeArtifacts.zip, packages/debian13/prereqs). Does nothing when all tools are
# available or when the package carries no offline artifacts (online installation).
# Uses only plain bash and the tools every Debian host has, because jq is not available yet.

set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
K2S_INSTALL_DIR="${K2S_INSTALL_DIR:-$(cd "$script_dir/../../../../../" && pwd)}"
export K2S_INSTALL_DIR
export K2S_LOG_FILE="${K2S_LOG_FILE:-/var/log/k2s.log}"
source "$K2S_INSTALL_DIR/lib/modules/linux/common/logging.sh"

tools=(jq unzip flock ssh ssh-keygen ip ss sysctl modprobe chattr lsattr fuser openssl sudo)
missing=()
for tool in "${tools[@]}"; do
  command -v "$tool" >/dev/null 2>&1 || missing+=("$tool")
done
(( ${#missing[@]} > 0 )) || exit 0

zip="$K2S_INSTALL_DIR/bin/LinuxNodeArtifacts.zip"
if [[ ! -f "$zip" ]]; then
  k2s_log WARN "[Prerequisites] Missing host tools (${missing[*]}) and no offline artifacts available; install them manually."
  exit 0
fi
[[ ${EUID} -eq 0 ]] || { k2s_log ERROR "[Prerequisites] Missing host tools (${missing[*]}); run as root to install them from the package."; exit 1; }

work="$(mktemp -d "${TMPDIR:-/tmp}/k2s-prereqs.XXXXXX")"
trap 'rm -rf "$work"' EXIT
k2s_log INFO "[Prerequisites] Installing missing host tools (${missing[*]}) from '$zip'."
member='packages/debian13/prereqs/*'
if command -v unzip >/dev/null 2>&1; then
  unzip -q "$zip" "$member" -d "$work"
elif command -v bsdtar >/dev/null 2>&1; then
  bsdtar -xf "$zip" -C "$work" 'packages/debian13/prereqs'
elif command -v python3 >/dev/null 2>&1; then
  python3 -c 'import sys, zipfile
z = zipfile.ZipFile(sys.argv[1])
z.extractall(sys.argv[2], [n for n in z.namelist() if n.startswith("packages/debian13/prereqs/")])' "$zip" "$work"
else
  k2s_log ERROR "[Prerequisites] Neither unzip, bsdtar nor python3 is available to read '$zip'."
  exit 1
fi
compgen -G "$work/packages/debian13/prereqs/*.deb" >/dev/null || { k2s_log ERROR "[Prerequisites] '$zip' contains no packages/debian13/prereqs/*.deb. Rebuild the package with the current 'k2s system package --for-offline-installation'."; exit 1; }

# Install only what is needed: the package providing a missing tool plus bundled packages that are not installed yet
# (new dependencies). Packages already installed are never touched, so base system libraries are not replaced.
declare -A tool_package=([jq]=jq [unzip]=unzip [flock]=util-linux [ssh]=openssh-client [ssh-keygen]=openssh-client
  [ip]=iproute2 [ss]=iproute2 [sysctl]=procps [modprobe]=kmod [chattr]=e2fsprogs [lsattr]=e2fsprogs [fuser]=psmisc
  [openssl]=openssl [sudo]=sudo)
declare -A wanted=()
for tool in "${missing[@]}"; do wanted["${tool_package[$tool]}"]=1; done
debs=()
for deb in "$work"/packages/debian13/prereqs/*.deb; do
  pkg="$(dpkg-deb -f "$deb" Package)"
  if [[ -n "${wanted[$pkg]:-}" ]] || ! dpkg-query -W -f='${Status}' "$pkg" 2>/dev/null | grep -q '^install ok installed'; then
    debs+=("$deb")
  fi
done
(( ${#debs[@]} > 0 )) || { k2s_log ERROR "[Prerequisites] No bundled package provides the missing tools (${missing[*]})."; exit 1; }
# apt orders the installation (pre-dependencies) and works offline because only local archives are given
DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "${debs[@]}"

for tool in "${tools[@]}"; do
  command -v "$tool" >/dev/null 2>&1 || { k2s_log ERROR "[Prerequisites] Tool '$tool' is still not available after installing the offline packages."; exit 1; }
done
k2s_log INFO '[Prerequisites] Host tools installed.'