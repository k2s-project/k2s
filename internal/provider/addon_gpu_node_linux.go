// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/k2s-project/k2s/internal/definitions"
)

const (
	gpuNodeAddonName       = "gpu-node"
	enableGpuNodeScript    = "Enable-GpuNode.sh"
	disableGpuNodeScript   = "Disable-GpuNode.sh"
	gpuNodeTimeSlicesParam = "timeslices"
	gpuNodeNodeParam       = "node"
)

// gpuNodeEnableArgs maps the addon parameters to the arguments of Enable-GpuNode.sh. Parameter names are lower-cased by
// parsePsParams (-TimeSlices, -Node).
func (p *linuxAddonProvider) gpuNodeEnableArgs(params map[string]string, preserveTimeSlicing bool) []string {
	args := []string{"--install-dir", p.installDir}
	if p.configDir != "" {
		args = append(args, "--config-dir", p.configDir)
	}
	if preserveTimeSlicing {
		args = append(args, "--preserve-time-slicing")
	}
	if timeSlices := params[gpuNodeTimeSlicesParam]; timeSlices != "" {
		args = append(args, "--time-slices", timeSlices)
	}
	if nodes := params[gpuNodeNodeParam]; nodes != "" {
		args = append(args, "--node", nodes)
	}
	return args
}

// enableGpuNode deploys the NVIDIA device plugin on the worker nodes that are prepared for GPU workloads: those that
// 'k2s node add' prepared and, with the parameter node, existing workers that the script prepares first (toolkit,
// CRI-O, labels). The generic enable of a Linux host applies the whole manifests folder, which does not fit this addon: it holds two
// variants of the time-slicing ConfigMap and the DCGM exporter, which is not deployed. Enable-GpuNode.sh applies
// exactly the manifests the addon needs.
func (p *linuxAddonProvider) enableGpuNode(cfg AddonEnableConfig) error {
	// the GPU setup of a worker configures CRI-O and would start it beside another runtime
	if runtime := linuxContainerRuntime(p.configDir); runtime != definitions.LinuxRuntimeCrio {
		return NotSupportedError("addon gpu-node enable",
			fmt.Sprintf("addon 'gpu-node' is available with the CRI-O runtime only; the Linux nodes of this cluster run '%s'", runtime))
	}

	alreadyEnabled := p.isAddonEnabledInConfig(gpuNodeAddonName)
	if alreadyEnabled && strings.TrimSpace(cfg.Params[gpuNodeNodeParam]) == "" {
		return errors.New("addon 'gpu-node' is already enabled, nothing to do")
	}

	preserveTimeSlicing := alreadyEnabled && cfg.Params[gpuNodeTimeSlicesParam] == ""
	if err := p.runAddonScript(enableGpuNodeScript, "addon gpu-node enable", p.gpuNodeEnableArgs(cfg.Params, preserveTimeSlicing), cfg.ShowOutput); err != nil {
		return err
	}

	if !alreadyEnabled {
		if err := p.addAddonToConfig(gpuNodeAddonName, ""); err != nil {
			return fmt.Errorf("recording addon 'gpu-node' as enabled: %w", err)
		}
	}
	slog.Info("[Addon] Addon enabled", "name", gpuNodeAddonName)
	return nil
}

func (p *linuxAddonProvider) disableGpuNode(cfg AddonDisableConfig) error {
	if !p.isAddonEnabledInConfig(gpuNodeAddonName) && !isAddonDeployed(gpuNodeAddonName) {
		return errors.New("addon 'gpu-node' is already disabled, nothing to do")
	}

	if err := p.runAddonScript(disableGpuNodeScript, "addon gpu-node disable", []string{"--install-dir", p.installDir}, cfg.ShowOutput); err != nil {
		return err
	}

	if err := p.removeAddonFromConfig(gpuNodeAddonName, ""); err != nil {
		return fmt.Errorf("recording addon 'gpu-node' as disabled: %w", err)
	}
	slog.Info("[Addon] Addon disabled", "name", gpuNodeAddonName)
	return nil
}
