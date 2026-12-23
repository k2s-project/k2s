// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/k2s-project/k2s/internal/definitions"
	"github.com/k2s-project/k2s/internal/host"
	kjson "github.com/k2s-project/k2s/internal/json"
	"github.com/k2s-project/k2s/internal/output"
	"github.com/k2s-project/k2s/internal/providers/bash"
	"gopkg.in/yaml.v3"
)

type linuxAddonProvider struct {
	installDir string
	configDir  string
	stdWriter  output.StreamWriter
}

func newLinuxAddonProvider(cfg ProviderConfig) *linuxAddonProvider {
	return &linuxAddonProvider{
		installDir: cfg.InstallDir,
		configDir:  cfg.ConfigDir,
		stdWriter:  cfg.StdWriter,
	}
}

// addonManifest is the minimal structure parsed from addon.manifest.yaml.
type addonManifest struct {
	Metadata struct {
		Name        string `yaml:"name"`
		Description string `yaml:"description"`
	} `yaml:"metadata"`
}

// linuxAddon is the implementation of an addon on a Linux host.
type linuxAddon struct {
	enable  func(p *linuxAddonProvider, cfg AddonEnableConfig) error
	disable func(p *linuxAddonProvider, cfg AddonDisableConfig) error
	// status is nil for an addon that reports only whether it is deployed.
	status func(p *linuxAddonProvider, cfg AddonStatusConfig) AddonStatusInfo
	// infraNodeSelector is set if enable honours --infra-node-selector.
	infraNodeSelector bool
}

// linuxAddons lists the addons that have their own implementation on a Linux host. All other
// addons use the generic manifest apply of Enable and Disable.
var linuxAddons = map[string]linuxAddon{
	"registry": {
		enable:  (*linuxAddonProvider).enableRegistry,
		disable: (*linuxAddonProvider).disableRegistry,
		status:  (*linuxAddonProvider).registryStatus,
	},
	"ingress": {
		enable:  (*linuxAddonProvider).enableIngress,
		disable: (*linuxAddonProvider).disableIngress,
		status:  (*linuxAddonProvider).ingressStatus,
	},
	gpuNodeAddonName: {
		enable:  (*linuxAddonProvider).enableGpuNode,
		disable: (*linuxAddonProvider).disableGpuNode,
	},
	autoscalingAddonName: {
		enable:  (*linuxAddonProvider).enableAutoscaling,
		disable: (*linuxAddonProvider).disableAutoscaling,
		status:  statusWhileEnabled(autoscalingAddonName, (*linuxAddonProvider).autoscalingStatus),
	},
	metricsAddonName: {
		enable:            (*linuxAddonProvider).enableMetrics,
		disable:           (*linuxAddonProvider).disableMetrics,
		status:            statusWhileEnabled(metricsAddonName, (*linuxAddonProvider).metricsStatus),
		infraNodeSelector: true,
	},
}

func init() {
	if os.Getenv("KUBECONFIG") == "" {
		if _, err := os.Stat("/etc/kubernetes/admin.conf"); err == nil {
			_ = os.Setenv("KUBECONFIG", "/etc/kubernetes/admin.conf")
		}
	}
}

func (p *linuxAddonProvider) loadManifest(addonName string) (*addonManifest, error) {
	manifestPath := filepath.Join(p.installDir, "addons", addonName, "addon.manifest.yaml")
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("cannot read addon manifest for '%s': %w", addonName, err)
	}
	var m addonManifest
	if err := yaml.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("cannot parse addon manifest for '%s': %w", addonName, err)
	}
	return &m, nil
}

func (p *linuxAddonProvider) Enable(cfg AddonEnableConfig) error {
	slog.Info("[Addon] Enabling addon", "name", cfg.Name, "implementation", cfg.Implementation)

	if err := rejectInfraNodeSelector(cfg.Name, cfg.Params, nil); err != nil {
		return err
	}

	if addon, ok := linuxAddons[cfg.Name]; ok {
		return addon.enable(p, cfg)
	}

	manifestsDir := filepath.Join(p.installDir, "addons", cfg.Name, "manifests")
	if _, err := os.Stat(manifestsDir); err != nil {
		return fmt.Errorf("addon manifests directory not found for '%s': %w", cfg.Name, err)
	}

	// Apply all YAML manifests in the addon's manifests/ directory
	if err := exec.Command("kubectl", "apply", "-f", manifestsDir, "--recursive").Run(); err != nil {
		return fmt.Errorf("kubectl apply failed for addon '%s': %w", cfg.Name, err)
	}

	// Wait for addon pods to be ready (best-effort, 120s timeout)
	slog.Info("[Addon] Waiting for addon pods to be ready", "name", cfg.Name)
	deadline := time.Now().Add(120 * time.Second)
	for time.Now().Before(deadline) {
		output, err := exec.Command("kubectl", "get", "pods", "-A",
			"-l", fmt.Sprintf("app.kubernetes.io/name=%s", cfg.Name),
			"-o", "jsonpath={.items[*].status.conditions[?(@.type=='Ready')].status}").Output()
		if err == nil {
			statuses := strings.Fields(string(output))
			if len(statuses) > 0 {
				allReady := true
				for _, s := range statuses {
					if s != "True" {
						allReady = false
						break
					}
				}
				if allReady {
					slog.Info("[Addon] Addon pods are ready", "name", cfg.Name)
					break
				}
			}
		}
		time.Sleep(3 * time.Second)
	}

	slog.Info("[Addon] Addon enabled", "name", cfg.Name)
	return nil
}

