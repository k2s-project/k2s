// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"
)

const (
	autoscalingAddonName    = "autoscaling"
	autoscalingNamespace    = "autoscaling"
	autoscalingReadyTimeout = 300 * time.Second
)

var autoscalingDeployments = []string{"keda-operator", "keda-metrics-apiserver", "keda-admission"}

func (p *linuxAddonProvider) autoscalingManifest() string {
	return filepath.Join(p.installDir, "addons", "autoscaling", "manifests", "keda.yaml")
}

// enableAutoscaling installs KEDA, the counterpart of addons/autoscaling/Enable.ps1.
func (p *linuxAddonProvider) enableAutoscaling(cfg AddonEnableConfig) error {
	if err := p.requireRunningSystem(cfg.ShowOutput); err != nil {
		return err
	}
	if p.isAddonEnabledInConfig(autoscalingAddonName) {
		return errors.New("addon 'autoscaling' is already enabled, nothing to do")
	}

	p.console(cfg.ShowOutput, "Installing KEDA")
	// The KEDA CRDs exceed the size limit of the last-applied annotation of a client-side apply.
	if _, err := p.addonKubectl(addonApplyTimeout, cfg.ShowOutput, "apply", "--server-side", "-f", p.autoscalingManifest()); err != nil {
		return fmt.Errorf("applying the KEDA manifests failed: %w", err)
	}
	if err := p.waitForAddonDeployments(autoscalingNamespace, autoscalingReadyTimeout, cfg.ShowOutput, autoscalingDeployments...); err != nil {
		return fmt.Errorf("installation of KEDA failed: %w", err)
	}

	if err := p.addAddonToConfig(autoscalingAddonName, ""); err != nil {
		return fmt.Errorf("recording addon 'autoscaling' as enabled: %w", err)
	}
	slog.Info("[Addon] Addon enabled", "name", autoscalingAddonName)
	p.console(cfg.ShowOutput, "Installation of autoscaling addon finished.")
	return nil
}

func (p *linuxAddonProvider) disableAutoscaling(cfg AddonDisableConfig) error {
	if err := p.requireRunningSystem(cfg.ShowOutput); err != nil {
		return err
	}
	if !p.isAddonEnabledInConfig(autoscalingAddonName) && !p.addonNamespaceHasPods(autoscalingNamespace) {
		return errors.New("addon 'autoscaling' is already disabled, nothing to do")
	}

	p.console(cfg.ShowOutput, "Uninstalling KEDA")
	if _, err := p.addonKubectl(addonDeleteTimeout, cfg.ShowOutput, "delete", "-f", p.autoscalingManifest(), "--ignore-not-found"); err != nil {
		return fmt.Errorf("removing the KEDA manifests failed: %w", err)
	}

	if err := p.removeAddonFromConfig(autoscalingAddonName, ""); err != nil {
		return fmt.Errorf("recording addon 'autoscaling' as disabled: %w", err)
	}
	slog.Info("[Addon] Addon disabled", "name", autoscalingAddonName)
	p.console(cfg.ShowOutput, "Uninstallation of autoscaling addon finished")
	return nil
}

// autoscalingStatus reports the property of addons/autoscaling/Get-Status.ps1.
func (p *linuxAddonProvider) autoscalingStatus() []AddonStatusProp {
	_, err := p.addonKubectl(addonStatusTimeout, false, "wait", "--timeout=5s", "--for=condition=Available",
		"-n", autoscalingNamespace, "deployment/keda-admission", "deployment/keda-operator")
	running := err == nil
	message := "KEDA is working"
	if !running {
		message = "KEDA is not working. Try restarting the cluster with 'k2s start' or disable and re-enable the addon with 'k2s addons disable autoscaling' and 'k2s addons enable autoscaling'"
	}
	return []AddonStatusProp{{Name: "IsKedaRunning", Value: running, Okay: &running, Message: &message}}
}
