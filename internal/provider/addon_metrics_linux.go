// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/k2s-project/k2s/internal/core/addonplacement"
)

const (
	metricsAddonName    = "metrics"
	metricsNamespace    = "metrics"
	metricsDeployment   = "metrics-server"
	metricsReadyTimeout = 900 * time.Second

	monitoringAddonName = "monitoring"
	monitoringNamespace = "monitoring"

	// infraNodeSelectorParam is the name under which RunCommand passes --infra-node-selector on.
	infraNodeSelectorParam = "infranodeselector"
	// infraNodeSelectorOption is the setup.json property of an enabled addon, as on a Windows host.
	infraNodeSelectorOption = "InfraNodeSelector"
)

func (p *linuxAddonProvider) metricsManifest() string {
	return filepath.Join(p.installDir, "addons", "metrics", "manifests", "metrics-server.yaml")
}

func (p *linuxAddonProvider) windowsExporterManifests() string {
	return filepath.Join(p.installDir, "addons", "common", "manifests", "windows-exporter")
}

// enableMetrics installs the metrics server and the Windows Exporter, the counterpart of
// addons/metrics/Enable.ps1.
func (p *linuxAddonProvider) enableMetrics(cfg AddonEnableConfig) error {
	if err := p.requireRunningSystem(cfg.ShowOutput); err != nil {
		return err
	}
	selector := cfg.Params[infraNodeSelectorParam]
	if p.isAddonEnabledInConfig(metricsAddonName) {
		return p.metricsAlreadyEnabledError(selector)
	}
	selector, err := p.incompleteMetricsInstallSelector(selector)
	if err != nil {
		return err
	}

	p.console(cfg.ShowOutput, "Installing Kubernetes Metrics Server")
	manifest := p.metricsManifest()
	hasMatchingNodes := true
	if selector != "" {
		rendered, _, err := addonplacement.RenderManifestDirectory(filepath.Dir(manifest), selector)
		if err != nil {
			return fmt.Errorf("rendering addon 'metrics' for infrastructure placement failed: %w", err)
		}
		if hasMatchingNodes, err = p.nodesMatchPlacement(rendered); err != nil {
			return err
		}
		renderedManifest, remove, err := writeRenderedAddonManifest(rendered)
		if err != nil {
			return fmt.Errorf("writing the rendered metrics-server manifests failed: %w", err)
		}
		defer remove()
		manifest = renderedManifest
	}

	// The record stays until the installation is complete: disable then removes what a failed
	// installation left behind, and a retry does not change the placement of a remaining workload.
	intent := map[string]any{"Name": metricsAddonName, "Implementation": ""}
	if selector != "" {
		intent[infraNodeSelectorOption] = selector
	}
	if err := p.setAddonInstallIntent(metricsAddonName, intent); err != nil {
		return fmt.Errorf("recording the installation of addon 'metrics' as started: %w", err)
	}

	if err := p.installMetricsServer(manifest, hasMatchingNodes, cfg.ShowOutput); err != nil {
		failure := fmt.Errorf("installation of metrics-server failed: %w", err)
		// As on a Windows host, a failed installation does not leave a metrics-server behind.
		if _, rollbackErr := p.addonKubectl(addonDeleteTimeout, cfg.ShowOutput, "delete", "deployment", metricsDeployment, "-n", metricsNamespace, "--ignore-not-found"); rollbackErr != nil {
			return fmt.Errorf("%w; rollback failed (%v). Retry, or run 'k2s addons disable metrics' to remove the remaining resources", failure, rollbackErr)
		}
		return fmt.Errorf("%w. Retry, or run 'k2s addons disable metrics' to remove the remaining resources", failure)
	}

	if err := p.addAddonToConfig(metricsAddonName, ""); err != nil {
		return fmt.Errorf("recording addon 'metrics' as enabled: %w", err)
	}
	if selector != "" {
		if err := p.setAddonOptionInConfig(metricsAddonName, "", infraNodeSelectorOption, selector); err != nil {
			return fmt.Errorf("recording the infrastructure node selector of addon 'metrics': %w", err)
		}
	}
	if err := p.setAddonInstallIntent(metricsAddonName, nil); err != nil {
		return fmt.Errorf("recording the installation of addon 'metrics' as completed: %w", err)
	}
	if !hasMatchingNodes {
		p.console(cfg.ShowOutput, fmt.Sprintf("[Placement] Addon 'metrics' was enabled with selector '%s'; no nodes currently match, so its Pods will remain Pending until a matching node is available.", selector))
	}
	slog.Info("[Addon] Addon enabled", "name", metricsAddonName, "infraNodeSelector", selector)
	p.console(cfg.ShowOutput, "Installation of Kubernetes Metrics Server finished.")
	return nil
}