func (p *linuxAddonProvider) Disable(cfg AddonDisableConfig) error {
	slog.Info("[Addon] Disabling addon", "name", cfg.Name, "implementation", cfg.Implementation)

	if addon, ok := linuxAddons[cfg.Name]; ok {
		return addon.disable(p, cfg)
	}

	manifestsDir := filepath.Join(p.installDir, "addons", cfg.Name, "manifests")
	if _, err := os.Stat(manifestsDir); err != nil {
		return fmt.Errorf("addon manifests directory not found for '%s': %w", cfg.Name, err)
	}

	if err := exec.Command("kubectl", "delete", "-f", manifestsDir, "--recursive", "--ignore-not-found").Run(); err != nil {
		return fmt.Errorf("kubectl delete failed for addon '%s': %w", cfg.Name, err)
	}

	slog.Info("[Addon] Addon disabled", "name", cfg.Name)
	return nil
}

func ensureTlsSecret(namespace, secretName, commonName string) error {
	return ensureTlsSecretContext(context.Background(), namespace, secretName, commonName)
}

func ensureTlsSecretContext(ctx context.Context, namespace, secretName, commonName string) error {
	out, err := registryKubectlOutput(ctx, "get", "secret", secretName, "-n", namespace, "--ignore-not-found")
	if err == nil && len(strings.TrimSpace(string(out))) > 0 {
		return nil
	}

	keyFile, err := os.CreateTemp("", "tls-*.key")
	if err != nil {
		return err
	}
	keyPath := keyFile.Name()
	keyFile.Close()
	defer os.Remove(keyPath)

	certFile, err := os.CreateTemp("", "tls-*.crt")
	if err != nil {
		return err
	}
	certPath := certFile.Name()
	certFile.Close()
	defer os.Remove(certPath)

	if err := runLinuxAddonProcess(ctx, false, "openssl", "req", "-x509", "-nodes", "-days", "365",
		"-newkey", "rsa:2048",
		"-keyout", keyPath,
		"-out", certPath,
		"-subj", fmt.Sprintf("/CN=%s", commonName),
	); err != nil {
		slog.Warn("[Addon] openssl req failed", "error", err)
		return err
	}

	kubectlArgs, err := registryKubectlArgs()
	if err != nil {
		return err
	}
	return runLinuxAddonProcess(ctx, false, "kubectl", append(kubectlArgs, "create", "secret", "tls", secretName,
		"-n", namespace,
		fmt.Sprintf("--cert=%s", certPath),
		fmt.Sprintf("--key=%s", keyPath),
	)...)
}

func (p *linuxAddonProvider) enableCertManager(showOutput bool) error {
	if isCertManagerReady() && isCaRootSecretAvailable() {
		return nil
	}

	certManagerFile := filepath.Join(p.installDir, "addons", "common", "manifests", "certmanager", "cert-manager.yaml")
	cmd := exec.Command("kubectl", "apply", "-f", certManagerFile)
	if showOutput {
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
	}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("applying cert-manager manifests: %w", err)
	}

	_ = exec.Command("kubectl", "wait", "--for=condition=Available", "deployment/cert-manager", "-n", "cert-manager", "--timeout=120s").Run()
	_ = exec.Command("kubectl", "wait", "--for=condition=Available", "deployment/cert-manager-cainjector", "-n", "cert-manager", "--timeout=120s").Run()
	_ = exec.Command("kubectl", "wait", "--for=condition=Available", "deployment/cert-manager-webhook", "-n", "cert-manager", "--timeout=120s").Run()

	// Wait for cainjector to populate the validating webhook caBundle
	caDeadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(caDeadline) {
		out, err := exec.Command("kubectl", "get", "validatingwebhookconfiguration", "cert-manager-webhook",
			"-o", "jsonpath={.webhooks[0].clientConfig.caBundle}").Output()
		if err == nil && len(strings.TrimSpace(string(out))) > 100 {
			break
		}
		time.Sleep(2 * time.Second)
	}
	time.Sleep(3 * time.Second)

	caIssuerFile := filepath.Join(p.installDir, "addons", "common", "manifests", "certmanager", "ca-issuer.yaml")
	var applyErr error
	issuerDeadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(issuerDeadline) {
		cmdIssuer := exec.Command("kubectl", "apply", "--request-timeout=10s", "-f", caIssuerFile)
		out, err := cmdIssuer.CombinedOutput()
		if err == nil {
			applyErr = nil
			if showOutput && len(out) > 0 {
				fmt.Print(string(out))
			}
			break
		}
		applyErr = fmt.Errorf("%w: %s", err, string(out))
		time.Sleep(2 * time.Second)
	}
	if applyErr != nil {
		slog.Warn("[Addon] applying ca-issuer returned error", "error", applyErr)
	}

	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		out, err := exec.Command("kubectl", "get", "secret", "ca-issuer-root-secret", "-n", "cert-manager", "--ignore-not-found").Output()
		if err == nil && len(strings.TrimSpace(string(out))) > 0 {
			break
		}
		time.Sleep(2 * time.Second)
	}

	return nil
}

