// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"errors"

	"github.com/k2s-project/k2s/cmd/k2s/cmd/common"
	cconfig "github.com/k2s-project/k2s/internal/contracts/config"
	"github.com/k2s-project/k2s/internal/core/config"
	"github.com/k2s-project/k2s/internal/provider"
	"github.com/k2s-project/k2s/internal/terminal"
	"github.com/spf13/cobra"
)

var proxyShowCmd = &cobra.Command{
	Use:   "show",
	Short: "Show proxy information",
	Long:  "This command shows information about the proxy",
	RunE:  showProxyConfig,
}

type ProxyInfo struct {
	common.CmdResult
	Proxy          *string  `json:"proxy"`
	ProxyOverrides []string `json:"proxyoverrides"`
}

func showProxyConfig(cmd *cobra.Command, args []string) error {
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

	proxyInfo, err := context.Providers().Proxy.Show(provider.ProxyQueryConfig{ShowOutput: showOutput})
	if err != nil {
		return err
	}

	printer := terminal.NewTerminalPrinter()

	// Display proxy configuration
	if proxyInfo.Proxy != "" {
		printer.Println("Proxy: " + proxyInfo.Proxy)
	} else {
		printer.Println("Proxy: <not configured>")
	}

	// Display proxy overrides
	if len(proxyInfo.ProxyOverrides) > 0 {
		printer.Println("Proxy Overrides:")
		for _, v := range proxyInfo.ProxyOverrides {
			printer.Println("  - " + v)
		}
	} else {
		printer.Println("Proxy Overrides: <none>")
	}

	return nil
}
