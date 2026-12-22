// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func (p *linuxAddonProvider) enableIngress(cfg AddonEnableConfig) error {
	unlock, err := lockRegistryAddonOperation()
	if err != nil {
		return err
	}
	defer unlock()
	return p.enableIngressLocked(cfg)
}

func (p *linuxAddonProvider) enableIngressLocked(cfg AddonEnableConfig) error {
	impl := cfg.Implementation
	if impl == "" {
		impl = "nginx"
	}

	// 1. Conflict checks
	if p.isAddonEnabledInConfig("ingress", impl) {
		return fmt.Errorf("addon 'ingress %s' is already enabled, nothing to do", impl)
	}
	for _, other := range []string{"nginx", "traefik", "nginx-gw"} {
		if other != impl && p.isAddonEnabledInConfig("ingress", other) {
			return fmt.Errorf("addon 'ingress %s' is enabled. Disable it first to avoid port conflicts", other)
		}
	}
	if p.isAddonEnabledInConfig("gateway-api") {
		return fmt.Errorf("addon 'gateway-api' is enabled. Disable it first to avoid port conflicts")
	}

	omitCertMgr := cfg.Params != nil && (cfg.Params["omitcertmgr"] == "true" || cfg.Params["omit-cert-mgr"] == "true")
	if !omitCertMgr {
		_ = p.enableCertManager(cfg.ShowOutput)
	} else {
		if impl == "nginx-gw" {
			fmt.Println("[ingress nginx-gw] WARNING: cert-manager omitted. TLS certificates must be provided manually for HTTPS to function.")
		} else {
			fmt.Printf("[ingress %s] Skipping cert-manager installation (--omitCertMgr)\n", impl)
		}
	}

	nodeIP := getNodeIP()
	if nodeIP == "" {
		nodeIP = "127.0.0.1"
	}

	switch impl {
	case "nginx":
		_ = exec.Command("kubectl", "create", "namespace", "ingress-nginx").Run()
		manifestFile := filepath.Join(p.installDir, "addons", "ingress", "nginx", "manifests", "ingress-nginx.yaml")
		cmd := exec.Command("kubectl", "apply", "-f", manifestFile)
		if cfg.ShowOutput {
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
		}
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("kubectl apply ingress-nginx failed: %w", err)
		}

		if nodeIP != "127.0.0.1" {
			patchJson := fmt.Sprintf(`{"spec":{"externalIPs":["%s"]}}`, nodeIP)
			_ = exec.Command("kubectl", "patch", "svc", "ingress-nginx-controller", "-n", "ingress-nginx", "-p", patchJson).Run()
		}

		rolloutCmd := exec.Command("kubectl", "rollout", "status", "deployment/ingress-nginx-controller", "-n", "ingress-nginx", "--timeout=180s")
		if cfg.ShowOutput {
			rolloutCmd.Stdout = os.Stdout
			rolloutCmd.Stderr = os.Stderr
		}
		if err := rolloutCmd.Run(); err != nil {
			return fmt.Errorf("ingress controller rollout failed: %w", err)
		}

		clusterLocal := filepath.Join(p.installDir, "addons", "ingress", "nginx", "manifests", "cluster-local-ingress.yaml")
		if _, err := os.Stat(clusterLocal); err == nil {
			_ = exec.Command("kubectl", "apply", "-f", clusterLocal).Run()
		}

	case "traefik":
		if err := p.ensureGatewayApiCrds(); err != nil {
			slog.Warn("[Addon] ensuring gateway-api crds returned error", "error", err)
		}

		_ = exec.Command("kubectl", "create", "namespace", "ingress-traefik").Run()

		traefikManifestsDir := filepath.Join(p.installDir, "addons", "ingress", "traefik", "manifests")
		cmd := exec.Command("kubectl", "apply", "-k", traefikManifestsDir)
		if cfg.ShowOutput {
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
		}
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("kubectl apply traefik manifests failed: %w", err)
		}

		if nodeIP != "127.0.0.1" {
			patchSvcJson := fmt.Sprintf(`{"spec":{"externalIPs":["%s"]}}`, nodeIP)
			_ = exec.Command("kubectl", "patch", "svc", "traefik", "-n", "ingress-traefik", "-p", patchSvcJson).Run()

			patchDepJson := fmt.Sprintf(`[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--providers.kubernetesIngress.ingressEndpoint"},{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--providers.kubernetesIngress.ingressEndpoint.ip=%s"}]`, nodeIP)
			_ = exec.Command("kubectl", "patch", "deployment", "traefik", "-n", "ingress-traefik", "--type=json", "-p", patchDepJson).Run()
		}

		rolloutCmd := exec.Command("kubectl", "rollout", "status", "deployment/traefik", "-n", "ingress-traefik", "--timeout=180s")
		if cfg.ShowOutput {
			rolloutCmd.Stdout = os.Stdout
			rolloutCmd.Stderr = os.Stderr
		}
		if err := rolloutCmd.Run(); err != nil {
			return fmt.Errorf("traefik rollout failed: %w", err)
		}

		clusterLocal := filepath.Join(p.installDir, "addons", "ingress", "traefik", "manifests", "cluster-local-ingress.yaml")
		if _, err := os.Stat(clusterLocal); err == nil {
			_ = exec.Command("kubectl", "apply", "-f", clusterLocal).Run()
		}

	case "nginx-gw":
		if err := p.ensureGatewayApiCrds(); err != nil {
			slog.Warn("[Addon] ensuring gateway-api crds returned error", "error", err)
		}

		ngfCrdsDir := filepath.Join(p.installDir, "addons", "ingress", "nginx-gw", "manifests", "crds")
		var crdErr error
		for attempt := 0; attempt < 3; attempt++ {
			cmdCrds := exec.Command("kubectl", "apply", "--server-side", "--force-conflicts", "--request-timeout=30s", "-f", ngfCrdsDir)
			if cfg.ShowOutput {
				cmdCrds.Stdout = os.Stdout
				cmdCrds.Stderr = os.Stderr
			}
			if err := cmdCrds.Run(); err == nil {
				crdErr = nil
				break
			} else {
				crdErr = err
				time.Sleep(2 * time.Second)
			}
		}
		if crdErr != nil {
			return fmt.Errorf("applying nginx-gw crds failed: %w", crdErr)
		}
		_ = exec.Command("kubectl", "wait", "--for=condition=Established", "crd/nginxproxies.gateway.nginx.org", "--timeout=60s").Run()

		_ = exec.Command("kubectl", "create", "namespace", "nginx-gw").Run()

		ngfManifestsDir := filepath.Join(p.installDir, "addons", "ingress", "nginx-gw", "manifests")
		cmd := exec.Command("kubectl", "apply", "-k", ngfManifestsDir)
		if cfg.ShowOutput {
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
		}
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("kubectl apply nginx-gw manifests failed: %w", err)
		}

		proxyTmpl := filepath.Join(p.installDir, "addons", "ingress", "nginx-gw", "manifests", "nginxproxy.yaml")
		proxyBytes, err := os.ReadFile(proxyTmpl)
		if err == nil {
			renderedProxy := strings.ReplaceAll(string(proxyBytes), "__CONTROL_PLANE_IP__", nodeIP)
			applyProxyCmd := exec.Command("kubectl", "apply", "--server-side", "--force-conflicts", "-f", "-")
			applyProxyCmd.Stdin = strings.NewReader(renderedProxy)
			if err := applyProxyCmd.Run(); err != nil {
				slog.Warn("[Addon] applying nginxproxy.yaml returned error", "error", err)
			}
		}

		rolloutCmd := exec.Command("kubectl", "rollout", "status", "deployment/nginx-gw-controller", "-n", "nginx-gw", "--timeout=180s")
		if cfg.ShowOutput {
			rolloutCmd.Stdout = os.Stdout
			rolloutCmd.Stderr = os.Stderr
		}
		if err := rolloutCmd.Run(); err != nil {
			return fmt.Errorf("nginx-gw rollout failed: %w", err)
		}

		_ = ensureTlsSecret("nginx-gw", "k2s-cluster-local-tls", "k2s.cluster.local")
		_ = ensureTlsSecret("nginx-gw", "k2s-registry-local-tls", "k2s.registry.local")

		if !omitCertMgr {
			certFile := filepath.Join(p.installDir, "addons", "ingress", "nginx-gw", "manifests", "k2s-cluster-local-tls-certificate.yaml")
			_ = exec.Command("kubectl", "apply", "-f", certFile).Run()
		}

		clusterLocal := filepath.Join(p.installDir, "addons", "ingress", "nginx-gw", "manifests", "cluster-local-nginx-gw.yaml")
		if _, err := os.Stat(clusterLocal); err == nil {
			_ = exec.Command("kubectl", "apply", "--server-side", "--force-conflicts", "-f", clusterLocal).Run()
		}

	default:
		return fmt.Errorf("ingress implementation '%s' is not supported", impl)
	}

	setHostEntry("k2s.cluster.local", nodeIP)
	configureClusterLocalDns()
	if err := p.addAddonToConfig("ingress", impl); err != nil {
		return err
	}
	if err := p.setAddonOptionInConfig("ingress", impl, "OmitCertMgr", omitCertMgr); err != nil {
		return err
	}
	_ = p.updateRegistryIngress()

	return nil
}

