// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/k2s-project/k2s/internal/cli"
	ve "github.com/k2s-project/k2s/internal/version"
	"github.com/k2s-project/k2s/internal/windows/nodereconciler"
)

const cliName = "nodereconciler"

func main() {
	versionFlag := cli.NewVersionFlag(cliName)
	kubeconfigPath := flag.String("kubeconfig", "", "Path to kubeconfig file")
	vfpRulesPath := flag.String("vfprules", "", "Path to bin/cni/vfprules.json")
	vfpRulesExe := flag.String("vfprules-exe", "", "Path to bin/cni/vfprules.exe")
	vfpGatewayIP := flag.String("vfp-gateway", "172.20.1.2", "cbr0 gateway IP for VFP routes")
	configDir := flag.String("config-dir", `C:\ProgramData\K2s`, "K2s setup config directory for cluster.json cache")
	loopbackAdapter := flag.String("loopback-adapter", "Loopbackk2s", "Name of the K2s loopback adapter")
	hnsModulePath := flag.String("hns-module", "", "Path to hns.module.psm1 providing Get-HnsEndpoint (default: derived from the executable location)")
	resyncPeriod := flag.Duration("resync", 60*time.Second, "Informer resync period")
	flag.Parse()

	if *versionFlag {
		ve.GetVersion().Print(cliName)
		return
	}

	if *kubeconfigPath == "" {
		slog.Error("[NodeReconciler] --kubeconfig is required")
		os.Exit(1)
	}

	if *vfpRulesExe == "" && *vfpRulesPath != "" {
		*vfpRulesExe = filepath.Join(filepath.Dir(*vfpRulesPath), "vfprules.exe")
	}

	if *hnsModulePath == "" {
		*hnsModulePath = defaultHnsModulePath()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	rec := nodereconciler.New(nodereconciler.Config{
		VfpRulesPath: *vfpRulesPath,
		VfpGatewayIP: *vfpGatewayIP,
		ConfigDir:    *configDir,
		ResyncPeriod: *resyncPeriod,
	}, &nodereconciler.WindowsHostNetworking{
		LoopbackAdapterName: *loopbackAdapter,
		VfpRulesExePath:     *vfpRulesExe,
		HnsModulePath:       *hnsModulePath,
	})

	slog.Info("[NodeReconciler] Starting K2s node network reconciler", "kubeconfig", *kubeconfigPath, "vfprules", *vfpRulesPath)
	for {
		clientset, err := buildClientset(*kubeconfigPath)
		if err != nil {
			slog.Warn("[NodeReconciler] Waiting for Kubernetes client/kubeconfig", "path", *kubeconfigPath, "err", err)
		} else {
			err = rec.Run(ctx, clientset)
			if ctx.Err() != nil {
				slog.Info("[NodeReconciler] Shutting down cleanly")
				return
			}
			slog.Warn("[NodeReconciler] Informer loop exited; retrying", "err", err)
		}

		select {
		case <-ctx.Done():
			slog.Info("[NodeReconciler] Shutting down cleanly")
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func buildClientset(kubeconfigPath string) (*kubernetes.Clientset, error) {
	restCfg, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	if err != nil {
		return nil, err
	}
	return kubernetes.NewForConfig(restCfg)
}

// defaultHnsModulePath resolves hns.module.psm1 relative to '<kubePath>\bin\nodereconciler.exe'.
func defaultHnsModulePath() string {
	exePath, err := os.Executable()
	if err != nil {
		return ""
	}
	kubePath := filepath.Dir(filepath.Dir(exePath))
	return filepath.Join(kubePath, "lib", "modules", "windows", "node", "k2s.node.module", "windowsnode", "network", "hns.module.psm1")
}