func (p *linuxAddonProvider) disableCertManager() error {
	if p.isAddonEnabledInConfig("security") ||
		p.isAddonEnabledInConfig("ingress", "nginx") ||
		p.isAddonEnabledInConfig("ingress", "traefik") ||
		p.isAddonEnabledInConfig("ingress", "nginx-gw") {
		return nil
	}

	caIssuerFile := filepath.Join(p.installDir, "addons", "common", "manifests", "certmanager", "ca-issuer.yaml")
	_ = exec.Command("kubectl", "delete", "--ignore-not-found", "--timeout=30s", "-f", caIssuerFile).Run()
	certManagerFile := filepath.Join(p.installDir, "addons", "common", "manifests", "certmanager", "cert-manager.yaml")
	_ = exec.Command("kubectl", "delete", "--ignore-not-found", "--timeout=30s", "-f", certManagerFile).Run()
	return nil
}

func isCertManagerReady() bool {
	return isCertManagerReadyContext(context.Background())
}

func isCertManagerReadyContext(ctx context.Context) bool {
	out, err := registryKubectlOutput(ctx, "get", "deployment", "cert-manager", "-n", "cert-manager", "-o", "jsonpath={.status.readyReplicas}")
	return err == nil && strings.TrimSpace(string(out)) != "" && strings.TrimSpace(string(out)) != "0"
}

func isCaRootSecretAvailable() bool {
	out, err := exec.Command("kubectl", "get", "secret", "ca-issuer-root-secret", "-n", "cert-manager", "--ignore-not-found").Output()
	return err == nil && len(strings.TrimSpace(string(out))) > 0
}

func (p *linuxAddonProvider) List(_ AddonListConfig) (*AddonListResult, error) {
	slog.Debug("[Addon] Listing addons")

	addonsDir := filepath.Join(p.installDir, "addons")
	entries, err := os.ReadDir(addonsDir)
	if err != nil {
		return nil, fmt.Errorf("cannot read addons directory: %w", err)
	}

	result := &AddonListResult{}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		manifestPath := filepath.Join(addonsDir, entry.Name(), "addon.manifest.yaml")
		if _, err := os.Stat(manifestPath); err != nil {
			continue // not an addon directory
		}

		m, err := p.loadManifest(entry.Name())
		if err != nil {
			slog.Warn("[Addon] Could not load manifest", "addon", entry.Name(), "error", err)
			continue
		}

		enabled := isAddonDeployed(entry.Name())

		result.Addons = append(result.Addons, AddonInfo{
			Name:        m.Metadata.Name,
			Enabled:     enabled,
			Description: m.Metadata.Description,
		})
	}

	return result, nil
}

func (p *linuxAddonProvider) Status(cfg AddonStatusConfig) (*AddonStatusResult, error) {
	if addon, ok := linuxAddons[cfg.Name]; ok && addon.status != nil {
		return &AddonStatusResult{Addons: []AddonStatusInfo{addon.status(p, cfg)}}, nil
	}

	// Fallback to List for any other addon
	result := &AddonStatusResult{}
	list, err := p.List(AddonListConfig{})
	if err != nil {
		return nil, err
	}
	for _, addon := range list.Addons {
		if cfg.Name != "" && addon.Name != cfg.Name {
			continue
		}
		info := AddonStatusInfo{
			Name:    addon.Name,
			Enabled: addon.Enabled,
		}
		result.Addons = append(result.Addons, info)
	}
	return result, nil
}