func (p *linuxAddonProvider) installMetricsServer(manifest string, waitForReadiness, showOutput bool) error {
	if _, err := p.addonKubectl(addonApplyTimeout, showOutput, "apply", "-f", manifest); err != nil {
		return fmt.Errorf("applying the metrics-server manifests failed: %w", err)
	}

	// The exporter is a DaemonSet for Windows nodes that is shared with the monitoring addon. As on
	// a Windows host its result does not fail the addon: the ServiceMonitor of the exporter needs
	// the CRDs of the monitoring addon.
	p.console(showOutput, "Deploying Windows Exporter for Windows node metrics")
	if _, err := p.addonKubectl(addonApplyTimeout, showOutput, "apply", "-k", p.windowsExporterManifests()); err != nil {
		slog.Warn("[Addon] Deploying the Windows Exporter reported errors", "error", err)
	}

	if !waitForReadiness {
		return nil
	}
	if err := p.waitForAddonDeployments(metricsNamespace, metricsReadyTimeout, showOutput, metricsDeployment); err != nil {
		return err
	}
	p.console(showOutput, "All metric server pods are up and ready.")
	return nil
}

// metricsAlreadyEnabledError explains that placement is not changed in place, as
// Get-AddonPlacementSelectorConflictMessage does on a Windows host.
func (p *linuxAddonProvider) metricsAlreadyEnabledError(requestedSelector string) error {
	if requestedSelector != "" {
		saved := p.savedInfraNodeSelector(metricsAddonName)
		if saved == "" {
			return errors.New("addon 'metrics' is already enabled without saved infrastructure placement. Disable it and re-enable it with the requested selector; placement changes are not applied in place")
		}
		if canonicalInfraNodeSelector(saved) != canonicalInfraNodeSelector(requestedSelector) {
			return fmt.Errorf("addon 'metrics' is already enabled with infrastructure node selector '%s'. Disable it and re-enable it with the new selector; placement changes are not applied in place", saved)
		}
	}
	return errors.New("addon 'metrics' is already enabled, nothing to do")
}

// incompleteMetricsInstallSelector returns the selector to install with. A placement recorded by an
// installation that was not completed is kept, as Get-AddonEffectiveInfrastructureSelector does on
// a Windows host.
func (p *linuxAddonProvider) incompleteMetricsInstallSelector(requestedSelector string) (string, error) {
	intent, found := p.addonInstallIntent(metricsAddonName)
	if !found {
		return requestedSelector, nil
	}
	saved, _ := intent[infraNodeSelectorOption].(string)
	if saved == "" {
		return requestedSelector, nil
	}
	if requestedSelector != "" && canonicalInfraNodeSelector(requestedSelector) != canonicalInfraNodeSelector(saved) {
		return "", fmt.Errorf("addon 'metrics' has incomplete installation intent '%s'. Retry with that selector or disable the addon before changing it", saved)
	}
	return saved, nil
}

