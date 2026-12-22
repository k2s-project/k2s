<!--
SPDX-FileCopyrightText: © 2025 The K2s Authors
SPDX-License-Identifier: Apache-2.0
-->

# Provider Package

The `provider` package defines **platform-agnostic interfaces** for all K2s operations and supplies build-tagged implementations for each supported host OS (Windows, Linux).

## Purpose

Command handlers in `cmd/k2s/cmd/` call provider interfaces exclusively, eliminating any `runtime.GOOS` checks or build-tagged dispatch files from the command layer. All platform differences are encapsulated here.

## Interfaces

| Interface | Methods | Responsibility |
|-----------|---------|----------------|
| `ClusterProvider` | Install, Uninstall, Start, Stop, Status | Cluster lifecycle management |
| `ImageProvider` | List, Pull, Remove, Build, Import, Export, Tag, Push, Clean, Repair, RegistryAdd, RegistryRemove | Container image and registry operations |
| `NodeProvider` | Add, Remove, Rename, Start, Stop | Worker node management |
| `SystemProvider` | Dump, Upgrade, Package, Reset, ResetNetwork, Compact, Backup, Restore, CertificateRenew, CertificateAutoRotation, Check | System-level operations and read-only health checks |
| `AddonProvider` | Enable, Disable, List, Status, Export, Import, Backup, ValidateRestore, Restore, RunCommand | Addon lifecycle and addon data backup/restore |
| `ProxyProvider` | Get, Show, ListOverrides, Set, Reset, AddOverrides, DeleteOverrides | Upstream HTTP proxy and no-proxy list (`k2s system proxy`) |

## File Layout

```
provider/
├── provider.go             # Registry struct, ProviderConfig
├── cluster.go              # ClusterProvider interface + config/result types
├── image.go                # ImageProvider interface + config types
├── node.go                 # NodeProvider interface + config types
├── system.go               # SystemProvider interface + config types
├── addon.go                # AddonProvider interface + config types
├── proxy.go                # ProxyProvider interface + config types
├── errors.go               # ErrNotSupported, UnsupportedOperationError, NotSupportedError(), ProviderFailure
├── registry_windows.go     # Build-tagged factory → Windows providers
├── registry_linux.go       # Build-tagged factory → Linux providers (prints experimental warning)
├── cluster_windows.go      # Windows: delegates to PowerShell scripts
├── cluster_linux.go        # Linux: lifecycle → Bash via internal/linux/lifecycle; Status native Go (kubectl)
├── cluster_status_linux.go # Linux: status running state (host units, API server, worker VM and services)
├── host_probes_linux.go    # Linux: systemd unit and libvirt domain probes shared by status and system check
├── image_windows.go        # Windows: delegates to PowerShell scripts
├── image_linux.go          # Linux: Bash image scripts + crictl/nerdctl/ctr/buildah
├── kubectl_linux.go        # Linux: kubectl helpers
├── node_windows.go         # Windows: delegates to PowerShell scripts
├── node_linux.go           # Linux: node add/remove/start/stop via Bash (worker/bare-metal/*.sh)
├── node_package_*linux.go  # Linux: node package creation (incl. images)
├── system_windows.go       # Windows: delegates to PowerShell scripts
├── system_linux.go         # Linux: reset via Bash lifecycle; certificate auto-rotation in Go
├── system_certificate_linux.go # Linux: certificate renewal and control-plane reload
├── system_dump_linux*.go   # Linux: Go-native system dump (collectors, redaction, zip)
├── system_backup_linux.go  # Linux: system backup
├── system_check_*.go       # Read-only health checks (k2s system check)
├── addon_windows.go        # Windows: delegates to PowerShell scripts
├── addon_linux.go          # Linux: native kubectl
├── addon_registry_linux.go # Linux: registry addon
├── addon_ingress_linux.go  # Linux: ingress addon (nginx, traefik, nginx-gw)
├── addon_autoscaling_linux.go # Linux: autoscaling addon (KEDA)
├── addon_metrics_linux.go  # Linux: metrics addon (metrics-server, Windows Exporter, --infra-node-selector)
├── addon_gpu_node_linux.go # Linux: gpu-node addon (Enable-GpuNode.sh / Disable-GpuNode.sh)
├── proxy_windows.go        # Windows: delegates to PowerShell scripts
├── proxy_linux.go          # Linux: reads proxy.conf in Go; changes via Bash (host/system/proxy/Update-Proxy.sh)
├── ps_result_windows.go    # Windows-only: local PS result types (avoids import cycle)
└── README.md               # This file
```

## No PowerShell on Linux

`*_linux.go` files must not import `internal/providers/powershell` or run PowerShell on the host. Use Go or Bash (`lib/scripts/linux/`, `lib/modules/linux/`). Only commands for the managed Windows worker VM run PowerShell, inside that VM over SSH. Enforced by `test/native-linux-layout.sh`.

`k2s system users add` is not supported on Linux hosts: host access is managed through Linux accounts and sudo, and Kubernetes authentication is configured separately.

## Experimental Status

> **Linux host support is experimental.** The Linux providers cover cluster lifecycle (install, start, stop, uninstall, reset), status, image management, addon enable/disable/list/status, node add (online or from an offline node package), removal, start and stop, system dump, proxy settings (`k2s system proxy`), backup, restore, certificate operations, health checks, and compaction of the managed Windows worker disk on mixed-OS setups. Not yet available on Linux: system upgrade, compaction on Linux-only setups,  addon export/import, node rename, and image repair. These return an unsupported or not-implemented error. A runtime warning is printed to stderr on every CLI invocation on Linux.

## How It Works

1. **Initialisation**: During `PersistentPreRunE` in `cmd.go`, a `Registry` is created via `NewRegistry(ProviderConfig{...})`. The build-tagged factory (`registry_windows.go` or `registry_linux.go`) instantiates the correct implementations.

2. **Access**: The `Registry` is stored in the `CmdContext` and accessed by command handlers via `context.Providers()`.

3. **Dispatch**: Command handlers call e.g. `context.Providers().Cluster.Start(config)` — fully platform-agnostic.

4. **Windows path**: Providers delegate to PowerShell scripts via `powershell.ExecutePsWithStructuredResult`, preserving the established Go ↔ PS bridge.

5. **Linux path**: Cluster lifecycle operations are dispatched via `internal/linux/lifecycle` to the Bash entry scripts in `lib/scripts/linux/debian/linuxonly/`, which use the modules in `lib/modules/linux/` (kubeadm, CRI-O, libvirt/virsh). All other operations use Go with native tools (kubectl, crictl, buildah, nerdctl, SSH). There is no PowerShell dependency.

6. **Unsupported ops**: Methods not available on the current platform return an error created by `NotSupportedError(...)` (an `UnsupportedOperationError` that matches `ErrNotSupported` via `errors.Is`).

## Adding a New Provider

1. Define the interface in a new `<domain>.go` file.
2. Create `<domain>_windows.go` and `<domain>_linux.go` with implementations.
3. Add the field to `Registry` and wire it in both `registry_*.go` factories.
4. Call the provider from command handlers via `context.Providers().<Domain>.Method(...)`.

## Import Cycle Note

The Windows providers need to return result types compatible with the CLI command layer (`common.CmdResult`, `common.CmdFailure`). To avoid an import cycle (`provider` → `cmd/common` → `provider`), local mirror types are defined in `ps_result_windows.go`. These are structurally identical and are used only within the Windows provider implementations.