// statusWhileEnabled reports the status properties of an addon while setup.json records it as enabled.
func statusWhileEnabled(addonName string, props func(p *linuxAddonProvider) []AddonStatusProp) func(*linuxAddonProvider, AddonStatusConfig) AddonStatusInfo {
	return func(p *linuxAddonProvider, _ AddonStatusConfig) AddonStatusInfo {
		info := AddonStatusInfo{Name: addonName, Enabled: p.isAddonEnabledInConfig(addonName)}
		if info.Enabled {
			info.Props = props(p)
		}
		return info
	}
}

// Export runs Export-Addon.sh, the native Linux counterpart of addons/Export.ps1: it writes the addons
// as an OCI artifact K2s-<version>-addons-<names>.oci.tar into the output directory. Windows images
// cannot be pulled on a Linux host and are skipped.
func (p *linuxAddonProvider) Export(cfg AddonExportConfig) error {
	args := []string{"--output-dir", cfg.OutputDir}
	for _, name := range cfg.Names {
		args = append(args, "--addon", name)
	}
	if cfg.OmitImages {
		args = append(args, "--omit-images")
	}
	if cfg.OmitPackages {
		args = append(args, "--omit-packages")
	}

	slog.Info("[Addon] Exporting addons", "directory", cfg.OutputDir, "names", cfg.Names, "omitImages", cfg.OmitImages, "omitPackages", cfg.OmitPackages)

	return p.runAddonScript("Export-Addon.sh", "addons export", args, cfg.ShowOutput)
}

// Import runs Import-Addon.sh, the native Linux counterpart of addons/Import.ps1: it stages the addons
// of an exported OCI artifact into the addons directory and loads their Linux images into the container
// runtime of this host, or over SSH into the nodes selected with --node/--nodes. Addons are not
// enabled; that is 'k2s addons enable'.
func (p *linuxAddonProvider) Import(cfg AddonImportConfig) error {
	args := []string{"--file", cfg.ArtifactFile, "--config-dir", p.setupConfigDir()}
	for _, name := range cfg.Names {
		args = append(args, "--addon", name)
	}
	for _, omit := range cfg.Omit {
		args = append(args, "--omit", omit)
	}
	if cfg.Nodes != "" {
		args = append(args, "--nodes", cfg.Nodes)
	}
	if cfg.SshPrivateKeyPath != "" {
		args = append(args, "--ssh-key", cfg.SshPrivateKeyPath)
	}

	slog.Info("[Addon] Importing addons", "artifact", cfg.ArtifactFile, "names", cfg.Names, "omit", cfg.Omit, "nodes", cfg.Nodes)

	return p.runAddonScript("Import-Addon.sh", "addons import --node/--nodes", args, cfg.ShowOutput)
}

// addonScriptExitNotSupported is the exit code with which an addon script rejects a request that the
// Linux host cannot serve, e.g. importing images onto a Windows node.
const addonScriptExitNotSupported = 3