func (p *linuxAddonProvider) disableIngress(cfg AddonDisableConfig) error {
	unlock, err := lockRegistryAddonOperation()
	if err != nil {
		return err
	}
	defer unlock()
	return p.disableIngressLocked(cfg)
}

func (p *linuxAddonProvider) disableIngressLocked(cfg AddonDisableConfig) error {
	impl := cfg.Implementation
	if impl == "" {
		impl = "nginx"
	}

	nsName := "ingress-nginx"
	switch impl {
	case "traefik":
		nsName = "ingress-traefik"
	case "nginx-gw":
		nsName = "nginx-gw"
	}

	if !p.isAddonEnabledInConfig("ingress", impl) && !isAddonDeployed(nsName) {
		return fmt.Errorf("addon 'ingress %s' is already disabled, nothing to do", impl)
	}

	removeHostEntry("k2s.cluster.local")

	switch impl {
	case "nginx":
		clusterLocal := filepath.Join(p.installDir, "addons", "ingress", "nginx", "manifests", "cluster-local-ingress.yaml")
		_ = exec.Command("kubectl", "delete", "-f", clusterLocal, "--ignore-not-found").Run()
		manifestFile := filepath.Join(p.installDir, "addons", "ingress", "nginx", "manifests", "ingress-nginx.yaml")
		_ = exec.Command("kubectl", "delete", "-f", manifestFile, "--ignore-not-found").Run()
		_ = exec.Command("kubectl", "delete", "namespace", "ingress-nginx", "--ignore-not-found").Run()

	case "traefik":
		clusterLocal := filepath.Join(p.installDir, "addons", "ingress", "traefik", "manifests", "cluster-local-ingress.yaml")
		_ = exec.Command("kubectl", "delete", "-f", clusterLocal, "--ignore-not-found").Run()
		traefikManifestsDir := filepath.Join(p.installDir, "addons", "ingress", "traefik", "manifests")
		_ = exec.Command("kubectl", "delete", "-k", traefikManifestsDir, "--ignore-not-found").Run()
		_ = exec.Command("kubectl", "delete", "namespace", "ingress-traefik", "--ignore-not-found").Run()
		_ = p.deleteGatewayApiCrds()

	case "nginx-gw":
		clusterLocal := filepath.Join(p.installDir, "addons", "ingress", "nginx-gw", "manifests", "cluster-local-nginx-gw.yaml")
		_ = exec.Command("kubectl", "delete", "-f", clusterLocal, "--ignore-not-found").Run()
		certFile := filepath.Join(p.installDir, "addons", "ingress", "nginx-gw", "manifests", "k2s-cluster-local-tls-certificate.yaml")
		_ = exec.Command("kubectl", "delete", "-f", certFile, "--ignore-not-found").Run()
		ngfManifestsDir := filepath.Join(p.installDir, "addons", "ingress", "nginx-gw", "manifests")
		_ = exec.Command("kubectl", "delete", "-k", ngfManifestsDir, "--ignore-not-found").Run()
		ngfCrdsDir := filepath.Join(p.installDir, "addons", "ingress", "nginx-gw", "manifests", "crds")
		_ = exec.Command("kubectl", "delete", "-f", ngfCrdsDir, "--ignore-not-found").Run()
		_ = exec.Command("kubectl", "delete", "namespace", "nginx-gw", "--ignore-not-found").Run()
		_ = p.deleteGatewayApiCrds()
	}

	_ = p.removeAddonFromConfig("ingress", impl)
	_ = p.disableCertManager()
	_ = p.updateRegistryIngress()

	return nil
}

