// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"bufio"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/k2s-project/k2s/internal/output"
	"github.com/k2s-project/k2s/internal/providers/bash"
)

// linuxProxyConfigFile is written by the native lifecycle (see k2s_proxy_config_write in
// lib/modules/linux/infra/proxy.sh) in the same format as on a Windows host.
const linuxProxyConfigFile = "proxy.conf"

// linuxNoProxyEntryPattern matches host names, domains (optionally with a leading '.' or '*.'),
// IPv4/IPv6 addresses and CIDRs. It deliberately excludes quotes, whitespace and shell or
// systemd metacharacters because the entries end up in systemd units and PowerShell scripts.
var linuxNoProxyEntryPattern = regexp.MustCompile(`^[A-Za-z0-9*._:/\[\]-]+$`)

type linuxProxyProvider struct {
	installDir  string
	configDir   string
	stdWriter   output.StreamWriter
	runScriptFn func(script string, showOutput bool, args ...string) error
}

func newLinuxProxyProvider(cfg ProviderConfig) *linuxProxyProvider {
	return &linuxProxyProvider{
		installDir: cfg.InstallDir,
		configDir:  cfg.ConfigDir,
		stdWriter:  cfg.StdWriter,
	}
}

func (p *linuxProxyProvider) Get(_ ProxyQueryConfig) (string, error) {
	settings, err := p.readSettings()
	if err != nil {
		return "", err
	}
	return settings.Proxy, nil
}

func (p *linuxProxyProvider) Show(_ ProxyQueryConfig) (*ProxySettings, error) {
	return p.readSettings()
}

func (p *linuxProxyProvider) ListOverrides(_ ProxyQueryConfig) ([]string, error) {
	settings, err := p.readSettings()
	if err != nil {
		return nil, err
	}
	return settings.ProxyOverrides, nil
}

func (p *linuxProxyProvider) Set(cfg ProxySetConfig) error {
	if err := validateLinuxProxyUri(cfg.Uri); err != nil {
		return err
	}

	// The proxy URI may contain credentials. Hand it over in a 0600 file next to proxy.conf
	// instead of on the command line, where every local user could read it.
	proxyFile, err := p.writeProxyFile(cfg.Uri)
	if err != nil {
		return err
	}
	defer os.Remove(proxyFile)

	slog.Info("[Proxy] Setting proxy")
	return p.update(cfg.ShowOutput, cfg.LinuxOnly, "set", "--proxy-file", proxyFile)
}

func (p *linuxProxyProvider) Reset(cfg ProxyResetConfig) error {
	slog.Info("[Proxy] Resetting proxy settings")
	return p.update(cfg.ShowOutput, cfg.LinuxOnly, "reset")
}

func (p *linuxProxyProvider) AddOverrides(cfg ProxyOverridesConfig) error {
	if err := validateLinuxNoProxyEntries(cfg.Overrides); err != nil {
		return err
	}
	slog.Info("[Proxy] Adding proxy overrides", "overrides", cfg.Overrides)
	return p.update(cfg.ShowOutput, cfg.LinuxOnly, "add-overrides", cfg.Overrides...)
}

func (p *linuxProxyProvider) DeleteOverrides(cfg ProxyOverridesConfig) error {
	if err := validateLinuxNoProxyEntries(cfg.Overrides); err != nil {
		return err
	}
	slog.Info("[Proxy] Deleting proxy overrides", "overrides", cfg.Overrides)
	return p.update(cfg.ShowOutput, cfg.LinuxOnly, "delete-overrides", cfg.Overrides...)
}

func (p *linuxProxyProvider) scriptPath() string {
	return filepath.Join(p.installDir, "lib", "scripts", "linux", "debian", "host", "system", "proxy", "Update-Proxy.sh")
}

func (p *linuxProxyProvider) update(showOutput, linuxOnly bool, action string, values ...string) error {
	args := []string{action, "--config-dir", p.configDir, fmt.Sprintf("--linux-only=%t", linuxOnly)}
	if len(values) > 0 {
		if action == "add-overrides" || action == "delete-overrides" {
			args = append(args, "--")
		}
		args = append(args, values...)
	}
	return p.runScript(p.scriptPath(), showOutput, args...)
}