// runAddonScript runs an addon script of lib/scripts/linux/debian/host/addon. Its last error line is
// the reason of a failure; the not-supported exit code becomes a NotSupportedError for the operation.
func (p *linuxAddonProvider) runAddonScript(name, operation string, args []string, showOutput bool) error {
	scriptOut := &scriptOutput{next: p.stdWriter}
	script := filepath.Join(p.installDir, "lib", "scripts", "linux", "debian", "host", "addon", name)
	err := bash.NewScript(script).WithArgs(args...).WithShowLogs(showOutput).WithStdWriter(scriptOut).Exec()
	if err == nil {
		return nil
	}

	reason := scriptOut.lastError
	if reason == "" {
		reason = err.Error()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == addonScriptExitNotSupported {
		return NotSupportedError(operation, reason)
	}
	return errors.New(reason)
}

// scriptOutput passes the output of a script on and keeps its last error line, which is the reason a
// failing script reports.
type scriptOutput struct {
	next      output.StreamWriter
	lastError string
}

func (o *scriptOutput) WriteStdOut(message string) {
	if o.next != nil {
		o.next.WriteStdOut(message)
	}
}

func (o *scriptOutput) WriteStdErr(message string) {
	if line := strings.TrimSpace(message); line != "" {
		o.lastError = line
	}
	if o.next != nil {
		o.next.WriteStdErr(message)
	}
}

func (o *scriptOutput) Flush() {
	if o.next != nil {
		o.next.Flush()
	}
}

func (p *linuxAddonProvider) setupConfigDir() string {
	if p.configDir != "" {
		return p.configDir
	}
	return host.K2sConfigDir()
}

const (
	addonApplyTimeout  = 5 * time.Minute
	addonDeleteTimeout = 5 * time.Minute
	addonStatusTimeout = 30 * time.Second
	// addonWaitGrace lets kubectl report its own --timeout before the call is cancelled.
	addonWaitGrace = 15 * time.Second
)

// linuxAddonSystemRunning reports whether the system runs, as 'k2s status' determines it. Tests
// replace it.
var linuxAddonSystemRunning = func(p *linuxAddonProvider) bool {
	state := loadLinuxRunningState(newLinuxRunningStateProbes(p.installDir, p.configDir, p.stdWriter))
	if !state.isRunning {
		slog.Warn("[Addon] The system is not running", "issues", state.issues)
	}
	return state.isRunning
}

// requireRunningSystem refuses to change an addon while the system is not running, as
// Test-SystemAvailability does on a Windows host.
func (p *linuxAddonProvider) requireRunningSystem(showOutput bool) error {
	p.console(showOutput, "Checking cluster status")
	if !linuxAddonSystemRunning(p) {
		return &ProviderFailure{Severity: SeverityWarning, Code: "system-not-running", Message: "K2s is not running. To interact with the system, please start K2s first."}
	}
	return nil
}

// console reports the progress of an addon operation on the console and in the log. With shown
// logs the log entry is already printed.
func (p *linuxAddonProvider) console(showOutput bool, message string) {
	slog.Info("[Addon] " + message)
	if !showOutput {
		p.writeStdOut(message)
	}
}

// addonKubectl runs kubectl for the implementation of an addon and returns its standard output;
// standard error is part of the returned error.
func (p *linuxAddonProvider) addonKubectl(timeout time.Duration, showOutput bool, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	out, err := linuxAddonCommandOutputWithContext(ctx, "kubectl", args...)
	if text := strings.TrimSpace(string(out)); showOutput && text != "" {
		p.writeStdOut(text)
	}
	return string(out), err
}

func (p *linuxAddonProvider) writeStdOut(message string) {
	if p.stdWriter != nil {
		p.stdWriter.WriteStdOut(message)
	}
}

// waitForAddonDeployments waits until the deployments are rolled out. The timeout covers all of them.
func (p *linuxAddonProvider) waitForAddonDeployments(namespace string, timeout time.Duration, showOutput bool, deployments ...string) error {
	deadline := time.Now().Add(timeout)
	for _, deployment := range deployments {
		remaining := max(time.Until(deadline), time.Second)
		kubectlTimeout := fmt.Sprintf("--timeout=%ds", int(math.Ceil(remaining.Seconds())))
		if _, err := p.addonKubectl(remaining+addonWaitGrace, showOutput, "rollout", "status", "deployment/"+deployment, "-n", namespace, kubectlTimeout); err != nil {
			return fmt.Errorf("deployment '%s' in namespace '%s' did not become ready: %w", deployment, namespace, err)
		}
	}
	return nil
}

// addonNamespaceHasPods reports whether an addon is deployed although setup.json does not record it,
// e.g. after it was applied by the generic manifest apply of an earlier version.
func (p *linuxAddonProvider) addonNamespaceHasPods(namespace string) bool {
	out, err := p.addonKubectl(defaultKubeTimeout, false, "get", "pods", "-n", namespace, "-o", "name")
	return err == nil && strings.TrimSpace(out) != ""
}

// writeRenderedAddonManifest writes a rendered manifest to a temporary file for kubectl. The
// returned function removes the file.
func writeRenderedAddonManifest(content []byte) (string, func(), error) {
	file, err := os.CreateTemp("", "k2s-addon-*.yaml")
	if err != nil {
		return "", nil, err
	}
	remove := func() { _ = os.Remove(file.Name()) }
	if _, err := file.Write(content); err != nil {
		_ = file.Close()
		remove()
		return "", nil, err
	}
	if err := file.Close(); err != nil {
		remove()
		return "", nil, err
	}
	return file.Name(), remove, nil
}

func (p *linuxAddonProvider) RunCommand(cfg AddonRunCommandConfig) error {
	params := parsePsParams(cfg.Params)
	if err := rejectInfraNodeSelector(cfg.AddonName, params, cfg.ParameterValues); err != nil {
		return err
	}
	if selector := cfg.ParameterValues["InfraNodeSelector"]; selector != "" {
		params[infraNodeSelectorParam] = selector
	}
	switch cfg.CommandName {
	case "enable":
		return p.Enable(AddonEnableConfig{
			Name:           cfg.AddonName,
			Implementation: cfg.Implementation,
			Params:         params,
			ShowOutput:     cfg.ShowOutput,
		})
	case "disable":
		return p.Disable(AddonDisableConfig{
			Name:           cfg.AddonName,
			Implementation: cfg.Implementation,
			Params:         params,
			ShowOutput:     cfg.ShowOutput,
		})
	default:
		return NotSupportedError(fmt.Sprintf("addon %s", cfg.CommandName),
			fmt.Sprintf("addon '%s' command on Linux hosts is not yet implemented", cfg.CommandName))
	}
}

// rejectInfraNodeSelector fails before any side effect for addons whose Linux implementation does
// not place its workloads yet.
func rejectInfraNodeSelector(addonName string, params, parameterValues map[string]string) error {
	if params[infraNodeSelectorParam] == "" && parameterValues["InfraNodeSelector"] == "" {
		return nil
	}
	if linuxAddons[addonName].infraNodeSelector {
		return nil
	}
	return NotSupportedError("infra-node-selector", fmt.Sprintf(
		"infrastructure node selector placement of addon '%s' is not available on Linux hosts yet; remove --infra-node-selector", addonName))
}

func parsePsParams(params []string) map[string]string {
	m := make(map[string]string)
	for i := 0; i < len(params); i++ {
		p := strings.TrimSpace(params[i])
		if !strings.HasPrefix(p, "-") {
			continue
		}
		p = strings.TrimPrefix(p, "-")

		// Case 1: "-Key Value" (space-separated in single entry)
		if spaceIdx := strings.Index(p, " "); spaceIdx != -1 {
			key := strings.ToLower(strings.TrimSpace(p[:spaceIdx]))
			val := strings.Trim(strings.TrimSpace(p[spaceIdx+1:]), "'\"")
			m[key] = val
			continue
		}

		// Case 2: "-Key:Value"
		if colonIdx := strings.Index(p, ":"); colonIdx != -1 {
			key := strings.ToLower(strings.TrimSpace(p[:colonIdx]))
			val := strings.Trim(strings.TrimSpace(p[colonIdx+1:]), "'\"")
			m[key] = val
			continue
		}

		// Case 3: "-Key" followed by "Value" in next element
		key := strings.ToLower(strings.TrimSpace(p))
		if i+1 < len(params) && !strings.HasPrefix(strings.TrimSpace(params[i+1]), "-") {
			m[key] = strings.Trim(strings.TrimSpace(params[i+1]), "'\"")
			i++
		} else {
			// Case 4: Boolean flag
			m[key] = "true"
		}
	}
	return m
}

func (p *linuxAddonProvider) addAddonToConfig(addonName string, impl ...string) error {
	configDir := p.configDir
	if configDir == "" {
		configDir = host.K2sConfigDir()
	}
	configPath := filepath.Join(configDir, definitions.K2sRuntimeConfigFileName)
	cfgMap, err := kjson.FromFile[map[string]any](configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("loading setup config: %w", err)
	}

	implementation := ""
	if len(impl) > 0 {
		implementation = impl[0]
	}

	var addons []any
	if rawAddons, ok := (*cfgMap)["EnabledAddons"]; ok && rawAddons != nil {
		if list, ok := rawAddons.([]any); ok {
			addons = append(addons, list...)
		}
	}

	exists := false
	for _, a := range addons {
		if m, ok := a.(map[string]any); ok {
			if n, ok := m["Name"].(string); ok && strings.EqualFold(n, addonName) {
				if implementation == "" {
					exists = true
					break
				}
				if im, ok := m["Implementation"].(string); ok && strings.EqualFold(im, implementation) {
					exists = true
					break
				}
			}
		}
	}
	if !exists {
		addons = append(addons, map[string]any{
			"Name":           addonName,
			"Implementation": implementation,
		})
	}

	(*cfgMap)["EnabledAddons"] = addons
	return kjson.ToFile(configPath, cfgMap)
}

func (p *linuxAddonProvider) setAddonOptionInConfig(addonName, implementation, key string, value any) error {
	configDir := p.configDir
	if configDir == "" {
		configDir = host.K2sConfigDir()
	}
	configPath := filepath.Join(configDir, definitions.K2sRuntimeConfigFileName)
	cfgMap, err := kjson.FromFile[map[string]any](configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("loading setup config: %w", err)
	}
	rawAddons, ok := (*cfgMap)["EnabledAddons"].([]any)
	if !ok {
		return fmt.Errorf("setup config has no EnabledAddons list")
	}
	for _, addon := range rawAddons {
		entry, ok := addon.(map[string]any)
		if !ok {
			continue
		}
		name, _ := entry["Name"].(string)
		impl, _ := entry["Implementation"].(string)
		if strings.EqualFold(name, addonName) && strings.EqualFold(impl, implementation) {
			entry[key] = value
			return kjson.ToFile(configPath, cfgMap)
		}
	}
	return fmt.Errorf("enabled addon '%s %s' is missing from setup config", addonName, implementation)
}

func (p *linuxAddonProvider) addonOptionInConfig(addonName, implementation, key string) (any, bool, error) {
	configDir := p.configDir
	if configDir == "" {
		configDir = host.K2sConfigDir()
	}
	configPath := filepath.Join(configDir, definitions.K2sRuntimeConfigFileName)
	cfgMap, err := kjson.FromFile[map[string]any](configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("loading setup config: %w", err)
	}
	rawAddons, ok := (*cfgMap)["EnabledAddons"].([]any)
	if !ok {
		return nil, false, nil
	}
	for _, addon := range rawAddons {
		entry, ok := addon.(map[string]any)
		if !ok {
			continue
		}
		name, _ := entry["Name"].(string)
		impl, _ := entry["Implementation"].(string)
		if strings.EqualFold(name, addonName) && strings.EqualFold(impl, implementation) {
			value, found := entry[key]
			return value, found, nil
		}
	}
	return nil, false, nil
}

func (p *linuxAddonProvider) removeAddonFromConfig(addonName string, impl ...string) error {
	configDir := p.configDir
	if configDir == "" {
		configDir = host.K2sConfigDir()
	}
	configPath := filepath.Join(configDir, definitions.K2sRuntimeConfigFileName)
	cfgMap, err := kjson.FromFile[map[string]any](configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("loading setup config: %w", err)
	}

	implementation := ""
	if len(impl) > 0 {
		implementation = impl[0]
	}

	var addons []any
	if rawAddons, ok := (*cfgMap)["EnabledAddons"]; ok && rawAddons != nil {
		if list, ok := rawAddons.([]any); ok {
			for _, a := range list {
				if m, ok := a.(map[string]any); ok {
					if n, ok := m["Name"].(string); ok && strings.EqualFold(n, addonName) {
						if implementation != "" {
							if im, ok := m["Implementation"].(string); ok && strings.EqualFold(im, implementation) {
								continue
							}
						} else {
							continue
						}
					}
				}
				addons = append(addons, a)
			}
		}
	}

	(*cfgMap)["EnabledAddons"] = addons
	return kjson.ToFile(configPath, cfgMap)
}

// addonInstallIntentsKey is the setup.json list of addon installations that were started but not
// completed, as on a Windows host.
const addonInstallIntentsKey = "AddonPlacementIntents"

// addonInstallIntent returns the entry of an addon installation that was started but not completed.
func (p *linuxAddonProvider) addonInstallIntent(addonName string) (map[string]any, bool) {
	cfgMap, err := kjson.FromFile[map[string]any](filepath.Join(p.setupConfigDir(), definitions.K2sRuntimeConfigFileName))
	if err != nil {
		return nil, false
	}
	intents, _ := (*cfgMap)[addonInstallIntentsKey].([]any)
	for _, raw := range intents {
		if intent, ok := raw.(map[string]any); ok {
			if name, _ := intent["Name"].(string); strings.EqualFold(name, addonName) {
				return intent, true
			}
		}
	}
	return nil, false
}

// setAddonInstallIntent records that the installation of an addon was started; a nil intent
// removes the record again.
func (p *linuxAddonProvider) setAddonInstallIntent(addonName string, intent map[string]any) error {
	configPath := filepath.Join(p.setupConfigDir(), definitions.K2sRuntimeConfigFileName)
	cfgMap, err := kjson.FromFile[map[string]any](configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("loading setup config: %w", err)
	}
	recorded, _ := (*cfgMap)[addonInstallIntentsKey].([]any)
	intents := []any{}
	for _, raw := range recorded {
		if other, ok := raw.(map[string]any); ok {
			if name, _ := other["Name"].(string); strings.EqualFold(name, addonName) {
				continue
			}
		}
		intents = append(intents, raw)
	}
	if intent == nil && len(intents) == len(recorded) {
		return nil
	}
	if intent != nil {
		intents = append(intents, intent)
	}
	if len(intents) == 0 {
		delete(*cfgMap, addonInstallIntentsKey)
	} else {
		(*cfgMap)[addonInstallIntentsKey] = intents
	}
	return kjson.ToFile(configPath, cfgMap)
}

func updateHostsContent(content, hostname, ip string) string {
	lines := strings.Split(content, "\n")
	var newLines []string
	found := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			newLines = append(newLines, line)
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) >= 2 {
			var remaining []string
			hasHost := false
			for _, f := range fields[1:] {
				if f == hostname {
					hasHost = true
				} else {
					remaining = append(remaining, f)
				}
			}
			if hasHost {
				if fields[0] == ip && len(remaining) == 0 {
					found = true
					newLines = append(newLines, line)
					continue
				}
				if len(remaining) > 0 {
					newLines = append(newLines, fmt.Sprintf("%s %s", fields[0], strings.Join(remaining, " ")))
				}
				continue
			}
		}
		newLines = append(newLines, line)
	}
	if !found {
		newLines = append(newLines, fmt.Sprintf("%s %s", ip, hostname))
	}
	return strings.Join(newLines, "\n")
}

