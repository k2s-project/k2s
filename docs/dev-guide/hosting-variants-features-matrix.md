<!--
SPDX-FileCopyrightText: © 2026 The K2s Authors
SPDX-License-Identifier: Apache-2.0
-->

# Hosting Variants Features Matrix
See also [Hosting Variants](../user-guide/hosting-variants.md).

| Hosting Variant             | Host OS |   L2Bridge    |   DNSProxy    |   HttpProxy   |   VFPRules    | Image Commands |
| --------------------------- | :-----: | :-----------: | :-----------: | :-----------: | :-----------: | :------------: |
| Host                        | Windows |   &#10004;    |   &#10004;    |   &#10004;    |   &#10004;    |    &#10004;    |
| Development-Only            | Windows |   &#10008;    |   &#10008;    |   &#10004;    |   &#10008;    |    &#10004;    |
| Linux-only                  | Windows |   &#10008;    |   &#10008;    |   &#10008;    |   &#10008;    |    &#10004;    |
| Host (WSL)                  | Windows |   &#10004;    |   &#10004;    |   &#10004;    |   &#10004;    |    &#10004;    |
| Development-Only (WSL)      | Windows |   &#10008;    |   &#10008;    |   &#10004;    |   &#10008;    |    &#10004;    |
| Linux-only (WSL)            | Windows | not supported | not supported | not supported | not supported | not supported  |
| Linux Host *(experimental)* | Linux   |   &#10008;    |   &#10008;    |   &#10008;    |   &#10008;    |    &#10004;    |

## *Linux Host*

!!! warning "Experimental"
    Linux host support is experimental. Some features may be incomplete or change without notice.

On a Linux host the control plane runs natively (no VM). An optional Windows VM is provisioned via libvirt/KVM for mixed-OS workloads. Networking uses standard Linux routing and iptables — L2Bridge, DNSProxy, VFPRules are Windows-specific components and are not used.

`k2s addons export` and `k2s addons import` are implemented by the Bash scripts `Export-Addon.sh` and `Import-Addon.sh` in `lib/scripts/linux/debian/host/addon/`, the counterparts of `addons/Export.ps1` and `addons/Import.ps1`; they share the OCI format helpers of `lib/modules/linux/cluster/addon-oci.sh`, and the CLI only passes the command line on. Windows hosts keep using the PowerShell scripts; on Linux-only installations they skip the Windows images on export and import, and the Windows packages on export.

## *GPU Nodes (gpu-node addon)*
- **Windows host**: The addon configures the KubeMaster VM (GPU-PV) and, with external workers, all workers that have a GPU.
- **Linux host** *(experimental)*: External bare-metal workers with a native NVIDIA driver (several GPUs possible) are configured by `k2s node add`; `k2s addons enable gpu-node` deploys the device plugin to them (Bash, no PowerShell); `--node` prepares named workers that are not yet GPU nodes (toolkit, CRI-O, labels, online install) before deploying. Covered by the e2e workflow `ci-e2e-linux-cluster-node-gpu.yml` on a self-hosted GPU runner.

## *Image Commands*
Container image lifecycle operations (`build`, `clean`, `export`, `import`, `ls`, `pull`, `push`, `rm`, `tag`, `registry add`, `registry rm`, `registry ls`) are supported across all active hosting variants:
- **Windows host**: Delegated to PowerShell automation managing the host Windows node and remote Linux VM.
- **Linux host (Reverted setup)**: Managed natively via Linux tools (`crictl`, `ctr`, `nerdctl`, `buildah`) and symmetric Bash scripts (`lib/scripts/linux/debian/host/image/`), requiring no PowerShell. Windows-only operations (e.g. `--windows` build flag, `image reset-win-storage`) and multi-node selectors are rejected with actionable errors.

## *L2Bridge*
Creation of *L2Bridge* is essential for communication between *Pods* across *Linux* and *Windows* nodes. In principle, a network adapter named `cbr0` is created to facilitate communication across nodes.

## *DNSProxy*
Acts as internal DNS server on *Windows* node. Status can be checked with cmd `nssm status dnsproxy`.

## *HttpProxy*
Internal proxy running on *Windows* node. Status can be checked with cmd `nssm status httpproxy`.

In order to access resources on the internet the following proxy settings need to be used:

- *Host*: Proxy `http://172.19.1.1:8181` needs to be used inside *Linux* *Pods* and *Windows* *Pods*. The *Linux* node needs the proxy as well.
- *Linux-only*: No proxy needs to be used. Internet access is possible through NAT.

!!! example
    ```console
    curl www.example.com --proxy http://172.19.1.1:8181
    ```

## *VFPRules*
Dynamic rules added in `cbr0` switch for *Windows* containers networking.
