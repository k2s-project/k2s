<!--
SPDX-FileCopyrightText: © 2026 The K2s Authors
SPDX-License-Identifier: Apache-2.0
-->

# Preparing a Windows Worker QCOW2

The native Linux K2s host creates a new SSH key for every managed Windows
worker. During temporary password-bootstrap operation, K2s authenticates once
as `remote`, installs that generated public key, then continues with key-only
SSH authentication. No config-drive CD-ROM is attached to the worker.

## Prepare the Hyper-V VM

Create and fully update a Windows 11 Hyper-V VM. Open an elevated PowerShell
session inside the guest and run the following script once:

```powershell
$ErrorActionPreference = 'Stop'

$password = ConvertTo-SecureString -String 'admin' -AsPlainText -Force
if (-not (Get-LocalUser -Name remote -ErrorAction SilentlyContinue)) {
    New-LocalUser -Name remote -Password $password -PasswordNeverExpires | Out-Null
}
Set-LocalUser -Name remote -Password $password
if (-not (Get-LocalGroupMember -Group 'Administrators' | Where-Object Name -Match '(^|\\)remote$')) {
    Add-LocalGroupMember -Group 'Administrators' -Member remote
}

# Required by the Windows Kubernetes worker: HNS and Host Compute Service.
$features = @('Containers', 'Microsoft-Hyper-V-All', 'VirtualMachinePlatform')
Enable-WindowsOptionalFeature -Online -FeatureName $features -All -NoRestart | Out-Null

$openSshCapability = Get-WindowsCapability -Online -Name OpenSSH.Server~~~~0.0.1.0
if ($openSshCapability.State -ne 'Installed') {
    Add-WindowsCapability -Online -Name OpenSSH.Server~~~~0.0.1.0 | Out-Null
    $openSshCapability = Get-WindowsCapability -Online -Name OpenSSH.Server~~~~0.0.1.0
}
if ($openSshCapability.State -ne 'Installed') {
    throw "OpenSSH Server capability is not installed. Current state: $($openSshCapability.State)"
}

if (-not (Get-Service -Name sshd -ErrorAction SilentlyContinue)) {
    $installSshd = Join-Path $env:WINDIR 'System32\OpenSSH\install-sshd.ps1'
    $sshdExe = Join-Path $env:WINDIR 'System32\OpenSSH\sshd.exe'
    if (Test-Path $installSshd) {
        & $installSshd
    }
    elseif (Test-Path $sshdExe) {
        & (Join-Path $env:WINDIR 'System32\OpenSSH\ssh-keygen.exe') -A
        New-Service -Name sshd -BinaryPathName "`"$sshdExe`"" -DisplayName 'OpenSSH SSH Server' -StartupType Automatic | Out-Null
    }
    else {
        throw "OpenSSH Server capability is marked Installed but sshd.exe is missing: $sshdExe. Remove and reinstall the capability before continuing."
    }
}
if (-not (Get-Service -Name sshd -ErrorAction SilentlyContinue)) {
    throw 'OpenSSH Server did not register the sshd service.'
}
Set-Service -Name sshd -StartupType Automatic
Start-Service sshd
New-NetFirewallRule -DisplayName 'K2s Windows worker SSH' -Direction Inbound -Action Allow -Protocol TCP -LocalPort 22 -ErrorAction SilentlyContinue | Out-Null

# Keep the worker stable. Apply Windows updates only during planned image maintenance.
$windowsUpdatePolicy = 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\WindowsUpdate\AU'
New-Item -Path $windowsUpdatePolicy -Force | Out-Null
New-ItemProperty -Path $windowsUpdatePolicy -Name NoAutoUpdate -PropertyType DWord -Value 1 -Force | Out-Null
Stop-Service -Name wuauserv -Force -ErrorAction SilentlyContinue
Set-Service -Name wuauserv -StartupType Disabled

