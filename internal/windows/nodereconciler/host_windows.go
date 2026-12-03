// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package nodereconciler

import (
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
)

// WindowsHostNetworking implements HostNetworking on a Windows K2s host.
type WindowsHostNetworking struct {
	LoopbackAdapterName string
	VfpRulesExePath     string
}

func (w *WindowsHostNetworking) EnableIPv4ForwardingForTarget(targetIP string) error {
	loopback := w.LoopbackAdapterName
	if loopback == "" {
		loopback = "Loopbackk2s"
	}
	ps := fmt.Sprintf(`
$route = Find-NetRoute -RemoteIPAddress '%s' -ErrorAction SilentlyContinue | Select-Object -First 1
if ($null -ne $route) {
    $alias = (Get-NetIPInterface -InterfaceIndex $route.InterfaceIndex -AddressFamily IPv4 -ErrorAction SilentlyContinue | Select-Object -First 1).InterfaceAlias
    if (-not [string]::IsNullOrWhiteSpace($alias) -and $alias -ne '%s') {
        netsh int ipv4 set int "$alias" forwarding=enabled | Out-Null
    }
}
`, targetIP, loopback)
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", ps)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("enable IPv4 forwarding: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (w *WindowsHostNetworking) RemoveConflictingLoopbackRoute(podCIDR string) error {
	loopback := w.LoopbackAdapterName
	if loopback == "" {
		loopback = "Loopbackk2s"
	}
	ps := fmt.Sprintf(`
$adapter = Get-NetAdapter -Name '%s' -ErrorAction SilentlyContinue
if ($null -ne $adapter) {
    Get-NetRoute -InterfaceIndex $adapter.ifIndex -DestinationPrefix '%s' -ErrorAction SilentlyContinue |
        Remove-NetRoute -Confirm:$false -ErrorAction SilentlyContinue
}
`, loopback, podCIDR)
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", ps)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("remove Loopbackk2s route %s: %w (%s)", podCIDR, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (w *WindowsHostNetworking) EnsureStaticRoute(podCIDR, nextHopIP string) error {
	_ = exec.Command("route", "delete", podCIDR).Run()
	out, err := exec.Command("route", "-p", "add", podCIDR, nextHopIP, "METRIC", "4").CombinedOutput()
	if err != nil {
		return fmt.Errorf("route add %s %s: %w (%s)", podCIDR, nextHopIP, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (w *WindowsHostNetworking) DeleteStaticRoute(podCIDR string) error {
	_ = exec.Command("route", "delete", podCIDR).Run()
	return nil
}

func (w *WindowsHostNetworking) ReconcileExistingHnsEndpoints() error {
	if w.VfpRulesExePath == "" {
		return nil
	}
	ps := `Get-HnsEndpoint -ErrorAction SilentlyContinue | Where-Object { $_.VirtualNetworkName -eq 'cbr0' } | Select-Object -ExpandProperty ID`
	out, err := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", ps).Output()
	if err != nil {
		return fmt.Errorf("list cbr0 HNS endpoints: %w", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		portID := strings.ToLower(strings.TrimSpace(line))
		if portID == "" {
			continue
		}
		if runErr := exec.Command(w.VfpRulesExePath, "-portid", portID).Run(); runErr != nil {
			slog.Warn("[NodeReconciler] vfprules.exe failed for HNS endpoint", "portid", portID, "err", runErr)
		}
	}
	return nil
}
