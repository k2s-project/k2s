<!--
SPDX-FileCopyrightText: © 2026 The K2s Authors
SPDX-License-Identifier: Apache-2.0
-->

# K2s Code Signing

This document describes package file signing on Windows and Linux.

## Overview

K2s includes the following Windows code signing capabilities:

- **PowerShell Scripts**: All `.ps1`, `.psm1` files are signed with Authenticode signatures
- **Executables**: All `.exe`, `.dll` files are signed with code signing certificates
- **Installer Packages**: All `.msi` files are signed with code signing certificates
- **Automated Packaging**: Create complete signed packages via `k2s system package`
- **CI/CD Integration**: Automated signing in GitHub Actions workflows

**Note**: CMD and BAT files cannot be Authenticode signed as they are plain text files and are excluded from the signing process.

**Important**: The Windows certificate-store operations below require administrator privileges. Linux package signing does not use the Windows certificate store.

## Quick Start

### Create a Signed Package

```powershell
# Create package with existing certificate
k2s system package --target-dir "C:\tmp" --name "k2s-signed.zip" --certificate "mycert.pfx" --password "mycertpassword"

# Create package for offline installation with code signing
k2s system package --target-dir "C:\tmp" --name "k2s-offline-signed.zip" --for-offline-installation --certificate "mycert.pfx" --password "mycertpassword"
```

### Install Certificate for Trust

```powershell
# Import certificate from package using standard PowerShell cmdlets (requires administrator privileges)
Import-PfxCertificate -FilePath k2s-signing.pfx -CertStoreLocation Cert:\LocalMachine\My
Import-Certificate -FilePath k2s-signing.pfx -CertStoreLocation Cert:\LocalMachine\TrustedPublisher
```

### Create Self-Signed Certificate for Testing

For development and testing purposes, you can create a self-signed code signing certificate. **Important**: Self-signed certificates must be installed to the Trusted Root store to avoid trust warnings.

```powershell
# Create a self-signed code signing certificate (requires administrator privileges)
$cert = New-SelfSignedCertificate -Subject "CN=K2s Test Code Signing" `
    -Type CodeSigningCert `
    -KeyUsage DigitalSignature `
    -KeyAlgorithm RSA `
    -KeyLength 2048 `
    -NotAfter (Get-Date).AddYears(5) `
    -CertStoreLocation Cert:\LocalMachine\My `
    -KeyExportPolicy Exportable

# Export to PFX file with password
$password = ConvertTo-SecureString "TestPassword123" -AsPlainText -Force
Export-PfxCertificate -Cert $cert -FilePath "k2s-test-signing.pfx" -Password $password

# Export the public certificate for trust installation
Export-Certificate -Cert $cert -FilePath "k2s-test-signing.cer"

# Install to Trusted Root Certification Authorities (makes the certificate trusted)
Import-Certificate -FilePath "k2s-test-signing.cer" -CertStoreLocation Cert:\LocalMachine\Root

# Install to TrustedPublisher store for PowerShell script execution
Import-Certificate -FilePath "k2s-test-signing.cer" -CertStoreLocation Cert:\LocalMachine\TrustedPublisher

# Test the certificate with K2s package creation
k2s system package --target-dir "C:\tmp" --name "k2s-test-signed.zip" --certificate "k2s-test-signing.pfx" --password "TestPassword123"
```

**Why install to Trusted Root?**
Self-signed certificates are not trusted by default. Installing the certificate to `Cert:\LocalMachine\Root` makes Windows trust the certificate, preventing "certificate chain terminated in a root certificate which is not trusted" errors during code signing verification.

## Command Reference

### `k2s system package`

Creates a K2s package, optionally signing supported files.

**Required Options:**

- `--target-dir, -d`: Target directory for the package
- `--name, -n`: The name of the zip package (must have .zip extension)

**Code Signing Options:**

- `--certificate, -c`: Path to code signing certificate (.pfx file)
- `--password, -w`: Password for the certificate file

**Additional Options:**

- `--for-offline-installation`: Creates a package for offline installation
- `--proxy, -p`: HTTP proxy if available
- `--master-cpus`: Number of CPUs allocated to master VM
- `--master-memory`: Amount of RAM to allocate to master VM (minimum 2GB)
- `--master-disk`: Disk size allocated to the master VM (minimum 10GB)
- `--k8s-bins`: Path to directory of locally built Kubernetes binaries

**Examples:**

```bash
# Basic package creation
k2s system package --target-dir "C:\tmp" --name "k2s-package.zip"

