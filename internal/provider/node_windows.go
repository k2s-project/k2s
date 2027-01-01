// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package provider

import (
	"fmt"
	"net"
	"path/filepath"

	"github.com/k2s-project/k2s/cmd/k2s/utils"
	"github.com/k2s-project/k2s/internal/core/clusterconfig"
	"github.com/k2s-project/k2s/internal/core/config"
	"github.com/k2s-project/k2s/internal/output"
	"github.com/k2s-project/k2s/internal/providers/powershell"
)

type windowsNodeProvider struct {
	installDir string
	stdWriter  output.StreamWriter
}

func (p *windowsNodeProvider) Rename(cfg NodeRenameConfig) error {
	cfg, err := cfg.Validated()
	if err != nil {
		return err
	}
	script, params := buildRenameScript(p.installDir, cfg)
	// The script reports failures as structured data; its exit code alone does not reach the CLI.
	result, err := powershell.ExecutePsWithStructuredResult[*psCmdResult](script, "CmdResult", p.stdWriter, params...)
	if err != nil {
		return err
	}
	return result.checkFailure()
}

func buildRenameScript(installDir string, cfg NodeRenameConfig) (string, []string) {
	script := utils.FormatScriptFilePath(filepath.Join(installDir, "lib", "scripts", "windows", "worker", "Rename.ps1"))
	params := []string{
		"-OldName " + utils.EscapeWithSingleQuotes(cfg.OldName),
		"-NewName " + utils.EscapeWithSingleQuotes(cfg.NewName),
		fmt.Sprintf("-TimeoutSeconds %d", int(cfg.Timeout.Seconds())),
	}
	if cfg.Force {
		params = append(params, "-Force")
	}
	if cfg.ShowOutput {
		params = append(params, "-ShowLogs")
	}
	return script, params
}

func newWindowsNodeProvider(cfg ProviderConfig) *windowsNodeProvider {
	return &windowsNodeProvider{
		installDir: cfg.InstallDir,
		stdWriter:  cfg.StdWriter,
	}
}

func (p *windowsNodeProvider) Add(cfg NodeAddConfig) error {
	isLocalVM, err := config.DetectLocalVM(cfg.IpAddress, p.installDir)
	if err != nil {
		return fmt.Errorf("failed to determine node type: %w", err)
	}

	scriptDir := "bare-metal"
	if isLocalVM {
		p.stdWriter.WriteStdOut("🖥️  Detected local Hyper-V VM on KubeSwitch network — using local-VM provisioning path")
		scriptDir = filepath.Join("hyper-v-vm", "existing-vm")
	}
	psCmd := utils.FormatScriptFilePath(filepath.Join(p.installDir, "lib", "scripts", "windows", "worker", "linux", scriptDir, "Add.ps1"))

	var params string
	if cfg.UserName != "" {
		params += " -UserName " + cfg.UserName
	}
	if cfg.IpAddress != "" {
		params += " -IpAddress " + cfg.IpAddress
	}
	if cfg.NodePackagePath != "" {
		params += " -NodePackagePath '" + cfg.NodePackagePath + "'"
	}
	if cfg.ShowOutput {
		params += " -ShowLogs"
	}

	return powershell.ExecutePs(psCmd+params, p.stdWriter)
}

func (p *windowsNodeProvider) Remove(cfg NodeRemoveConfig) error {
	psCmd := utils.FormatScriptFilePath(filepath.Join(p.installDir, "lib", "scripts", "windows", "worker", "linux", "bare-metal", "Remove.ps1"))

	var params string
	if cfg.NodeName != "" {
		params += " -NodeName " + utils.EscapeWithSingleQuotes(cfg.NodeName)
	}
	if cfg.IpAddress != "" {
		parsed := net.ParseIP(cfg.IpAddress)
		if parsed == nil {
			return fmt.Errorf("invalid IP address %q", cfg.IpAddress)
		}
		params += " -IpAddress " + utils.EscapeWithSingleQuotes(parsed.String())
	}
	if cfg.UserName != "" {
		if !clusterconfig.IsValidSSHUsername(cfg.UserName) {
			return fmt.Errorf("invalid SSH username %q", cfg.UserName)
		}
		params += " -UserName " + utils.EscapeWithSingleQuotes(cfg.UserName)
	}
	if cfg.ShowOutput {
		params += " -ShowLogs"
	}

	return powershell.ExecutePs(psCmd+params, p.stdWriter)
}

func (p *windowsNodeProvider) Start(cfg NodeStartConfig) error {
	script, err := buildNodeStartScript(p.installDir, cfg)
	if err != nil {
		return err
	}
	return powershell.ExecutePs(script, p.stdWriter)
}

func (p *windowsNodeProvider) Stop(cfg NodeStopConfig) error {
	return powershell.ExecutePs(buildNodeStopScript(p.installDir, cfg), p.stdWriter)
}

func buildNodeStartScript(installDir string, cfg NodeStartConfig) (string, error) {
	cmd := utils.FormatScriptFilePath(filepath.Join(installDir, "lib", "scripts", "windows", cfg.Role, cfg.OS, "bare-metal", "Start.ps1"))

	if cfg.ShowOutput {
		cmd += " -ShowLogs"
	}
	if cfg.AdditionalHooksDir != "" {
		cmd += " -AdditionalHooksDir " + utils.EscapeWithSingleQuotes(cfg.AdditionalHooksDir)
	}
	if cfg.IpAddress != "" {
		parsed := net.ParseIP(cfg.IpAddress)
		if parsed == nil {
			return "", fmt.Errorf("invalid IP address %q", cfg.IpAddress)
		}
		cmd += " -IpAddress " + utils.EscapeWithSingleQuotes(parsed.String())
	}
	if cfg.NodeName != "" {
		cmd += " -NodeName " + utils.EscapeWithSingleQuotes(cfg.NodeName)
	}
	if cfg.SingleNode {
		cmd += " -SingleNode"
	}
	return cmd, nil
}

func buildNodeStopScript(installDir string, cfg NodeStopConfig) string {
	cmd := utils.FormatScriptFilePath(filepath.Join(installDir, "lib", "scripts", "windows", cfg.Role, cfg.OS, "bare-metal", "Stop.ps1"))

	if cfg.ShowOutput {
		cmd += " -ShowLogs"
	}
	if cfg.AdditionalHooksDir != "" {
		cmd += " -AdditionalHooksDir " + utils.EscapeWithSingleQuotes(cfg.AdditionalHooksDir)
	}
	if cfg.NodeName != "" {
		cmd += " -NodeName " + utils.EscapeWithSingleQuotes(cfg.NodeName)
	}
	if cfg.SingleNode {
		cmd += " -SingleNode"
	}
	if cfg.WaitForNotReady {
		cmd += " -WaitForNotReady"
	}
	return cmd
}
