// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package common

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/k2s-project/k2s/cmd/k2s/utils"
	contracts "github.com/k2s-project/k2s/internal/contracts/config"
	"github.com/k2s-project/k2s/internal/core/clusterconfig"
	"github.com/k2s-project/k2s/internal/definitions"
	"github.com/k2s-project/k2s/internal/host"
)

// resolveLocalKubeconfigPath prefers the root-owned kubeadm admin kubeconfig of a native Linux
// control plane, because the user-level kubeconfig may be stale or point to a different cluster
// and would silently select a cluster.json fallback. Windows hosts have no admin.conf.
func resolveLocalKubeconfigPath(configuredPath string) string {
	candidates := []string{
		linuxAdminKubeconfigPath,
		strings.TrimSpace(configuredPath),
	}
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return configuredPath
}

func ReadClusterConfig(cmdCtx *CmdContext) (*clusterconfig.Cluster, error) {
	configured := filepath.Join(cmdCtx.Config().Host().KubeConfig().CurrentDir(), definitions.KubeconfigName)
	kubeconfigPath := resolveLocalKubeconfigPath(configured)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return clusterconfig.ReadFromKubeconfigOrCache(ctx, kubeconfigPath, cmdCtx.Config().Host().K2sSetupConfigDir())
}

// ParseNodeSelector reads the nodes/node flags (identified by nodeFlagName and nodesFlagName) and
// returns the trimmed node name(s) (empty when not set). When both flags are specified, the
// nodes flag takes precedence over the node flag.
func ParseNodeSelector(cmd *cobra.Command, nodeFlagName, nodesFlagName string) (string, error) {
	nodesOption, err := cmd.Flags().GetString(nodesFlagName)
	if err != nil {
		return "", err
	}

	nodeOption, err := cmd.Flags().GetString(nodeFlagName)
	if err != nil {
		return "", err
	}

	nodeSelector := strings.TrimSpace(nodesOption)
	if IsNodeSelectorEmpty(nodeSelector) {
		nodeSelector = strings.TrimSpace(nodeOption)
	}

	return nodeSelector, nil
}

// AppendNodesParam appends the -Nodes parameter to the PS call only when a node selector is provided.
func AppendNodesParam(params []string, nodes string) []string {
	if IsNodeSelectorEmpty(nodes) {
		return params
	}

	return append(params, " -Nodes "+utils.EscapeWithSingleQuotes(nodes))
}

// IsNodeSelectorEmpty reports whether a comma-separated node selector contains no non-blank entries.
func IsNodeSelectorEmpty(selector string) bool {
	parts := strings.Split(selector, ",")
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			return false
		}
	}
	return true
}

func ValidateNodeSelector(nodeSelector string, runtimeConfig *contracts.K2sRuntimeConfig) error {
	configured := ""
	if homeDir, err := os.UserHomeDir(); err == nil {
		configured = filepath.Join(homeDir, ".kube", definitions.KubeconfigName)
	}
	kubeconfigPath := resolveLocalKubeconfigPath(configured)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	clusterCfg, _ := clusterconfig.ReadFromKubeconfigOrCache(ctx, kubeconfigPath, host.K2sConfigDir())
	return validateNodeSelectorWithClusterConfig(nodeSelector, runtimeConfig, clusterCfg)
}

func validateNodeSelectorWithClusterConfig(nodeSelector string, runtimeConfig *contracts.K2sRuntimeConfig, clusterCfg *clusterconfig.Cluster) error {
	if IsNodeSelectorEmpty(nodeSelector) {
		return nil
	}

	if runtimeConfig == nil || runtimeConfig.InstallConfig() == nil || !runtimeConfig.InstallConfig().LinuxOnly() {
		return nil
	}

	var cpHostname string
	if runtimeConfig.ControlPlaneConfig() != nil {
		cpHostname = strings.ToLower(runtimeConfig.ControlPlaneConfig().Hostname())
	}
	localHost, _ := os.Hostname()
	localHost = strings.ToLower(localHost)

	knownLinuxWorkers := make(map[string]bool)
	if clusterCfg != nil {
		for _, n := range clusterCfg.Nodes {
			if strings.EqualFold(string(n.OS), string(clusterconfig.OsTypeLinux)) || n.OS == "" {
				if name := strings.ToLower(strings.TrimSpace(n.Name)); name != "" {
					knownLinuxWorkers[name] = true
				}
			}
		}
	}

	if strings.Contains(nodeSelector, ",") && len(knownLinuxWorkers) == 0 {
		return fmt.Errorf("multi-node selection '%s' is not supported on a Linux-only installation; only the local Linux host is available", nodeSelector)
	}

	for _, rawPart := range strings.Split(nodeSelector, ",") {
		part := strings.TrimSpace(rawPart)
		if part == "" {
			continue
		}
		lower := strings.ToLower(part)
		if isWindowsWorkerSelector(lower) {
			return fmt.Errorf("node '%s' is a Windows worker node; Linux-only installations do not contain Windows worker nodes", part)
		}

		isLocal := lower == "linux" || (cpHostname != "" && lower == cpHostname) || (localHost != "" && lower == localHost)
		if !isLocal && !knownLinuxWorkers[lower] {
			hostname := ""
			if runtimeConfig.ControlPlaneConfig() != nil {
				hostname = runtimeConfig.ControlPlaneConfig().Hostname()
			}
			if hostname == "" {
				hostname = localHost
			}
			if len(knownLinuxWorkers) > 0 {
				return fmt.Errorf("node '%s' is not part of this cluster", part)
			}
			return fmt.Errorf("node '%s' is not part of this cluster; Linux-only installation only targets the local host node ('%s')", part, hostname)
		}
	}

	return nil
}

func isWindowsWorkerSelector(lower string) bool {
	return lower == "windows" ||
		lower == "win-worker" ||
		lower == "k2s-win-worker" ||
		strings.HasPrefix(lower, "win-worker-") ||
		strings.HasPrefix(lower, "winworker")
}
