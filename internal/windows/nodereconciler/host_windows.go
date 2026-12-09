// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package nodereconciler

import (
	"fmt"
	"log/slog"
	"net"
	"os/exec"
	"strings"
)

// WindowsHostNetworking implements HostNetworking on a Windows K2s host.
type WindowsHostNetworking struct {
	LoopbackAdapterName string
	VfpRulesExePath     string
}

func escapePowerShellSingleQuoted(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

func (w *WindowsHostNetworking) EnableIPv4ForwardingForTarget(targetIP string) error {
	parsedIP := net.ParseIP(strings.TrimSpace(targetIP))
	if parsedIP == nil || parsedIP.To4() == nil {
		return fmt.Errorf("invalid target IPv4 address %q", targetIP)
	}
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
`, parsedIP.String(), escapePowerShellSingleQuoted(loopback))
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", ps)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("enable IPv4 forwarding: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (w *WindowsHostNetworking) RemoveConflictingLoopbackRoute(podCIDR string) error {
	_, parsedNet, err := net.ParseCIDR(strings.TrimSpace(podCIDR))
	if err != nil || parsedNet.IP.To4() == nil {
		return fmt.Errorf("invalid IPv4 pod CIDR %q", podCIDR)
	}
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
`, escapePowerShellSingleQuoted(loopback), parsedNet.String())
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", ps)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("remove Loopbackk2s route %s: %w (%s)", podCIDR, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (w *WindowsHostNetworking) EnsureStaticRoute(podCIDR, nextHopIP string) error {
	_, parsedNet, err := net.ParseCIDR(strings.TrimSpace(podCIDR))
	if err != nil || parsedNet.IP.To4() == nil {
		return fmt.Errorf("invalid IPv4 pod CIDR %q", podCIDR)
	}
	parsedHop := net.ParseIP(strings.TrimSpace(nextHopIP))
	if parsedHop == nil || parsedHop.To4() == nil {
		return fmt.Errorf("invalid IPv4 next-hop %q", nextHopIP)
	}
	_ = exec.Command("route", "delete", parsedNet.String()).Run()
	out, err := exec.Command("route", "-p", "add", parsedNet.String(), parsedHop.String(), "METRIC", "4").CombinedOutput()
	if err != nil {
		return fmt.Errorf("route add %s %s: %w (%s)", parsedNet.String(), parsedHop.String(), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (w *WindowsHostNetworking) DeleteStaticRoute(podCIDR string) error {
	_, parsedNet, err := net.ParseCIDR(strings.TrimSpace(podCIDR))
	if err != nil || parsedNet.IP.To4() == nil {
		return fmt.Errorf("invalid IPv4 pod CIDR %q", podCIDR)
	}
	_ = exec.Command("route", "delete", parsedNet.String()).Run()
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