func (p *linuxAddonProvider) ensureGatewayApiCrds() error {
	crdFile := filepath.Join(p.installDir, "addons", "common", "manifests", "crds", "gateway-crds", "gateway-api-v1.4.1.yaml")
	var applyErr error
	for attempt := 0; attempt < 3; attempt++ {
		cmd := exec.Command("kubectl", "apply", "--server-side", "--force-conflicts", "--request-timeout=30s", "-f", crdFile)
		if err := cmd.Run(); err == nil {
			applyErr = nil
			break
		} else {
			applyErr = err
			time.Sleep(2 * time.Second)
		}
	}
	if applyErr != nil {
		return fmt.Errorf("applying gateway-api crds: %w", applyErr)
	}
	waitCmd := exec.Command("kubectl", "wait", "--for=condition=Established", "crd/gateways.gateway.networking.k8s.io", "--timeout=60s")
	_ = waitCmd.Run()
	return nil
}

func (p *linuxAddonProvider) deleteGatewayApiCrds() error {
	if p.isAddonEnabledInConfig("ingress", "traefik") ||
		p.isAddonEnabledInConfig("ingress", "nginx-gw") ||
		p.isAddonEnabledInConfig("gateway-api") {
		return nil
	}
	crdFile := filepath.Join(p.installDir, "addons", "common", "manifests", "crds", "gateway-crds", "gateway-api-v1.4.1.yaml")
	_ = exec.Command("kubectl", "delete", "-f", crdFile, "--ignore-not-found").Run()
	return nil
}

