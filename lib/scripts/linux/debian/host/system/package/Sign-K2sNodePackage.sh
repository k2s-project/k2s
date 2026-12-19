#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "$K2S_INSTALL_DIR/lib/modules/linux/common/logging.sh"
source "$script_dir/Sign-K2sPackage.sh"
certificate="$1"
shift
k2s_initialize_signing
work="$(mktemp -d "${TMPDIR:-/tmp}/k2s-node-signing.XXXXXX")"
trap 'rm -rf "$work"' EXIT
k2s_prepare_signing_verification "$work"
for root in "$@"; do
  [[ -d "$root" ]] || continue
  k2s_sign_windows_files "$root" "$work"
  k2s_sign_linux_files "$root" "$work"
done
unset pfx_password
