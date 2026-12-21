#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

# Isolated tests for GPU package fallback, ownership recording and node-reset purging.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
test_dir="$repo_root/test/.gpu-package-ownership-$BASHPID"
installer="$repo_root/cfg/nodeextension/debian13/scripts/install-nvidia-gpu-packages.sh"
mkdir "$test_dir"
trap '/bin/rm -rf -- "$test_dir"' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "PASS: $*"; }

status_file="$test_dir/installed"
ownership_file="$test_dir/state/toolkit-packages"
mock_log="$test_dir/mock.log"
mkdir -p "$test_dir/bin" "$test_dir/state" "$test_dir/empty-packages" "$test_dir/packages"
touch "$status_file"
printf '#!/bin/sh\nexit 0\n' > "$test_dir/bin/nvidia-container-runtime"
chmod +x "$test_dir/bin/nvidia-container-runtime"

dpkg-query() {
  local package="${*: -1}"
  if [[ $package == "${MOCK_CONFIG_FILES_PACKAGE:-}" ]]; then
    printf 'deinstall ok config-files'
  elif [[ $package == "${MOCK_PREEXISTING_PACKAGE:-}" ]]; then
    printf 'deinstall ok installed'
  elif grep -Fq "$package"$'\t' "$MOCK_STATUS_FILE"; then
    awk -F '\t' -v package="$package" '$1 == package { print $2; exit }' "$MOCK_STATUS_FILE"
  else
    printf 'unknown ok not-installed'
  fi
}

# A mock .deb is an empty file named after its package.
dpkg-deb() {
  local package
  package="$(basename "$2" .deb)"
  if [[ ${3:-} == Package ]]; then
    printf '%s\n' "$package"
  else
    printf 'Package: %s\nVersion: 1.18.0-1\nArchitecture: amd64\n' "$package"
  fi
}

mock_add_installed() {
  mock_set_status "$1" 'install ok installed'
}

mock_set_status() {
  local package="$1" status="$2"
  grep -Fv "$package"$'\t' "$MOCK_STATUS_FILE" > "$MOCK_STATUS_FILE.new" || true
  mv "$MOCK_STATUS_FILE.new" "$MOCK_STATUS_FILE"
  printf '%s\t%s\n' "$package" "$status" >> "$MOCK_STATUS_FILE"
}

sudo() {
  [[ "${1:-}" != fuser ]] || return 1
  if [[ "${1:-}" == DEBIAN_FRONTEND=noninteractive ]]; then shift; fi
  case "${1:-}" in
    mkdir) shift; command mkdir "$@"; return ;;
    touch) shift; command touch "$@"; return ;;
    rm) shift; command rm "$@"; return ;;
    tee) shift; command tee "$@"; return ;;
    install) shift; command install "$@"; return ;;
    mktemp) shift; command mktemp "$@"; return ;;
    chmod) shift; command chmod "$@"; return ;;
    gpg)
      shift
      while [[ $# -gt 0 ]]; do
        if [[ $1 == -o ]]; then
          shift
          cat > "$1"
          return
        fi
        shift
      done
      return 1 ;;
    apt-get)
      shift
      printf 'apt-get %s\n' "$*" >> "$MOCK_LOG"
      case " $* " in
        *' update '*) return 0 ;;
        *' --simulate '*) printf '%s\n' "${MOCK_APT_PLAN:-}"; return 0 ;;
        *' install '*)
          if [[ ! -f "$MOCK_OWNERSHIP_FILE" ]] || ! grep -Fxq nvidia-container-toolkit "$MOCK_OWNERSHIP_FILE"; then
            fail 'apt-get ran before per-package ownership was recorded'
          fi
          # Only the offline installation restricts APT to the node package.
          if [[ "$*" == *Dir::Etc::sourcelist=* ]]; then
            grep -Fxq libnvidia-container-tools "$MOCK_OWNERSHIP_FILE" \
              || fail 'offline apt-get ran before per-package ownership was recorded'
            if [[ ${MOCK_INSTALL_MODE:-success} == partial ]]; then
              mock_set_status libnvidia-container-tools 'install ok unpacked'
              mock_set_status nvidia-container-toolkit 'install reinstreq half-installed'
              return 1
            fi
          fi
          mock_add_installed nvidia-container-toolkit
          return 0 ;;
      esac ;;
  esac
  fail "Unexpected sudo command: $*"
}

curl() {
  printf 'curl %s\n' "$*" >> "$MOCK_LOG"
  [[ ${MOCK_CURL_FAIL:-false} != true ]] || return 22
  case "${*: -1}" in
    */gpgkey) printf 'mock key\n' ;;
    *) printf 'deb https://example.invalid/repo stable main\n' ;;
  esac
}

