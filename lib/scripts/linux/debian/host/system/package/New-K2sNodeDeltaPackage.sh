#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export K2S_INSTALL_DIR="${K2S_INSTALL_DIR:-$(cd "$script_dir/../../../../../../.." && pwd)}"
export K2S_LOG_FILE="${K2S_LOG_FILE:-/tmp/k2s-package.log}"
source "$K2S_INSTALL_DIR/lib/modules/linux/common/logging.sh"
source "$K2S_INSTALL_DIR/lib/modules/linux/common/validation.sh"

target_dir="" package_name="" base_package="" target_package="" os_name="" certificate=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --target-dir) target_dir="$2"; shift 2 ;;
    --name) package_name="$2"; shift 2 ;;
    --base-package) base_package="$2"; shift 2 ;;
    --target-package) target_package="$2"; shift 2 ;;
    --os) os_name="$2"; shift 2 ;;
    --certificate) certificate="$2"; shift 2 ;;
    *) k2s_log ERROR "[NodeDelta] Unknown option: $1"; exit 1 ;;
  esac
done
[[ -n "$target_dir" && -n "$package_name" && "$package_name" == *.zip && "$package_name" != */* ]] \
  || { k2s_log ERROR '[NodeDelta] A target directory and ZIP file name are required.'; exit 1; }
[[ -f "$base_package" && -f "$target_package" ]] \
  || { k2s_log ERROR '[NodeDelta] Both input packages must exist.'; exit 1; }
for tool in python3 zip; do k2s_require_command "$tool"; done
if [[ -n "$certificate" ]]; then
  source "$script_dir/Sign-K2sPackage.sh"
  k2s_initialize_signing
fi
mkdir -p "$target_dir"
target_dir="$(cd "$target_dir" && pwd)"
zip_path="$target_dir/$package_name"
[[ ! -e "$zip_path" ]] || { k2s_log ERROR "[NodeDelta] Output already exists: $zip_path"; exit 1; }
if [[ -n "$certificate" ]]; then k2s_check_signing_output "$zip_path"; fi
work="$(mktemp -d "${TMPDIR:-/tmp}/k2s-node-delta.XXXXXX")"
trap 'rm -rf "$work"' EXIT
stage="$work/stage"
mkdir -p "$stage"

if ! python3 - "$base_package" "$target_package" "$stage" "$os_name" "$certificate" <<'PY'
import hashlib
import json
import os
import pathlib
import re
import shutil
import stat
import sys
import tarfile
import zipfile
from datetime import datetime, timezone

base_path, target_path, stage, requested_os, certificate = sys.argv[1:]

def files(archive):
    entries = {}
    seen = set()
    for item in archive.infolist():
        path = pathlib.PurePosixPath(item.filename)
        if (not item.filename or "\\" in item.filename or path.is_absolute()
                or ".." in path.parts or path in seen
                or "\n" in item.filename or "\r" in item.filename
                or stat.S_ISLNK(item.external_attr >> 16)):
            raise ValueError(f"unsafe or duplicate archive entry: {item.filename!r}")
        seen.add(path)
        if not item.is_dir():
            entries[str(path)] = item
    return entries

def distributions(entries):
    return {p.split("/")[1] for p in entries
            if p.startswith("packages/") and len(p.split("/")) >= 3}

def digest(archive, entry):
    h = hashlib.sha256()
    with archive.open(entry) as source:
        for chunk in iter(lambda: source.read(1024 * 1024), b""):
            h.update(chunk)
    return h.digest()

def image_identity(archive, entry):
    """Returns the manifest digests from index.json of an OCI archive, or None if they cannot be read.

    Re-exporting one image yields archives with different bytes, so images are compared by these digests.
    """
    try:
        with archive.open(entry) as source, tarfile.open(fileobj=source, mode="r|") as image:
            for member in image:
                if member.isfile() and member.name in ("index.json", "./index.json"):
                    if member.size > 1024 * 1024:
                        return None
                    manifests = json.load(image.extractfile(member))["manifests"]
                    digests = sorted(manifest["digest"] for manifest in manifests)
                    if digests and all(re.fullmatch(r"sha256:[0-9a-f]{64}", d) for d in digests):
                        return digests
                    return None
    except (tarfile.TarError, ValueError, KeyError, TypeError):
        pass
    return None

with zipfile.ZipFile(base_path) as base, zipfile.ZipFile(target_path) as target:
    old, new = files(base), files(target)
    common = distributions(old) & distributions(new)
    if requested_os:
        selected = requested_os.lower()
        if selected not in common:
            raise ValueError(f"OS {selected!r} is not present in both node packages")
    elif len(common) == 1:
        selected = next(iter(common))
    else:
        raise ValueError("node packages must have one common OS, or specify --os")
    prefix = f"packages/{selected}/"
    def selected_file(path):
        return (path.startswith(prefix) and path.endswith(".deb")
                or path.startswith("images/") and "/" not in path[len("images/"):]
                and path.endswith(".tar"))
    def is_changed(path):
        if path.startswith("images/"):
            old_image = image_identity(base, old_files[path])
            new_image = image_identity(target, new_files[path])
            if old_image and new_image:
                return old_image != new_image
        return digest(base, old_files[path]) != digest(target, new_files[path])
    old_files = {p: entry for p, entry in old.items() if selected_file(p)}
    new_files = {p: entry for p, entry in new.items() if selected_file(p)}
    added = sorted(new_files.keys() - old_files.keys())
    removed = sorted(old_files.keys() - new_files.keys())
    changed = sorted(p for p in old_files.keys() & new_files.keys() if is_changed(p))
    os.makedirs(os.path.join(stage, "packages", selected), exist_ok=True)
    # Preserve the OS folder even for an images-only or removals-only delta.
    pathlib.Path(stage, "packages", selected, ".k2s-node-delta").touch()
    for path in added + changed:
        destination = pathlib.Path(stage, *pathlib.PurePosixPath(path).parts)
        destination.parent.mkdir(parents=True, exist_ok=True)
        with target.open(new_files[path]) as source, destination.open("wb") as output:
            shutil.copyfileobj(source, output)
        sidecar = path + ".p7s"
        if not certificate and sidecar in new:
            with target.open(new[sidecar]) as source, open(str(destination) + ".p7s", "wb") as output:
                shutil.copyfileobj(source, output)
    new_package_names = {pathlib.PurePosixPath(p).name.split("_", 1)[0]
                         for p in new_files if p.startswith(prefix)}
    removed_debs = [p[len(prefix):] for p in removed if p.startswith(prefix)
                    and pathlib.PurePosixPath(p).name.split("_", 1)[0] not in new_package_names]
    removed_images = [p[len("images/"):] for p in removed if p.startswith("images/")]
    for name, items in (("packages.removed", removed_debs), ("images.removed", removed_images)):
        if items:
            pathlib.Path(stage, name).write_text("\n".join(items) + "\n", encoding="utf-8")
    manifest = {
        "ManifestVersion": "2.0", "DeltaType": "node-package",
        "GeneratedUtc": datetime.now(timezone.utc).isoformat(),
        "BasePackage": os.path.basename(base_path), "TargetPackage": os.path.basename(target_path),
        "Added": added, "Changed": changed, "Removed": removed,
        "AddedCount": len(added), "ChangedCount": len(changed), "RemovedCount": len(removed),
        "HashAlgorithm": "SHA256",
        "DebianPackageDiff": {
            "Added": [p[len(prefix):] for p in added if p.startswith(prefix)],
            "Changed": [p[len(prefix):] for p in changed if p.startswith(prefix)],
            "Removed": removed_debs,
        },
        "DebianDeltaRelativePath": f"packages/{selected}",
    }
    pathlib.Path(stage, "delta-manifest.json").write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
PY
then
  k2s_log ERROR '[NodeDelta] Could not compare input packages.'
  exit 1
fi

helpers="$K2S_INSTALL_DIR/lib/scripts/windows/host/system/package/scripts"
cp "$helpers/apply-node-delta.sh" "$helpers/verify-node-delta.sh" "$stage/"
if [[ -n "$certificate" ]]; then
  mkdir "$work/signing"
  k2s_prepare_signing_verification "$work/signing"
  k2s_sign_windows_files "$stage" "$work/signing"
  k2s_sign_linux_files "$stage" "$work/signing"
  unset pfx_password
fi
if ! (cd "$stage" && zip -qr "$zip_path" .); then
  rm -f "$zip_path"
  k2s_log ERROR "[NodeDelta] Could not create $zip_path."
  exit 1
fi
k2s_log INFO "[NodeDelta] Created $zip_path"