func (p *linuxAddonProvider) disableMetrics(cfg AddonDisableConfig) error {
	if err := p.requireRunningSystem(cfg.ShowOutput); err != nil {
		return err
	}
	_, incomplete := p.addonInstallIntent(metricsAddonName)
	if !p.isAddonEnabledInConfig(metricsAddonName) && !incomplete && !p.addonNamespaceHasPods(metricsNamespace) {
		return errors.New("addon 'metrics' is already disabled, nothing to do")
	}
	if incomplete {
		p.console(cfg.ShowOutput, "Addon 'metrics' has an incomplete installation intent; cleaning up any partial resources")
	}

	p.console(cfg.ShowOutput, "Uninstalling Kubernetes Metrics Server")
	if _, err := p.addonKubectl(addonDeleteTimeout, cfg.ShowOutput, "delete", "-f", p.metricsManifest(), "--ignore-not-found"); err != nil {
		return fmt.Errorf("removing the metrics-server manifests failed: %w", err)
	}
	if err := p.removeAddonFromConfig(metricsAddonName, ""); err != nil {
		return fmt.Errorf("recording addon 'metrics' as disabled: %w", err)
	}
	if err := p.setAddonInstallIntent(metricsAddonName, nil); err != nil {
		return fmt.Errorf("recording addon 'metrics' as disabled: %w", err)
	}

	// The monitoring addon is not recorded in setup.json while it is deployed by the generic manifest apply.
	if p.isAddonEnabledInConfig(monitoringAddonName) || p.addonNamespaceHasPods(monitoringNamespace) {
		p.console(cfg.ShowOutput, "Windows Exporter kept (still needed by monitoring addon)")
	} else {
		p.console(cfg.ShowOutput, "Removing Windows Exporter (no longer needed by any addon)")
		if _, err := p.addonKubectl(addonDeleteTimeout, cfg.ShowOutput, "delete", "-k", p.windowsExporterManifests(), "--ignore-not-found"); err != nil {
			slog.Warn("[Addon] Removing the Windows Exporter reported errors", "error", err)
		}
	}

	slog.Info("[Addon] Addon disabled", "name", metricsAddonName)
	p.console(cfg.ShowOutput, "Uninstallation of Kubernetes Metrics Server finished")
	return nil
}

// metricsStatus reports the properties of addons/metrics/Get-Status.ps1.
func (p *linuxAddonProvider) metricsStatus() []AddonStatusProp {
	_, err := p.addonKubectl(addonStatusTimeout, false, "wait", "--timeout=5s", "--for=condition=Available",
		"-n", metricsNamespace, "deployment/"+metricsDeployment)
	running := err == nil
	message := "The metrics server is working"
	if !running {
		message = "The metrics server is not working. Try restarting the cluster with 'k2s start' or disable and re-enable the addon with 'k2s addons disable metrics' and 'k2s addons enable metrics'"
	}
	props := []AddonStatusProp{{Name: "IsMetricsServerRunning", Value: running, Okay: &running, Message: &message}}
	return append(props, p.metricsPlacementStatus()...)
}

