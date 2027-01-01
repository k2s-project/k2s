// SPDX-FileCopyrightText:  © 2024 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package remove

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"

	"github.com/k2s-project/k2s/cmd/k2s/cmd/common"
	"github.com/k2s-project/k2s/cmd/k2s/cmd/status"
	"github.com/k2s-project/k2s/cmd/k2s/utils"
	cconfig "github.com/k2s-project/k2s/internal/contracts/config"
	"github.com/k2s-project/k2s/internal/core/config"
	"github.com/k2s-project/k2s/internal/definitions"
	"github.com/k2s-project/k2s/internal/provider"
	"github.com/pterm/pterm"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

const (
	MachineName          = "name"
	MachineNameFlagUsage = "Hostname of the node"
	IpAddressFlag        = "ip-addr"
	IpAddressFlagUsage   = "Optional IP address of the node (fallback when the Node object was already deleted)"
	UserNameFlag         = "username"
	UserNameFlagUsage    = "Optional SSH username for remote cleanup (fallback when the Node object was already deleted)"
)

func NewCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "remove",
		Short: "Remove a node from the cluster",
		Long:  "Removes a node from a K2s cluster",
		Example: `  # Remove a worker node by its hostname
  k2s node remove --name worker-node-1

  # Remove an orphaned worker node with explicit SSH details
  k2s node remove --name worker-node-1 --ip-addr 192.168.1.50 --username remote`,
		RunE: removeNode,
	}
	cmd.Flags().StringP(MachineName, "m", "", MachineNameFlagUsage)
	cmd.Flags().StringP(IpAddressFlag, "i", "", IpAddressFlagUsage)
	cmd.Flags().StringP(UserNameFlag, "u", "", UserNameFlagUsage)
	cmd.MarkFlagsOneRequired(MachineName)

	cmd.Flags().SortFlags = false
	cmd.Flags().PrintDefaults()

	return cmd
}

func removeNode(ccmd *cobra.Command, args []string) error {
	cmdSession := common.StartCmdSession(ccmd.CommandPath())
	context := ccmd.Context().Value(common.ContextKeyCmdContext).(*common.CmdContext)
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

	if err := context.EnsureK2sK8sContext(runtimeConfig.ClusterConfig().Name()); err != nil {
		return err
	}

	systemStatus, err := status.LoadStatus(context)
	if err != nil {
		return fmt.Errorf("could not determine system status: %w", err)
	}

	if !systemStatus.RunningState.IsRunning {
		return common.CreateSystemNotRunningCmdFailure()
	}

	if runtimeConfig.InstallConfig().SetupName() != definitions.SetupNameK2s {
		return errors.New("removing node is not supported for this setup type. Aborting")
	}

	outputFlag, err := strconv.ParseBool(ccmd.Flags().Lookup(common.OutputFlagName).Value.String())
	if err != nil {
		return err
	}

	machineName := ccmd.Flags().Lookup(MachineName).Value.String()
	ipAddress := ccmd.Flags().Lookup(IpAddressFlag).Value.String()
	userName := ccmd.Flags().Lookup(UserNameFlag).Value.String()

	pterm.Printfln("🤖 Removing node from K2s cluster")

	if err := context.Providers().Node.Remove(provider.NodeRemoveConfig{
		NodeName:   machineName,
		IpAddress:  ipAddress,
		UserName:   userName,
		ShowOutput: outputFlag,
	}); err != nil {
		return err
	}

	cmdSession.Finish()

	return nil
}

func buildRemoveNodeCmd(flags *pflag.FlagSet, setupName string) (string, error) {
	outputFlag, err := strconv.ParseBool(flags.Lookup(common.OutputFlagName).Value.String())
	if err != nil {
		return "", err
	}

	if setupName != definitions.SetupNameK2s {
		return "", errors.New("removing node is not supported for this setup type. Aborting")
	}

	cmd := utils.FormatScriptFilePath(filepath.Join(utils.InstallDir(), "lib", "scripts", "windows", "worker", "linux", "bare-metal", "Remove.ps1"))

	if outputFlag {
		cmd += " -ShowLogs"
	}

	machineName := flags.Lookup(MachineName).Value.String()

	if machineName != "" {
		cmd += " -NodeName " + machineName
	}

	return cmd, nil
}