func removeHostsContent(content, hostname string) string {
	lines := strings.Split(content, "\n")
	var newLines []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			newLines = append(newLines, line)
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) >= 2 {
			var remaining []string
			hasHost := false
			for _, f := range fields[1:] {
				if f == hostname {
					hasHost = true
				} else {
					remaining = append(remaining, f)
				}
			}
			if hasHost {
				if len(remaining) > 0 {
					newLines = append(newLines, fmt.Sprintf("%s %s", fields[0], strings.Join(remaining, " ")))
				}
				continue
			}
		}
		newLines = append(newLines, line)
	}
	return strings.Join(newLines, "\n")
}

func setHostEntry(hostname, ip string) {
	setHostEntryContext(context.Background(), hostname, ip)
}

func setHostEntryContext(ctx context.Context, hostname, ip string) {
	content, err := os.ReadFile("/etc/hosts")
	if err != nil {
		return
	}
	newContent := updateHostsContent(string(content), hostname, ip)
	if err := os.WriteFile("/etc/hosts", []byte(newContent), 0o644); err != nil {
		_ = runLinuxAddonProcess(ctx, false, "sudo", "sh", "-c", fmt.Sprintf("printf '%%s\n' %q > /etc/hosts", newContent))
	}
}

func removeHostEntry(hostname string) {
	content, err := os.ReadFile("/etc/hosts")
	if err != nil {
		return
	}
	newContent := removeHostsContent(string(content), hostname)
	if err := os.WriteFile("/etc/hosts", []byte(newContent), 0o644); err != nil {
		cmd := exec.Command("sudo", "sh", "-c", fmt.Sprintf("printf '%%s\n' %q > /etc/hosts", newContent))
		_ = cmd.Run()
	}
}

