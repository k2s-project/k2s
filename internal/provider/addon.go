// SPDX-FileCopyrightText:  © 2025 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package provider

// AddonProvider abstracts addon management operations.
// On Windows: delegates to PowerShell scripts (Enable.ps1, Disable.ps1, etc.).
// On Linux: reads addon.manifest.yaml and applies manifests via kubectl directly.
type AddonProvider interface {
	// Enable enables an addon with the given parameters.
	Enable(config AddonEnableConfig) error

	// Disable disables an addon.
	Disable(config AddonDisableConfig) error

	// List returns all available addons and their status.
	List(config AddonListConfig) (*AddonListResult, error)

	// Status returns the status of specific or all addons.
	Status(config AddonStatusConfig) (*AddonStatusResult, error)

	// Export exports addon state for offline transfer.
	Export(config AddonExportConfig) error

	// Import imports addon state from an offline package.
	Import(config AddonImportConfig) error

	// Backup writes the addon data and a backup.json manifest into
	// config.BackupDir. The caller packages the directory as a zip archive.
	Backup(config AddonBackupConfig) error

	// Restore enables the addon and restores the data that the caller
	// extracted from a backup archive into config.BackupDir.
	Restore(config AddonRestoreConfig) error

	// ValidateRestore checks whether a backup can be restored without changing cluster state.
	ValidateRestore(config AddonRestoreConfig) error

	// RunCommand executes an arbitrary addon command (e.g., enable, disable,
	// update) as defined in the addon.manifest.yaml. The generic addon command
	// handler uses this to dispatch manifest-defined operations through the
	// provider instead of calling PowerShell directly.
	RunCommand(config AddonRunCommandConfig) error
}

// AddonEnableConfig holds parameters for enabling an addon.
type AddonEnableConfig struct {
	Name           string
	Implementation string
	Params         map[string]string // Dynamic parameters from addon.manifest.yaml flags
	ShowOutput     bool
}

// AddonDisableConfig holds parameters for disabling an addon.
type AddonDisableConfig struct {
	Name           string
	Implementation string
	Params         map[string]string
	ShowOutput     bool
}

// AddonListConfig holds parameters for listing addons.
type AddonListConfig struct {
	ShowOutput bool
}

// AddonListResult holds the list of available addons.
type AddonListResult struct {
	Addons []AddonInfo
}

// AddonInfo holds information about a single addon.
type AddonInfo struct {
	Name            string
	Enabled         bool
	Description     string
	Implementations []string
}

// AddonStatusConfig holds parameters for querying addon status.
type AddonStatusConfig struct {
	Name       string // Empty means all addons
	Directory  string // Full path to addon directory (required by PS Get-Status.ps1)
	ShowOutput bool
}

// AddonStatusResult holds addon status information.
type AddonStatusResult struct {
	Addons []AddonStatusInfo
}

// AddonStatusInfo holds status for a single addon.
type AddonStatusInfo struct {
	Name    string
	Enabled bool
	Props   []AddonStatusProp
}

// AddonStatusProp holds a single status property for an addon.
type AddonStatusProp struct {
	Name    string
	Value   any     // native type from PS (bool, string, float64, etc.)
	Okay    *bool   // nil = informational (cyan), non-nil = success/warning
	Message *string // optional display message (overrides Name: Value formatting)
}

// AddonExportConfig holds parameters for exporting addons as an OCI artifact.
type AddonExportConfig struct {
	OutputDir    string   // Absolute directory that receives the '.oci.tar' artifact
	Names        []string // Addons to export; empty means all addons
	OmitImages   bool     // Do not pull and package container images
	OmitPackages bool     // Do not download and package offline packages
	ShowOutput   bool
}

// AddonImportConfig holds parameters for importing addons from an exported OCI artifact.
type AddonImportConfig struct {
	ArtifactFile string   // Absolute path of the '.oci.tar' artifact
	Names        []string // Addons to import; empty means all addons of the artifact
	Nodes        string   // Comma-separated target nodes for the images; empty means the default targets
	Omit         []string // Omit options whose images are not imported
	ShowOutput   bool

	// SshPrivateKeyPath is the key used to reach additional Linux worker nodes (Linux host only).
	SshPrivateKeyPath string
}

// AddonBackupConfig holds parameters for backing up addon data.
type AddonBackupConfig struct {
	AddonName      string // Addon metadata name (e.g., "ingress")
	Implementation string // Implementation name; equals AddonName for single-implementation addons
	AddonDirectory string // Full path to the implementation directory (contains Backup.ps1 on Windows)
	BackupDir      string // Staging directory that receives the backup files and backup.json
	ShowOutput     bool
}

// AddonRestoreConfig holds parameters for restoring addon data.
type AddonRestoreConfig struct {
	AddonName      string // Addon metadata name (e.g., "ingress")
	Implementation string // Implementation name; equals AddonName for single-implementation addons
	AddonDirectory string // Full path to the implementation directory (contains Restore.ps1 on Windows)
	BackupDir      string // Staging directory holding the extracted backup files and backup.json
	// EnableParams carries pre-formatted Enable.ps1 parameters that replay the
	// placement recorded in backup.json. Only the Windows provider uses them.
	EnableParams []string
	// Params carries native enable options recorded in backup.json.
	Params map[string]string
	// InfraNodeSelector is the placement recorded in backup.json, if any.
	InfraNodeSelector string
	ShowOutput        bool
}

// AddonRunCommandConfig holds parameters for executing an arbitrary addon
// command as defined in the addon.manifest.yaml. The Params slice carries
// pre-formatted script parameters (PowerShell-style) which the Windows provider
// passes through to PS, and the Linux provider ignores for native operations.
type AddonRunCommandConfig struct {
	AddonName       string            // Addon metadata name (e.g., "dashboard")
	Implementation  string            // Selected implementation for multi-implementation addons
	CommandName     string            // Command name from manifest (e.g., "enable", "disable", "update")
	AddonDirectory  string            // Full path to addon directory
	ScriptSubPath   string            // Script path relative to addon directory (e.g., "Enable.ps1")
	Params          []string          // Pre-formatted script parameters for Windows
	ParameterValues map[string]string // Raw mapped values for native provider operations
	ShowOutput      bool
}

// addonCmdName returns the name users pass to 'k2s addons' commands, e.g.
// "registry" or "ingress nginx" for an implementation of a multi-implementation addon.
func addonCmdName(addonName, implementation string) string {
	if implementation == "" || implementation == addonName {
		return addonName
	}
	return addonName + " " + implementation
}