// metricsPlacementStatus compares the saved infrastructure node selector with the selector the
// metrics-server Pod template enforces, as Get-AddonInfrastructurePlacementStatus does on a
// Windows host.
func (p *linuxAddonProvider) metricsPlacementStatus() []AddonStatusProp {
	selector := p.savedInfraNodeSelector(metricsAddonName)
	if selector == "" {
		return nil
	}
	props := []AddonStatusProp{{Name: "Infrastructure node selector", Value: selector}}
	placement := func(value string, okay bool, message string) []AddonStatusProp {
		return append(props, AddonStatusProp{Name: "Infrastructure placement - " + metricsDeployment, Value: value, Okay: &okay, Message: &message})
	}

	out, err := p.addonKubectl(addonStatusTimeout, false, "get", "deployment", metricsDeployment, "-n", metricsNamespace, "-o", "json")
	if err != nil {
		return placement("Unable to inspect workload selector", false,
			fmt.Sprintf("Could not inspect deployment '%s' to determine its effective node selector: %v", metricsDeployment, err))
	}
	var deployment struct {
		Spec struct {
			Template struct {
				Spec struct {
					NodeSelector map[string]string `json:"nodeSelector"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := json.Unmarshal([]byte(out), &deployment); err != nil {
		return placement("Unable to inspect workload selector", false,
			fmt.Sprintf("Could not determine the effective node selector for deployment '%s': %v", metricsDeployment, err))
	}
	effective := deployment.Spec.Template.Spec.NodeSelector
	if len(effective) == 0 {
		return placement("Unable to inspect workload selector", false,
			fmt.Sprintf("Could not determine the effective node selector for deployment '%s': The workload Pod template has no nodeSelector.", metricsDeployment))
	}

	requested, err := addonplacement.ParseSelector(selector)
	if err != nil {
		return placement("Incorrect placement", false, fmt.Sprintf("Saved selector '%s' is invalid: %v", selector, err))
	}
	var drift []string
	for _, key := range slices.Sorted(maps.Keys(requested)) {
		if value, found := effective[key]; !found || value != requested[key] {
			drift = append(drift, key+"="+requested[key])
		}
	}
	if len(drift) > 0 {
		return placement("Incorrect placement", false,
			fmt.Sprintf("Deployment '%s' does not enforce saved selector '%s'; missing or weakened requirements: %s.", metricsDeployment, selector, strings.Join(drift, ", ")))
	}

	effectiveSelector := addonplacement.FormatSelector(effective)
	nodes, err := p.addonKubectl(addonStatusTimeout, false, "get", "nodes", "-l", effectiveSelector, "-o", "name")
	if err != nil {
		return placement("Unable to check matching nodes", false, fmt.Sprintf("Could not check nodes for '%s': %v", effectiveSelector, err))
	}
	if strings.TrimSpace(nodes) == "" {
		return placement("No matching nodes", false,
			fmt.Sprintf("No nodes currently match '%s'; replacement Pods for '%s' will remain Pending until a matching node is available.", effectiveSelector, metricsDeployment))
	}
	return placement("Matching nodes for "+effectiveSelector, true,
		fmt.Sprintf("The actual Pod template selector for '%s' matches one or more nodes.", metricsDeployment))
}

// nodesMatchPlacement reports whether nodes exist for every workload of a manifest that was rendered
// with an infrastructure node selector. Without matching nodes the Pods stay Pending, so enable
// does not wait for them.
func (p *linuxAddonProvider) nodesMatchPlacement(rendered []byte) (bool, error) {
	selectors, err := addonplacement.WorkloadSelectors(rendered)
	if err != nil {
		return false, err
	}
	for _, selector := range selectors {
		nodes, err := p.addonKubectl(defaultKubeTimeout, false, "get", "nodes", "-l", selector, "-o", "name")
		if err != nil {
			return false, fmt.Errorf("could not validate infrastructure selector '%s' against the cluster: %w", selector, err)
		}
		if strings.TrimSpace(nodes) == "" {
			slog.Warn("[Addon] No nodes currently match the infrastructure selector", "selector", selector)
			return false, nil
		}
	}
	return true, nil
}

// savedInfraNodeSelector returns the infrastructure node selector an addon was enabled with.
func (p *linuxAddonProvider) savedInfraNodeSelector(addonName string) string {
	value, _, err := p.addonOptionInConfig(addonName, "", infraNodeSelectorOption)
	if err != nil {
		slog.Warn("[Addon] Could not read the saved infrastructure node selector", "name", addonName, "error", err)
		return ""
	}
	selector, _ := value.(string)
	return selector
}

func canonicalInfraNodeSelector(selector string) string {
	requirements, err := addonplacement.ParseSelector(selector)
	if err != nil {
		return selector
	}
	return addonplacement.FormatSelector(requirements)
}