func getNodeIP() string {
	return getNodeIPContext(context.Background())
}

func getNodeIPContext(ctx context.Context) string {
	out, err := registryKubectlOutput(ctx, "get", "nodes", "-o", "jsonpath={.items[0].status.addresses[?(@.type==\"InternalIP\")].address}")
	if err == nil && len(strings.TrimSpace(string(out))) > 0 {
		return strings.TrimSpace(string(out))
	}
	return "127.0.0.1"
}

func (p *linuxAddonProvider) isAddonEnabledInConfig(addonName string, impl ...string) bool {
	configDir := p.configDir
	if configDir == "" {
		configDir = host.K2sConfigDir()
	}
	configPath := filepath.Join(configDir, definitions.K2sRuntimeConfigFileName)
	cfgMap, err := kjson.FromFile[map[string]any](configPath)
	if err != nil {
		return false
	}
	if rawAddons, ok := (*cfgMap)["EnabledAddons"]; ok && rawAddons != nil {
		if list, ok := rawAddons.([]any); ok {
			for _, a := range list {
				if m, ok := a.(map[string]any); ok {
					if n, ok := m["Name"].(string); ok && strings.EqualFold(n, addonName) {
						if len(impl) > 0 && impl[0] != "" {
							if im, ok := m["Implementation"].(string); ok && !strings.EqualFold(im, impl[0]) {
								continue
							}
						}
						return true
					}
				}
			}
		}
	}
	return false
}

