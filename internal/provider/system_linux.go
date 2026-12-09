// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"bufio"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	kjson "github.com/k2s-project/k2s/internal/json"
	"github.com/k2s-project/k2s/internal/linux/lifecycle"
	"github.com/k2s-project/k2s/internal/output"
)

// linuxWindowsWorkerStateFile is written by the native lifecycle when it
// provisions the managed Windows worker (see lib/modules/linux/node/windows-worker.sh).
const linuxWindowsWorkerStateFile = "windows-worker.json"

type linuxWindowsWorkerState struct {
	Name string `json:"name"`
}

type linuxSystemProvider struct {
	installDir string
	configDir  string
	stdWriter  output.StreamWriter
}

var linuxRunCombinedOutput = func(name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	// Tool output is matched against English text, e.g. the virsh domain state.
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	return cmd.CombinedOutput()
}

var linuxExecuteLifecycle = lifecycle.Execute

var linuxConfirm = func(prompt string) bool {
	fmt.Print(prompt)
	answer, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.TrimSpace(answer) == "y"
}

func newLinuxSystemProvider(cfg ProviderConfig) *linuxSystemProvider {
	return &linuxSystemProvider{
		installDir: cfg.InstallDir,
		configDir:  cfg.ConfigDir,
		stdWriter:  cfg.StdWriter,
	}
}

func (p *linuxSystemProvider) Dump(cfg SystemDumpConfig) error {
	slog.Info("[System] Dumping cluster info")
	args := []string{"cluster-info", "dump"}
	if cfg.OutputDir != "" {
		args = append(args, "--output-directory="+cfg.OutputDir)
	}
	cmd := exec.Command("kubectl", args...)
	cmd.Stdout = nil
	cmd.Stderr = nil
	return cmd.Run()
}

func (p *linuxSystemProvider) Upgrade(_ SystemUpgradeConfig) error {
	return NotSupportedError("system upgrade",
		"cluster upgrade on Linux hosts is not yet implemented; use package-based reinstall instead")
}

func (p *linuxSystemProvider) Package(cfg SystemPackageConfig) error {
	if cfg.NodePackage {
		if cfg.ForDeltaPackage {
			return NotSupportedError("node package delta",
				"node package delta creation on Linux hosts is not yet implemented")
		}
		return p.buildNodePackage(cfg)
	}
	return NotSupportedError("system package",
		"offline packaging on Linux hosts is not yet implemented")
}

func (p *linuxSystemProvider) Reset(_ SystemResetConfig) error {
	// Resetting the cluster on Linux is done via the native uninstall process, similar to Windows system reset flow.
	slog.Info("[System] Resetting cluster via native Linux uninstall")
	if err := lifecycle.Execute("Uninstall", lifecycle.Operation{
		InstallDir: p.installDir,
		ConfigDir:  p.configDir,
		LinuxOnly:  true,
	}, p.stdWriter, false); err != nil {
		return fmt.Errorf("native Linux uninstall failed: %w", err)
	}
	return nil
}

func (p *linuxSystemProvider) ResetNetwork(_ SystemResetNetworkConfig) error {
	return p.resetNetwork()
}

func (p *linuxSystemProvider) resetNetwork() error {
	slog.Info("[System] Resetting network interfaces")
	var failures []string

	cleanup := []struct {
		command        string
		args           []string
		ignoreNotFound bool
		display        string
	}{
		{command: "ip", args: []string{"link", "delete", "cni0"}, ignoreNotFound: true, display: "ip link delete cni0"},
		{command: "ip", args: []string{"link", "delete", "flannel.1"}, ignoreNotFound: true, display: "ip link delete flannel.1"},
		{command: "iptables", args: []string{"-F"}, display: "iptables -F"},
		{command: "iptables", args: []string{"-t", "nat", "-F"}, display: "iptables -t nat -F"},
		{command: "iptables", args: []string{"-X"}, display: "iptables -X"},
	}

	for _, step := range cleanup {
		output, err := linuxRunCombinedOutput(step.command, step.args...)
		if err == nil {
			continue
		}

		trimmedOutput := strings.TrimSpace(string(output))
		if step.ignoreNotFound && isLinuxLinkNotFound(trimmedOutput) {
			continue
		}

		if trimmedOutput == "" {
			failures = append(failures, fmt.Sprintf("%s: %v", step.display, err))
			continue
		}
		failures = append(failures, fmt.Sprintf("%s: %v (%s)", step.display, err, trimmedOutput))
	}

	if len(failures) > 0 {
		return fmt.Errorf("linux network cleanup failed: %s", strings.Join(failures, "; "))
	}

	return nil
}

func isLinuxLinkNotFound(output string) bool {
	return strings.Contains(output, "Cannot find device") || strings.Contains(output, "does not exist")
}

