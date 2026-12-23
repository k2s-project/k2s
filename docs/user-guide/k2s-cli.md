<!--
SPDX-FileCopyrightText: © 2026 The K2s Authors
SPDX-License-Identifier: Apache-2.0
-->

# k2s CLI

The *k2s* CLI is the primary interface for managing a *K2s* cluster. It covers the full lifecycle — installation, startup, upgrade, image management, addon management, and system maintenance.

!!! warning "Linux Host Support — Experimental"
    Running the *k2s* CLI on a **Linux host** is an experimental feature. Core cluster lifecycle commands (`install`, `start`, `stop`, `uninstall`, `status`), image/addon management, `system backup`, and `system restore` work, but some system commands (`system upgrade`, `system package`) are not yet implemented on Linux. See [Hosting Variants](hosting-variants.md#linux-host) for details.

Every command supports `--output` / `-o` (show log in terminal) and `--verbosity` / `-v` (log level, default `info`) as global flags.

```console
k2s -h
```

!!! tip
    When *K2s* is installed, the executables including *k2s* CLI have been added to `PATH`, so that the CLI can be called by using its name only.

!!! note
    Most of the *k2s* CLI commands require administrator privileges.

---

## install

Installs a *K2s* Kubernetes cluster on the host machine.

```console
k2s install [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--master-cpus` | | Number of CPUs allocated to master VM (Windows host) |
| `--master-memory` | | RAM for master VM (minimum 2 GB) (Windows host) |
| `--master-memory-min` | | Minimum RAM for dynamic memory (enables dynamic memory) (Windows host) |
| `--master-memory-max` | | Maximum RAM for dynamic memory (enables dynamic memory) (Windows host) |
| `--master-disk` | | Disk size for master VM (minimum 10 GB) (Windows host) |
| `--worker-cpus` | | Number of CPUs allocated to the managed Windows worker VM (Linux host) |
| `--worker-memory` | | RAM for the managed Windows worker VM (minimum 2 GB, format `<number>GB`) (Linux host) |
| `--worker-disk` | | Disk size for the managed Windows worker VM (minimum 20 GB, format `<number>GB`) (Linux host) |
| `--worker-image` | `-i` | Path to a prepared Windows QCOW2 image for the managed Windows worker VM (Linux host) |
| `--proxy` | `-p` | HTTP proxy |
| `--no-proxy` | | No-proxy hosts/domains (comma-separated) |
| `--config` | `-c` | Path to config file |
| `--wsl` | | Use WSL 2 for hosting the KubeMaster (Windows host) |
| `--linux-only` | | No Windows worker node |
| `--linux-runtime` | | Container runtime of the Linux nodes: `crio` (default) or `containerd` |
| `--force-online-installation` | `-f` | Force online installation |
| `--delete-files-for-offline-installation` | `-d` | Delete offline-only files after online install |
| `--k8s-bins` | | Path to locally built Kubernetes binaries (Windows host) |
| `--skip-start` | | Do not start the cluster after installation |
| `--append-log` | | Append to existing log file |
| `--additional-hooks-dir` | | Directory with additional hook scripts |

**Dynamic Memory Examples:**

```console
# Static memory (default behavior)
k2s install --master-memory 4GB

# Dynamic memory - starts with 2GB, can grow based on host capacity
k2s install --master-memory-min 2GB
# Max auto-calculated: 50% of host RAM (e.g., 16GB on 32GB host)

# Dynamic memory - starts with 6GB (default), can shrink to 2GB when idle, grow to 8GB
k2s install --master-memory-max 8GB
# Min auto-calculated: 30% of startup (2GB, with 2GB floor)

# Dynamic memory with min and max - starts with 2GB, can grow up to 8GB
k2s install --master-memory-min 2GB --master-memory-max 8GB

# Dynamic memory with explicit startup - starts with 4GB, scales between 2GB-8GB
k2s install --master-memory 4GB --master-memory-min 2GB --master-memory-max 8GB
```

!!! note "Dynamic Memory with Intelligent Defaults"
    - Specifying `--master-memory-min` or `--master-memory-max` **automatically enables** Hyper-V dynamic memory
    
    **Intelligent Defaults:**
    - **Min not specified:** Defaults to 30% of startup (floor: 2GB) - allows VM to shrink significantly when idle
    - **Max not specified:** Defaults to 50% of host RAM (floor: 8GB, ceiling: 32GB) - allows VM to grow as needed
    - **Startup not specified with min:** VM starts with minimum memory for optimal resource efficiency
    
    **Validation Rules:**
    - Minimum memory must be ≤ maximum memory
    - Minimum memory must be ≤ startup memory (if specified)
    - Maximum memory must be ≥ startup memory (if specified)
    - Dynamic memory is **not supported with WSL2** (`--wsl` flag uses static memory only)

!!! note "Container runtime of the Linux nodes"
    The Linux nodes of a cluster (the control plane and Linux worker nodes) run *CRI-O* by default. `--linux-runtime containerd` installs the cluster with *containerd*, the container runtime of the *Windows* nodes, instead. Not everything is available with it yet, see [Container Runtime of the Linux Nodes](../op-manual/installing-k2s.md#container-runtime-of-the-linux-nodes). Any other value is rejected before the installation starts.

    The runtime is selected once, at installation, for all Linux nodes of the cluster: worker nodes added later with `k2s node add` get the same runtime. To change it, uninstall *K2s* and install it again. An installation created by an earlier *K2s* version, whose setup does not record a runtime, is a *CRI-O* cluster.

    `k2s status -o wide` shows the runtime of each node in the `CONTAINER-RUNTIME` column.

---

## uninstall

Removes the *K2s* cluster from the host machine.

```console
k2s uninstall [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--skip-purge` | | Keep installation files on disk |
| `--delete-files-for-offline-installation` | `-d` | Delete offline-only files |
| `--additional-hooks-dir` | | Directory with additional hook scripts |

---

## start

Starts a previously installed *K2s* cluster.

```console
k2s start [flags]
```

The command waits until the control-plane pods (etcd, kube-apiserver, kube-controller-manager, kube-scheduler) are Ready and fails if they are not Ready within 300 seconds. On a *Linux* host with a managed Windows worker, it also waits up to 300 seconds for the Windows node to become Ready. These limits apply to each wait, not to the whole command. On a timeout, the error and pod or node diagnostics are written to the log.

`--ignore-if-running` skips the start only if `k2s status` reports the system as running.

| Flag | Short | Description |
|------|-------|-------------|
| `--ignore-if-running` | `-i` | Skip if already running |
| `--autouse-cached-vswitch` | | Re-use the cached vSwitch (cbr0 / KubeSwitch) |
| `--node` | | Start only the specified additional node |
| `--additional-hooks-dir` | | Directory with additional hook scripts |

---

## stop

Stops the running *K2s* cluster.

```console
k2s stop [flags]
```

On a *Linux* host with a managed Windows worker, the command first stops the *K2s* services inside the worker and removes its *K2s* network setup, as on a Windows host, and then shuts the worker VM down. If stopping the services fails or takes longer than 300 seconds, a warning is logged and the VM is shut down anyway. If the VM does not shut down within 120 seconds, it is forced off.

| Flag | Short | Description |
|------|-------|-------------|
| `--cache-vswitch` | | Cache vswitches for cluster connectivity |
| `--node` | | Stop only the specified additional node |
| `--no-wait` | | Skip waiting for the node readiness transition (skips the ~50 second wait for `NotReady` state) |
| `--additional-hooks-dir` | | Directory with additional hook scripts |

---

## status

Prints status information about the *K2s* cluster.

```console
k2s status [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--output` | `-o` | Output format: `wide`, `json` |

---

## version

Prints the installed *K2s* version.

```console
k2s version
```

---

## image

Manage container images on the cluster nodes.

The subcommands `pull`, `push`, `tag`, `export`, `import`, `rm`, `clean`, `registry add`, `registry rm` and `registry ls` additionally accept `--node` (node name, e.g. `worker-1`) and `--nodes` (comma-separated node names) to target specific nodes.

### image ls

List images on all nodes.

```console
k2s image ls [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--include-k8s-images` | `-A` | Include Kubernetes system images |
| `--node` | | Node name to list images from (e.g. `worker-1`) |
| `--nodes` | | Comma-separated node names to list images from |
| `--output` | `-o` | Output format: `json` |

### image build

Build a container image.

> [!NOTE]
> Building Windows container images (`--windows`) is only supported on Windows worker nodes and will return an error when invoked on a Linux-only installation.

```console
k2s image build [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--input-folder` | `-d` | Build context directory (default `.`) |
| `--dockerfile` | `-f` | Dockerfile location |
| `--image-name` | `-n` | Image name |
| `--image-tag` | `-t` | Image tag |
| `--build-arg` | | Build arguments (repeatable) |
| `--windows` | `-w` | Build a Windows container image |
| `--push` | `-p` | Push to private registry after build |

### image pull

Pull an image onto a Kubernetes node.

```console
k2s image pull <image> [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--windows` | `-w` | Pull onto the Windows node |

### image push

Push an image into a registry.

```console
k2s image push [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--id` | | Image ID |
| `--image-name` | `-n` | Image name including tag |

### image tag

Tag an existing image with a new name.

```console
k2s image tag [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--id` | | Image ID |
| `--image-name` | `-n` | Current image name including tag |
| `--target-name` | `-t` | New image name including tag |

### image export

Export an image to a tar archive.

```console
k2s image export [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--id` | `-i` | Image ID |
| `--name` | `-n` | Image name including tag |
| `--tar` | `-t` | Output tar file path |
| `--docker-archive` | | Export as docker-archive (default: oci-archive) |

!!! note
    On a Linux node that runs *containerd*, an image can lack layers that the node already had from another image when it pulled the image. An export needs them, so `k2s image export` first fetches the missing layers from the registry of the image, by the digest of the image on the node. If the registry cannot be reached, the export fails and names the image.

### image import

Import an image from a tar archive.

```console
k2s image import [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--tar` | `-t` | Path to oci-archive tar |
| `--dir` | `-d` | Directory containing multiple oci-archive tars |
| `--windows` | `-w` | Import as Windows image |
| `--docker-archive` | | Import from docker-archive tar |

!!! note "Multi-image Docker archives"
    Before importing a Linux image archive, K2s inspects its `manifest.json`. If the archive is a Docker archive containing several images (for example, created with `docker save image1 image2`), K2s detects this automatically, even without `--docker-archive`. How such an archive is imported depends on the container runtime of the Linux node.

    On Linux nodes that run *containerd*, the archive is imported in a single operation, as described below for Windows image archives.

    On Linux nodes that run *CRI-O*, K2s imports each image separately with its tags from `manifest.json`; layers shared by the images are stored only once. Entries that are invalid (for example, referencing missing files) are skipped. If any image fails, the command reports an error, and images that were already imported are kept. Multi-image OCI archives (an `index.json` with several images and no Docker `manifest.json`) are not supported on these nodes.

    Single-image archives are imported as before.

    If an archive contains a `manifest.json` that is empty, malformed, not a list of image entries, present more than once, or unreadable, the archive is not imported on any node type, and the command reports an error. A fallback import could import only part of such an archive and still report success. An archive that cannot be listed at all is passed to the container runtime unchanged, which reports its own error. Paths in `manifest.json` must be relative to the archive root. When a multi-image archive is imported from a Windows host on a Linux node that runs *CRI-O*, an entry that references an absolute, drive-qualified, UNC, or `..` path outside the archive is skipped as invalid; on a native Linux host that runs *CRI-O*, Buildah fails to import such an entry. In both cases the other entries are imported and the command reports an error.

    On a native Linux host (experimental), reading `manifest.json` requires `jq`, which the K2s Linux host installation already requires as a host prerequisite (no download happens at import time). If `jq` is missing, the import of a Docker archive fails with an error instead of falling back to a single-image import. On a native Linux host, a file that is not a tar archive is also rejected before the container runtime is called. Because Buildah archive references use `:` as a separator, an archive whose path contains `:` is rejected on a native Linux host that runs *CRI-O*; rename or move it before importing. OCI archives without `manifest.json` do not need `jq`.

    Windows image archives (`-w`, or a Windows node selected with `--node`/`--nodes`) and Linux image archives for nodes that run *containerd* are imported by containerd in a single operation, which imports all images of the archive and stores shared layers only once. Afterwards, K2s checks that every tag listed in `manifest.json` is present in the `k8s.io` namespace and reports the missing images as an error. Because containerd does not import untagged Docker archive entries, such an archive is reported as failed. If the image list cannot be read after the import, the import is also reported as failed, because the image names could not be verified. Archives without a Docker `manifest.json` (for example OCI archives) are imported as before, but their image names are not verified. On a Linux node that runs *containerd*, such an import is reported as failed if the archive names its image by a tag only: containerd then stores the image under a placeholder name (`import-<date>:<tag>`) instead of a usable one. If any layer of the archive is missing, containerd imports no image at all. On a native Linux host, archives are imported with `ctr` without this name check, both into the *containerd* of the host and, with `-w`, into the Windows VM.

    On both Linux and Windows, if several entries of an archive use the same tag, the tag refers to the last of them. K2s logs a warning, except for the imports with `ctr` on a native Linux host.

### image rm

Remove a container image.

```console
k2s image rm [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--id` | `-i` | Image ID |
| `--name` | `-n` | Image name |
| `--from-registry` | | Remove from local registry |
| `--force` | `-f` | Force removal (removes containers using the image first) |

!!! note
    On Linux nodes, removing an image by one of its names removes only that name while the image has other names, for example a name added with `k2s image tag`. On Windows nodes, it removes the image with all its names. Removing an image by its ID removes it with all its names on Windows nodes and on Linux nodes that run *containerd*.

### image clean

Remove all non-system container images from every node.

```console
k2s image clean
```

### image repair

Restore missing Kubernetes system images on the control-plane node from the local image archives.

```console
k2s image repair [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--output` | `-o` | Show log in terminal |

K2s keeps the image store of the control-plane node across unclean shutdowns (for example, a power loss), so the control plane can start without pulling images. This matters for offline installations, which cannot pull images. On a *CRI-O* cluster, K2s configures *CRI-O* not to wipe its image store on the next start; *containerd* does not wipe its image store at a start.

During installation and update, K2s also saves the system images of the control-plane node as archives in `bin\linuxnode\images` of the installation folder. If system images are still missing, `k2s image repair` compares these archives with the images on the control-plane node, imports only the missing ones, restarts the kubelet, and waits until the control plane is ready. The kubelet is restarted even if no image is missing.

The command requires *K2s* to be installed, the control-plane VM to be running (for example, after a failed `k2s start`), and the *K2s* cluster to be the current `kubectl` context. The control plane itself does not need to be healthy. If the control plane does not become ready during `k2s start`, the error output suggests running `k2s image repair`.

!!! warning "Remaining risk"
    - On a *CRI-O* cluster, if the image store is actually corrupted after an unclean shutdown, CRI-O's storage check removes the damaged images instead of wiping the whole store. `k2s image repair` restores only the system images (control plane, CNI and `clusterip-webhook`). Re-import other images, such as addon and workload images, with `k2s image import`.
    - On a *containerd* cluster, K2s writes an image to the disk as soon as it is pulled, imported or built, so that the image survives a power loss right afterwards. An import that the power loss interrupted can be repeated: import the archive again if the image is not listed. An image whose pull or build was still running at the power loss can be listed although no container starts from it. Remove such an image with `k2s image rm --force` and pull or build it again.
    - The archives are refreshed by `k2s system update` only if the cluster is running during the update.
    - Linux worker nodes are not repaired. After a `k2s system update`, Linux worker VMs created from a `Kubenode-Base.vhdx` of an earlier *K2s* version do not keep their image store across unclean shutdowns.

!!! note
    `k2s image repair` only works on the control-plane node and is not supported on Linux hosts.

### image reset-win-storage

Reset the containerd and Docker image storage on Windows nodes.

> [!NOTE]
> Resetting Windows container storage is Windows-specific and is not supported on Linux-only or Linux host installations.

```console
k2s image reset-win-storage [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--containerd` | | Containerd directory |
| `--docker` | | Docker directory |
| `--max-retry` | | Max retries for directory deletion (default `1`) |
| `--force-zap` | `-z` | Use `zap.exe` to forcefully remove directories |
| `--force` | `-f` | No user prompts |

### image registry

Manage configured container registries.

On Linux hosts, registries are added and removed natively without PowerShell. With *containerd*, a registry gets a `hosts.toml` in `/etc/containerd/certs.d/<registry>/` and an entry in the BuildKit configuration; with *CRI-O*, a drop-in file in `/etc/containers/registries.conf.d/`. With both runtimes, the credentials are stored in `/root/.config/containers/auth.json`.

#### image registry add

```console
k2s image registry add <registry-url> [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--username` | `-u` | Registry username |
| `--password` | `-p` | Registry password |
| `--skip-verify` | | Skip HTTPS certificate verification |
| `--plain-http` | | Allow plain HTTP fallback |

#### image registry rm

```console
k2s image registry rm <registry-url>
```

#### image registry ls

```console
k2s image registry ls
```

---

## addons

Manage optional cluster addons. See the [Addons](addons.md) page for a full overview.

### addons ls

List all available addons and their status.

```console
k2s addons ls [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--output` | `-o` | Output format: `json` |

### addons enable / disable

Enable or disable a specific addon. The subcommands and their flags are defined dynamically from each addon's `addon.manifest.yaml`.

```console
k2s addons enable <addon> [flags]
k2s addons disable <addon> [flags]
```

!!! example
    ```console
    k2s addons enable ingress nginx
    k2s addons enable registry
    k2s addons disable dashboard
    ```

### addons status

Print the status of a specific addon.

```console
k2s addons status <addon> [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--output` | `-o` | Output format: `json` |

### addons export

Export an addon and its container images as an OCI artifact.

Exports of addons with several implementations (e.g. `storage`, `ingress`,
`rollout`) include the files at the addon root (such as `README.md`, companion
license files and shared modules like `storage-validation.module.psm1`, but not
`addon.manifest.yaml`) in a `shared-scripts` layer, independently of image and
package omission options. Single-implementation addons do not produce this
layer. Import restores these shared files to the addon root without replacing
implementation-specific READMEs.

importer when importing archives containing this layer.

```console
k2s addons export <addon> [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--directory` | `-d` | Target directory for the exported artifact |
| `--omit-images` | | Omit container images from export |
| `--omit-packages` | | Omit packages (debian, linux, windows) from export |

!!! note "Linux host (experimental)"
    On a Linux host the export is done by the Bash script `lib/scripts/linux/debian/host/addon/Export-Addon.sh`; no PowerShell is involved. It writes the same OCI layout, layers, annotations and file name (`K2s-<version>-addons-<names>.oci.tar`) as on Windows, so the artifact can be imported on Windows and Linux hosts. Linux images are pulled and exported as OCI archives with the tools of the cluster's container runtime: `nerdctl` and `ctr` with *containerd*, `buildah` with *CRI-O*. Windows images (`#windows_image` and `offline_usage.windows`) cannot be pulled on a Linux host and are skipped; the export reports how many were skipped. Offline packages are downloaded like on Windows, but on the host itself: the `repos` commands of the addon manifest run on the host and may add apt sources, Debian packages are downloaded with `apt-get --download-only` (and kept in `~/.<addon>` for later exports), and Linux `curl` packages are downloaded through the K2s HTTP proxy (`<kubeSwitch>:8181`); Windows packages are skipped, they are only used on Windows hosts. Use `--omit-packages` to leave the host unchanged. So that an artifact never lacks content it needs offline, the export fails when a requested addon implementation does not exist, a Helm chart cannot be rendered, or a Debian package cannot be downloaded. The export needs `tar`, `sha256sum`, `jq` and [yq](https://github.com/mikefarah/yq){target="_blank"}, plus `nerdctl` (*containerd*) or `buildah` (*CRI-O*) unless `--omit-images` is given and `helm` for Helm-based addons.

!!! note "Linux-only installation on a Windows host"
    A Linux-only installation has no Windows node, so `Export.ps1` skips the Windows images and the Windows `curl` packages (and reports how many) while exporting everything else as usual; image listing and export there only query the Linux control plane. Import skips the Windows images there as well.

### addons import

Import a previously exported addon from an OCI artifact.

```console
k2s addons import <addon> [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--file` | `-f` | Path to the OCI artifact tar file |
| `--node` | | Target node name for addon image import (e.g. `worker-1`); defaults to the nodes described below |
| `--nodes` | | Target node names (comma-separated) for addon image import (e.g. `worker-1,worker-2`) |
| `--omit` | | Skip the images of an omitted addon functionality, e.g. `omitCertMgr` or `ingress/nginx:omitCertMgr`. Repeatable |

Addon import supports Windows-hosted mixed clusters, Windows-hosted `--linux-only` installations, and native Linux installations (experimental). Default image targets depend on the setup:

| Setup | Default image targets |
|-------|-----------------------|
| Windows host with Linux and Windows nodes | Linux images on the control-plane; Windows images on the local Windows worker |
| Windows host installed with `--linux-only` | Linux images on the control-plane; Windows images are skipped |
| Native Linux host | Linux images on the local host; Windows images are skipped |

Use `--node` to import images onto a specific worker node, control-plane, or local Windows worker, or `--nodes` to import them onto multiple nodes. Only select nodes present in your installation; native Linux import supports Linux targets only. When both `--node` and `--nodes` are provided, `--nodes` takes precedence. Target nodes must exist and be in the `Ready` state; otherwise the command fails without importing anything.

```console
# Import an addon and distribute its images to a specific worker node
k2s addons import registry -f C:\tmp\addons.oci.tar --node worker-1

# Import an addon and distribute its images to multiple worker nodes
k2s addons import registry -f C:\tmp\addons.oci.tar --nodes worker-1,worker-2
```

!!! note "Linux host"
    On a Linux host the import is done by the Bash script `lib/scripts/linux/debian/host/addon/Import-Addon.sh`; no PowerShell is involved. It needs `tar`, `sha256sum`, `jq` and [yq](https://github.com/mikefarah/yq){target="_blank"}, which the K2s Linux host installation already provides. The addon files are staged into the `addons` directory and the Linux images are imported into the container runtime of the host. `--omit` works as described above. Without `--node`/`--nodes` the images go to the local host only. With `--node`/`--nodes` they go exactly to the selected nodes: the local host node (its node name or `linux`) is imported directly, and an additional Linux worker is reached over SSH (archive copy to disk-backed `/var/tmp`, import into the container runtime of the cluster, cleanup). A worker must be listed in the cluster descriptor (`cluster.json`) with IP address and user, and must be `Ready`. Explicit local targets are checked for readiness using the actual local node name. Windows nodes are rejected, and the Windows images of the artifact are not imported. The offline packages are put in place like on Windows, so that the addons can be enabled offline: the Debian packages replace `~/.<addon>`, a Linux package with an absolute destination is copied there on the host, and one with a relative destination goes to `~/.<addon>/<destination>`; when the last selected node is an additional Linux worker, the Debian packages and relatively placed Linux packages go to that worker instead. Windows packages are skipped. All explicitly selected nodes are checked before anything is imported. Remote temporary archives are removed after successful imports and failed uploads/imports; cleanup failures are reported alongside the original error.

    ```console
    k2s addons import registry -f /tmp/addons.oci.tar
    ```

### addons backup

Back up addon data (persistent volumes, configuration).

```console
k2s addons backup <addon> [implementation] [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--file` | `-f` | Output zip file path |

### addons restore

Restore addon data from a backup.

```console
k2s addons restore <addon> [implementation] [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--file` | `-f` | Input zip file path (default: newest match in `C:\Temp\k2s\Addons`) |

On a Linux host, backup and restore are available for `registry`, `ingress nginx` and `ingress traefik`. See [Backing Up and Restoring Addons](../op-manual/backing-up-restoring-addons.md#experimental-linux-host).

---

## system

Perform system-level tasks — upgrading, packaging, backup/restore, diagnostics, certificates, proxy, users, and network reset.

### system upgrade

Upgrade the installed *K2s* cluster to the version of the package (full upgrade or in-place delta update).

```console
k2s system upgrade [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--skip-resources` | `-s` | Skip takeover of K8s resources |
| `--skip-images` | `-i` | Skip takeover of container images |
| `--delete-files` | `-d` | Delete downloaded files after upgrade |
| `--config` | `-c` | Path to config file |
| `--proxy` | `-p` | HTTP proxy |
| `--backup-dir` | `-b` | Backup directory |
| `--force` | `-f` | Force upgrade even if versions are not consecutive |
| `--additional-hooks-dir` | | Directory with additional hook scripts |
| `--node` | `-n` | Name of the worker node to upgrade (requires `--path`) |
| `--path` | | Path to a node package zip for an offline node upgrade (requires `--node`) |

### system package

Build a *K2s* zip package (optionally offline, delta, node-package, or code-signed).

```console
k2s system package [flags]
```

**Full Package Flags**

| Flag | Short | Description |
|------|-------|-------------|
| `--target-dir` | `-d` | **Required.** Target directory |
| `--name` | `-n` | **Required.** Package zip file name; must end with `.zip` |
| `--for-offline-installation` | | Create offline package |
| `--delta-package` | | Create a delta package |
| `--package-version-from` | | Base full-package zip (required with `--delta-package`) |
| `--package-version-to` | | Target full-package zip (required with `--delta-package`) |
| `--certificate` | `-c` | Code-signing certificate (.pfx) |
| `--password` | `-w` | Certificate password |
| `--profile` | | Packaging profile: `Dev` (default) or `Lite`; Lite skips optional build and large intermediate artifacts |
| `--addons-list` | | Comma-separated addons to include |
| `--master-cpus` | | CPUs for master VM |
| `--master-memory` | | Memory for master VM |
| `--master-disk` | | Disk for master VM |
| `--proxy` | `-p` | HTTP proxy. Optional for `--node-package`; when omitted the local cluster proxy `http://172.19.1.1:8181` is used by default |
| `--k8s-bins` | | Path to locally built Kubernetes binaries |
| `--node-package` | | Create a Linux worker node package. Requires an installed and running *K2s* cluster. The local cluster proxy is used by default; override with `-p` if needed |
| `--os` | | Target Linux distribution for `--node-package`, for example `debian12` or `debian13` |
| `--arch` | | Target CPU architecture for `--node-package`: `amd64` (default) or `arm64`. `arm64` is Debian-family only and must be built natively on a Linux arm64 host (no cross-build/VM path) |
| `--include-gpu` | | Include NVIDIA Container Toolkit packages for GPU support. When `k2s node add` uses a package built with this flag, GPU support is auto-configured if an NVIDIA GPU is detected |

Example for node package creation:

```console
k2s system package --node-package --os debian12 --target-dir "C:\out" --name "debian12-node.zip"
```

Example for node package with GPU support:

```console
k2s system package --node-package --os debian13 --include-gpu --target-dir "C:\out" --name "debian13-gpu.zip"
```

Example for an arm64 node package, run on a Linux arm64 host (prerequisites: [Node Package on a Linux Host](../op-manual/creating-offline-package.md#node-package-on-a-linux-host)):

```console
sudo k2s system package --node-package --os debian13 --arch arm64 --target-dir /tmp/out --name debian13-node-arm64.zip
```

### system backup

Back up the cluster (resources, persistent volumes, user images). Supported on both Windows and Linux hosts.

```console
k2s system backup [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--file` | `-f` | Output zip file path (default: temp directory) |
| `--skip-images` | | Skip container image backup |
| `--skip-pvs` | | Skip persistent volume backup |
| `--additional-hooks-dir` | | Directory with additional hook scripts |
| `--output` | `-o` | Show command output in terminal |

**Examples:**

```console
# Full backup (Windows)
k2s system backup -f C:\backups\k2s-backup.zip

# Full backup (Linux)
k2s system backup -f /tmp/backups/k2s-backup.zip

# Fast backup skipping images and persistent volumes with output display
k2s system backup -f /tmp/backups/k2s-backup.zip --skip-images --skip-pvs -o
```

### system restore

Restore a *K2s* cluster from a backup.

```console
k2s system restore [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--file` | `-f` | **Required.** Backup zip file |
| `--error-on-failure` | `-e` | Fail on resource-restore errors |
| `--additional-hooks-dir` | | Directory with additional hook scripts |

### system dump

Dump full system status to a folder for diagnostics.

```console
k2s system dump [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--skip-open` | `-S` | Do not open the dump folder afterwards (best effort on Linux hosts, see [Opening the Dump Folder](../troubleshooting/diagnostics.md#opening-the-dump-folder)) |
| `--node` | | Additional node name to collect diagnostics for (e.g. `worker-1`) |
| `--nodes` | | Comma-separated additional node names to collect diagnostics for (takes precedence over `--node`) |

On Linux hosts, run the command with `sudo`. The path of the created zip is printed when the dump is complete. See [Dumping K2s Debug Information](../troubleshooting/diagnostics.md#dumping-k2s-debug-information).

### system check

Run read-only health checks for known causes of problems and print `pass`, `warn`, `fail` or `skip` for each, together with a suggested fix. Nothing on the system is changed. The command exits with a non-zero exit code if at least one check fails. See [Running Health Checks](../troubleshooting/diagnostics.md#running-health-checks) for the list of checks.

| Status | Meaning |
|--------|---------|
| `pass` | No problem found |
| `warn` | Problem that may cause issues |
| `fail` | Problem likely to break the cluster |
| `skip` | Not applicable or could not be evaluated |

```console
k2s system check [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--output` | `-o` | Output format: `json` |

### system certificate renew

Renew Kubernetes certificates. The control plane must be running; the command does not start it. If `k2s start` fails because the certificates have expired, run this command afterwards. Without `--force`, the control-plane certificates are renewed only if one of them has expired. If a certificate is missing, the command fails without renewing any certificate, because `kubeadm certs renew` cannot create missing certificates. The ClusterIP webhook serving certificate is renewed and the K2s entries in the user kubeconfig are refreshed on every run.

On a *Linux* host, run the command with `sudo`; it refreshes the invoking user's `~/.kube/config`. When the control-plane certificates are renewed, the command also renews the kubelet credentials, restarts the control-plane static pods and waits until the API server is ready. If the restart or the wait fails, the next run completes them, also without `--force`.

```console
k2s system certificate renew [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--force` | `-f` | Force renewal |

### system certificate autorotation

Manage kubelet certificate auto-rotation (control-plane node only). The flags are mutually exclusive.

```console
k2s system certificate autorotation [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--enable` | `-e` | Enable kubelet certificate auto-rotation |
| `--disable` | `-d` | Disable kubelet certificate auto-rotation |
| `--status` | `-s` | Show the current auto-rotation status |

### system compact

Compact the VM disk to reclaim unused space. On Windows hosts this compacts the control-plane VHDX; on Linux hosts it compacts the managed Windows worker's QCOW2 disk. The cluster is restored to its previous running/stopped state unless `--no-restart` is given. Compaction is not supported for Linux-only or WSL-based setups. See [Compacting VHDX Storage](../op-manual/compacting-vhdx-storage.md).

```console
k2s system compact [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--no-restart` | | Keep the cluster stopped after compaction |
| `--yes` | `-y` | Skip confirmation prompts |

### system proxy

Manage HTTP proxy settings for the cluster.

```console
k2s system proxy set <proxy-uri>
k2s system proxy get
k2s system proxy show
k2s system proxy reset
```

On a Linux host, `set`, `reset` and the override changes update the `k2s-httpproxy` service,
the container runtime proxy configuration and, on mixed-OS setups, the no-proxy list of the
Windows worker. If the Windows worker is not running, it is updated on the next `k2s start`.

#### system proxy override

Manage no-proxy overrides.

```console
k2s system proxy override add <hosts...>
k2s system proxy override delete <hosts...>
k2s system proxy override ls
```

### system users add

Grant a Windows user access to the *K2s* cluster.

Not supported on Linux hosts: host access is managed through Linux accounts and sudo, and Kubernetes authentication is configured separately.

```console
k2s system users add [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--username` | `-u` | Windows user name (mutually exclusive with `--id`) |
| `--id` | `-i` | Windows user ID (mutually exclusive with `--username`) |

### system reset

Reset the local K2s system state.

```console
k2s system reset
```

On Windows this runs the standard host reset flow.

On Linux hosts this runs the native uninstall-style cleanup for the installed Linux-only setup, removing the cluster state, common CNI interfaces, and persisted K2s runtime configuration so a fresh install can be started afterwards. Host-network-only cleanup remains the responsibility of `k2s system reset network`.

### system reset network

Reset the host network configuration (requires reboot).

```console
k2s system reset network [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--force` | `-f` | Force network reset |

When a setup is still installed, uninstall it first or run `k2s system reset` before using the standalone network reset. On Linux hosts, `k2s system reset network` is the host-network cleanup path; `k2s system reset` removes only the installed Linux-only cluster state and persisted K2s runtime state.

---

## node

Manage additional cluster nodes.

Currently, `node` commands document and support additional Linux worker nodes on physical hosts or existing VMs. Support for Windows worker nodes will follow. `node rename` additionally covers the local Windows worker host.

### node add

Add a Linux worker node to the cluster over SSH. The node's OS and CPU architecture are detected automatically; an unsupported OS or architecture prints a warning and no node is added. The lowercased hostname of the node becomes its Kubernetes node name.

```console
k2s node add [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--ip-addr` | `-i` | **Required.** IP address of the node |
| `--username` | `-u` | **Required.** SSH username |
| `--role` | `-r` | Node role (default `worker`). Only `worker` is supported at the moment; any other value prints a warning and no node is added |
| `--node-package` | `-p` | Path to a node package ZIP for offline installation |

Use `--node-package` together with a node package created through `k2s system package --node-package --os ...` on an installed *K2s* cluster when adding a Linux worker node without internet access.

The public *K2s* SSH key (`sshKey` section and `configDir.ssh` of `cfg/config.json`, e.g. `%USERPROFILE%\.ssh\k2s\id_rsa.pub` on *Windows* or `~/.ssh/k2s/id_ed25519.pub` on a *Linux* host) must already be authorized on the node (`~/.ssh/authorized_keys` of the SSH user); `k2s node add` does not install it. See [Extending a K2s Cluster](../op-manual/extending-k2s-cluster.md).

### node remove

Remove a node from the cluster.

```console
k2s node remove [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--name` | `-m` | **Required.** Hostname of the node |

### node rename

Repair the Kubernetes identity of a worker node after its operating-system hostname was changed. Kubernetes cannot rename a Node, so the command replaces the Node object and reissues the kubelet certificate for the new name. The cluster, the node's pod network range (PodCIDR) and its custom metadata are kept. Run the command from the Windows K2s host; it does not change the OS hostname itself.

```console
k2s node rename --old-name OLD-NODE --new-name NEW-NODE
```

| Flag | Description |
|------|-------------|
| `--old-name` | **Required.** Existing Kubernetes Node name |
| `--new-name` | **Required.** Current OS hostname of the worker; the new Node name is its lowercase form |
| `--timeout` | Repair timeout, between `1m` and `24h` (default `15m`) |
| `--force` | Continue when a partially registered replacement Node carries workloads (see [Partially registered replacement](#partially-registered-replacement)) |

Supported workers:

- Linux workers added with `k2s node add`, on physical hosts and existing Hyper-V VMs. Change the hostname on the worker first; the worker must stay reachable through its stored SSH connection. K2s keeps running, so no `k2s start` is needed.
- The local Windows worker host. Change the Windows computer name and reboot first. K2s must be running again when the command is run: check with `k2s status` after the reboot, and run `k2s start` only if it is not running.

The command makes no change and reports an error when the actual hostname of the worker differs from `--new-name`, and for these targets:

- a control-plane node
- a node that K2s does not manage (neither added with `k2s node add` nor the local Windows worker host)
- an additional Windows worker, or a managed node of an unsupported type
- the local Windows host of a Linux-only installation
- any node when the command is run from a Linux K2s host

#### Linux worker

The command cordons the old Node. It temporarily restores the old kubelet name using its existing client certificate, allowing a worker that became NotReady after a hostname change to register again and drain gracefully. Drain refuses unmanaged pods; it permits deletion of pod-local `emptyDir` data, but does not delete persistent volume contents. PodDisruptionBudgets are handled as described under [Disruption budgets](#disruption-budgets). If drain is blocked, certificate replacement does not proceed.

After drain completes, the command stops kubelet and the remaining pod sandboxes, pre-creates a cordoned replacement with the same PodCIDR(s), and uses kubeadm's kubelet-start phase to bootstrap new credentials. Previous kubelet client and serving credentials are backed up in a root-only directory under `/var/lib/kubelet/k2s-identity-backup.*`. Runtime and CNI configuration are retained; there is no kubeadm reset or package/image download.

Once the replacement is validated, the command updates the stored worker name and the routes to the worker. The IP, SSH username, and Hyper-V VM name are unchanged. At the end it removes the temporary copy of the kubelet flags file (`/var/lib/kubelet/k2s-rename-kubeadm-flags.env`) that it saved before the drain; if that removal fails, the rename still succeeds and the command reports the file so you can delete it manually.

#### Local Windows worker host

After the reboot, the kubelet runs under the new hostname, so the old Node is NotReady. The command proceeds in the same way as for a Linux worker:

1. It cordons the old Node.
2. It temporarily sets the old name in the kubelet start script (`<install directory>\smallsetup\common\StartKubelet.ps1`) and restarts `kubelet` and `kubeproxy`, so that the old Node becomes Ready again. The original script is kept as `<system drive>:\var\lib\kubelet\k2s-rename-StartKubelet.ps1` until it is restored in step 4.
3. It drains the old Node gracefully, with the same rules as for a Linux worker. If drain is blocked, nothing else is changed.
4. It stops `kubeproxy`, `kubelet`, the remaining pod sandboxes, and `flanneld`, and restores the kubelet start script.
5. It sets the new lowercase hostname in the `kubeproxy` service (`--hostname-override`), the `flanneld` service (`NODE_NAME`), and the kubelet flags file, and moves the previous kubelet client and serving credentials to `<system drive>:\var\lib\kubelet\k2s-identity-backup.*`.
6. It pre-creates a cordoned replacement with the same PodCIDR(s), then restarts `containerd` and starts `flanneld`, `kubelet`, and `kubeproxy`. `httpproxy` and `dnsproxy` do not use the hostname and are also used by the control plane and the other nodes, so they are not restarted, only started if they are not running. The kubelet requests a new certificate for the new name.

There is no HNS reset and no kubeadm reset, and the cluster descriptor of additional nodes is not changed. The settings of `containerd`, `httpproxy`, and `dnsproxy` are not modified.

#### Disruption budgets

The drain respects PodDisruptionBudgets as long as another node can run the drained pods: a Ready, schedulable node with the same operating system and without a `NoSchedule` or `NoExecute` taint that the renamed node does not carry itself. A budget that blocks the drain then fails the rename at the timeout; relax the budget and retry.

If there is no such node, for example while the Windows host is the only Windows node, a budget could never be satisfied, because its replacement pods cannot start anywhere. In that case the command reports that budgets are not checked and deletes the pods instead of evicting them. The pods are still shut down gracefully by the kubelet, and they stay `Pending` until the renamed node is Ready and schedulable again.

#### Effect on the control plane and other nodes

The command changes only the worker that is renamed and its Node objects. It does not restart or reconfigure anything on the control plane or on other nodes:

- Pods drained from the worker are recreated on other nodes by their controllers, as with any drain.
- For a Linux worker, a short-lived bootstrap token is created on the control plane and revoked afterwards.
- The old and the new Node share one pod network. Before the old Node is deleted, it is taken out of flannel's management, so that flannel on the other nodes keeps its route to that pod network.
- As a safeguard, the command reads the control plane's route to that pod network before and after the old Node is deleted, and reports a warning if the route was lost.

#### Result

Only after the replacement is Ready and its certificate, IP address, OS, and PodCIDR(s) are validated does the command retire the old Node and restore the original scheduling state. On the Windows host, all six services must also be running. The new client certificate must identify `system:node:NEW-NODE` in `system:nodes`.

The command then reports the old and new names, the node type, the PodCIDR, and the preserved labels and taints. Custom labels, custom taints, and user annotations are preserved; Kubernetes-managed identity and network metadata are regenerated. Workloads or PVs with placement constraints selecting the old hostname need separate review.

#### Partially registered replacement

A Node named `NEW-NODE` may already exist when the command starts:

- If an earlier attempt of this command created it, it is reused.
- If the same machine registered it on its own (same internal IP address), it is cordoned, deleted after the worker's services are stopped, and recreated with the PodCIDR and metadata of the old Node. If it carries workloads other than DaemonSet pods, the command stops with an error. Migrate those workloads, or pass `--force` to continue without migrating them. Their containers are then stopped with the worker's services, and each pod is either removed by Kubernetes or started again on the renamed node.
- If it belongs to a different machine or operating system, the rename is rejected.

#### Recovery

On failure, the command ends with an error and a non-zero exit code. The error names the phase that failed and says whether the old Node still exists. A failure while validating the target means that no changes were made. For any later phase, inspect the target services, correct the blocker, then retry the same command. Nodes may remain cordoned, and the old Node is never deleted before the replacement has passed validation.

- Linux worker: if the original client certificate is already missing or invalid, restore the old credentials before retrying. Bootstrap tokens are short-lived and revoked after the bootstrap attempt.
- Windows host: if the command fails before the drain completes, the node services keep running under the old name, but the kubelet uses the new hostname again the next time it starts. If it fails after the drain, `kubeproxy`, `kubelet`, and `flanneld` stay stopped until a retry succeeds. If the new certificate does not arrive, check the kubelet log and the pending certificate requests with `kubectl get csr`.
- Both: the command does not force-delete workloads as a substitute for a safe drain.

### node copy

Copy files or folders between the host and a node.

```console
k2s node copy [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--ip-addr` | `-i` | **Required.** Node IP address |
| `--username` | `-u` | **Required.** SSH username |
| `--source` | `-s` | **Required.** Source path |
| `--target` | `-t` | **Required.** Target path |
| `--reverse` | `-r` | Copy from node to host |
| `--port` | `-p` | SSH port (default `22`) |
| `--timeout` | | Connection timeout (default `30s`) |

### node exec

Execute a command on a remote node.

```console
k2s node exec [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--ip-addr` | `-i` | **Required.** Node IP address |
| `--username` | `-u` | **Required.** SSH username |
| `--command` | `-c` | **Required.** Command to execute |
| `--port` | `-p` | SSH port (default `22`) |
| `--timeout` | | Connection timeout (default `30s`) |
| `--raw` | `-r` | Print only remote output |

### node connect

Open an interactive SSH session to a remote node.

```console
k2s node connect [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--ip-addr` | `-i` | **Required.** Node IP address |
| `--username` | `-u` | **Required.** SSH username |
| `--port` | `-p` | SSH port (default `22`) |
| `--timeout` | | Connection timeout (default `30s`) |