// isAddonDeployed checks if an addon has any pods deployed in the cluster.
func isAddonDeployed(addonName string) bool {
	return isAddonDeployedWithKubeconfig(addonName, "")
}

func isAddonDeployedWithKubeconfig(addonName, kubeconfig string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), defaultKubeTimeout)
	defer cancel()

	kubectlCmd := func(args ...string) *exec.Cmd {
		if kubeconfig != "" {
			args = append([]string{"--kubeconfig", kubeconfig}, args...)
		}
		return exec.CommandContext(ctx, "kubectl", args...)
	}

	namespaces := []string{addonName}
	if addonName == "ingress" {
		namespaces = append(namespaces, "ingress-nginx", "ingress-traefik", "nginx-gw")
	}

	for _, ns := range namespaces {
		output, err := kubectlCmd("get", "pods", "-n", ns,
			"-o", "jsonpath={.items}").Output()
		if err == nil && len(strings.TrimSpace(string(output))) > 2 {
			return true
		}
	}

	output, err := kubectlCmd("get", "pods", "-A",
		"-l", fmt.Sprintf("app.kubernetes.io/name=%s", addonName),
		"-o", "jsonpath={.items}").Output()
	if err == nil && len(strings.TrimSpace(string(output))) > 2 {
		return true
	}

	output, err = kubectlCmd("get", "pods", "-A",
		"-l", fmt.Sprintf("app=%s", addonName),
		"-o", "jsonpath={.items}").Output()
	if err == nil && len(strings.TrimSpace(string(output))) > 2 {
		return true
	}

	return false
}
