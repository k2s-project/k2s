#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

# Creates a delta package (zip) between two full K2s Linux offline packages.
# Contains all files that were added or changed in the target package (compared by SHA-256),
# plus delta-manifest.json listing added, changed and removed files.
# Addon content is skipped (addons are managed separately via 'k2s addons enable/disable').

set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export K2S_INSTALL_DIR="${K2S_INSTALL_DIR:-$(cd "$script_dir/../../../../../../.." && pwd)}"
export K2S_LOG_FILE="${K2S_LOG_FILE:-/tmp/k2s-package.log}"

source "$K2S_INSTALL_DIR/lib/modules/linux/common/logging.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/common/validation.sh"

target_dir=""
package_name=""
base_package=""
target_package=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    -d|--target-dir) target_dir="$2"; shift 2 ;;
    -n|--name) package_name="$2"; shift 2 ;;
    --base-package) base_package="$2"; shift 2 ;;
    --target-package) target_package="$2"; shift 2 ;;
    -h|--help)
      echo "Usage: New-K2sDeltaPackage.sh -d <target-dir> -n <name.zip> --base-package <old.zip> --target-package <new.zip>"
      exit 0 ;;
    *) k2s_log ERROR "[DeltaPkg] Unknown option: $1"; exit 1 ;;
  esac
done

[[ -n "$target_dir" ]] || { k2s_log ERROR "[DeltaPkg] --target-dir is required"; exit 1; }
[[ -n "$package_name" ]] || { k2s_log ERROR "[DeltaPkg] --name is required"; exit 1; }
[[ "$package_name" == *.zip ]] || { k2s_log ERROR "[DeltaPkg] package name must end with .zip"; exit 1; }
[[ "$package_name" != */* ]] || { k2s_log ERROR "[DeltaPkg] package name must not contain path separators"; exit 1; }
[[ -f "$base_package" ]] || { k2s_log ERROR "[DeltaPkg] base package not found: $base_package"; exit 1; }
[[ -f "$target_package" ]] || { k2s_log ERROR "[DeltaPkg] target package not found: $target_package"; exit 1; }

for cmd in zip unzip sha256sum; do
  k2s_require_command "$cmd"
done

mkdir -p "$target_dir"
target_dir="$(cd "$target_dir" && pwd)"
zip_path="$target_dir/$package_name"
work="$(mktemp -d "${TMPDIR:-/tmp}/k2s-delta.XXXXXX")"
trap 'rm -rf "$work"' EXIT

# Rejects archives with entries that would extract outside the destination.
extract_safe() {
  local zip="$1" dest="$2" entry
  while IFS= read -r entry; do
    case "$entry" in
      /*|../*|*/../*|*/..|..) k2s_log ERROR "[DeltaPkg] unsafe entry '$entry' in $zip"; exit 1 ;;
    esac
  done < <(unzip -Z1 "$zip")
  mkdir -p "$dest"
  unzip -q "$zip" -d "$dest"
}

is_skipped() {
  case "$1" in
    addons/*|SHA256SUMS|package-manifest.json) return 0 ;;
  esac
  return 1
}

# Writes "<sha256>  <relative path>" for all non-skipped files, sorted by path.
file_map() {
  local root="$1" f
  (cd "$root" && find . -type f -print0 | sort -z | while IFS= read -r -d '' f; do
    f="${f#./}"
    is_skipped "$f" && continue
    sha256sum -- "$f"
  done)
}

json_escape() { sed -e 's/\\/\\\\/g' -e 's/"/\\"/g'; }

json_array() {
  local first=true line
  printf '['
  while IFS= read -r line; do
    [[ -n "$line" ]] || continue
    $first || printf ','
    first=false
    printf '"%s"' "$(printf '%s' "$line" | json_escape)"
  done
  printf ']'
}

k2s_log INFO "[DeltaPkg] Extracting base package"
extract_safe "$base_package" "$work/base"
k2s_log INFO "[DeltaPkg] Extracting target package"
extract_safe "$target_package" "$work/target"

file_map "$work/base" > "$work/base.map"
file_map "$work/target" > "$work/target.map"

# Path lists derived from the maps (first 66 characters are "<hash>  ").
cut -c67- "$work/base.map" | sort > "$work/base.paths"
cut -c67- "$work/target.map" | sort > "$work/target.paths"
comm -13 "$work/base.paths" "$work/target.paths" > "$work/added.txt"
comm -23 "$work/base.paths" "$work/target.paths" > "$work/removed.txt"
# Lines only in the target map whose path exists in the base are changed files.
comm -13 <(sort "$work/base.map") <(sort "$work/target.map") | cut -c67- | sort > "$work/changed_or_added.txt"
comm -12 "$work/changed_or_added.txt" "$work/base.paths" > "$work/changed.txt"

stage="$work/stage"
mkdir -p "$stage"
while IFS= read -r rel; do
  mkdir -p "$stage/$(dirname "$rel")"
  cp -a "$work/target/$rel" "$stage/$rel"
done < "$work/changed_or_added.txt"

added_count=$(wc -l < "$work/added.txt")
changed_count=$(wc -l < "$work/changed.txt")
removed_count=$(wc -l < "$work/removed.txt")
k2s_log INFO "[DeltaPkg] Added: $added_count, Changed: $changed_count, Removed: $removed_count"

target_k8s="$(grep -Eo '"kubernetesVersion": *"[^"]+"' "$work/target/package-manifest.json" 2>/dev/null | grep -Eo 'v[0-9.]+' || true)"
base_k8s="$(grep -Eo '"kubernetesVersion": *"[^"]+"' "$work/base/package-manifest.json" 2>/dev/null | grep -Eo 'v[0-9.]+' || true)"

cat > "$stage/delta-manifest.json" <<EOF
{
  "manifestVersion": "2.0",
  "generatedUtc": "$(date -u +%Y-%m-%dT%H:%M:%SZ)",
  "basePackage": "$(basename "$base_package" | json_escape)",
  "targetPackage": "$(basename "$target_package" | json_escape)",
  "baseKubernetesVersion": "$base_k8s",
  "targetKubernetesVersion": "$target_k8s",
  "added": $(json_array < "$work/added.txt"),
  "changed": $(json_array < "$work/changed.txt"),
  "removed": $(json_array < "$work/removed.txt"),
  "addedCount": $added_count,
  "changedCount": $changed_count,
  "removedCount": $removed_count
}
EOF

(cd "$stage" && find . -type f ! -name SHA256SUMS -print0 | sort -z | xargs -0 sha256sum > SHA256SUMS)

rm -f "$zip_path"
(cd "$stage" && zip -qr "$zip_path" .)
k2s_log INFO "[DeltaPkg] Created $zip_path"