```

Restart the source VM once after enabling the Windows features, then rerun the
verification commands below before converting its VHDX.

Shut down the VM. Preserve its partition style: K2s automatically boots an MBR
image with BIOS and a GPT image with UEFI. Do not generalize the image after
configuring OpenSSH, because its service and the `remote` account must remain in
the base image.

## Convert to QCOW2

K2s does not bundle a QCOW2 conversion utility. Install the QEMU `qemu-img`
utility on the Hyper-V host, shut down the source VM, and locate its VHDX with
`Get-VMHardDiskDrive`. Convert that VHDX from an elevated PowerShell session:

```powershell
$vhdx = (Get-VMHardDiskDrive -VMName '<Hyper-V VM name>').Path
qemu-img.exe convert -p -f vhdx -O qcow2 -o compat=1.1 $vhdx 'E:\Images\WindowsWorker-Base.qcow2'
qemu-img.exe check 'E:\Images\WindowsWorker-Base.qcow2'
```

Use the resulting image with `--worker-image`. Before publishing it,
verify the image source VM has the required components:

```powershell
Get-Service sshd
Get-LocalUser remote
Get-LocalGroupMember -Group 'Administrators' | Where-Object Name -Match '(^|\\)remote$'
Get-Service hns, vmcompute
```

## Temporary Password Bootstrap

For the current bootstrap workflow, K2s uses the temporary `remote` password
`admin`. An alternative password can be supplied only through the process
environment; do not add it to an install configuration file or command-line
flag:

```console
sudo env K2S_WINDOWS_WORKER_PASSWORD=admin ./k2s install --worker-image /path/to/WindowsWorker-Base.qcow2
```

K2s uses this password once to install its generated public key for `remote`;
all subsequent worker actions use the generated key. Remove this password
bootstrap after the worker onboarding path has been finalized.

After key authentication succeeds, K2s copies its required runtime files to
`C:\k2s` before initializing the Windows worker: `VERSION`, `cfg`, `lib`,
`smallsetup`, `bin`, and `LocalHooks` when present. The QCOW2 therefore does
not need a preinstalled K2s directory.

Because `remote` is a local administrator, Windows OpenSSH applies its
`Match Group administrators` rule. K2s installs the generated key in
`C:\ProgramData\ssh\administrators_authorized_keys` with the ACL required by
that rule; it does not use `C:\Users\remote\.ssh\authorized_keys`.
## Tuning the Worker on Nested Virtualization

When the Linux host is itself a virtual machine (for example a CI VMI), the worker
runs under nested virtualization and is slow: a step that takes seconds on
bare metal can take many minutes, and SSH may stop answering for over a minute.
K2s therefore applies the following by default:

- The worker's join script excludes only the K2s installation directory from
  Microsoft Defender scanning; real-time and behavior monitoring stay enabled.
  When no `WindowsNodeArtifacts.zip` is staged, it moves the downloaded Windows
  node artifacts into place instead of compressing and expanding them
  (`Invoke-DeployWinArtifacts -SkipArchive`); a staged archive is reused.
- The libvirt domain uses the Hyper-V enlightenments `reset`, `frequencies`,
  `tlbflush` and `ipi`, the `rtc` (`catchup`) and `pit` (`delay`) timers, and
  hides the `svm`/`vmx` CPU flags so that Windows cannot start Hyper-V as a
  third nesting level.
- While the worker joins and starts, K2s follows the worker's own K2s log when the
  SSH session drops, and fails early if the worker script has died or the domain is
  no longer running. Each poll is bounded by the remaining idle and phase timeouts.
- Before the l2 bridge (`cbr0`) is created, the worker's DHCP address is converted to a
  static address (the libvirt network reserves it for the worker's MAC anyway). The
  bridge moves the NIC's IP configuration to a new host vNIC; relying on a fresh DHCP
  exchange there was observed to stall, leaving the worker without a network. A hook
  re-applies the address if the new vNIC does not carry it.

The following environment variables, set in the process environment of
`k2s install` like `K2S_WINDOWS_WORKER_PASSWORD`, adjust this behavior:

| Variable | Default | Purpose |
|---|---|---|
| `K2S_WINDOWS_WORKER_NIC_MODEL` | `e1000` | NIC model: `e1000`, `e1000e` or `virtio`. |
| `K2S_WINDOWS_WORKER_DISK_BUS` | `sata` | Disk bus: `sata` or `virtio`. |
| `K2S_WINDOWS_WORKER_EXPOSE_VIRTUALIZATION` | `false` | Set to `true` to keep `svm`/`vmx` visible to the worker. |
| `K2S_WINDOWS_WORKER_IDLE_TIMEOUT_SECONDS` | `1800` | Fail a join/start phase when the worker's K2s log has not grown for this long. |
| `K2S_WINDOWS_WORKER_PHASE_TIMEOUT_SECONDS` | `3600` | Fail a join/start phase that takes longer than this in total. |

`virtio` for the NIC or the disk is much cheaper to emulate than `e1000`/`sata`, but
Windows can only use it if the image was built with the virtio drivers (see the
`-VirtioDrivers` switch of the base image build). With a disk bus of `virtio` and an image
without the `viostor` driver the worker does not boot, so keep the defaults unless you
know the image contains the drivers.

## Evaluation Licence of the Worker Image

An image built from a Windows *Evaluation* ISO stops working when the evaluation period
(90 days from the first start, counted from the build) has expired: `wlms.exe` then shuts the
operating system down about one hour after every boot ("The license period for this
installation of Windows has expired"). A worker that outlives that hour disappears in the
middle of a run.

K2s checks the licence after the worker boots (during install and start):

- A non-evaluation installation, or an evaluation with at least
  `K2S_WINDOWS_WORKER_LICENSE_MIN_MINUTES` (default `240`) left, is left alone.
- Otherwise K2s runs `slmgr /rearm`, restarts the worker and checks again. The worker disk is
  an overlay on the cached base image, so the re-arm only affects this worker; the re-arm
  count of the base image is not used up, and the next worker starts from the base image
  again and is re-armed again.
- If the licence still has less than 60 minutes left (or is expired), the install fails with
  a clear message instead of losing the worker an hour later. With 60 minutes or more left it
  continues with a warning.

Re-arming requires that the image still has re-arms left (K2s logs the count). When it
reports none, or the install reports an expired licence that cannot be re-armed, rebuild the
base image from a new evaluation ISO or use a licensed ISO.

| Variable | Default | Purpose |
|---|---|---|
| `K2S_WINDOWS_WORKER_LICENSE_MIN_MINUTES` | `240` | Remaining evaluation time that is considered healthy. |
| `K2S_WINDOWS_WORKER_LICENSE_REARM` | `true` | Set to `false` to only report the licence state and never re-arm. |
