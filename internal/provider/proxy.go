// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package provider

// ProxyProvider abstracts the management of the K2s proxy settings (upstream proxy and no-proxy list).
// On Windows: delegates to PowerShell scripts.
// On Linux: reads the proxy configuration natively and applies changes through Bash scripts.
type ProxyProvider interface {
	// Get returns the configured upstream proxy; empty if none is configured.
	Get(config ProxyQueryConfig) (string, error)

	// Show returns the configured upstream proxy and the no-proxy list.
	Show(config ProxyQueryConfig) (*ProxySettings, error)

	// ListOverrides returns the no-proxy list.
	ListOverrides(config ProxyQueryConfig) ([]string, error)

	// Set sets the upstream proxy and applies it to the K2s services.
	Set(config ProxySetConfig) error

	// Reset removes the upstream proxy and the user-defined no-proxy entries.
	Reset(config ProxyResetConfig) error

	// AddOverrides adds entries to the no-proxy list.
	AddOverrides(config ProxyOverridesConfig) error

	// DeleteOverrides removes entries from the no-proxy list.
	DeleteOverrides(config ProxyOverridesConfig) error
}

// ProxySettings holds the persisted proxy settings.
type ProxySettings struct {
	Proxy          string
	ProxyOverrides []string
}

// ProxyQueryConfig holds parameters for read-only proxy operations.
type ProxyQueryConfig struct {
	ShowOutput bool
}

// ProxySetConfig holds parameters for setting the upstream proxy.
type ProxySetConfig struct {
	Uri string
	// LinuxOnly indicates that the cluster has no Windows worker to update.
	LinuxOnly  bool
	ShowOutput bool
}

// ProxyResetConfig holds parameters for resetting the proxy settings.
type ProxyResetConfig struct {
	// LinuxOnly indicates that the cluster has no Windows worker to update.
	LinuxOnly  bool
	ShowOutput bool
}

// ProxyOverridesConfig holds parameters for adding or deleting no-proxy entries.
type ProxyOverridesConfig struct {
	Overrides []string
	// LinuxOnly indicates that the cluster has no Windows worker to update.
	LinuxOnly  bool
	ShowOutput bool
}