# Package for offline installation
k2s system package --target-dir "C:\tmp" --name "k2s-offline.zip" --for-offline-installation

# Signed package with existing certificate
k2s system package --target-dir "C:\tmp" --name "k2s-signed.zip" --certificate "./certs/my-cert.pfx" --password "certpassword"

# Signed offline package with all options
k2s system package --target-dir "C:\tmp" --name "k2s-complete.zip" --for-offline-installation --certificate "./certs/my-cert.pfx" --password "certpassword" --proxy "http://proxy:8080"
```

**Note**: Both `--certificate` and `--password` must be provided together.

## Linux full package signing

Linux full, delta, node and node-delta package signing requires `openssl`, `osslsigncode`, `zip`, and `python3` on the packaging host. System delta creation also requires `unzip`. Linux full system package creation checks for `zip` and `unzip`, and, when signing is requested, for `openssl`, `osslsigncode` and `python3`. If any are missing, it attempts to install them online when run as root with APT; it fails if installation fails or a tool is still missing. This also applies when creating an offline installation package. Other package types require their tools to be installed beforehand. For example, on Debian 13:

```console
sudo apt-get install openssl osslsigncode zip unzip python3
```

The PFX must contain a certificate and private key and be stored **outside** the K2s installation directory, without hard links to it inside that directory. Signed full packages reject symbolic links in the staged tree, preventing external files from being included through links. Supply `--password` alongside `--certificate`; Linux passwords must not contain line breaks. Unsigned packages remain supported. Node package signing on a Windows host is not supported.

Passing a password on the command line can expose it through shell history and process listings. Use a protected automation environment and avoid typing production passwords directly into an interactive shell. The Linux signing subprocess receives the password through stdin.

K2s recursively signs `.ps1`, `.psm1`, `.exe`, `.dll` and `.msi` files in the staged package folders with Authenticode. If `bin/WindowsNodeArtifacts.zip` is present, K2s also signs those file types inside it and repacks the archive. Delta packages sign the eligible files included in the delta.

After signing each file, Linux packaging checks the signature with `osslsigncode`, using certificates from the PFX and the host's CA bundle. Supply the certificate chain in the PFX or host CA store if needed. This is a signing-time self-check, not independent trust validation; revocation checks are disabled and signatures are not timestamped.

On Linux hosts, `.sh` and `.bash` scripts, shell-shebang scripts, ELF binaries, `.deb` files and tar-family archives receive adjacent detached DER CMS signatures named `<file>.p7s`, using the same PFX. This includes files inside `bin/LinuxNodeArtifacts.zip` and files in node packages. `.deb` signatures are **not** embedded Debian signatures and do not use `debsigs` or GPG; Debian package managers do not automatically check these sidecars. Other formats, ZIP archives and `SHA256SUMS` are not signed. The unsigned checksum list cannot authenticate the package or detect added files. K2s does not automatically verify signatures during installation; independently verify every file and signer before use.

Packaging rejects PowerShell scripts with incomplete signature blocks or code after a signature block, rather than silently dropping that content when re-signing.

### Create a test certificate on Linux

This self-signed certificate is **for testing only**. For production use a code-signing certificate issued by your trusted CA and protect its private key. The following commands create an unencrypted private key, readable only by the current user, in a private directory outside the K2s tree:

```bash
umask 077
mkdir -p "$HOME/k2s-signing"
cd "$HOME/k2s-signing"
openssl req -x509 -newkey rsa:3072 -nodes -days 365 \
  -keyout test-key.pem -out test-signer.pem \
  -subj "/CN=K2s Test Code Signing" \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,digitalSignature,keyCertSign" \
  -addext "extendedKeyUsage=codeSigning"
