<!--
SPDX-FileCopyrightText: © 2026 The K2s Authors
SPDX-License-Identifier: Apache-2.0
-->

# Diagnostics
## *K2s* System Status
To inspect the full *K2s* system status, run:
```console
k2s status -o wide
```

## Running Health Checks
To check the host and the cluster for known causes of problems, run:
```console
k2s system check
```

Results show each check's topic and status as `pass`, `warn`, `fail` or `skip`, with hints for problems. Text and JSON use the same descriptions and messages. The command does not change anything on the system and exits with a non-zero exit code if at least one check fails, so it can also be used in scripts. Use `k2s system check -o json` for machine-readable output.

| Check | Host | Description |
|-------|------|-------------|
| `host-disk-space` | *Windows*, *Linux* | Fails below 10 GiB and warns below 20 GiB of free space on the drives used by *K2s* (see [Disk Pressure](known-issues.md#disk-pressure)) |
| `apipa-address` | *Windows* | Warns if an active network adapter has an APIPA address (`169.254.x.x`) (see [Microsoft APIPA / Link-Local Address](known-issues.md#microsoft-apipa-link-local-address)); skipped for *Linux*-only and build-only setups |
| `hyperv-vmms` | *Windows* | Fails if the *Hyper-V* Virtual Machine Management service is not running; skipped for *WSL* setups |
| `cluster-certificates` | *Windows*, *Linux* | Fails if the cluster CA, the client certificate in the kubeconfig or the API server certificate has expired and warns if one expires within 30 days (renew them with [`k2s system certificate renew --force`](../user-guide/k2s-cli.md#system-certificate-renew)); skipped for build-only setups |
| `linux-service-crio`, `linux-service-kubelet`, `linux-service-k2s-httpproxy`, `linux-service-k2s-dnsproxy` | *Linux* | Fail if the named host service is missing or not active; inspect its `systemctl status` and `journalctl` logs |
| `linux-kvm` | *Linux* | Fails if `/dev/kvm` is missing, is not a character device or cannot be opened for reasons other than permissions |
| `linux-libvirt` | *Linux* | Fails if the system libvirt connection is unavailable; check `libvirtd` or the modular libvirt services and sockets |
| `linux-worker-network` | *Linux* | Fails if the `k2s-switch` libvirt network is missing or inactive |
| `linux-windows-worker` | *Linux* | Fails if the managed Windows worker VM is missing or not running |

The API server certificate can only be checked while the cluster is running.

Linux KVM, libvirt, network and Windows worker checks are skipped on Linux-only setups. A check that cannot be evaluated because of permissions is skipped with a reason; access to `/dev/kvm` is checked for the current user, not the VM process, and the worker state file is normally readable only by root. The command does not elevate privileges. Inactive K2s services or a stopped Windows worker are reported as failures, including after an intentional `k2s stop`. Check `k2s status` and start K2s if it should be running.

## Disruption in networking
When there is no internet access on the host machine or when container images cannot be pulled, it is recommended to restart the cluster networking in the following scenarios:

- The host machine is switched between networks (e.g. remote or office).
- The host machine experiences an unintended crash.
- After booting the host machine from hibernation, or following a reboot or shutdown.
- The VPN on the host machine is turned on or off (e.g., Zscaler).

```console
k2s stop
k2s start
```

## Log Files
To analyze the log files, browse the directory `<install-drive>\var\log`. The main log file is `k2s.log`.

The log root is configurable; see [Configuring the K2s Log Folder](../op-manual/log-folder.md) for how to relocate it.

## Dumping *K2s* Debug Information
To dump *K2s* system information, run:
```console
k2s system dump
```

The dump collects logs, configuration, and cluster state into a zip file at `C:\var\log\k2s-dump-<hostname>-<datetime>.zip`.

Use `--node <name>` or `--nodes <name1>,<name2>` to also collect diagnostics from additional nodes. If both are set, `--nodes` takes precedence. An empty `--nodes` value (`--nodes=""`) is ignored, and `--nodes` without a value is rejected.

### Linux Hosts

On a Linux host, run the dump with root privileges. Without root, the command fails and no dump is created:

```console
sudo k2s system dump
```

The zip is written to the K2s log folder (by default `/var/log/k2s-dump-<hostname>-<datetime>.zip`) with permissions `0600`, and its path is printed when the dump is complete. The dump never starts, stops or changes a node, VM or cluster resource. The zip contains one folder named like the zip file:

| Path | Content |
|------|---------|
| `cluster/` | `pods-wide.txt`, `nodes-wide.txt` and `events.txt` of all namespaces; `describe-<node>.txt` for the control plane, the Windows worker and every requested node; `<namespace>-<pod>/describe.txt`, `logs.txt` and `logs-previous.txt` for every pod in every namespace (at most 10 MiB per container log); `cluster-info-dump/` with the output of `kubectl cluster-info dump --all-namespaces` |
| `node/` | `<node>-node.txt`, `-resources.txt`, `-processes.txt` and `-systemd-units.txt` of the control plane and of the collected Linux workers, `<node>-services.txt` with status and journal of `crio`, `kubelet` and `k2s-routes` of the collected Linux workers, and `<node>-node.txt`, `-processes.txt` and `-services.txt` of the Windows worker |
| `host/` | Network addresses and routes, processes, resources, packages, `virsh` information, and status, unit file and the last 5000 journal lines of `crio`, `kubelet`, `k2s-httpproxy`, `k2s-dnsproxy`, `k2s-proxy-network` and libvirt (`systemd-<service>.txt`, only for installed services) |
| `networking/` | `iptables`/`nftables` rules, sockets, neighbors, and DNS configuration |
| `logs/` | `k2s.log`, the `k2s/` log folder (at most 200 files), the kubelet log, the QEMU log of the Windows worker VM, `<windows-node>/` with the K2s and service logs of the Windows worker, and `<linux-node>/kubelet.log` of the collected Linux workers. Each log keeps its last 20 MiB; the QEMU log keeps 1 MiB and each Windows worker log 4 MiB |
| `config/` | `setup.json` and other K2s configuration files, with secrets redacted |
| `errors.txt` | Every diagnostic step that failed, or `No collection failures.`, followed by the diagnostics that were truncated or omitted because of size limits |

While `kubectl cluster-info dump` runs, its output on disk is limited as well: each file is limited to 64 MiB with `prlimit` (util-linux), and kubectl is stopped when all its files together exceed 512 MiB. In that case the namespaces that kubectl had not written yet are missing. If `prlimit` is not installed, only the total is limited, and `errors.txt` says so.

Each file of `cluster-info-dump/` in the zip is limited to 16 MiB: JSON files keep their beginning, logs keep their end, and a marker shows where data was cut. All `cluster-info-dump/` files together are limited to 256 MiB; when the limit is reached, pod logs are omitted first. Stopped collection and truncated, omitted or cut files are listed in `errors.txt` and reported in a console warning.

Nodes are selected as follows:

- The control plane is always collected.
- The Windows worker VM of a mixed-OS setup is collected automatically over the existing K2s SSH connection when the VM is running. A stopped VM is not started; it is reported instead.
- Linux workers are collected only when they are requested with `--node`/`--nodes` and were added with `k2s node add`, so that `cluster.json` holds their SSH user. They are reached with the K2s SSH key, and the host key must already be in the `~/.ssh/known_hosts` file of the account running the dump. `k2s node add` runs as root and stores the host key in `/root/.ssh/known_hosts`. The dump reads the file of the root account even if `HOME` points elsewhere (for example with `sudo -E`). Unknown or changed host keys are refused and never added automatically. Reading the journal and the kubelet log requires passwordless `sudo` for the SSH user on the worker.
- Requested nodes that are not part of the cluster, Linux nodes that are not registered in `cluster.json`, and Windows nodes other than the K2s-managed Windows worker VM are not collected over SSH. Only `kubectl describe node` is collected for nodes that are part of the cluster.

Each node that is skipped or has failing diagnostic steps is reported with one console warning that names the node and the reason, and the failure is recorded in `errors.txt`. The remaining nodes are still collected, and the dump is created as long as any diagnostics were collected. If nothing could be collected, the command fails and no zip is created.

Private keys, kubeconfigs, certificates, `proxy.conf`, and secret folders are not collected. Passwords, tokens, secrets, API keys, and credentials in the collected files are redacted, including JSON fields and environment variables whose names indicate a secret (for example `{"name":"DB_PASSWORD","value":"..."}`), regardless of the order of `name` and `value`. Quoted values are redacted up to their closing quote, values that continue on more deeply indented lines are redacted together with those lines, the value that follows a secret flag such as `--token` in a command or argument list is redacted, and private keys that are cut off by output limits are redacted up to the end of the output. JSON files are redacted field by field; other text, and JSON that cannot be parsed, is redacted by patterns. Review the dump before sharing it.

#### Opening the Dump Folder

On Windows hosts, the dump folder is opened in File Explorer unless `--skip-open` is set. On Linux hosts, opening the folder is only a convenience and is best effort: the zip and its printed path never depend on it, and a folder that cannot be opened never makes the dump fail.

Without `--skip-open`, a Linux host opens the folder that contains the zip with `xdg-open` if all of the following apply. Otherwise, after the zip path, the command prints `Not opening the dump folder: <reason>`:

- `DISPLAY` or `WAYLAND_DISPLAY` is set. `sudo` keeps `DISPLAY` by default but drops `WAYLAND_DISPLAY`; Wayland desktops such as GNOME usually also set `DISPLAY` for Xwayland.
- The command was started with `sudo` by a non-root user, so that `SUDO_UID` and `SUDO_GID` identify that user.
- `xdg-open` is installed. It is part of the Debian package `xdg-utils`, which is not installed on every Debian 13 system (for example not on a server without a desktop). K2s never installs it, a desktop environment or a file manager.

The folder is therefore not opened on a headless host, in an SSH session without X11 forwarding, when logged in as root, or when the command is started with `su`, `doas` or `pkexec`.

`xdg-open` runs as the user who ran `sudo`, never as root: it runs without a shell, without the groups of root, in a new session, and with a minimal environment. That environment contains the display variables, `XDG_CURRENT_DESKTOP`, `LANG`, the user's name and home directory, and the runtime directory `/run/user/<uid>` and D-Bus session bus derived from the user ID. Whether a file manager actually opens depends on that user's desktop session; with SSH X11 forwarding it may open on the SSH client. The zip stays owned by root with permissions `0600`, so the file manager shows it, but reading it still requires root. To copy it for that user:

```console
sudo install -m 0600 -o "$USER" -g "$(id -gn)" <zip path> ~/
```

The command waits at most 10 seconds for `xdg-open`; a launcher that is still running after that is left running. If `xdg-open` cannot be started or fails, a warning shows the reason and the zip path, and the command still succeeds. With `--skip-open`, the command only reports that opening was skipped and does not check the display, the `sudo` user or `xdg-open`.

## Network Diagnostics Dump

A dedicated network diagnostics dump is also available. It collects network-specific information (adapter states, routes, HNS networks, firewall rules) separately from the general system dump. The network dump script is located at `lib\scripts\windows\host\system\dump\network_dump.ps1`.

## Packet Capture

For deep network troubleshooting, capture packet traces on the Windows host:

1. Navigate to the debug directory:
   ```console
   cd <installation-folder>\smallsetup\debug
   ```
2. Start capturing:
   ```console
   .\startpacketcapture.cmd
   ```
3. Reproduce the issue.
4. Stop capturing:
   ```console
   .\stoppacketcapture.cmd
   ```
5. Analyse the trace file at `C:\server.etl` using [Microsoft Network Monitor](https://www.microsoft.com/en-us/download/details.aspx?id=4865){target="_blank"} or [Wireshark](https://www.wireshark.org){target="_blank"} (with an ETL conversion tool).

## Debug Helper Scripts

Several PowerShell debug scripts are available in `smallsetup\helpers\` for diagnosing specific subsystems:

| Script | Purpose |
|--------|---------|
| `DebugFlannel.ps1` | Inspect flannel CNI state, subnet leases, and routing tables |
| `DebugKubelet.ps1` | Inspect kubelet logs and configuration on the Windows host |
| `DebugProxy.ps1` | Inspect kube-proxy state and service routing rules |
| `DebugLoopbackConnectionProfile.ps1` | Debug the loopback adapter connection profile (in `smallsetup\debug\`) |

### Usage

Run from an elevated PowerShell prompt:

```powershell
cd <installation-folder>\smallsetup\helpers
.\DebugFlannel.ps1
.\DebugKubelet.ps1
.\DebugProxy.ps1
```

## Network Repair Scripts

When networking issues persist after a restart, these helper scripts can restore connectivity:

| Script | Purpose |
|--------|---------|
| `RecreateRoutes.ps1` | Recreate pod/service network routes on the Windows host |
| `ResetNetwork.ps1` | Full network reset (adapters, routes, HNS networks) |
| `ResetSystem.ps1` | Full system reset (network + cluster state) |
| `RefreshEnv.ps1` | Refresh environment variables without restarting the shell |

!!! warning
    `ResetSystem.ps1` is destructive — it resets the entire *K2s* system state. Use it only as a last resort.

Alternatively, use the CLI for a network reset (requires a reboot):

```console
k2s system reset network
```

On Linux hosts, `k2s system reset network` performs the host-network cleanup path. It leaves the K2s runtime configuration in place; use `k2s system reset` when you also need to remove the installed Linux-only cluster state and persisted K2s install state.

## Listing ALL PVCs
Get the list of all mounted volumes, their size and their namespace:
```console
kg pv
```

Get the list of all mounted volume claims and their current usage:
```console
kg pvc -A
```
