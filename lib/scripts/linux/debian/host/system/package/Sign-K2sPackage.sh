#!/usr/bin/env bash
# SPDX-FileCopyrightText: © 2026 The K2s Authors
# SPDX-License-Identifier: Apache-2.0

# Sourced by the package scripts. The password remains in the parent shell and is
# passed to signing tools through pipes, never through arguments or environment.

# Signing tools are never installed by K2s; a missing tool stops the packaging.
k2s_require_signing_tools() {
  local -A tool_packages=([openssl]=openssl [osslsigncode]=osslsigncode [zip]=zip [unzip]=unzip [python3]=python3 [realpath]=coreutils)
  local tool missing_cmds="" missing_pkgs=""
  for tool in openssl osslsigncode zip unzip python3 realpath; do
    command -v "$tool" >/dev/null 2>&1 && continue
    missing_cmds+="${missing_cmds:+, }$tool"
    missing_pkgs+="${missing_pkgs:+ }${tool_packages[$tool]}"
  done
  [[ -n "$missing_cmds" ]] || return 0
  k2s_log ERROR "[Signing] signing a package needs $missing_cmds on this host; install it with 'sudo apt-get install $missing_pkgs'"
  return 1
}

k2s_initialize_signing() {
  local install_root pfx_link
  k2s_require_signing_tools || return 1
  [[ -f "$certificate" ]] || { k2s_log ERROR "[Signing] PFX file not found: $certificate"; return 1; }
  certificate="$(realpath "$certificate")" \
    || { k2s_log ERROR '[Signing] Could not resolve the PFX path.'; return 1; }
  install_root="$(realpath "$K2S_INSTALL_DIR")" \
    || { k2s_log ERROR '[Signing] Could not resolve the K2s installation directory.'; return 1; }
  [[ "$certificate" != "$install_root/"* ]] || { k2s_log ERROR '[Signing] Keep the PFX outside the K2s installation directory so it cannot be packaged.'; return 1; }
  pfx_link="$(find "$install_root" -type f -samefile "$certificate" -print -quit)" \
    || { k2s_log ERROR '[Signing] Could not inspect the installation directory for PFX hard links.'; return 1; }
  [[ -z "$pfx_link" ]] || { k2s_log ERROR '[Signing] A hard link to the PFX exists in the K2s installation directory.'; return 1; }
  IFS= read -r pfx_password || { k2s_log ERROR '[Signing] Could not read the PFX password.'; return 1; }
  printf '%s\n' "$pfx_password" | openssl pkcs12 -in "$certificate" -noout -passin stdin \
    || { k2s_log ERROR '[Signing] Could not read the PFX; check the certificate and password.'; return 1; }
}

k2s_check_signing_output() {
  local zip_path="$1"
  if [[ "$zip_path" -ef "$certificate" ]]; then
    k2s_log ERROR '[Signing] The package output must not overwrite the PFX.'
    return 1
  fi
}

k2s_prepare_signing_verification() {
  local work="$1"
  printf '%s\n' "$pfx_password" | openssl pkcs12 -in "$certificate" -nokeys -passin stdin -out "$work/signing-trust.pem" \
    || { k2s_log ERROR '[Signing] Could not extract certificates from the PFX.'; return 1; }
  printf '%s\n' "$pfx_password" | openssl pkcs12 -in "$certificate" -clcerts -nokeys -passin stdin -out "$work/signing-cert.pem" \
    || { k2s_log ERROR '[Signing] Could not extract the signing certificate from the PFX.'; return 1; }
  if [[ -f /etc/ssl/certs/ca-certificates.crt ]]; then
    cat /etc/ssl/certs/ca-certificates.crt >> "$work/signing-trust.pem" || return 1
  fi
}

k2s_sign_linux_files() {
  local root="$1" work="$2" replace_signatures="${3:-false}" file signature temporary
  [[ -d "$root" ]] || return 0
  if ! python3 - "$root" "$work/linux-sign-files" <<'PY'
import os
import re
import sys

extensions = (".sh", ".bash", ".deb", ".tar", ".tar.gz", ".tgz", ".tar.xz",
              ".txz", ".tar.bz2", ".tbz2", ".tar.zst", ".tzst")
shell = re.compile(rb"^#!\s*(?:/usr/bin/env\s+(?:-S\s+)?)?(?:\S*/)?(?:ba|da|k|z)?sh(?:\s|$)")
with open(sys.argv[2], "wb") as result:
    for directory, _, files in os.walk(sys.argv[1]):
        for name in sorted(files):
            path = os.path.join(directory, name)
            if os.path.islink(path) or not os.path.isfile(path):
                continue
            lower = name.lower()
            if lower.endswith((".p7s", ".ps1", ".psm1", ".exe", ".dll", ".msi", ".zip")):
                continue
            with open(path, "rb") as source:
                header = source.read(256)
            if lower.endswith(extensions) or header.startswith(b"\x7fELF") or shell.match(header):
                result.write(os.fsencode(path) + b"\0")
PY
  then
    k2s_log ERROR "[Signing] Could not identify Linux files in $root."
    return 1
  fi
  while IFS= read -r -d '' file; do
    signature="$file.p7s"
    temporary="$work/linux-signature.p7s"
    if [[ -e "$signature" || -L "$signature" ]]; then
      if [[ "$replace_signatures" != true ]] || ! openssl cms -verify -binary -inform DER \
        -in "$signature" -content "$file" -noverify -out /dev/null > /dev/null 2>&1; then
        k2s_log ERROR "[Signing] Refusing to overwrite an existing signature: $signature"
        return 1
      fi
    fi
    k2s_log INFO "[Signing] Signing ${file#"$root"/}"
    if ! openssl cms -sign -binary -md sha256 -in "$file" -signer "$work/signing-cert.pem" \
      -inkey <(printf '%s\n' "$pfx_password" | openssl pkcs12 -in "$certificate" -nocerts -nodes -passin stdin) \
      -outform DER -out "$temporary"; then
      k2s_log ERROR "[Signing] CMS signing failed: $file"
      return 1
    fi
    if ! openssl cms -verify -binary -inform DER -in "$temporary" -content "$file" \
      -nointern -certfile "$work/signing-cert.pem" -CAfile "$work/signing-cert.pem" \
      -partial_chain -purpose any -out /dev/null > "$work/verify.log" 2>&1; then
      k2s_log ERROR "[Signing] CMS verification failed: $file"
      cat "$work/verify.log" >&2
      return 1
    fi
    mv -f -- "$temporary" "$signature" || return 1
  done < "$work/linux-sign-files"
}