// Compact rewrites the QCOW2 disk of the managed Windows worker, the only VM
// on a Linux host, so that space freed inside the guest is returned to the host.
func (p *linuxSystemProvider) Compact(cfg SystemCompactConfig) error {
	if cfg.LinuxOnly {
		return NotSupportedError("system compact",
			"Linux-only setups on a Linux host have no VM disk to compact; the control plane runs natively on the host")
	}

	worker, err := readLinuxWindowsWorkerState(p.configDir)
	if err != nil {
		return err
	}

	stopAuthorized := cfg.Yes
	if !cfg.Yes {
		state, err := linuxRunCombinedOutput("virsh", "domstate", worker.Name)
		if err != nil {
			return fmt.Errorf("cannot determine the Windows worker state: %w", err)
		}
		workerState := strings.TrimSpace(string(state))
		if workerState != "running" && workerState != "shut off" {
			return fmt.Errorf("cannot compact the Windows worker in state %q", workerState)
		}
		controlPlaneRunning, err := linuxControlPlaneRunning()
		if err != nil {
			return err
		}
		if (workerState == "running" || controlPlaneRunning) &&
			!linuxConfirm("The cluster must be stopped to compact the Windows worker disk. Stop cluster now? (y/n) ") {
			slog.Info("[System] Compaction cancelled by user")
			return nil
		}
		stopAuthorized = workerState == "running" || controlPlaneRunning
	}

	return linuxExecuteLifecycle("Compact", lifecycle.Operation{
		InstallDir:     p.installDir,
		ConfigDir:      p.configDir,
		NoRestart:      cfg.NoRestart,
		StopAuthorized: stopAuthorized,
		LinuxOnly:      cfg.LinuxOnly,
	}, p.stdWriter, cfg.ShowOutput)
}

func linuxControlPlaneRunning() (bool, error) {
	running := false
	for _, service := range []string{"kubelet", "crio", "k2s-httpproxy"} {
		state, err := linuxRunCombinedOutput("systemctl", "show", "--property=ActiveState", "--value", service)
		if err != nil {
			return false, fmt.Errorf("cannot determine the control-plane state from service %q: %w", service, err)
		}
		switch strings.TrimSpace(string(state)) {
		case "active", "activating", "reloading", "maintenance":
			running = true
		case "inactive", "failed", "deactivating":
		default:
			return false, fmt.Errorf("cannot determine the control-plane state from service %q (state %q)", service, strings.TrimSpace(string(state)))
		}
	}
	return running, nil
}

func readLinuxWindowsWorkerState(configDir string) (*linuxWindowsWorkerState, error) {
	state, err := kjson.FromFile[linuxWindowsWorkerState](filepath.Join(configDir, linuxWindowsWorkerStateFile))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, NotSupportedError("system compact",
				"no managed Windows worker is installed, so there is no VM disk to compact")
		}
		return nil, fmt.Errorf("cannot read the Windows worker state: %w", err)
	}
	if state == nil || state.Name == "" {
		return nil, fmt.Errorf("the Windows worker state in '%s' does not name the worker VM", configDir)
	}
	return state, nil
}

func (p *linuxSystemProvider) Backup(cfg SystemBackupConfig) error {
	return runLinuxSystemBackupWithProviderConfig(p.installDir, ProviderConfig{
		InstallDir: p.installDir,
		ConfigDir:  p.configDir,
		StdWriter:  p.stdWriter,
	}, cfg)
}

func (p *linuxSystemProvider) Restore(cfg SystemRestoreConfig) error {
	return runLinuxSystemRestoreWithProviderConfig(p.installDir, ProviderConfig{
		InstallDir: p.installDir,
		ConfigDir:  p.configDir,
		StdWriter:  p.stdWriter,
	}, cfg)
}

func (p *linuxSystemProvider) CertificateRenew(cfg SystemCertRenewConfig) error {
	slog.Info("[System] Renewing Kubernetes certificates")
	if err := exec.Command("kubeadm", "certs", "renew", "all").Run(); err != nil {
		return err
	}
	return p.renewWebhookCertificates(cfg.Force)
}

// renewWebhookCertificates renews the serving certificate of the clusterip-webhook by restarting its deployment (the
// init container generates a fresh certificate on each Pod start), then the client certificate with which
// kube-apiserver authenticates to the webhook. Both are skipped only when the deployment does not exist. kubectl uses
// the admin kubeconfig of the local cluster, so the KUBECONFIG or current context of the caller cannot select another
// cluster.
func (p *linuxSystemProvider) renewWebhookCertificates(force bool) error {
	slog.Info("[System] Renewing clusterip-webhook certificate")
	deployed, err := clusterIPWebhookDeployed()
	if err != nil {
		return fmt.Errorf("[System] Kubernetes certificates were renewed, but the clusterip-webhook certificates were NOT renewed "+
			"because it could not be determined whether the clusterip-webhook deployment exists; resolve the error and run "+
			"'k2s system certificate renew' again: %w", err)
	}
	if !deployed {
		slog.Info("[System] clusterip-webhook deployment not found - skipping webhook cert renewal")
		return nil
	}

	if out, err := linuxRunCombinedOutput("kubectl", "--kubeconfig", linuxAdminKubeconfig, "rollout", "restart",
		"deployment/clusterip-webhook", "-n", "k2s-webhook"); err != nil {
		return fmt.Errorf("failed to restart clusterip-webhook deployment: %w\n%s", err, out)
	}

	if out, err := linuxRunCombinedOutput("kubectl", "--kubeconfig", linuxAdminKubeconfig, "rollout", "status",
		"deployment/clusterip-webhook", "-n", "k2s-webhook", "--timeout=120s"); err != nil {
		return fmt.Errorf("clusterip-webhook deployment did not become ready: %w\n%s", err, out)
	}

	slog.Info("[System] clusterip-webhook certificate renewed successfully")
	return p.renewWebhookClientCertificate(force)
}

