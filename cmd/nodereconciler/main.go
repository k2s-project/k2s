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

	restCfg, err := clientcmd.BuildConfigFromFlags("", *kubeconfigPath)
	if err != nil {
		slog.Error("[NodeReconciler] Failed to build kubeconfig", "path", *kubeconfigPath, "err", err)
		os.Exit(1)
	}

	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		slog.Error("[NodeReconciler] Failed to create Kubernetes clientset", "err", err)
		os.Exit(1)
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
	})

	slog.Info("[NodeReconciler] Starting K2s node network reconciler", "kubeconfig", *kubeconfigPath, "vfprules", *vfpRulesPath)
	if err := rec.Run(ctx, clientset); err != nil {
		slog.Error("[NodeReconciler] Stopped with error", "err", err)
		os.Exit(1)
	}
}
