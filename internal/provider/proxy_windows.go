// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package provider

import (
	"path/filepath"
	"strings"

	"github.com/k2s-project/k2s/cmd/k2s/utils"
	"github.com/k2s-project/k2s/internal/output"
	"github.com/k2s-project/k2s/internal/providers/powershell"
)

// psProxyResult mirrors the structured result of the proxy PowerShell scripts.
type psProxyResult struct {
	psCmdResult
	Proxy          *string  `json:"proxy"`
	ProxyOverrides []string `json:"proxyoverrides"`
}

type windowsProxyProvider struct {
	installDir string
	stdWriter  output.StreamWriter
}

func newWindowsProxyProvider(cfg ProviderConfig) *windowsProxyProvider {
	return &windowsProxyProvider{
		installDir: cfg.InstallDir,
		stdWriter:  cfg.StdWriter,
	}
}

func (p *windowsProxyProvider) scriptPath(script string) string {
	return utils.FormatScriptFilePath(filepath.Join(p.installDir, "lib", "scripts", "windows", "host", "system", "proxy", script))
}

func (p *windowsProxyProvider) query(script, messageType string, showOutput bool) (*psProxyResult, error) {
	psCmd := p.scriptPath(script)
	if showOutput {
		psCmd += " -ShowLogs"
	}
	result, err := powershell.ExecutePsWithStructuredResult[*psProxyResult](psCmd, messageType, p.stdWriter)
	if err != nil {
		return nil, err
	}
	if err := result.checkFailure(); err != nil {
		return nil, err
	}
	return result, nil
}

func (p *windowsProxyProvider) exec(psCmd string, showOutput bool) error {
	if showOutput {
		psCmd += " -ShowLogs"
	}
	result, err := powershell.ExecutePsWithStructuredResult[*psCmdResult](psCmd, "ProxyOverrides", p.stdWriter)
	if err != nil {
		return err
	}
	if result != nil {
		return result.checkFailure()
	}
	return nil
}

func (p *windowsProxyProvider) Get(cfg ProxyQueryConfig) (string, error) {
	result, err := p.query("GetProxy.ps1", "ProxyServer", cfg.ShowOutput)
	if err != nil {
		return "", err
	}
	if result.Proxy == nil {
		return "", nil
	}
	return *result.Proxy, nil
}

func (p *windowsProxyProvider) Show(cfg ProxyQueryConfig) (*ProxySettings, error) {
	result, err := p.query("ShowProxy.ps1", "ShowProxyResult", cfg.ShowOutput)
	if err != nil {
		return nil, err
	}
	settings := &ProxySettings{ProxyOverrides: result.ProxyOverrides}
	if result.Proxy != nil {
		settings.Proxy = *result.Proxy
	}
	return settings, nil
}

func (p *windowsProxyProvider) ListOverrides(cfg ProxyQueryConfig) ([]string, error) {
	result, err := p.query(filepath.Join("override", "ListProxyOverrides.ps1"), "ProxyOverrides", cfg.ShowOutput)
	if err != nil {
		return nil, err
	}
	return result.ProxyOverrides, nil
}

func (p *windowsProxyProvider) Set(cfg ProxySetConfig) error {
	return p.exec(p.scriptPath("SetProxy.ps1")+" -Uri "+utils.EscapeWithSingleQuotes(cfg.Uri), cfg.ShowOutput)
}

func (p *windowsProxyProvider) Reset(cfg ProxyResetConfig) error {
	return p.exec(p.scriptPath("ResetProxy.ps1"), cfg.ShowOutput)
}

func (p *windowsProxyProvider) AddOverrides(cfg ProxyOverridesConfig) error {
	return p.exec(p.scriptPath(filepath.Join("override", "AddProxyOverride.ps1"))+" -Overrides "+utils.EscapeArrayWithSingleQuotes(cfg.Overrides), cfg.ShowOutput)
}

func (p *windowsProxyProvider) DeleteOverrides(cfg ProxyOverridesConfig) error {
	return p.exec(p.scriptPath(filepath.Join("override", "DeleteProxyOverride.ps1"))+" -Overrides "+utils.EscapeArrayWithSingleQuotes(splitCommaSeparated(cfg.Overrides)), cfg.ShowOutput)
}

// splitCommaSeparated splits comma-separated values, because proxy.conf stores each
// override as one list entry and 'override add a,b' persists two entries.
func splitCommaSeparated(values []string) []string {
	var result []string
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if part = strings.TrimSpace(part); part != "" {
				result = append(result, part)
			}
		}
	}
	return result
}
