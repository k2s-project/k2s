// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const linuxAdminKubeconfig = "/etc/kubernetes/admin.conf"

func init() {
	EnsureKubeconfigEnv()
}

// EnsureKubeconfigEnv sets KUBECONFIG to /etc/kubernetes/admin.conf if KUBECONFIG is not already set
// and ~/.kube/config does not exist.
func EnsureKubeconfigEnv() {
	if val := resolveKubeconfigEnv(os.Getenv, os.UserHomeDir, os.Stat); val != "" {
		_ = os.Setenv("KUBECONFIG", val)
	}
}

// resolveKubeconfigEnv determines if KUBECONFIG needs to be explicitly set.
// - If KUBECONFIG is already non-empty, it returns "" (no override).
// - Else if ~/.kube/config exists, it returns "" (kubectl default behavior).
// - Else if /etc/kubernetes/admin.conf exists, it returns "/etc/kubernetes/admin.conf".
// - Otherwise, it returns "".
func resolveKubeconfigEnv(
	getEnv func(string) string,
	userHomeDir func() (string, error),
	stat func(string) (os.FileInfo, error),
) string {
	if v := getEnv("KUBECONFIG"); v != "" {
		return ""
	}
	if home, err := userHomeDir(); err == nil {
		userKubeconfig := filepath.Join(home, ".kube", "config")
		if _, err := stat(userKubeconfig); err == nil {
			return ""
		}
	}
	if _, err := stat(linuxAdminKubeconfig); err == nil {
		return linuxAdminKubeconfig
	}
	return ""
}

// kubectlClient runs kubectl against a fixed kubeconfig instead of the ambient one.
type kubectlClient struct {
	kubeconfig string
	// run replaces the kubectl invocation in tests.
	run func(timeout time.Duration, args ...string) (string, error)
}

func newLocalKubectlClient() (*kubectlClient, error) {
	if _, err := os.Stat(linuxAdminKubeconfig); err != nil {
		return nil, fmt.Errorf("kubeconfig of the local K2s cluster '%s' not found: %w", linuxAdminKubeconfig, err)
	}
	kc := &kubectlClient{kubeconfig: linuxAdminKubeconfig}

	ctx, cancel := context.WithTimeout(context.Background(), clusterReachableTimeout)
	defer cancel()
	if out, err := kc.command(ctx, "cluster-info", "--request-timeout=5s").CombinedOutput(); err != nil {
		return nil, fmt.Errorf("local K2s cluster is not reachable using '%s': %w: %s", linuxAdminKubeconfig, err, string(out))
	}
	return kc, nil
}

func (k *kubectlClient) command(ctx context.Context, args ...string) *exec.Cmd {
	if k.kubeconfig != "" {
		args = append([]string{"--kubeconfig", k.kubeconfig}, args...)
	}
	return exec.CommandContext(ctx, "kubectl", args...)
}

// output returns the standard output of kubectl; standard error is part of the returned error.
func (k *kubectlClient) output(timeout time.Duration, args ...string) (string, error) {
	if k.run != nil {
		return k.run(timeout, args...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	var stdout, stderr bytes.Buffer
	cmd := k.command(ctx, args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("kubectl %s failed: %w: %s", args[0], err, strings.TrimSpace(stderr.String()+stdout.String()))
	}
	return stdout.String(), nil
}

func (k *kubectlClient) env(base []string) []string {
	if k.kubeconfig == "" {
		return base
	}
	filtered := make([]string, 0, len(base)+1)
	for _, entry := range base {
		if !strings.HasPrefix(entry, "KUBECONFIG=") {
			filtered = append(filtered, entry)
		}
	}
	return append(filtered, "KUBECONFIG="+k.kubeconfig)
}