func configureClusterLocalDns() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, "resolvectl", "dns", "cni0", "172.21.0.10").Run()
	_ = exec.CommandContext(ctx, "resolvectl", "domain", "cni0", "~cluster.local").Run()
}

func (p *linuxAddonProvider) ingressStatus(cfg AddonStatusConfig) AddonStatusInfo {
	nodeIP := getNodeIP()
	impl := ""
	if cfg.Directory != "" {
		base := filepath.Base(cfg.Directory)
		if base == "traefik" || base == "nginx" || base == "nginx-gw" {
			impl = base
		}
	}
	if impl == "" {
		impl = "nginx"
	}
	enabled := p.isAddonEnabledInConfig("ingress", impl)
	info := AddonStatusInfo{
		Name:    "ingress",
		Enabled: enabled,
	}

	if enabled {
		controllerRunning := false
		extIpMatches := false
		depName := "ingress-nginx-controller"
		depNs := "ingress-nginx"
		svcName := "ingress-nginx-controller"
		svcNs := "ingress-nginx"
		propRunningName := "IsIngressNginxRunning"
		msgRunningTrue := "The nginx ingress controller is working"
		msgRunningFalse := "The nginx ingress controller is not working"
		msgExtIpTrue := fmt.Sprintf("The external IP for ingress-nginx service is set to %s", nodeIP)
		msgExtIpFalse := "The external IP for ingress-nginx service is not set properly"

		switch impl {
		case "traefik":
			depName = "traefik"
			depNs = "ingress-traefik"
			svcName = "traefik"
			svcNs = "ingress-traefik"
			propRunningName = "IsTraefikRunning"
			msgRunningTrue = "The traefik ingress controller is working"
			msgRunningFalse = "The traefik ingress controller is not working"
			msgExtIpTrue = fmt.Sprintf("The external IP for traefik service is set to %s", nodeIP)
			msgExtIpFalse = "The external IP for traefik service is not set properly"
		case "nginx-gw":
			depName = "nginx-gw-controller"
			depNs = "nginx-gw"
			svcName = "nginx-cluster-local-nginx-gw"
			svcNs = "nginx-gw"
			propRunningName = "IsNginxGatewayRunning"
			msgRunningTrue = "The nginx gateway fabric controller is working"
			msgRunningFalse = "The nginx gateway fabric controller is not working"
			msgExtIpTrue = fmt.Sprintf("The external IP for nginx-gw service is set to %s", nodeIP)
			msgExtIpFalse = "The external IP for nginx-gw service is not set properly"
		}

		out, err := exec.Command("kubectl", "get", "deployment", depName, "-n", depNs, "-o", "jsonpath={.status.readyReplicas}").Output()
		if err == nil && strings.TrimSpace(string(out)) != "" && strings.TrimSpace(string(out)) != "0" {
			controllerRunning = true
		}
		msgRunning := msgRunningFalse
		if controllerRunning {
			msgRunning = msgRunningTrue
		}
		info.Props = append(info.Props, AddonStatusProp{
			Name:    propRunningName,
			Value:   controllerRunning,
			Okay:    &controllerRunning,
			Message: &msgRunning,
		})

		outSvc, err := exec.Command("kubectl", "get", "service", svcName, "-n", svcNs, "-o", "jsonpath={.spec.externalIPs[0]}").Output()
		if err == nil && strings.Trim(strings.TrimSpace(string(outSvc)), "\"") == nodeIP {
			extIpMatches = true
		}
		msgExtIp := msgExtIpFalse
		if extIpMatches {
			msgExtIp = msgExtIpTrue
		}
		info.Props = append(info.Props, AddonStatusProp{
			Name:    "IsExternalIPSet",
			Value:   extIpMatches,
			Okay:    &extIpMatches,
			Message: &msgExtIp,
		})

		cmReady := isCertManagerReady()
		msgCm := "The cert-manager is not installed (omitted during addon enablement)."
		if cmReady {
			msgCm = "The cert-manager API is ready"
		}
		info.Props = append(info.Props, AddonStatusProp{
			Name:    "IsCertManagerAvailable",
			Value:   cmReady,
			Okay:    &cmReady,
			Message: &msgCm,
		})

		caReady := isCaRootSecretAvailable()
		msgCa := "The CA root certificate is not available (cert-manager was omitted)."
		if caReady {
			msgCa = "The CA root certificate is available"
		}
		info.Props = append(info.Props, AddonStatusProp{
			Name:    "IsCaRootCertificateAvailable",
			Value:   caReady,
			Okay:    &caReady,
			Message: &msgCa,
		})
	}

	return info
}
