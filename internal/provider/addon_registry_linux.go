// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/k2s-project/k2s/internal/definitions"
	"github.com/k2s-project/k2s/internal/host"
	kjson "github.com/k2s-project/k2s/internal/json"
	"github.com/k2s-project/k2s/internal/providers/bash"
)

const (
	addRegistryScript    = "Add-Registry.sh"
	removeRegistryScript = "Remove-Registry.sh"

	registryReachableTimeout  = 2 * time.Minute
	registryReachableInterval = 2 * time.Second
)

// registryReachableHost returns the host the registry answers on, through the ingress or its
// NodePort. Tests replace it.
var registryReachableHost = func() (string, bool) {
	client := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		Timeout:   5 * time.Second,
	}
	for _, u := range []string{"https://k2s.registry.local/v2/", "http://k2s.registry.local:30500/v2/", "http://127.0.0.1:30500/v2/"} {
		resp, err := client.Get(u)
		if err != nil {
			continue
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusUnauthorized {
			return strings.TrimPrefix(strings.TrimPrefix(strings.TrimSuffix(u, "/v2/"), "http://"), "https://"), true
		}
	}
	return "", false
}

// waitForRegistryReachable waits until the registry answers the way 'k2s addons status registry'
// checks it. An ingress controller needs a moment until it serves a route that was just applied.
func waitForRegistryReachable(ctx context.Context, timeout, interval time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if _, reachable := registryReachableHost(); reachable {
			return true
		}
		if time.Now().Add(interval).After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(interval):
		}
	}
}

func (p *linuxAddonProvider) enableRegistry(cfg AddonEnableConfig) error {
	unlock, err := lockRegistryAddonOperation()
	if err != nil {
		return err
	}
	defer unlock()
	return p.enableRegistryWithOptionsContext(context.Background(), cfg, false)
}

func (p *linuxAddonProvider) enableRegistryForRestore(ctx context.Context, cfg AddonEnableConfig) error {
	return p.enableRegistryWithOptionsContext(ctx, cfg, true)
}

