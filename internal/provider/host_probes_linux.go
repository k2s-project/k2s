// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// linuxUnitState holds the systemd state of a host unit.
type linuxUnitState struct {
	LoadState   string
	ActiveState string
}

const (
	linuxProbeTimeout         = 5 * time.Second
	libvirtSystemURI          = "qemu:///system"
	libvirtDomainStateRunning = "running"
	systemdLoadStateLoaded    = "loaded"
	systemdActiveStateActive  = "active"
)

var errWindowsWorkerUnnamed = errors.New("Windows worker state does not name a VM")

// linuxK2sHostServices returns the host services that a running cluster needs, led by the
// container runtime of the cluster.
func linuxK2sHostServices(configDir string) []string {
	return []string{linuxRuntimeService(configDir), "kubelet", "k2s-httpproxy", "k2s-dnsproxy"}
}

func (s linuxUnitState) isActive() bool {
	return s.LoadState == systemdLoadStateLoaded && s.ActiveState == systemdActiveStateActive
}

func probeLinuxUnit(run func(string, ...string) ([]byte, error), name string) (linuxUnitState, []byte, error) {
	output, err := run("systemctl", "show", "--property=LoadState,ActiveState", name+".service")
	if err != nil {
		return linuxUnitState{}, output, err
	}
	fields := linuxProbeFields(output)
	return linuxUnitState{LoadState: fields["LoadState"], ActiveState: fields["ActiveState"]}, output, nil
}

// resolveWindowsWorkerVMName returns the libvirt domain name from windows-worker.json.
// Read errors are returned unwrapped; a missing name yields errWindowsWorkerUnnamed.
func resolveWindowsWorkerVMName(configDir string, read func(string) (*windowsWorkerState, error)) (string, error) {
	state, err := read(configDir)
	if err != nil {
		return "", err
	}
	if state == nil || strings.TrimSpace(state.Name) == "" {
		return "", errWindowsWorkerUnnamed
	}
	return state.Name, nil
}

func probeLibvirtDomainState(run func(string, ...string) ([]byte, error), name string) (string, []byte, error) {
	output, err := run("virsh", "--readonly", "-c", libvirtSystemURI, "domstate", name)
	return strings.TrimSpace(string(output)), output, err
}

func runLinuxProbeCommand(name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), linuxProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "SYSTEMD_PAGER=cat")
	output, err := cmd.CombinedOutput()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return output, fmt.Errorf("%s timed out after %s: %w", name, linuxProbeTimeout, ctx.Err())
	}
	return output, err
}

func linuxProbeFields(output []byte) map[string]string {
	fields := make(map[string]string)
	for _, line := range strings.Split(string(output), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			key, value, ok = strings.Cut(line, ":")
		}
		if ok {
			fields[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
	}
	return fields
}

func linuxProbeErrorDetail(output []byte, err error) string {
	if detail := strings.TrimSpace(string(output)); detail != "" {
		return err.Error() + ": " + detail
	}
	return err.Error()
}
