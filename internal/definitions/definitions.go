// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package definitions

import "time"

const (
	// TODO: configure centrally in config.json eventually
	SSHRemoteUser            = "remote"
	SSHDefaultPort    uint16 = 22
	SSHDefaultTimeout        = 30 * time.Second

	KubeconfigName = "config"

	SetupNameK2s                   = "k2s"
	SetupNameBuildOnlyEnv          = "BuildOnlyEnv"
	K2sRuntimeConfigFileName       = "setup.json"
	EffectiveInstallConfigFileName = "effective-install-config.json"
	EffectiveInstallConfigPathKey  = "EffectiveInstallConfigPath"
	SetupCorruptedKey              = "Corrupted"
	LegacyClusterName              = "kubernetes"

	// Container runtimes selectable for the Linux nodes of a cluster.
	LinuxRuntimeContainerd = "containerd"
	LinuxRuntimeCrio       = "crio"
	// DefaultLinuxRuntime is used for new installations that do not select a runtime.
	DefaultLinuxRuntime = LinuxRuntimeCrio
	// LegacyLinuxRuntime is the runtime of installations whose setup config predates the runtime selection.
	LegacyLinuxRuntime = LinuxRuntimeCrio

	// SetupConfigDirEnvVar overrides the K2s setup config directory ('configDir.k2s')
	// for child processes (e.g. the PowerShell upgrade scripts). When set, it takes
	// precedence over the 'configDir.k2s' entry of the running package's cfg/config.json.
	// It is used during 'k2s system upgrade' to point the upgrade scripts to the setup
	// config of the already installed K2s, which may reside in a customized location.
	SetupConfigDirEnvVar = "K2S_SETUP_CONFIG_DIR"

	K2sUsersPrefix = "k2s-"
	K2sUserGroup   = K2sUsersPrefix + "users"
)