openssl pkcs12 -export -inkey test-key.pem -in test-signer.pem -out test-signer.pfx
```

Enter and confirm a PFX password when prompted. Keep the PFX and private key secret; distribute `test-signer.pem` separately through a trusted channel. Remove the unencrypted key when no longer needed.

### Create and verify a Linux signed package

```console
sudo k2s system package --target-dir /home/admin/k2s-output --name k2s-signed.zip --for-offline-installation --certificate /home/USER/k2s-signing/test-signer.pfx --password "TestPassword"
```

Replace `USER` with the actual owner and `TestPassword` with the test PFX password; ensure the invoking user can read the PFX. Obtain the expected signer certificate independently and check its fingerprint through a trusted channel. Do not trust a certificate solely because it accompanies the package.

```bash
 openssl x509 -in /home/admin/k2s-signing/test-signer.pem -noout -subject -fingerprint -sha256
```

After checking the fingerprint, extract the package in an isolated location and verify individual files before using them. For the self-signed test certificate:

```bash
sudo chown -R admin:admin k2s-output
unzip -q k2s-signed.zip -d k2s-extracted
osslsigncode verify -CAfile /home/admin/k2s-signing/test-signer.pem -ignore-timestamp -in k2s-output/k2s-extracted/addons/autoscaling/Enable.ps1
osslsigncode verify -CAfile /home/admin/k2s-signing/test-signer.pem  -ignore-timestamp -in k2s-output/k2s-extracted/addons/addons.module.psm1
```

You can also inspect the end of a PowerShell script for its signature block:

```bash
tail -n 10 k2s-extracted/addons/autoscaling/Enable.ps1
```

Look for `# SIG # End signature block`. This only shows that a signature block appears to be present; it does not verify the signature, file integrity or signer. Use `osslsigncode` and the Windows check below for verification.

The example assumes the autoscaling addon is included. Verify every file you intend to use, including `.exe`, `.dll` and `.msi` files, and check the reported signer against the expected certificate. For CA-issued certificates use the appropriate trusted CA chain and your organization's verification policy. For files in `bin/WindowsNodeArtifacts.zip`, extract that archive separately and verify those files too.

Verify a Linux file against its adjacent CMS signature and an independently trusted signer certificate:

```bash
openssl cms -verify -binary -inform DER -in k2s-output/k2s-extracted/build.sh.p7s \
  -content k2s-output/k2s-extracted/build.sh -nointern \
  -certfile /home/admin/k2s-signing/test-signer.pem \
  -CAfile /home/admin/k2s-signing/test-signer.pem -partial_chain -purpose any -out /dev/null

 
   openssl cms -verify -binary -inform DER -in k2s-output/k2s-extracted/bin/packages/debian13/buildah/buildah_1.39.3+ds1-1+b7_amd64.deb.p7s  \
  -content k2s-output/k2s-extracted/bin/packages/debian13/buildah/buildah_1.39.3+ds1-1+b7_amd64.deb  -nointern \
  -certfile /home/admin/k2s-signing/test-signer.pem \
  -CAfile /home/admin/k2s-signing/test-signer.pem -partial_chain -purpose any -out /dev/null
```

Apply the same command to each Linux file and sidecar, including those extracted from `bin/LinuxNodeArtifacts.zip`. A missing signature, verification failure or unexpected signer means the file must not be trusted. The signing-time self-check uses the certificate extracted from the PFX; it does not establish independent trust. No revocation checks or timestamps are configured.

**PowerShell scripts need an additional Windows check:** `osslsigncode` 2.9 can report success when content has been appended after a script's signature block. Before executing a `.ps1` or `.psm1`, verify it on Windows with `Get-AuthenticodeSignature` and require `Status` to be `Valid` with the expected signer. A self-signed test certificate must first be trusted on that Windows machine.

```powershell
$signature = Get-AuthenticodeSignature -FilePath C:\k2s-extracted\addons\autoscaling\Enable.ps1
$signature | Format-List Status, StatusMessage, SignerCertificate
```

