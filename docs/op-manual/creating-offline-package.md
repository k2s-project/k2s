<!--
SPDX-FileCopyrightText: © 2026 The K2s Authors
SPDX-License-Identifier: Apache-2.0
-->

# Creating Offline Package
## *K2s* Offline Package
*K2s* provides support for creating an offline installation package[^1].

[^1]: Creating of and installing from an offline package is currently supported for the [Host Variant](../user-guide/hosting-variants.md#host-default) only.

No *K2s* cluster must be installed in order to create an offline package.

To inspect various parameter options, run:
```console
<repo>\k2s.exe system package -h
```

To create a fully offline-capable install package, set the `--for-offline-installation` flag:
```console
<repo>\k2s.exe system package -d <path-to-output-packe>.zip --for-offline-installation
```

### Addon Selection

By default, all addons are included in the package. To customize which addons are included, use the `--addons-list` flag:

```console
# Include only specific addons
k2s system package -d C:\output -n k2s.zip --addons-list "ingress nginx,monitoring,logging"

# Exclude all addons from the package
k2s system package -d C:\output -n k2s.zip --addons-list none
```

!!! note
    For multi-implementation addons like *ingress*, specify the implementation name separated by a space (e.g., `ingress nginx` or `ingress traefik`).

The `--addons-list` flag works with both *Dev* (default) and *Lite* profiles.

The *Lite* profile reduces package size by excluding optional build artifacts and large intermediate artifacts. Documentation and test code for delivered components remain included: when all addons are packaged, addon tests are included as well; when `--addons-list` limits the delivery, only tests for the selected addons are kept.

### Full Package on a Linux Host

On a Linux host *(experimental)*, `k2s system package` builds the full package natively and supports `--profile` and `--addons-list` with the same semantics as on Windows:

- `--addons-list` keeps only the listed addons (multi-implementation addons as `ingress nginx`); `none` removes all addons. Shared addon modules and `addons/common` are always kept, unknown names are skipped with a warning, and the selection is recorded under `addons` in `package-manifest.json`.
- `--profile Lite` omits the `build/` metadata folder and the `Kubemaster-Base.rootfs.tar.gz` tarball. *Dev* (default) keeps both. Large `*genericcloud*.qcow2` guest images are excluded in both profiles.
- `--for-offline-installation` additionally bundles the Debian packages (`packages/debian13/kubernetes`, `buildah` and `prereqs` with the basic host tools `jq`, `unzip`, `openssh-client` and similar), the CLI tools `yq`, `helm` and `krew` (`tools/`) and the container images as OCI archives (`images/`) in one archive, `bin/LinuxNodeArtifacts.zip` (the Linux counterpart of `WindowsNodeArtifacts.zip`), so the target host can install without internet access. The packaging host needs `zip`, `gpg`, `curl` and `containerd` (the images are exported with `ctr`); when the command runs with `sudo`, it installs the missing ones. The Debian packages are bundled with their complete dependency set, independent of what is installed on the packaging host. It requires internet access (or `--proxy`) while the package is created. Without the flag, only the repository files are packaged, like on Windows, and the target downloads these artifacts during installation. The setting is recorded as `forOfflineInstallation` in `package-manifest.json`.
- `--k8s-bins <dir>` (requires `--for-offline-installation`) expects locally built Linux `kubeadm`, `kubelet` and `kubectl` (ELF binaries). Applied only while the package is created: the binaries inside the packaged Kubernetes `.deb` files are replaced, so installation is unchanged. The local builds should report the packaged Kubernetes version. On the target host, `k2s install` first installs missing basic host tools (`jq`, `unzip`, `ssh`, `flock`, ...) from the `prereqs` packages inside `bin/LinuxNodeArtifacts.zip` (reading the zip needs `unzip`, `bsdtar` or `python3` on the host), then extracts `bin/LinuxNodeArtifacts.zip` to a temporary staging directory (requires `unzip` on the target host), installs the Debian packages and CLI tools from it (Kubernetes `.deb` files when they match the requested version, and downloads them only when they are missing), imports the images into CRI-O before `kubeadm init`, and deletes the staging directory afterwards. The Debian packages are installed with the bundle as the only package source: packages that are already installed on the host are kept, missing ones are added, and an installed package is upgraded from the bundle, with a warning in the log, only when a package being installed requires a newer version. This way an offline install works without internet access. The flag is recorded as `localK8sBins` in `package-manifest.json` and is supported for full packages only.
- `--certificate <file.pfx> --password <password>` signs supported Windows files with Authenticode and Linux files with detached CMS signatures, including eligible files inside `WindowsNodeArtifacts.zip` and `LinuxNodeArtifacts.zip`. The ZIP archives and checksum list are not signed. See [Linux package signing](code-signing.md#linux-full-package-signing) for prerequisites, coverage, password exposure risks and manual verification.

### Full Package on a Linux Host

On a Linux host *(experimental)*, `k2s system package` builds the full package natively and supports `--profile` and `--addons-list` with the same semantics as on Windows:

- `--addons-list` keeps only the listed addons (multi-implementation addons as `ingress nginx`); `none` removes all addons. Shared addon modules and `addons/common` are always kept, unknown names are skipped with a warning, and the selection is recorded under `addons` in `package-manifest.json`.
- `--profile Lite` omits the `build/` metadata folder and the `Kubemaster-Base.rootfs.tar.gz` tarball. *Dev* (default) keeps both. Large `*genericcloud*.qcow2` guest images are excluded in both profiles.
- `--for-offline-installation` additionally bundles the Debian packages (`packages/debian13/kubernetes`, `buildah` and `prereqs` with the basic host tools `jq`, `unzip`, `openssh-client` and similar), the CLI tools `yq`, `helm` and `krew` (`tools/`) and the container images as OCI archives (`images/`) in one archive, `bin/LinuxNodeArtifacts.zip` (the Linux counterpart of `WindowsNodeArtifacts.zip`), so the target host can install without internet access. The packaging host needs `zip`, `gpg`, `curl` and `containerd` (the images are exported with `ctr`); when the command runs with `sudo`, it installs the missing ones. The Debian packages are bundled with their complete dependency set, independent of what is installed on the packaging host. It requires internet access (or `--proxy`) while the package is created. Without the flag, only the repository files are packaged, like on Windows, and the target downloads these artifacts during installation. The setting is recorded as `forOfflineInstallation` in `package-manifest.json`.
- `--k8s-bins <dir>` (requires `--for-offline-installation`) expects locally built Linux `kubeadm`, `kubelet` and `kubectl` (ELF binaries). Applied only while the package is created: the binaries inside the packaged Kubernetes `.deb` files are replaced, so installation is unchanged. The local builds should report the packaged Kubernetes version. On the target host, `k2s install` first installs missing basic host tools (`jq`, `unzip`, `ssh`, `flock`, ...) from the `prereqs` packages inside `bin/LinuxNodeArtifacts.zip` (reading the zip needs `unzip`, `bsdtar` or `python3` on the host), then extracts `bin/LinuxNodeArtifacts.zip` to a temporary staging directory (requires `unzip` on the target host), installs the Debian packages and CLI tools from it (Kubernetes `.deb` files when they match the requested version, and downloads them only when they are missing), imports the images into CRI-O before `kubeadm init`, and deletes the staging directory afterwards. The Debian packages are installed with the bundle as the only package source: packages that are already installed on the host are kept, missing ones are added, and an installed package is upgraded from the bundle, with a warning in the log, only when a package being installed requires a newer version. This way an offline install works without internet access. The flag is recorded as `localK8sBins` in `package-manifest.json` and is supported for full packages only.
- `--certificate <file.pfx> --password <password>` signs supported Windows files with Authenticode and Linux files with detached CMS signatures, including eligible files inside `WindowsNodeArtifacts.zip` and `LinuxNodeArtifacts.zip`. The ZIP archives and checksum list are not signed. See [Linux package signing](code-signing.md#linux-full-package-signing) for prerequisites, coverage, password exposure risks and manual verification.

When no *K2s* variant is installed on the current system yet, package creation downloads the artifacts it needs, which requires an internet connection. If all dependencies are already available locally due to a previous installation of *K2s*, the offline package creation does not require an internet connection.

??? info "Offline Package Creation Diagram"
```mermaid
graph TD
    CallScript["'c\k\smallsetup\helpers\Buildk2sZipPackage.ps1\n [-Proxy myProxy]\n -TargetDirectory myExistingDirectory\n -ZipPackageFileName myZipPackage.zip\n [-ForOfflineInstallation]'"] --> if_for_offline{for offline\n installation?}
    if_for_offline -->|no| AddBaseImageToExclusionList("Include c\k\bin\Kubemaster-Base.vhdx to exclusion list")
    if_for_offline -->|yes| if_baseImage_available{"c\k\bin\Kubemaster-Base.vhdx\n exists?"}
    if_baseImage_available -->|yes| GetFilesAndDirectories
    if_baseImage_available -->|no| BuildAndProvisionKubemasterBaseImage
    AddBaseImageToExclusionList --> GetFilesAndDirectories
    BuildAndProvisionKubemasterBaseImage("Build and provision base image") --> GetFilesAndDirectories
    GetFilesAndDirectories("Get a list with all files and directories") --> FilterByExclusionList
    FilterByExclusionList("Remove files and directories from list according to exclusion list") --> CreateZipPackage
    CreateZipPackage("Create zip package") --> PopulateZipPackage("Populate zip package with directories and files")
```

!!! note
    Omitting the `--for-offline-installation` flag will effectively bundle only repository source files similar to the [*K2s* Releases](https://github.com/k2s-project/k2s/releases){target="_blank"}.

## Node Package for Offline Node Add

To add a Linux worker node to an existing cluster without internet access on that node, create a **node package**.

Node package creation requires an existing *K2s* cluster on the machine where you run the command, and it must use the local cluster proxy `http://172.19.1.1:8181`.

Inspect the available options:

```console
k2s system package -h
```

Example from a local directory using `k2s.exe` directly:

```console
.\k2s.exe system package --node-package --os debian12 --target-dir "D:\Linuxpackagetest" --name "debian12.zip" --proxy http://172.19.1.1:8181
```

Create an OS-specific node package ZIP:

```console
k2s system package --node-package --os debian12 --target-dir "C:\out" --name "debian12-node.zip" -p http://172.19.1.1:8181
```

Example for Debian 13:

```console
k2s system package --node-package --os debian13 --target-dir "C:\out" --name "debian13-node.zip" -p http://172.19.1.1:8181
```

Then add the node by passing the package to `k2s node add`:

```console
k2s node add --ip-addr <IPAddressOfNewNode> --username <UserNameForRemoteConnection> --node-package C:\out\debian13-node.zip
```

!!! note
    The node package is intended for extending an existing cluster with a Linux worker node. It is separate from the full offline installation package used for installing *K2s* itself. Besides `k2s node add`, a node can also join with the `join-k2s-node.sh` script from the package, see [Self-Joining Linux Worker Nodes](extending-k2s-cluster.md#self-joining-linux-worker-nodes).

See [Extending K2s cluster](extending-k2s-cluster.md) for the complete node onboarding workflow.

### Node Package on a Linux Host

On a Linux host *(experimental)*, `k2s system package --node-package` builds the package natively with the host's own `apt`, so the package matches the build host:

- Run the command with `sudo`.
- `--os` must match the host's Debian release (for example `debian13` on a Debian 13 host) and `--arch` the host's architecture. There is no cross-build.
- The host needs `skopeo`, `dpkg-deb` and `apt-get`. `skopeo` is not installed by *K2s*; install it with `sudo apt-get install skopeo`. The command checks these tools before it downloads anything.
- Without `--proxy`, packages and images are downloaded through the local cluster proxy `http://172.19.1.1:8181` (it uses the proxy given at `k2s install`), like on a Windows host; *K2s* must be running. A build host without a *K2s* installation, such as an arm64 build host, downloads directly and needs network access to the package repositories and container registries.

```console
sudo k2s system package --node-package --os debian13 --target-dir /tmp/out --name debian13-node.zip
```

Add `--certificate` and `--password` to sign eligible node package files on a Linux host. See [Linux package signing](code-signing.md#linux-full-package-signing) for verification and limitations.

### arm64 Node Package

To build an arm64 node package, run `k2s system package --node-package --arch arm64` **directly on a Linux arm64 host** with `sudo` (see [Node Package on a Linux Host](#node-package-on-a-linux-host)) — not on the Windows K2s host that builds the amd64 packages above:

```console
sudo k2s system package --node-package --os debian13 --arch arm64 --target-dir /tmp/out --name debian13-node-arm64.zip
```

Only Debian 13 arm64 is tested/validated today; `--os debian12 --arch arm64` runs the same code path but is untested. The package has the same layout as the amd64 package: `packages/` with the `.deb` files and `images/` with the Kubernetes, flannel and (with `--include-gpu`) NVIDIA container images as OCI archives.

### GPU-Enabled Node Package

To add a Linux worker node **with GPU support** in an air-gapped environment, include the NVIDIA Container Toolkit packages in the node package:

```console
k2s system package --node-package --os debian13 --include-gpu --target-dir C:\output --name debian13-node-gpu.zip
```

The `--include-gpu` flag downloads and bundles:

| Component | Purpose |
|-----------|---------|
| `libnvidia-container1` | Low-level library for container GPU access |
| `libnvidia-container-tools` | CLI tools for NVIDIA container runtime || `nvidia-container-toolkit-base` | Base library for nvidia-container-toolkit || `nvidia-container-runtime` | OCI-compliant runtime wrapper |
| `nvidia-container-toolkit` | High-level toolkit and configuration |
| GPU device plugin image | Kubernetes device plugin for GPU scheduling |

When using a GPU-enabled node package:

```console
k2s node add --ip-addr <IPAddressOfNewNode> --username <UserNameForRemoteConnection> --node-package C:\output\debian13-node-gpu.zip
```

K2s automatically detects if the target node has an NVIDIA GPU and configures GPU support:

- If an NVIDIA GPU is detected → installs toolkit from package, configures CRI-O, labels node
- If no NVIDIA GPU is detected → skips GPU configuration, node joins as regular worker

!!! warning "NVIDIA Drivers Required"
    The target node must have NVIDIA kernel drivers pre-installed. Verify with `nvidia-smi` before running `k2s node add`. K2s does **not** install kernel drivers.

See [GPU Node addon](../user-guide/gpu-node.md#external-gpu-worker-nodes) for complete GPU worker documentation.

## Addons Offline Package
To enable addons without an internet connection being available, the required binaries can be exported to an offline package as well.

### Addons Export
To inspect all export options, run:
```console
k2s addons export -h
```

Either specify one or more addons to export:
```console
k2s addons export registry -d <export-output-directory>
```

Or export all addons:
```console
k2s addons export -d <export-output-directory>
```

To export without container images (produces a lighter artifact):
```console
k2s addons export registry -d <export-output-directory> --omit-images
```

To export without packages (Debian, Linux, and Windows packages):
```console
k2s addons export registry -d <export-output-directory> --omit-packages
```

Both flags can be combined to export only configuration, manifests, and scripts:
```console
k2s addons export registry -d <export-output-directory> --omit-images --omit-packages
```

On a Linux host *(experimental)*, the export skips Windows container images and Windows packages, and package downloads run on the host itself (see [addons export](../user-guide/k2s-cli.md#addons-export)).

### Addons Import
To inspect all import options, run:
```console
k2s addons import -h
```

Either specify one or more addons to import from the offline package:
```console
k2s addons import registry -f <directory-containing-addons-archive>\K2s-<version>-addons-registry.oci.tar
```

Or import all addons from the offline package:
```console
k2s addons import -f <directory-containing-addons-archive>\K2s-<version>-addons-all.oci.tar
```

!!! note
    Importing a specific addon from the offline package does obviously not work when this package does not contain the specified addon.

After importing an addon, it can be enabled without internet connection being available.

## Delta Packages

For bandwidth-efficient upgrades, *K2s* supports creating delta packages that contain only the files changed between two versions. This significantly reduces package size for minor and patch upgrades.

See [Delta Packages](delta-packages.md) for detailed documentation on creating and applying delta packages.