// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package stop

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/pterm/pterm"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/k2s-project/k2s/cmd/k2s/cmd/common"
	"github.com/k2s-project/k2s/cmd/k2s/cmd/status"

	cconfig "github.com/k2s-project/k2s/internal/contracts/config"
	cc "github.com/k2s-project/k2s/internal/core/clusterconfig"
	"github.com/k2s-project/k2s/internal/core/config"
	"github.com/k2s-project/k2s/internal/definitions"
	"github.com/k2s-project/k2s/internal/provider"
)

var StopK8sCmd = &cobra.Command{
	Use:   "stop",
	Short: "Stops K2s cluster on the host machine",
	RunE:  stopk8s,
}

func init() {
	StopK8sCmd.Flags().String(common.AdditionalHooksDirFlagName, "", common.AdditionalHooksDirFlagUsage)
	StopK8sCmd.Flags().BoolP(common.CacheVSwitchFlagName, "", false, common.CacheVSwitchFlagUsage)
	StopK8sCmd.Flags().String(common.NodeFlagName, "", common.NodeFlagUsage)
	StopK8sCmd.Flags().BoolP("no-wait", "", false, "Skip waiting for node readiness transition (skip the ~50 second wait for NotReady state)")
	StopK8sCmd.Flags().SortFlags = false
	StopK8sCmd.Flags().PrintDefaults()
}

func stopk8s(cmd *cobra.Command, args []string) error {
	context := cmd.Context().Value(common.ContextKeyCmdContext).(*common.CmdContext)
	targetNodeName := strings.TrimSpace(cmd.Flags().Lookup(common.NodeFlagName).Value.String())

	cmdDisplayName := cmd.CommandPath()
	if targetNodeName != "" {
		cmdDisplayName = fmt.Sprintf("%s --node %s", cmdDisplayName, targetNodeName)
	}

	cmdSession := common.StartCmdSession(cmdDisplayName)

	if targetNodeName != "" {
		pterm.Printfln("🛑 Stopping K2s node '%s'", targetNodeName)
	} else {
		pterm.Printfln("🛑 Stopping K2s cluster")
	}
	runtimeConfig, err := config.ReadRuntimeConfig(context.Config().Host().K2sSetupConfigDir())
	if err != nil {
		if errors.Is(err, cconfig.ErrSystemInCorruptedState) {
			return common.CreateSystemInCorruptedStateCmdFailure()
		}
		if errors.Is(err, cconfig.ErrSystemNotInstalled) {
			return common.CreateSystemNotInstalledCmdFailure()
		}
		return err
	}

	if targetNodeName != "" {
		if err := stopNodeByName(context, cmd.Flags(), targetNodeName); err != nil {
			return err
		}

		cmdSession.Finish()
		return nil
	}

	err = stopAdditionalNodes(context, cmd.Flags())
	if err != nil {
		// Stop of additional nodes shall not impact the k2s cluster stop, any errors during stop should be treated as warnings.
		slog.Warn("Failures during stopping of additional nodes", "err", err)
	}

	// Read flags
	outputFlag, err := strconv.ParseBool(cmd.Flags().Lookup(common.OutputFlagName).Value.String())
	if err != nil {
		return err
	}
	additionalHooksDir := cmd.Flags().Lookup(common.AdditionalHooksDirFlagName).Value.String()
	cacheVSwitches, err := strconv.ParseBool(cmd.Flags().Lookup(common.CacheVSwitchFlagName).Value.String())
	if err != nil {
		return err
	}

	// Determine setup info from runtime config
	setupName := runtimeConfig.InstallConfig().SetupName()
	linuxOnly := runtimeConfig.InstallConfig().LinuxOnly()

	// Stop cluster via provider (handles platform dispatch)
	err = context.Providers().Cluster.Stop(provider.ClusterStopConfig{
		ShowLogs:           outputFlag,
		AdditionalHooksDir: additionalHooksDir,
		CacheVSwitch:       cacheVSwitches,
		SetupName:          setupName,
		LinuxOnly:          linuxOnly,
	})
	if err != nil {
		return err
	}

	cmdSession.Finish()
	return nil
}

func readClusterConfig(cmdCtx *common.CmdContext) (*cc.Cluster, error) {
	kubeconfigPath := filepath.Join(cmdCtx.Config().Host().KubeConfig().CurrentDir(), definitions.KubeconfigName)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return cc.ReadFromKubeconfigOrCache(ctx, kubeconfigPath, cmdCtx.Config().Host().K2sSetupConfigDir())
}

func stopNodeByName(cmdCtx *common.CmdContext, flags *pflag.FlagSet, nodeName string) error {
	clusterConfig, err := readClusterConfig(cmdCtx)
	if err != nil {
		return err
	}

	if clusterConfig == nil || len(clusterConfig.Nodes) == 0 {
		return fmt.Errorf("node %q not found: no additional nodes configured", nodeName)
	}

	node, found := findNodeByName(clusterConfig.Nodes, nodeName)
	if !found {
		return fmt.Errorf("node %q not found in additional node configuration", nodeName)
	}

	return cmdCtx.Providers().Node.Stop(nodeStopConfig(flags, node, true))
}

func findNodeByName(nodes []cc.Node, nodeName string) (cc.Node, bool) {
	for _, node := range nodes {
		if strings.EqualFold(strings.TrimSpace(node.Name), nodeName) {
			return node, true
		}
	}

	return cc.Node{}, false
}

func stopAdditionalNodes(cmdCtx *common.CmdContext, flags *pflag.FlagSet) error {
	systemStatus, err := status.LoadStatus(cmdCtx)
	if err != nil || !systemStatus.RunningState.IsRunning {
		// Nothing to do if system is not running
		return nil
	}

	clusterConfig, err := readClusterConfig(cmdCtx)
	if err != nil {
		return err
	}

	if clusterConfig == nil {
		return nil
	}

	for _, node := range clusterConfig.Nodes {
		err = cmdCtx.Providers().Node.Stop(nodeStopConfig(flags, node, false))
		if err != nil {
			slog.Warn("Failure during stop of node", "node", node.Name, "err", err)
		}
	}

	return nil
}

func nodeStopConfig(flags *pflag.FlagSet, node cc.Node, singleNode bool) provider.NodeStopConfig {
	outputFlag, _ := strconv.ParseBool(flags.Lookup(common.OutputFlagName).Value.String())
	noWait, _ := strconv.ParseBool(flags.Lookup("no-wait").Value.String())

	return provider.NodeStopConfig{
		NodeName:           node.Name,
		Role:               string(node.Role),
		OS:                 string(node.OS),
		AdditionalHooksDir: flags.Lookup(common.AdditionalHooksDirFlagName).Value.String(),
		SingleNode:         singleNode,
		// Waiting for NotReady only applies to a single node ('k2s stop --node').
		WaitForNotReady: singleNode && !noWait,
		ShowOutput:      outputFlag,
	}
}