func (p *linuxProxyProvider) runScript(script string, showOutput bool, args ...string) error {
	if p.runScriptFn != nil {
		return p.runScriptFn(script, showOutput, args...)
	}
	capture := &capturingStreamWriter{delegate: p.stdWriter}
	err := bash.NewScript(script).
		WithArgs(args...).
		WithShowLogs(showOutput).
		WithStdWriter(capture).
		Exec()
	if err != nil {
		out := strings.TrimSpace(capture.buf.String())
		if out != "" {
			return fmt.Errorf("updating the proxy settings failed: %w: %s (see /var/log/k2s.log for more information)", err, out)
		}
		return fmt.Errorf("updating the proxy settings failed: %w (see /var/log/k2s.log for more information)", err)
	}
	return nil
}

func (p *linuxProxyProvider) writeProxyFile(uri string) (string, error) {
	file, err := os.CreateTemp(p.configDir, ".proxy-*.conf")
	if err != nil {
		return "", fmt.Errorf("create proxy operation file: %w", err)
	}
	path := file.Name()
	if err := file.Chmod(0o600); err != nil {
		file.Close()
		os.Remove(path)
		return "", fmt.Errorf("secure proxy operation file: %w", err)
	}
	if _, err := file.WriteString(uri + "\n"); err != nil {
		file.Close()
		os.Remove(path)
		return "", fmt.Errorf("write proxy operation file: %w", err)
	}
	if err := file.Close(); err != nil {
		os.Remove(path)
		return "", fmt.Errorf("close proxy operation file: %w", err)
	}
	return path, nil
}

// readSettings parses proxy.conf the same way k2s_proxy_config_http and Get-ProxyConfig do.
// A missing file means that no proxy is configured.
func (p *linuxProxyProvider) readSettings() (*ProxySettings, error) {
	settings := &ProxySettings{ProxyOverrides: []string{}}
	file, err := os.Open(filepath.Join(p.configDir, linuxProxyConfigFile))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return settings, nil
		}
		return nil, fmt.Errorf("read proxy configuration: %w", err)
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		key, value, found := strings.Cut(scanner.Text(), "=")
		if !found {
			continue
		}
		value = strings.NewReplacer(`"`, "", "'", "", "\r", "").Replace(strings.TrimSpace(value))
		switch strings.TrimSpace(key) {
		case "http_proxy":
			settings.Proxy = value
		case "no_proxy":
			for _, entry := range strings.Split(value, ",") {
				if entry = strings.TrimSpace(entry); entry != "" {
					settings.ProxyOverrides = append(settings.ProxyOverrides, entry)
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read proxy configuration: %w", err)
	}
	return settings, nil
}

func validateLinuxProxyUri(uri string) error {
	parsed, err := url.Parse(uri)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("invalid proxy '%s': expected an absolute http or https URI, e.g. http://proxy.example.com:8080", redactProxyUri(uri))
	}
	if strings.ContainsAny(uri, " \t\r\n\"'\\`$;") {
		return fmt.Errorf("invalid proxy '%s': the URI must not contain whitespace, quotes or shell metacharacters; percent-encode them", redactProxyUri(uri))
	}
	return nil
}

func validateLinuxNoProxyEntries(entries []string) error {
	if len(entries) == 0 {
		return errors.New("no proxy overrides specified")
	}
	for _, entry := range entries {
		if !linuxNoProxyEntryPattern.MatchString(entry) {
			return fmt.Errorf("invalid proxy override '%s': expected a host name, domain, IP address or CIDR", entry)
		}
	}
	return nil
}

// redactProxyUri removes user information so that credentials never appear in error messages.
func redactProxyUri(uri string) string {
	parsed, err := url.Parse(uri)
	if err != nil || parsed.User == nil {
		if strings.Contains(uri, "@") {
			return "<redacted>"
		}
		return uri
	}
	parsed.User = url.User("<redacted>")
	return parsed.String()
}