export -f dpkg-query dpkg-deb mock_add_installed mock_set_status sudo curl fail
export PATH="$test_dir/bin:$PATH"
export MOCK_STATUS_FILE="$status_file" MOCK_OWNERSHIP_FILE="$ownership_file" MOCK_LOG="$mock_log"
export MOCK_CONFIG_FILES_PACKAGE=nvidia-container-runtime
export MOCK_PREEXISTING_PACKAGE=nvidia-container-toolkit-base
export K2S_GPU_STATE_DIR="$test_dir/state"
export K2S_GPU_APT_PROXY_CONF="$test_dir/apt-proxy-XXXXXX"
export K2S_GPU_NVIDIA_KEYRING="$test_dir/nvidia-keyring.gpg"
export K2S_GPU_NVIDIA_SOURCES="$test_dir/nvidia-sources.list"
export GPU_INSTALLER="$installer"

# A supplied package path is an offline contract: missing .debs must fail before any online attempt.
if bash -c 'source "$GPU_INSTALLER"' _ "$test_dir/empty-packages" ''; then
  fail 'accepted a supplied GPU package path with no debs'
fi
if grep -q '^curl ' "$mock_log" 2>/dev/null; then fail 'empty supplied package path attempted online fallback'; fi
if grep -q '^apt-get install ' "$mock_log" 2>/dev/null; then fail 'empty supplied package path attempted apt install'; fi
pass 'rejects supplied GPU package path with no debs and does not fall back online'

# Existing packages must not be recorded; the ownership file must exist before the offline installation.
# APT gets the node package as its only source: installed packages are not requested, nothing can be downloaded,
# and an installed package that has to be upgraded is logged.
printf 'libnvidia-container1\tinstall ok installed\n' > "$status_file"
touch "$test_dir/packages/nvidia-container-toolkit.deb" "$test_dir/packages/libnvidia-container1.deb"
export MOCK_APT_PLAN='Inst libnvidia-container1 [1.17.0-1] (1.18.0-1 . [amd64])'
if ! output="$(bash -c 'source "$GPU_INSTALLER"' _ "$test_dir/packages" '' 2>&1)"; then fail "offline package install did not complete: $output"; fi
unset MOCK_APT_PLAN
[[ "$(cat "$ownership_file")" == nvidia-container-toolkit ]] \
  || fail 'ownership record included preexisting config-files/held packages or retained an absent package'
offline_install="$(grep '^apt-get .* install -y ' "$mock_log")" || fail 'offline APT installation was not exercised'
[[ $offline_install == *--force-confold* ]] || fail 'offline installation did not preserve existing conffiles'
[[ $offline_install == *' nvidia-container-toolkit' && $offline_install != *' libnvidia-container1'* ]] \
  || fail 'offline installation requested a package that is already installed'
if grep '^apt-get ' "$mock_log" | grep -qv 'Dir::Etc::sourcelist='; then fail 'offline installation may download packages'; fi
grep -q 'WARNING: Upgrading installed package libnvidia-container1 from 1.17.0-1 to 1.18.0-1' <<< "$output" \
  || fail 'the upgrade of an installed package was not logged'
pass 'records absent toolkit packages before offline installation and prunes uninstalled packages'

# A held, fully installed toolkit is ready and must not be reinstalled.
printf 'nvidia-container-toolkit\thold ok installed\n' > "$status_file"
: > "$mock_log"
if ! bash -c 'source "$GPU_INSTALLER"' _ '' ''; then fail 'held toolkit installation was rejected'; fi
[[ ! -s "$mock_log" ]] || fail 'held toolkit installation was reinstalled'
pass 'accepts a held, fully installed toolkit'

# A repository-fetch failure happens before the ownership record is created.
printf 'libnvidia-container1\tinstall ok installed\n' > "$status_file"
/bin/rm -f "$ownership_file" "$test_dir/state/toolkit" "$test_dir/state/apt-repository" \
  "$test_dir/nvidia-keyring.gpg" "$test_dir/nvidia-sources.list"
export MOCK_CURL_FAIL=true
if bash -c 'source "$GPU_INSTALLER"' _ '' 'http://proxy.invalid:8080'; then fail 'online repository failure unexpectedly succeeded'; fi
[[ ! -e "$ownership_file" ]] || fail 'repository-fetch failure recorded packages never offered for install'
[[ -z "$(compgen -G "$test_dir/apt-proxy-*")" ]] || fail 'repository-fetch failure left the temporary proxy configuration'
unset MOCK_CURL_FAIL
pass 'does not retain ownership for packages when online fetch fails before installation'

# The empty path remains the intentional online flow used by the GPU addon.
printf 'libnvidia-container1\n' > "$status_file"
/bin/rm -f "$ownership_file" "$test_dir/state/toolkit" "$test_dir/state/apt-repository" \
  "$test_dir/nvidia-keyring.gpg" "$test_dir/nvidia-sources.list"
if ! bash -c 'source "$GPU_INSTALLER"' _ '' 'http://proxy.invalid:8080'; then fail 'online GPU package install did not complete'; fi
grep -q '^apt-get install ' "$mock_log" || fail 'online apt install was not exercised'
[[ "$(cat "$ownership_file")" == nvidia-container-toolkit ]] || fail 'online install retained absent package ownership'
[[ -z "$(compgen -G "$test_dir/apt-proxy-*")" ]] || fail 'online install left the temporary proxy configuration'
[[ -e "$test_dir/state/apt-repository" && -e "$test_dir/state/apt-keyring" ]] || fail 'online install did not record ownership of the repository files it created'
pass 'records package ownership before the intentional online installation path'

