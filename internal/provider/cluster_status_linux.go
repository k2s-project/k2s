// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/k2s-project/k2s/internal/output"
)

// linuxRunningStateProbes holds the dependencies of the Linux running state for unit testing.
type linuxRunningStateProbes struct {
	configDir          string
	linuxOnly          bool
	run                func(string, ...string) ([]byte, error)
	apiServerReachable func() bool
	readWorker         func(string) (*windowsWorkerState, error)
	workerPowerShell   func(context.Context, string) (string, error)
}

type linuxRunningState struct {
	isRunning          bool
	issues             []string
	apiServerReachable bool
}

const (
	windowsWorkerServicesTimeout = 30 * time.Second
	windowsServiceStatusRunning  = "Running"
)

var windowsWorkerServices = []string{"flanneld", "kubelet", "kubeproxy"}

func newLinuxRunningStateProbes(installDir, configDir string, stdWriter output.StreamWriter) linuxRunningStateProbes {
	worker := newWinWorkerClient(installDir, configDir, stdWriter)
	return linuxRunningStateProbes{
		configDir:          configDir,
		linuxOnly:          isLinuxOnlySetup(configDir),
		run:                runLinuxProbeCommand,
		apiServerReachable: isAPIServerReachable,
		readWorker:         readWindowsWorkerState,
		workerPowerShell: func(ctx context.Context, script string) (string, error) {
			return worker.runWindowsPowerShell(ctx, script, false)
		},
	}
}

// loadLinuxRunningState mirrors Get-RunningState on a Windows host: the cluster runs only if all checks pass.
func loadLinuxRunningState(probes linuxRunningStateProbes) linuxRunningState {
	issues := hostServiceIssues(probes.configDir, probes.run)

	apiServerReachable := probes.apiServerReachable()
	if !apiServerReachable {
		issues = append(issues, "Kubernetes API server is not reachable")
	}

	if !probes.linuxOnly {
		issues = append(issues, windowsWorkerIssues(probes)...)
	}

	slog.Debug("[Status] Running state loaded", "issues", issues)

	return linuxRunningState{
		isRunning:          len(issues) == 0,
		issues:             issues,
		apiServerReachable: apiServerReachable,
	}
}

func hostServiceIssues(configDir string, run func(string, ...string) ([]byte, error)) []string {
	var issues []string
	for _, service := range linuxK2sHostServices(configDir) {
		state, output, err := probeLinuxUnit(run, service)
		if err != nil {
			issues = append(issues, fmt.Sprintf("'%s' state could not be determined: %s (service)", service, linuxProbeErrorDetail(output, err)))
			continue
		}
		if !state.isActive() {
			issues = append(issues, fmt.Sprintf("'%s' not running (service)", service))
		}
	}
	return issues
}

func windowsWorkerIssues(probes linuxRunningStateProbes) []string {
	name, err := resolveWindowsWorkerVMName(probes.configDir, probes.readWorker)
	if err != nil {
		return []string{fmt.Sprintf("Windows worker state could not be determined: %v (VM)", err)}
	}

	domainState, output, err := probeLibvirtDomainState(probes.run, name)
	if err != nil {
		return []string{fmt.Sprintf("Windows worker '%s' state could not be determined: %s (VM)", name, linuxProbeErrorDetail(output, err))}
	}
	if domainState != libvirtDomainStateRunning {
		return []string{fmt.Sprintf("Windows worker '%s' not running, state is '%s' (VM)", name, domainState)}
	}

	ctx, cancel := context.WithTimeout(context.Background(), windowsWorkerServicesTimeout)
	defer cancel()
	serviceOutput, err := probes.workerPowerShell(ctx, windowsWorkerServicesScript())
	if err != nil {
		return []string{fmt.Sprintf("Windows worker '%s' services could not be queried: %v (SSH)", name, err)}
	}

	states := parseWindowsServiceStates(serviceOutput)
	var issues []string
	for _, service := range windowsWorkerServices {
		if states[service] != windowsServiceStatusRunning {
			issues = append(issues, fmt.Sprintf("'%s' not running on Windows worker '%s' (service)", service, name))
		}
	}
	return issues
}

// windowsWorkerServicesScript prints one "<name>=<status>" line per installed service. It filters all services
// because Get-Service -Name fails the command for a missing service even with -ErrorAction SilentlyContinue.
func windowsWorkerServicesScript() string {
	quoted := make([]string, 0, len(windowsWorkerServices))
	for _, service := range windowsWorkerServices {
		quoted = append(quoted, psSingleQuote(service))
	}
	return fmt.Sprintf("Get-Service | Where-Object { $_.Name -in @(%s) } | ForEach-Object { '{0}={1}' -f $_.Name, $_.Status }", strings.Join(quoted, ","))
}

func parseWindowsServiceStates(output string) map[string]string {
	states := make(map[string]string)
	for name, status := range linuxProbeFields([]byte(output)) {
		states[strings.ToLower(name)] = status
	}
	return states
}