k2s_sign_windows_files() {
  local root="$1" work="$2" file output
  find "$root" -type f \( -iname '*.ps1' -o -iname '*.psm1' -o -iname '*.exe' -o -iname '*.dll' -o -iname '*.msi' \) -print0 > "$work/sign-files" || return 1
  if ! python3 - "$work/sign-files" <<'PY'
import os
import sys

with open(sys.argv[1], "rb") as file_list:
    paths = file_list.read().split(b"\0")
for path in paths:
    if not path or not path.lower().endswith((b".ps1", b".psm1")):
        continue
    with open(path, "rb") as script:
        data = script.read()
    text = (data.decode("utf-16") if data.startswith((b"\xff\xfe", b"\xfe\xff"))
            else data.decode("utf-8-sig", errors="surrogateescape"))
    lines = text.splitlines()
    headers = [i for i, line in enumerate(lines) if line.strip() == "# SIG # Begin signature block"]
    if not headers:
        continue
    footers = [i for i, line in enumerate(lines) if line.strip() == "# SIG # End signature block"]
    if (len(headers) != 1 or len(footers) != 1 or footers[0] <= headers[0]
            or any(line.strip() for line in lines[footers[0] + 1:])):
        raise ValueError(f"unsafe or incomplete PowerShell signature block: {os.fsdecode(path)}")
PY
  then
    k2s_log ERROR '[Signing] Refusing to sign a PowerShell script with an unsafe signature block.'
    return 1
  fi
  while IFS= read -r -d '' file; do
    output="$work/$(basename "$file")"
    rm -f -- "$output"
    k2s_log INFO "[Signing] Signing ${file#"$root"/}"
    if ! printf '%s\n' "$pfx_password" | osslsigncode sign -pkcs12 "$certificate" \
      -readpass - -h sha256 -in "$file" -out "$output"; then
      k2s_log ERROR "[Signing] Authenticode signing failed: $file"
      return 1
    fi
    if ! osslsigncode verify -ignore-crl -CAfile "$work/signing-trust.pem" -in "$output" > "$work/verify.log" 2>&1; then
      k2s_log ERROR "[Signing] Authenticode verification failed: $file"
      cat "$work/verify.log" >&2
      return 1
    fi
    chmod --reference="$file" "$output" || return 1
    mv -f -- "$output" "$file" || return 1
  done < "$work/sign-files"
}

k2s_extract_signing_artifacts() {
  local archive="$1" extracted="$2"
  mkdir -p "$extracted"
  if ! python3 - "$archive" "$extracted" <<'PY'
import os
import pathlib
import stat
import sys
import zipfile

with zipfile.ZipFile(sys.argv[1]) as archive:
    seen = set()
    for entry in archive.infolist():
        path = pathlib.PurePosixPath(entry.filename)
        if (not entry.filename or "\\" in entry.filename or path.is_absolute()
                or ".." in path.parts or stat.S_ISLNK(entry.external_attr >> 16)
                or path in seen):
            raise ValueError(f"unsafe or duplicate archive entry: {entry.filename!r}")
        seen.add(path)
    archive.extractall(sys.argv[2])
    for entry in archive.infolist():
        mode = (entry.external_attr >> 16) & 0o777
        if entry.create_system == 3 and mode:
            os.chmod(os.path.join(sys.argv[2], entry.filename), mode)
PY
  then
    k2s_log ERROR "[Signing] Could not safely extract $archive."
    return 1
  fi
}

k2s_sign_windows_artifacts() {
  local archive="$1" work="$2" extracted repacked
  extracted="$work/windows-artifacts"
  repacked="$work/WindowsNodeArtifacts.zip"
  [[ -f "$archive" ]] || return 0
  k2s_extract_signing_artifacts "$archive" "$extracted" || return 1
  k2s_sign_windows_files "$extracted" "$work" || return 1
  (cd "$extracted" && zip -qr "$repacked" .) || return 1
  mv -f "$repacked" "$archive"
}

k2s_sign_linux_artifacts() {
  local archive="$1" work="$2" extracted repacked
  extracted="$work/linux-artifacts"
  repacked="$work/LinuxNodeArtifacts.zip"
  [[ -f "$archive" ]] || return 0
  k2s_extract_signing_artifacts "$archive" "$extracted" || return 1
  k2s_sign_linux_files "$extracted" "$work" true || return 1
  (cd "$extracted" && zip -qr "$repacked" .) || return 1
  mv -f "$repacked" "$archive"
}