# Pre-existing repository files are user-owned: they stay untouched and are not recorded.
printf 'libnvidia-container1\n' > "$status_file"
/bin/rm -f "$ownership_file" "$test_dir/state/toolkit" "$test_dir/state/apt-repository" "$test_dir/state/apt-keyring"
printf 'user keyring\n' > "$test_dir/nvidia-keyring.gpg"
printf 'user sources\n' > "$test_dir/nvidia-sources.list"
if ! bash -c 'source "$GPU_INSTALLER"' _ '' ''; then fail 'online install with existing repository files did not complete'; fi
[[ "$(cat "$test_dir/nvidia-sources.list")" == 'user sources' && "$(cat "$test_dir/nvidia-keyring.gpg")" == 'user keyring' ]] \
  || fail 'pre-existing repository files were overwritten'
[[ ! -e "$test_dir/state/apt-repository" && ! -e "$test_dir/state/apt-keyring" ]] || fail 'pre-existing repository files were recorded as K2s-owned'
pass 'leaves pre-existing NVIDIA repository files untouched'

# A failed partial offline install must retain only ownership for packages it actually installed.
printf 'libnvidia-container1\tinstall ok installed\n' > "$status_file"
/bin/rm -f "$ownership_file" "$test_dir/state/toolkit"
export MOCK_INSTALL_MODE=partial
if bash -c 'source "$GPU_INSTALLER"' _ "$test_dir/packages" ''; then fail 'partial offline install unexpectedly succeeded'; fi
[[ -s "$ownership_file" ]] || fail 'partial install discarded the ownership record'
[[ "$(cat "$ownership_file")" == $'nvidia-container-toolkit\nlibnvidia-container-tools' ]] \
  || fail 'partial install did not retain half-installed/unpacked packages while excluding preexisting config-files and held packages'
pass 'retains unpacked and half-installed package ownership after a partial failure'
unset MOCK_INSTALL_MODE

# Exercise the exact reset payload and verify it only purges installed, allowlisted packages in the ownership file.
export K2S_INSTALL_DIR="$repo_root" RESET_PAYLOAD="$test_dir/reset.sh"
source "$repo_root/lib/modules/linux/node/worker-node.module.sh"
jq() {
  case "$2" in
    .smallsetup.masterNetworkCIDR) printf '10.0.0.0/24\n' ;;
    .smallsetup.podNetworkCIDR) printf '10.1.0.0/16\n' ;;
    *) return 1 ;;
  esac
}
k2s_log() { :; }
k2s_log_output() { cat >/dev/null; }
k2s_node_ssh() { cat > "$RESET_PAYLOAD"; }
k2s_node_reset
sed "s#/var/lib/k2s-gpu#$test_dir/reset-state#g" "$RESET_PAYLOAD" > "$test_dir/reset-isolated.sh"
mkdir -p "$test_dir/reset-state"
printf '%s\n' nvidia-container-runtime libnvidia-container-tools 'untrusted-package;touch /bad' \
  > "$test_dir/reset-state/toolkit-packages"
export MOCK_PURGES="$test_dir/purges"

dpkg() {
  if [[ $1 == -s ]]; then
    case "$2" in nvidia-container-runtime|libnvidia-container-tools|libnvidia-container1) return 0 ;; *) return 1 ;; esac
  fi
  if [[ $1 == -P ]]; then
    printf '%s\n' "$*" >> "$MOCK_PURGES"
    if [[ ${MOCK_PURGE_FAIL:-false} == true && $* == *nvidia-container-runtime* ]]; then return 1; fi
    return 0
  fi
  return 1
}
kubeadm() { :; }
systemctl() { :; }
ip() { return 1; }
rm() {
  if [[ "$*" == *"$TEST_DIR_FIXTURE/reset-state"* ]]; then /bin/rm "$@"; else :; fi
}
sysctl() { :; }
apt-get() { :; }
export -f dpkg kubeadm systemctl ip rm sysctl apt-get jq k2s_log k2s_log_output k2s_node_ssh
bash "$test_dir/reset-isolated.sh"
[[ "$(tail -n 1 "$MOCK_PURGES")" == '-P nvidia-container-runtime libnvidia-container-tools' ]] \
  || fail 'reset did not restrict purging to installed, allowlisted K2s-owned packages'
[[ ! -e "$test_dir/reset-state" ]] || fail 'successful GPU cleanup retained its ownership state'
pass 'purges only installed packages listed in the K2s ownership record'

mkdir -p "$test_dir/reset-state"
printf '%s\n' nvidia-container-runtime > "$test_dir/reset-state/toolkit-packages"
export MOCK_PURGE_FAIL=true
if bash "$test_dir/reset-isolated.sh"; then fail 'failed toolkit purge reported a successful node reset'; fi
[[ -s "$test_dir/reset-state/toolkit-packages" ]] || fail 'failed toolkit purge erased ownership state'
pass 'preserves ownership state after a failed package removal'

printf 'Passed=9 Failed=0\n'
