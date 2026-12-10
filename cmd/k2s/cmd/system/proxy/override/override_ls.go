// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package override

import (
	"errors"

	"github.com/k2s-project/k2s/cmd/k2s/cmd/common"
	cconfig "github.com/k2s-project/k2s/internal/contracts/config"
	"github.com/k2s-project/k2s/internal/core/config"
	"github.com/k2s-project/k2s/internal/provider"
	"github.com/k2s-project/k2s/internal/terminal"
	"github.com/spf13/cobra"
)

type ProxyOverrides struct {
	common.CmdResult
	ProxyOverrides []string `json:"proxyoverrides"`
}

var overrideListCmd = &cobra.Command{
	Use:   "ls",
	Short: "List all overrides",
	Long:  "List all overrides in the system",
	RunE:  listProxyOverrides,
}

func listProxyOverrides(cmd *cobra.Command, args []string) error {
	context := cmd.Context().Value(common.ContextKeyCmdContext).(*common.CmdContext)
	_, err := config.ReadRuntimeConfig(context.Config().Host().K2sSetupConfigDir())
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

	overrides, err := context.Providers().Proxy.ListOverrides(provider.ProxyQueryConfig{ShowOutput: showOutput})
	if err != nil {
		return err
	}

	for _, v := range overrides {
		terminal.NewTerminalPrinter().Println(v)
	}

	return nil
}
