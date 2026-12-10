<!--
SPDX-FileCopyrightText: © 2026 The K2s Authors

SPDX-License-Identifier: Apache-2.0
-->

# GPU Node

The `gpu-node` addon configures the K2s control-plane Linux VM as a GPU node so that Kubernetes pods can request and use the NVIDIA GPU of the Windows host machine. GPU access is shared between the Windows host and the Linux VM simultaneously.

!!! info "Supported hosting variants"
    The `gpu-node` addon is fully supported on both **Hyper-V** and **WSL2** K2s setups. GPU access uses the GPU paravirtualization (GPU-PV) mechanism in both cases.

GPU workloads are scheduled via the [NVIDIA Device Plugin](https://github.com/NVIDIA/k8s-device-plugin) using the **CDI (Container Device Interface)** injection model — the same approach used by upstream Kubernetes.

---

## Prerequisites

- **WSL (Windows Subsystem for Linux)** must be installed on the Windows host. The WSL infrastructure provides the GPU paravirtualization library (`libdxcore.so`) that is required by both the Hyper-V and WSL2 hosting variants. No Linux distribution is needed:
  ```console
  wsl --install --no-distribution
  ```

- **NVIDIA drivers** must be installed on the Windows host before enabling the addon.
  Download from: [https://www.nvidia.com/Download/index.aspx](https://www.nvidia.com/Download/index.aspx)

!!! note
    A reboot of the Windows host may be required after installing either component.

- For **WSL2 hosting variant**: after installing or updating NVIDIA drivers you must restart the K2s cluster before enabling the addon:
  ```console
  k2s stop
  k2s start
  ```

---

## Enabling the Addon

### Exclusive GPU access (default)

Each pod gets exclusive access to the physical GPU:

```console
k2s addons enable gpu-node
```

### GPU time-slicing (shared access)

To allow multiple pods to share the GPU simultaneously, use the `--time-slices` flag:

```console
k2s addons enable gpu-node --time-slices 4
```

This configures the NVIDIA device plugin to advertise `4` virtual GPU slots backed by one physical GPU. Any integer from `2` to `16` is accepted. CUDA time-slicing handles multiplexing transparently — pods see `nvidia.com/gpu: 1` each and execute concurrently.

!!! warning
    Time-slicing shares **compute time** but does **not** partition GPU memory. All pods on the same physical GPU share the same memory pool. Use exclusive mode (`--time-slices 1`) for workloads with large VRAM requirements.

---

## Checking Status

```console
k2s addons status gpu-node
```

The status output reports:

| Property | Description |
|----------|-------------|
| `IsDevicePluginRunning` | Whether the NVIDIA Device Plugin DaemonSet is ready |
| `IsDCGMExporterRunning` | Whether the DCGM metrics exporter is running (see [Known Limitations](#known-limitations)) |
| `NodeGpuLabels` | Whether the control-plane node has `gpu=true` and `accelerator=nvidia` labels |
| `GpuAllocatable` | Number of GPU slots advertised to Kubernetes (reflects time-slicing replicas) |
| `GpuInUse` | Number of GPU slots currently held by running pods |
| `ExternalGpuWorkers` | Count and names of external GPU-capable worker nodes (auto-detected when NVIDIA GPU is present) |

---

## Hosting a GPU Pod

### Pod spec

Pods request GPU access by declaring a resource limit on `nvidia.com/gpu`. No `runtimeClassName` is required:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: my-gpu-workload
spec:
  restartPolicy: Never
  containers:
    - name: workload
      image: <your-cuda-image>
      resources:
        limits:
          nvidia.com/gpu: 1
```

The NVIDIA Device Plugin allocates a GPU slot and injects the following into the container via CDI annotations:

| Resource | Path | Purpose |
|----------|------|---------|
| Device | `/dev/dxg` | DirectX GPU device for WSL2/GPU-PV |
| Libraries | `/usr/lib/wsl/lib` | CUDA runtime (`libcuda.so`), D3D12 (`libd3d12.so`), dxcore (`libdxcore.so`) |
| Drivers | `/usr/lib/wsl/drivers` | Vendor-specific drivers (e.g., `libnvwgf2umx.so` for NVIDIA OpenGL via D3D12) |

The `LD_LIBRARY_PATH` environment variable is also set to `/usr/lib/wsl/lib` so that applications can discover GPU libraries at runtime.

### Targeting the GPU node explicitly

The control-plane node is automatically labeled `gpu=true` and `accelerator=nvidia` when the addon is enabled. Use these labels in `nodeSelector` to pin GPU workloads to it:

```yaml
spec:
  nodeSelector:
    gpu: "true"
    accelerator: nvidia
```

This is useful in multi-node K2s setups where you want to ensure the pod lands on the GPU node.

### Requesting multiple slots (time-slicing only)

When time-slicing is enabled with e.g. `--time-slices 4`, you can schedule up to 4 pods each requesting one slot:

```yaml
resources:
  limits:
    nvidia.com/gpu: 1   # each pod requests one slot; up to 4 can run concurrently
```

Requesting more than 1 `nvidia.com/gpu` per pod is not supported with time-slicing.

---

## Sample CUDA Workload

The following pod runs the NVIDIA vectorAdd CUDA sample to verify GPU allocation and compute access:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: gpu-test
spec:
  restartPolicy: Never
  containers:
    - name: gpu-test
      image: nvcr.io/nvidia/k8s/cuda-sample:vectoradd-cuda11.7.1
      imagePullPolicy: IfNotPresent
      resources:
        limits:
          nvidia.com/gpu: 1
```

```console
kubectl apply -f gpu-test.yaml
kubectl wait pod gpu-test --for=jsonpath='{.status.phase}'=Succeeded --timeout=120s
kubectl logs gpu-test
kubectl delete pod gpu-test
```

Expected output:

```
[Vector addition of 50000 elements]
Copy input data from the host memory to the CUDA device
CUDA kernel launch with 196 blocks of 256 threads
Copy output data from the CUDA device to the host memory
Test PASSED
```

This works on both Hyper-V GPU-PV and WSL2 setups.

---

## Offline Usage

In air-gapped environments where the Linux VM cannot reach the internet, use the export/import workflow:

```console
# On a machine with internet access:
k2s addons export gpu-node -d C:\Exports

# Transfer the exported .oci.tar file to the restricted host, then:
k2s addons import gpu-node -f C:\Exports\gpu-node_*.oci.tar

# Now enable normally — no internet required:
k2s addons enable gpu-node
```

---

## External GPU Worker Nodes

In addition to the KubeMaster VM, you can add external Linux machines with NVIDIA GPUs as GPU-capable worker nodes. This enables scaling GPU workloads across multiple physical machines.

### Prerequisites for External GPU Workers

| Requirement | Details |
|-------------|---------|
| **NVIDIA kernel drivers** | Must be pre-installed on the external Linux machine. Verify with `nvidia-smi`. |

!!! warning "Driver Installation"
    K2s does **not** install NVIDIA kernel drivers. Install them using your distribution's package manager or NVIDIA's official installer **before** running `k2s node add`.

!!! note "Linux host (experimental)"
    External GPU workers are supported on a Linux host as well: `k2s node add` configures them like on a Windows host, and `k2s addons enable gpu-node` deploys the device plugin. The addon option `--node` prepares workers that are not yet GPU nodes. See [Linux host](#linux-host-experimental).

### Online Workflow (Internet Available)

When the target machine has internet access, GPU support is **automatically detected and configured**:

```console
k2s node add --ip-addr 192.168.1.50 --username admin
```

**What happens automatically when an NVIDIA GPU is detected:**

1. Verifies NVIDIA drivers are functional (`nvidia-smi`)
2. Downloads and installs NVIDIA Container Toolkit packages
3. Configures CRI-O runtime with CDI (Container Device Interface) support
4. Labels the node with `gpu=true`, `accelerator=nvidia` and `gpu-platform=bare-metal` (see [Native NVIDIA driver and several GPUs](#native-nvidia-driver-and-several-gpus))

If no NVIDIA GPU is detected (or a non-NVIDIA GPU like AMD/Intel is present), GPU configuration is skipped and the node joins as a regular worker.

### Offline Workflow (Air-Gapped Environment)

For environments without internet access, create a GPU-enabled node package first.

**Step 1: Create the GPU node package** (on a machine with an installed and running *K2s* cluster)

```console
k2s system package --node-package --os debian13 --include-gpu --target-dir C:\packages --name debian13-gpu.zip
```

!!! note
    Node package creation requires an installed and running *K2s* cluster. The local cluster proxy `http://172.19.1.1:8181` is used by default to download the GPU artifacts, so `--proxy` does not need to be specified; pass `-p` only to override it.

The `--include-gpu` flag downloads and bundles:

- NVIDIA Container Toolkit `.deb` packages (`libnvidia-container1`, `libnvidia-container-tools`, `nvidia-container-runtime`, `nvidia-container-toolkit`)
- GPU device plugin container image (`nvcr.io/nvidia/k8s-device-plugin`)

**Step 2: Transfer the package** to the air-gapped environment.

**Step 3: Add the GPU worker node**

```console
k2s node add --ip-addr 192.168.1.50 --username admin --node-package C:\packages\debian13-gpu.zip
```

GPU support is configured automatically if:

- The target node has an NVIDIA GPU (detected via `nvidia-smi`)
- The node package includes GPU packages (created with `--include-gpu`)

!!! note "Without `--include-gpu`"
    If the node package was created **without** `--include-gpu`, GPU configuration will be skipped even if the target has an NVIDIA GPU. Create a new package with `--include-gpu` to enable GPU support.

### Native NVIDIA driver and several GPUs

An external worker uses the **native NVIDIA driver** of the machine (NVML is available). This differs from the KubeMaster VM, which reaches the GPU through GPU paravirtualization (`/dev/dxg`, no NVML), so K2s deploys a separate device plugin for each kind of node. The label `gpu-platform` tells them apart:

| Node | Label `gpu-platform` | Device plugin DaemonSet |
|------|----------------------|-------------------------|
| External worker with a native NVIDIA driver | `bare-metal` | `nvidia-device-plugin-baremetal` |
| KubeMaster VM, worker with `/dev/dxg` (GPU-PV) | `wsl` (or no label) | `nvidia-device-plugin` |

The bare-metal device plugin

- runs with the RuntimeClass `k2s-nvidia` (CRI-O runtime handler `nvidia`), so that the NVIDIA container runtime makes the driver libraries visible to it, and mounts the root file system of the node read-only to find them;
- advertises **every GPU** of the machine as `nvidia.com/gpu`; with `--time-slices N` each GPU is offered `N` times (two GPUs and `--time-slices 2` result in `4` slots);
- injects the GPUs into pods through CDI, so pods only declare `nvidia.com/gpu` and need no `runtimeClassName`.

`k2s node add` prepares the node for this: it installs the NVIDIA Container Toolkit, enables CDI in CRI-O, defines the `nvidia` runtime handler in the drop-in `/etc/crio/crio.conf.d/99-nvidia-gpu.conf` and generates the CDI specification `/etc/cdi/nvidia.yaml`. The change to CRI-O is validated and rolled back if CRI-O does not start with it. If the GPU setup fails, the node is added without GPU support (a warning is logged) and no GPU labels are set.

`k2s node remove` reverts what K2s added: the drop-in, a CDI specification and the Container Toolkit packages only if K2s created them (a toolkit that was installed before stays). The NVIDIA driver is never touched.

!!! tip "Check which device plugin serves a node"
    ```console
    kubectl get nodes -L gpu,accelerator,gpu-platform
    kubectl -n gpu-node get pods -o wide
    kubectl get node <name> -o jsonpath='{.status.allocatable.nvidia\.com/gpu}'
    ```

### Relation to `--infra-node-selector`

Addons such as `metrics` or `monitoring` can be pinned with `--infra-node-selector` to keep their central services (for example on the control plane) away from scale-out workers. The `gpu-node` addon does not take this option: it deploys only node agents (DaemonSets) that must run on the GPU nodes, and, like the node agents of the other addons, they are not moved by a selector. Which nodes run the device plugin is decided by the node labels (`gpu=true`, set by `k2s node add` or by `--node`).

### Linux host (experimental)

On a Linux host the control plane runs natively. `k2s addons enable gpu-node` applies the device plugin manifests with `kubectl` and waits until the labeled GPU nodes advertise `nvidia.com/gpu`; `k2s addons disable gpu-node` removes them. Add the GPU worker first (`k2s node add`), then enable the addon:

```console
k2s node add --ip-addr 192.168.1.50 --username admin --node-package debian13-gpu.zip
k2s addons enable gpu-node
k2s addons enable gpu-node --time-slices 2
```

The KubeMaster/WSL part of the addon does not exist on a Linux host. Without `--node` all nodes labeled `gpu=true` are served. With `--node` the named workers are prepared first, if they are not yet GPU nodes, and then served:

```console
k2s addons enable gpu-node --node gpu-worker-a,gpu-worker-b
```

For each named worker that does not have the labels `gpu=true` and `gpu-platform` the addon checks over SSH that the NVIDIA driver reports a GPU, installs the NVIDIA Container Toolkit, configures CRI-O (restarts it) and sets the labels, exactly the node-side steps of `k2s node add`. Use it for a worker that was added without GPU content (node package without `--include-gpu`, or the driver was installed later). The toolkit is downloaded from the NVIDIA apt repository, so the worker needs internet access; for an air-gapped worker create the node package with `--include-gpu` and add the worker with it. A worker that already is a GPU node is left as it is. The device plugin is deployed on all nodes labeled `gpu=true`, as on a Windows host; the time-slicing setting applies to all of them.

### Lifecycle Notes

| Scenario | Behavior |
|----------|----------|
| GPU worker added **before** addon enabled | Worker is labeled; device plugin deploys when addon is enabled |
| GPU worker added **after** addon enabled | Worker is labeled; device plugin pod starts automatically |
| Addon disabled | Device plugin removed; GPU labels preserved on workers |
| Addon re-enabled | Device plugin redeploys to all GPU-labeled nodes |

### Checking GPU Workers

```console
# List all GPU-capable nodes
kubectl get nodes -l gpu=true

# Check addon status (includes external worker count)
k2s addons status gpu-node
```

---

## Disabling the Addon

```console
k2s addons disable gpu-node
```

This removes the Device Plugin and DCGM Exporter DaemonSets, uninstalls the NVIDIA Container Toolkit packages from the Linux VM, reverts the GRUB boot entry to the default kernel (Hyper-V only), removes the GPU partition adapter from the VM (Hyper-V only), and removes the `gpu=true` / `accelerator=nvidia` node labels.

---

## Known Limitations

| Limitation | Details |
|------------|---------|
| **DCGM-Exporter not deployed** | NVML is unavailable on the dxcore/D3D12 driver path used by both WSL2 and Hyper-V GPU-PV. Because K2s only supports GPU-PV, the DCGM-Exporter DaemonSet is **not deployed** (it would crash-loop). `nvidia-smi` works for basic UUID queries. CUDA workloads are unaffected. |
| **`nvidia-smi` reports limited info** | Only UUID queries work reliably. Power draw, temperature, and utilization queries are not available via dxcore. |
| **Single GPU only (KubeMaster)** | Only one physical GPU is exposed to the KubeMaster VM. External workers with a native NVIDIA driver offer all of their GPUs. |
| **Hyper-V requirement** | GPU-PV (Hyper-V path) requires Windows 10 version 20H1 (build 19041) or later and a GPU with a WDDM 2.9+ driver. |
| **Linux host** *(experimental)* | The KubeMaster/WSL setup does not exist; `--node` accepts worker nodes added with `k2s node add` only (the control plane of a Linux host is not prepared). See [Linux host](#linux-host-experimental). |
| **Workers with MIG or vGPU** | Not covered; the device plugin is deployed with its default (non-MIG) configuration. |
| **Device plugin of a bare-metal worker** | The pod runs unprivileged with the root file system mounted read-only. If a driver layout needs more, the cause is found in the pod log (`FAIL_ON_INIT_ERROR=true` makes NVML problems visible). |

---

## Further Reading

- [NVIDIA Device Plugin for Kubernetes](https://github.com/NVIDIA/k8s-device-plugin)
- [WSL2 Linux Kernel](https://github.com/microsoft/WSL2-Linux-Kernel)
- [Container Device Interface (CDI) specification](https://github.com/cncf-tags/container-device-interface)
- [Addons overview](addons.md)
