// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package override

import (
	"errors"
	"fmt"

	"github.com/k2s-project/k2s/cmd/k2s/cmd/common"
	cconfig "github.com/k2s-project/k2s/internal/contracts/config"
	"github.com/k2s-project/k2s/internal/core/config"
	"github.com/k2s-project/k2s/internal/provider"
	"github.com/spf13/cobra"
)

var overrideAddCmd = &cobra.Command{
	Use:   "add",
	Short: "Add an override",
	RunE:  overrideAdd,
}

func overrideAdd(cmd *cobra.Command, args []string) error {
	context := cmd.Context().Value(common.ContextKeyCmdContext).(*common.CmdContext)
	runtimeConfig, err := config.ReadRuntimeConfig(context.Config().Host().K2sSetupConfigDir())
	if err != nil {
		if errors.Is(err, cconfig.ErrSystemNotInstalled) {
			return common.CreateSystemNotInstalledCmdFailure()
		}
		if errors.Is(err, cconfig.ErrSystemInCorruptedState) {
			return common.CreateSystemInCorruptedStateCmdFailure()
		}
		return err
	}

	showOutput, err := cmd.Flags().GetBool(common.OutputFlagName)
	if err != nil {
		return err
	}

	if len(args) == 0 {
		return fmt.Errorf("incorrect number of arguments specified")
	}

	return context.Providers().Proxy.AddOverrides(provider.ProxyOverridesConfig{
		Overrides:  args,
		LinuxOnly:  runtimeConfig.InstallConfig().LinuxOnly(),
		ShowOutput: showOutput,
	})
}