func (p *linuxAddonProvider) enableRegistryWithOptionsContext(ctx context.Context, cfg AddonEnableConfig, deferRollout bool) error {
	if p.isAddonEnabledInConfig("registry") {
		return fmt.Errorf("addon 'registry' is already enabled, nothing to do")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	ingressType := cfg.Params["ingress"]
	if ingressType != "" && ingressType != "none" {
		if ingressType != "nginx" && ingressType != "traefik" && ingressType != "nginx-gw" {
			return fmt.Errorf("ingress implementation '%s' is not supported", ingressType)
		}
		if !p.isAddonEnabledInConfig("ingress", ingressType) {
			if err := p.enableIngressLocked(AddonEnableConfig{Name: "ingress", Implementation: ingressType, ShowOutput: cfg.ShowOutput}); err != nil {
				return fmt.Errorf("auto-enabling ingress %s for registry failed: %w", ingressType, err)
			}
		}
	}

	// 1. Create storage directory on host
	if err := runLinuxAddonProcess(ctx, cfg.ShowOutput, "sudo", "mkdir", "-p", "/registry", "/registry/auth", "/registry/repository"); err != nil {
		return fmt.Errorf("creating registry storage directory failed: %w", err)
	}

	// 2. Create registry namespace
	_ = runLinuxAddonProcess(ctx, cfg.ShowOutput, "kubectl", "create", "namespace", "registry")

	// 3. Render registry manifests to a temporary directory without modifying installDir
	registryManifestsDir := filepath.Join(p.installDir, "addons", "registry", "manifests", "registry")
	tmpManifestsDir, err := os.MkdirTemp("", "k2s-registry-manifests-*")
	if err != nil {
		return fmt.Errorf("creating temp directory for registry manifests: %w", err)
	}
	defer os.RemoveAll(tmpManifestsDir)

	entries, err := os.ReadDir(registryManifestsDir)
	if err != nil {
		return fmt.Errorf("reading registry manifests dir: %w", err)
	}
	storageNode := getNodeName()
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		srcPath := filepath.Join(registryManifestsDir, entry.Name())
		dstPath := filepath.Join(tmpManifestsDir, entry.Name())
		data, err := os.ReadFile(srcPath)
		if err != nil {
			return fmt.Errorf("reading %s: %w", entry.Name(), err)
		}
		if entry.Name() == "persistent-volume.yaml" {
			data = []byte(strings.Replace(string(data), "__STORAGE_NODE__", storageNode, 1))
		}
		if deferRollout && entry.Name() == "statefulset.yaml" {
			data = []byte(strings.Replace(string(data), "replicas: 1", "replicas: 0", 1))
		}
		if err := os.WriteFile(dstPath, data, 0o644); err != nil {
			return fmt.Errorf("writing rendered %s: %w", entry.Name(), err)
		}
	}

	// 4. Apply registry kustomize manifests from temp directory
	if err := runLinuxAddonProcess(ctx, cfg.ShowOutput, "kubectl", "apply", "-k", tmpManifestsDir); err != nil {
		return fmt.Errorf("kubectl apply -k registry failed: %w", err)
	}

	if !deferRollout {
		// 5. Wait for registry statefulset rollout
		if err := runLinuxAddonProcess(ctx, cfg.ShowOutput, "kubectl", "rollout", "status", "statefulset/registry", "-n", "registry", "--timeout=180s"); err != nil {
			return fmt.Errorf("registry rollout failed: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// 6. Ensure /etc/hosts has k2s.registry.local pointing to node IP
	nodeIP := getNodeIPContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if nodeIP != "" && nodeIP != "127.0.0.1" {
		setHostEntryContext(ctx, "k2s.registry.local", nodeIP)
	} else {
		setHostEntryContext(ctx, "k2s.registry.local", "127.0.0.1")
	}

	// 7. Update setup.json and configure ingress / nodeport
	_ = p.addAddonToConfig("registry", "")
	if err := p.updateRegistryIngressContext(ctx); err != nil {
		return err
	}

	// 8. Without replicas, as for a restore, there is nothing to reach yet
	if !deferRollout && !waitForRegistryReachable(ctx, registryReachableTimeout, registryReachableInterval) {
		if err := ctx.Err(); err != nil {
			return err
		}
		p.console(cfg.ShowOutput, fmt.Sprintf("WARNING: The registry did not become reachable within %s. Check it with 'k2s addons status registry'.", registryReachableTimeout))
	}

	return nil
}

func (p *linuxAddonProvider) disableRegistry(cfg AddonDisableConfig) error {
	unlock, err := lockRegistryAddonOperation()
	if err != nil {
		return err
	}
	defer unlock()
	return p.disableRegistryLocked(cfg)
}

func (p *linuxAddonProvider) disableRegistryLocked(cfg AddonDisableConfig) error {
	if !p.isAddonEnabledInConfig("registry") && !isAddonDeployed("registry") {
		return fmt.Errorf("addon 'registry' is already disabled, nothing to do")
	}

	// Delete ingress manifests for all 3 controllers + nodeport
	_ = exec.Command("kubectl", "delete", "-k", filepath.Join(p.installDir, "addons", "registry", "manifests", "ingress-nginx"), "--ignore-not-found").Run()
	_ = exec.Command("kubectl", "delete", "-k", filepath.Join(p.installDir, "addons", "registry", "manifests", "ingress-traefik"), "--ignore-not-found").Run()
	_ = exec.Command("kubectl", "delete", "-k", filepath.Join(p.installDir, "addons", "registry", "manifests", "ingress-nginx-gw"), "--ignore-not-found").Run()
	_ = exec.Command("kubectl", "delete", "-f", filepath.Join(p.installDir, "addons", "registry", "manifests", "registry", "service-nodeport.yaml"), "--ignore-not-found").Run()

	registryManifestsDir := filepath.Join(p.installDir, "addons", "registry", "manifests", "registry")
	_ = exec.Command("kubectl", "delete", "-k", registryManifestsDir, "--ignore-not-found").Run()
	_ = exec.Command("kubectl", "delete", "namespace", "registry", "--ignore-not-found").Run()

	if cfg.Params != nil && (cfg.Params["deleteimages"] == "true" || cfg.Params["delete-images"] == "true" || cfg.Params["d"] == "true") {
		_ = exec.Command("sudo", "rm", "-rf", "/registry").Run()
	}

	// Remove host entry from /etc/hosts
	removeHostEntry("k2s.registry.local")

	// Remove registries via Remove-Registry.sh
	if _, err := os.Stat(p.registryScript(removeRegistryScript)); err == nil {
		p.runRegistryScript(removeRegistryScript, "--registry", "k2s.registry.local:30500")
		p.runRegistryScript(removeRegistryScript, "--registry", "k2s.registry.local")
	}

	// Update setup.json
	_ = p.removeAddonFromConfig("registry", "")
	_ = p.removeRegistryFromConfig("k2s.registry.local:30500")
	_ = p.removeRegistryFromConfig("k2s.registry.local")

	return nil
}

func (p *linuxAddonProvider) registryScript(name string) string {
	return filepath.Join(p.installDir, "lib", "scripts", "linux", "debian", "host", "image", "registry", name)
}

// runRegistryScript is best-effort: the script logs to the K2s log file itself, so only the failure is noted here.
func (p *linuxAddonProvider) runRegistryScript(name string, args ...string) {
	if err := bash.NewScript(p.registryScript(name)).WithArgs(args...).Exec(); err != nil {
		slog.Warn("[Addon] Registry script failed", "script", name, "error", err)
	}
}

func (p *linuxAddonProvider) updateRegistryIngress() error {
	return p.updateRegistryIngressContext(context.Background())
}

func (p *linuxAddonProvider) updateRegistryIngressContext(ctx context.Context) error {
	if !p.isAddonEnabledInConfig("registry") && !isAddonDeployed("registry") {
		return nil
	}
	run := func(args ...string) error {
		return runLinuxAddonProcess(ctx, false, "kubectl", args...)
	}
	script := func(name string, args ...string) error {
		err := runLinuxAddonProcess(ctx, false, "bash", append([]string{p.registryScript(name)}, args...)...)
		if err != nil {
			slog.Warn("[Addon] Registry script failed", "script", name, "error", err)
		}
		return err
	}

	if p.isAddonEnabledInConfig("ingress", "nginx") {
		_ = run("delete", "-k", filepath.Join(p.installDir, "addons", "registry", "manifests", "ingress-traefik"), "--ignore-not-found")
		_ = run("delete", "-k", filepath.Join(p.installDir, "addons", "registry", "manifests", "ingress-nginx-gw"), "--ignore-not-found")
		_ = run("delete", "-f", filepath.Join(p.installDir, "addons", "registry", "manifests", "registry", "service-nodeport.yaml"), "--ignore-not-found")

		_ = run("apply", "-k", filepath.Join(p.installDir, "addons", "registry", "manifests", "ingress-nginx"))

		_ = script(removeRegistryScript, "--registry", "k2s.registry.local:30500")
		_ = script(addRegistryScript, "--registry", "k2s.registry.local", "--plain-http")

		_ = p.removeRegistryFromConfig("k2s.registry.local:30500")
		_ = p.addRegistryToConfig("k2s.registry.local")
	} else if p.isAddonEnabledInConfig("ingress", "traefik") {
		_ = run("delete", "-k", filepath.Join(p.installDir, "addons", "registry", "manifests", "ingress-nginx"), "--ignore-not-found")
		_ = run("delete", "-k", filepath.Join(p.installDir, "addons", "registry", "manifests", "ingress-nginx-gw"), "--ignore-not-found")
		_ = run("delete", "-f", filepath.Join(p.installDir, "addons", "registry", "manifests", "registry", "service-nodeport.yaml"), "--ignore-not-found")

		_ = run("apply", "-k", filepath.Join(p.installDir, "addons", "registry", "manifests", "ingress-traefik"))

		_ = script(removeRegistryScript, "--registry", "k2s.registry.local:30500")
		_ = script(addRegistryScript, "--registry", "k2s.registry.local", "--plain-http")

		_ = p.removeRegistryFromConfig("k2s.registry.local:30500")
		_ = p.addRegistryToConfig("k2s.registry.local")
	} else if p.isAddonEnabledInConfig("ingress", "nginx-gw") {
		_ = run("delete", "-k", filepath.Join(p.installDir, "addons", "registry", "manifests", "ingress-nginx"), "--ignore-not-found")
		_ = run("delete", "-k", filepath.Join(p.installDir, "addons", "registry", "manifests", "ingress-traefik"), "--ignore-not-found")
		_ = run("delete", "-f", filepath.Join(p.installDir, "addons", "registry", "manifests", "registry", "service-nodeport.yaml"), "--ignore-not-found")

		_ = ensureTlsSecretContext(ctx, "nginx-gw", "k2s-registry-local-tls", "k2s.registry.local")
		certFile := filepath.Join(p.installDir, "addons", "registry", "manifests", "ingress-nginx-gw", "k2s-registry-local-tls-certificate.yaml")
		if isCertManagerReadyContext(ctx) {
			_ = run("apply", "-f", certFile)
		}

		_ = run("apply", "-k", filepath.Join(p.installDir, "addons", "registry", "manifests", "ingress-nginx-gw"))

		_ = script(removeRegistryScript, "--registry", "k2s.registry.local:30500")
		_ = script(addRegistryScript, "--registry", "k2s.registry.local", "--plain-http")

		_ = p.removeRegistryFromConfig("k2s.registry.local:30500")
		_ = p.addRegistryToConfig("k2s.registry.local")
	} else {
		_ = run("delete", "-k", filepath.Join(p.installDir, "addons", "registry", "manifests", "ingress-nginx"), "--ignore-not-found")
		_ = run("delete", "-k", filepath.Join(p.installDir, "addons", "registry", "manifests", "ingress-traefik"), "--ignore-not-found")
		_ = run("delete", "-k", filepath.Join(p.installDir, "addons", "registry", "manifests", "ingress-nginx-gw"), "--ignore-not-found")

		_ = run("apply", "-f", filepath.Join(p.installDir, "addons", "registry", "manifests", "registry", "service-nodeport.yaml"))

		_ = script(removeRegistryScript, "--registry", "k2s.registry.local")
		_ = script(addRegistryScript, "--registry", "k2s.registry.local:30500", "--plain-http")

		_ = p.removeRegistryFromConfig("k2s.registry.local")
		_ = p.addRegistryToConfig("k2s.registry.local:30500")
	}
	return ctx.Err()
}

func (p *linuxAddonProvider) registryStatus(_ AddonStatusConfig) AddonStatusInfo {
	enabled := p.isAddonEnabledInConfig("registry")
	info := AddonStatusInfo{
		Name:    "registry",
		Enabled: enabled,
	}

	if enabled {
		podRunning := false
		out, err := exec.Command("kubectl", "get", "statefulset", "registry", "-n", "registry", "-o", "jsonpath={.status.readyReplicas}").Output()
		if err == nil && strings.TrimSpace(string(out)) != "" && strings.TrimSpace(string(out)) != "0" {
			podRunning = true
		}
		msgPod := "The registry pod is not working"
		if podRunning {
			msgPod = "The registry pod is working"
		}
		info.Props = append(info.Props, AddonStatusProp{
			Name:    "IsRegistryPodRunning",
			Value:   podRunning,
			Okay:    &podRunning,
			Message: &msgPod,
		})

		regHost, reachable := registryReachableHost()
		msgReach := "The registry is not reachable"
		if reachable {
			msgReach = fmt.Sprintf("The registry '%s' is reachable", regHost)
		}
		info.Props = append(info.Props, AddonStatusProp{
			Name:    "IsRegistryReachable",
			Value:   reachable,
			Okay:    &reachable,
			Message: &msgReach,
		})
	}
	return info
}

func (p *linuxAddonProvider) addRegistryToConfig(registry string) error {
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

	var registries []any
	if rawRegs, ok := (*cfgMap)["Registries"]; ok && rawRegs != nil {
		if list, ok := rawRegs.([]any); ok {
			registries = append(registries, list...)
		}
	}

	exists := false
	for _, r := range registries {
		if s, ok := r.(string); ok && s == registry {
			exists = true
			break
		}
	}
	if !exists {
		registries = append(registries, registry)
	}

	(*cfgMap)["Registries"] = registries
	return kjson.ToFile(configPath, cfgMap)
}

func (p *linuxAddonProvider) removeRegistryFromConfig(registry string) error {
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

	var registries []any
	if rawRegs, ok := (*cfgMap)["Registries"]; ok && rawRegs != nil {
		if list, ok := rawRegs.([]any); ok {
			for _, r := range list {
				if s, ok := r.(string); ok && s == registry {
					continue
				}
				registries = append(registries, r)
			}
		}
	}

	(*cfgMap)["Registries"] = registries
	return kjson.ToFile(configPath, cfgMap)
}
