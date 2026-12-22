// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package nodereconciler

import (
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strings"
)

type WindowsHostNetworking struct {
	LoopbackAdapterName string
	VfpRulesExePath     string
	// HnsModulePath is the K2s hns.module.psm1 that provides Get-HnsEndpoint; the child
	// PowerShell process starts without K2s modules, so it must be imported explicitly.
	HnsModulePath string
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

	checkPS := fmt.Sprintf(
		`$r = Get-NetRoute -DestinationPrefix '%s' -AddressFamily IPv4 -ErrorAction SilentlyContinue | Where-Object { $_.NextHop -eq '%s' }; if ($r) { 'MATCH' }`,
		parsedNet.String(), parsedHop.String(),
	)
	if out, checkErr := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", checkPS).Output(); checkErr == nil {
		if strings.TrimSpace(string(out)) == "MATCH" {
			return nil
		}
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
	out, deleteErr := exec.Command("route", "delete", parsedNet.String()).CombinedOutput()
	if deleteErr == nil {
		return nil
	}

	// "route delete" also fails when the route is already gone, and its message is localized,
	// so confirm the route is absent instead of parsing the output.
	checkPS := fmt.Sprintf(
		`if (Get-NetRoute -DestinationPrefix '%s' -AddressFamily IPv4 -ErrorAction SilentlyContinue) { 'PRESENT' }`,
		parsedNet.String(),
	)
	checkOut, checkErr := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", checkPS).Output()
	if checkErr == nil && strings.TrimSpace(string(checkOut)) != "PRESENT" {
		return nil
	}
	return fmt.Errorf("route delete %s: %w (%s)", parsedNet.String(), deleteErr, strings.TrimSpace(string(out)))
}

func (w *WindowsHostNetworking) listCbr0HnsEndpoints() ([]string, error) {
	if w.HnsModulePath == "" {
		return nil, errors.New("list cbr0 HNS endpoints: hns.module.psm1 path is not configured")
	}
	ps := fmt.Sprintf(
		`Import-Module '%s' -DisableNameChecking -ErrorAction Stop; Get-HnsEndpoint -ErrorAction SilentlyContinue | Where-Object { $_.VirtualNetworkName -eq 'cbr0' } | Select-Object -ExpandProperty ID`,
		escapePowerShellSingleQuoted(w.HnsModulePath),
	)
	out, err := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", ps).Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return nil, fmt.Errorf("list cbr0 HNS endpoints: %w (%s)", err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, fmt.Errorf("list cbr0 HNS endpoints: %w", err)
	}
	var ids []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		portID := strings.ToLower(strings.TrimSpace(line))
		if portID != "" {
			ids = append(ids, portID)
		}
	}
	return ids, nil
}

func (w *WindowsHostNetworking) ReconcileExistingHnsEndpoints() error {
	if w.VfpRulesExePath == "" {
		return nil
	}
	portIDs, err := w.listCbr0HnsEndpoints()
	if err != nil {
		return err
	}
	var errs []error
	for _, portID := range portIDs {
		if runErr := exec.Command(w.VfpRulesExePath, "-portid", portID).Run(); runErr != nil {
			errs = append(errs, fmt.Errorf("vfprules.exe -portid %s: %w", portID, runErr))
		}
	}
	return errors.Join(errs...)
}

func (w *WindowsHostNetworking) resolveVfpPortName(friendlyPortID string) (string, error) {
	out, err := exec.Command(`C:\Windows\System32\vfpctrl.exe`, "/list-vmswitch-port").Output()
	if err != nil {
		return "", fmt.Errorf("vfpctrl /list-vmswitch-port: %w", err)
	}
	target := strings.ToLower(strings.TrimSpace(friendlyPortID))
	lastPortName := ""
	for _, line := range strings.Split(string(out), "\n") {
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.TrimSpace(parts[0])
		val := strings.TrimSpace(parts[1])
		switch key {
		case "Port name":
			lastPortName = val
		case "Port Friendly name":
			if strings.ToLower(val) == target && lastPortName != "" {
				return lastPortName, nil
			}
		}
	}
	return "", fmt.Errorf("VFP port not found for HNS endpoint %s", friendlyPortID)
}

func (w *WindowsHostNetworking) DeleteVfpRuleOnHnsEndpoints(ruleName string) error {
	trimmed := strings.TrimSpace(ruleName)
	if trimmed == "" || w.VfpRulesExePath == "" {
		return nil
	}
	portIDs, err := w.listCbr0HnsEndpoints()
	if err != nil {
		return err
	}
	var errs []error
	for _, portID := range portIDs {
		vfpPort, resolveErr := w.resolveVfpPortName(portID)
		if resolveErr != nil {
			errs = append(errs, resolveErr)
			continue
		}
		out, runErr := exec.Command(
			`C:\Windows\System32\vfpctrl.exe`,
			"/port", vfpPort,
			"/layer", "VNET_PA_ROUTE_LAYER",
			"/group", "VNET_GROUP_PA_ROUTE_IPV4_OUT",
			"/delete-rule", trimmed,
		).CombinedOutput()
		if runErr != nil {
			msg := strings.ToLower(string(out))
			if strings.Contains(msg, "not found") || strings.Contains(msg, "cannot find") || strings.Contains(msg, "does not exist") {
				continue
			}
			errs = append(errs, fmt.Errorf("vfpctrl delete-rule %s on port %s: %w (%s)", trimmed, vfpPort, runErr, strings.TrimSpace(string(out))))
		}
	}
	return errors.Join(errs...)
}