These signatures do not authenticate the ZIP structure or the presence or absence of files. Obtain the package through a trusted channel; verify archives safely before extracting and do not treat an unsigned checksum list as proof of authenticity.

### Sign a Linux system delta

Verify the source and target packages independently before using them to create a delta. Then create a signed delta:

```console
sudo k2s system package --delta-package --target-dir /tmp/k2s-output --name delta.zip --package-version-from /path/to/old.zip --package-version-to /path/to/new.zip --certificate /home/USER/k2s-signing/test-signer.pfx --password "TestPassword"
```

The delta signs its included eligible Windows and Linux files; its ZIP and checksum list are unsigned. Follow the individual-file verification steps above after safely extracting `delta.zip`. To create a node delta instead, add `--node-package` and use two node packages as inputs. Linux host system upgrades remain unsupported.

## PowerShell Module Reference

The `k2s.signing.module` provides low-level signing functionality. **Note**: All certificate operations require administrator privileges.

### Certificate Management

```powershell
# List K2s certificates (requires administrator privileges) - Use standard PowerShell cmdlets
Get-ChildItem -Path Cert:\LocalMachine\My | Where-Object { $_.Subject -like "*K2s*" }
```

### Signing Operations

```powershell
# Sign all files (executables and scripts) in directory using certificate file
Set-K2sFileSignature -SourcePath "C:\k2s" -CertificatePath "cert.pfx" -Password $securePassword
```

## Certificate Requirements

### Self-Signed Certificates

The built-in certificate creation uses:

- **Algorithm**: RSA 2048-bit
- **Key Usage**: Digital Signature
- **Validity**: 10 years (configurable)
- **Type**: Code Signing Certificate

### External Certificates

For production use, you can provide:

- **Commercial certificates** from trusted CAs (Digicert, GlobalSign, etc.)
- **Enterprise certificates** from internal CAs
- **Hardware Security Module (HSM)** certificates

Requirements:

- Must support code signing (`Enhanced Key Usage: 1.3.6.1.5.5.7.3.3`)
- Must be in PKCS#12 (.pfx) format with private key
- Must be password-protected

## Security Considerations

### Certificate Storage

- **Development**: Self-signed certificates stored in `LocalMachine\My` (requires administrator privileges)
- **Production**: Use HSM or secure certificate storage
- **CI/CD**: Certificates stored as encrypted secrets

### Trust Validation

The Windows signing process installs certificates in:

- `LocalMachine\My`: For signing operations
- `LocalMachine\TrustedPublisher`: For script execution
- `LocalMachine\Root`: For trust chain validation

### Execution Policy

Signed scripts work with these PowerShell execution policies:

- `RemoteSigned`: Allows locally created and signed scripts
- `AllSigned`: Requires all scripts to be signed
- `Restricted`: Blocks all script execution

## CI/CD Integration

### GitHub Actions

The included workflow (`.github/workflows/code-signing.yml`) provides:

- **Automatic signing** on commits to main/develop
- **Certificate management** via GitHub Secrets
- **Signed release packages** for tagged versions
- **Signature verification** in CI pipeline

### Setup GitHub Secrets

For automated signing, configure these secrets:

```
K2S_SIGNING_CERT_BASE64    # Base64-encoded .pfx certificate
K2S_SIGNING_CERT_PASSWORD  # Certificate password
```

### Manual Certificate Creation

To create certificates for CI/CD, use standard PowerShell cmdlets:

```powershell
# Create certificate using standard PowerShell
$cert = New-SelfSignedCertificate -Subject "CN=K2s Code Signing Certificate" `
    -Type CodeSigningCert `
    -KeyUsage DigitalSignature `
    -KeyAlgorithm RSA `
    -KeyLength 2048 `
    -NotAfter (Get-Date).AddYears(10) `
    -CertStoreLocation Cert:\LocalMachine\My

# Export to PFX file
$password = ConvertTo-SecureString "YourPassword" -AsPlainText -Force
Export-PfxCertificate -Cert $cert -FilePath "k2s-ci.pfx" -Password $password

# Convert to base64 for GitHub Secrets
$bytes = [System.IO.File]::ReadAllBytes("k2s-ci.pfx")
$base64 = [Convert]::ToBase64String($bytes)
Write-Output $base64
```

