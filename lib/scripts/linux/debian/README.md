<!--
SPDX-FileCopyrightText: © 2026 The K2s Authors
SPDX-License-Identifier: Apache-2.0
-->

# Native Debian 13 Host Automation

`linuxonly/` contains the native Linux lifecycle entry points. They require root,
write lifecycle dispatch messages to `/var/log/k2s.log`, and invoke the installed
`k2s` CLI through `lib/modules/linux/cluster/lifecycle.sh`. `host/` delegates to
the same implementation to avoid a second native Linux lifecycle.

`ProvisionPackages.sh` is the native host boundary for version-pinned Debian
package provisioning. The Debian package assets remain under
`cfg/nodeextension/debian13/` because they are also consumed by Windows-host
Linux worker provisioning.

`worker/bare-metal/Add.sh` joins a Debian 13 (amd64 or arm64) worker node to the
cluster from an offline node package. It is invoked by `k2s node add` and uses
`lib/modules/linux/node/worker-node.module.sh`.

`host/image/` and `host/addon/` contain the native counterparts of the Windows image and addon
scripts; the `k2s` CLI calls them for `k2s image ...` and `k2s addons export|import` on a Linux host.

`host/system/proxy/Update-Proxy.sh` applies `k2s system proxy set|reset|override add|delete`
on a Linux host: it updates `proxy.conf`, the `k2s-httpproxy` unit and the CRI-O/containers
proxy drop-ins, restarts the affected services, and propagates the no-proxy list to a running
Windows worker VM (otherwise the worker is updated on the next `k2s start`).

For direct operational invocation, use the Linux-only entry points, for example:

```console
sudo ./lib/scripts/linux/debian/linuxonly/Install.sh --proxy http://proxy.example:8080
sudo ./lib/scripts/linux/debian/linuxonly/Stop.sh
sudo ./lib/scripts/linux/debian/linuxonly/Start.sh
sudo ./lib/scripts/linux/debian/linuxonly/Uninstall.sh
```