// clusterIPWebhookDeployed reports whether the clusterip-webhook deployment exists in the local cluster. kubectl exits
// with 1 for every error, so a missing deployment is recognised only by the empty output of --ignore-not-found; a
// failed query or unexpected output is an error and never means "not deployed".
func clusterIPWebhookDeployed() (bool, error) {
	out, err := linuxRunCombinedOutput("kubectl", "--kubeconfig", linuxAdminKubeconfig, "get", "deployment",
		"clusterip-webhook", "-n", "k2s-webhook", "--ignore-not-found", "-o", "name")
	if err != nil {
		return false, fmt.Errorf("kubectl get failed: %w\n%s", err, out)
	}
	var lines []string
	for line := range strings.Lines(string(out)) {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	if slices.Contains(lines, "deployment.apps/clusterip-webhook") {
		return true, nil
	}
	if len(lines) == 0 {
		return false, nil
	}
	return false, fmt.Errorf("unexpected output of kubectl get: %s", strings.Join(lines, " "))
}

// renewWebhookClientCertificate renews the client certificate with which kube-apiserver authenticates to the
// ClusterIP webhook (mutual TLS) when it expires within 30 days, or always with force, and verifies it. On failure the
// script restores the previous certificate; a new client CA is never created.
func (p *linuxSystemProvider) renewWebhookClientCertificate(force bool) error {
	slog.Info("[ClusterIP-Webhook] Renewing the kube-apiserver client certificate if required", "force", force)
	script, err := webhookAuthScriptPath(p.installDir)
	if err != nil {
		return err
	}
	output, runErr := linuxRunCombinedOutput("bash", webhookAuthRenewArgs(script, force)...)
	if err := webhookAuthOutcome("renew", output, runErr); err != nil {
		return err
	}
	slog.Info("[ClusterIP-Webhook] kube-apiserver client certificate is valid and verified")
	return nil
}

func (p *linuxSystemProvider) CertificateAutoRotation(cfg SystemCertAutoRotationConfig) error {
	const kubeletConfigPath = "/var/lib/kubelet/config.yaml"

	// patchScript uses only sed/grep — no python3 dependency.
	// It creates a backup before patching and restores on failure.
	patchScript := func(value string) string {
		return fmt.Sprintf(`
set -euo pipefail
CONFIG="%s"
BACKUP="${CONFIG}.bak"
sudo cp "$CONFIG" "$BACKUP"
if sudo grep -q 'rotateCertificates' "$CONFIG"; then
    sudo sed -i 's/rotateCertificates:.*/rotateCertificates: %s/' "$CONFIG"
else
    echo 'rotateCertificates: %s' | sudo tee -a "$CONFIG" > /dev/null
fi
`, kubeletConfigPath, value, value)
	}

	if cfg.Enable {
		slog.Info("[System] Enabling kubelet certificate auto-rotation")
		cmd := exec.Command("bash", "-c", patchScript("true"))
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("failed to enable rotateCertificates in kubelet config: %w\n%s", err, out)
		}
		slog.Info("[System] Restarting kubelet to apply auto-rotation setting")
		if out, err := exec.Command("systemctl", "restart", "kubelet").CombinedOutput(); err != nil {
			return fmt.Errorf("failed to restart kubelet: %w\n%s", err, out)
		}
		return nil
	}

	if cfg.Disable {
		slog.Info("[System] Disabling kubelet certificate auto-rotation")
		cmd := exec.Command("bash", "-c", patchScript("false"))
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("failed to disable rotateCertificates in kubelet config: %w\n%s", err, out)
		}
		slog.Info("[System] Restarting kubelet to apply auto-rotation setting")
		if out, err := exec.Command("systemctl", "restart", "kubelet").CombinedOutput(); err != nil {
			return fmt.Errorf("failed to restart kubelet: %w\n%s", err, out)
		}
		return nil
	}

	// status (default)
	slog.Info("[System] Checking kubelet certificate auto-rotation status")
	statusScript := fmt.Sprintf(`
CONFIG="%s"
if sudo grep -q 'rotateCertificates: true' "$CONFIG"; then
    echo "Kubelet certificate auto-rotation: enabled"
else
    echo "Kubelet certificate auto-rotation: disabled (or not set)"
fi
`, kubeletConfigPath)
	out, err := exec.Command("bash", "-c", statusScript).Output()
	if err != nil {
		return fmt.Errorf("failed to read kubelet config: %w", err)
	}
	slog.Info("[System] " + string(out))
	return nil
}