## Verification

### Verify PowerShell Scripts

```powershell
# Check script signature
$sig = Get-AuthenticodeSignature -FilePath "script.ps1"
Write-Host "Status: $($sig.Status)"
Write-Host "Signer: $($sig.SignerCertificate.Subject)"
```

### Verify Executables

```cmd
# Using signtool (Windows SDK required)
signtool verify /v /pa app.exe

# Check certificate details
signtool verify /v /pa /all app.exe
```

### Package Verification

On Linux, `package-manifest.json` records package options and `SHA256SUMS` lists file checksums. Neither is signed; verify eligible Windows files individually as described above.

## Troubleshooting

### Common Issues

**"Execution policy does not allow this script"**

- Solution: Install certificate using standard PowerShell cmdlets (`Import-PfxCertificate`, `Import-Certificate`)
- Alternative: Set execution policy to `RemoteSigned`

**"Certificate not found for signing"**

- Solution: Verify certificate is in `LocalMachine\My` store (requires administrator privileges)
- Check thumbprint matches signing command

**"Signtool not found"**

- Solution: Install Windows SDK or Visual Studio Build Tools
- Alternative: Use Windows ADK

### Debug Signing Issues

```powershell
# List available certificates (requires administrator privileges)
Get-ChildItem Cert:\LocalMachine\My | Where-Object { $_.KeyUsage -band [System.Security.Cryptography.X509Certificates.X509KeyUsageFlags]::DigitalSignature }

# Test certificate
$cert = Get-ChildItem Cert:\LocalMachine\My\THUMBPRINT
Test-Certificate -Cert $cert -Policy SSL

# Validate script signature
$sig = Get-AuthenticodeSignature -FilePath "script.ps1"
$sig | Format-List *
```

## Best Practices

### Development

- Use self-signed certificates for local development
- Include certificate import in setup scripts
- Test with `AllSigned` execution policy

### Production

- Use commercial or enterprise CA certificates
- Implement certificate rotation procedures
- Monitor certificate expiration dates
- Use HSM for private key protection

### Distribution

- Include certificates in installation packages
- Document certificate import procedures
- Provide verification instructions
- Maintain certificate trust chains

## Related Documentation

- [PowerShell Execution Policies](https://docs.microsoft.com/en-us/powershell/module/microsoft.powershell.core/about/about_execution_policies)
- [Authenticode Signing](https://docs.microsoft.com/en-us/powershell/module/microsoft.powershell.security/set-authenticodesignature)
- [Code Signing Best Practices](https://docs.microsoft.com/en-us/windows-hardware/drivers/dashboard/code-signing-best-practices)

## Development and Testing

### Unit Testing

The K2s signing module includes comprehensive unit tests that demonstrate best practices for testing PowerShell modules with external dependencies:

**Location**: `lib\modules\windows\common\k2s.signing.module\k2s.signing.module.unit.tests.ps1`

**Key Features**:

- **Zero Side Effects**: Tests use mocks and don't create certificates or modify system state
- **Fast Execution**: Complete test suite runs in ~1-2 seconds
- **Comprehensive Coverage**: Tests all signing functions and edge cases
- **Mock Strategy**: Uses module-level mocking with PSObject-based certificate mocks

**Running Tests**:

```powershell
# Run signing module unit tests
Invoke-Pester .\lib\modules\windows\common\k2s.signing.module\k2s.signing.module.unit.tests.ps1

# Run with detailed output
Invoke-Pester -Output Detailed .\lib\modules\windows\common\k2s.signing.module\k2s.signing.module.unit.tests.ps1
```

The unit tests serve as both validation and documentation of proper mocking techniques for external dependencies like certificate operations, file system access, and external tool execution.

For detailed information about PowerShell module unit testing best practices, see [Automated Testing with Pester](../dev-guide/contributing/automated-testing.md#automated-testing-with-pester).
