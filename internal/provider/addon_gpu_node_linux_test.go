// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// newGpuNodeTestProvider returns a provider whose host/addon scripts are the given stubs.
func newGpuNodeTestProvider(t *testing.T, scripts map[string]string) (*linuxAddonProvider, string) {
	t.Helper()
	installDir := t.TempDir()
	scriptDir := filepath.Join(installDir, "lib", "scripts", "linux", "debian", "host", "addon")
	if err := os.MkdirAll(scriptDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range scripts {
		if err := os.WriteFile(filepath.Join(scriptDir, name), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	configDir := t.TempDir()
	return &linuxAddonProvider{installDir: installDir, configDir: configDir}, configDir
}

func writeSetupConfig(t *testing.T, configDir string, enabledAddons ...string) {
	t.Helper()
	addons := []map[string]string{}
	for _, name := range enabledAddons {
		addons = append(addons, map[string]string{"Name": name, "Implementation": ""})
	}
	data, err := json.Marshal(map[string]any{"EnabledAddons": addons})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "setup.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func enabledAddonNames(t *testing.T, configDir string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(configDir, "setup.json"))
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		EnabledAddons []struct{ Name string }
	}
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, addon := range config.EnabledAddons {
		names = append(names, addon.Name)
	}
	return names
}

func TestGpuNodeEnableArgs(t *testing.T) {
	for name, tc := range map[string]struct {
		configDir           string
		params              map[string]string
		preserveTimeSlicing bool
		expected            []string
	}{
		"no parameters":         {params: map[string]string{}, expected: []string{"--install-dir", "/opt/k2s"}},
		"config directory":      {configDir: "/var/lib/k2s", params: map[string]string{}, expected: []string{"--install-dir", "/opt/k2s", "--config-dir", "/var/lib/k2s"}},
		"time slices":           {params: map[string]string{"timeslices": "4"}, expected: []string{"--install-dir", "/opt/k2s", "--time-slices", "4"}},
		"preserve time slicing": {params: map[string]string{"node": "gpu-2"}, preserveTimeSlicing: true, expected: []string{"--install-dir", "/opt/k2s", "--preserve-time-slicing", "--node", "gpu-2"}},
		"nodes":                 {configDir: "/var/lib/k2s", params: map[string]string{"node": "gpu-1,gpu-2"}, expected: []string{"--install-dir", "/opt/k2s", "--config-dir", "/var/lib/k2s", "--node", "gpu-1,gpu-2"}},
		"unrelated argument":    {params: map[string]string{"showlogs": "true"}, expected: []string{"--install-dir", "/opt/k2s"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := &linuxAddonProvider{installDir: "/opt/k2s", configDir: tc.configDir}
			if actual := p.gpuNodeEnableArgs(tc.params, tc.preserveTimeSlicing); !slices.Equal(actual, tc.expected) {
				t.Fatalf("expected %v, got %v", tc.expected, actual)
			}
		})
	}
}

func TestRunCommand_EnableGpuNode_PassesParametersToScriptAndRecordsAddon(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args")
	p, configDir := newGpuNodeTestProvider(t, map[string]string{
		"Enable-GpuNode.sh": "#!/usr/bin/env bash\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\n",
	})
	writeSetupConfig(t, configDir)

	err := p.RunCommand(AddonRunCommandConfig{AddonName: "gpu-node", CommandName: "enable", Params: []string{"-TimeSlices", "4"}})
	if err != nil {
		t.Fatalf("enable failed: %v", err)
	}

	recorded, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Fields(string(recorded))
	if !slices.Contains(args, "--time-slices") || !slices.Contains(args, "4") {
		t.Fatalf("expected --time-slices 4 to reach the script, got %v", args)
	}
	if names := enabledAddonNames(t, configDir); !slices.Equal(names, []string{"gpu-node"}) {
		t.Fatalf("expected gpu-node to be recorded as enabled, got %v", names)
	}
}

func TestEnableGpuNode_AlreadyEnabled(t *testing.T) {
	p, configDir := newGpuNodeTestProvider(t, map[string]string{"Enable-GpuNode.sh": "#!/usr/bin/env bash\nexit 1\n"})
	writeSetupConfig(t, configDir, "gpu-node")

	err := p.Enable(AddonEnableConfig{Name: "gpu-node"})

	if err == nil || !strings.Contains(err.Error(), "already enabled") {
		t.Fatalf("expected an already-enabled error, got: %v", err)
	}
}

func TestEnableGpuNode_RejectsContainerdClusterBeforeRunningTheScript(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	p, configDir := newGpuNodeTestProvider(t, map[string]string{
		"Enable-GpuNode.sh": "#!/usr/bin/env bash\ntouch '" + marker + "'\n",
	})
	if err := os.WriteFile(filepath.Join(configDir, "setup.json"), []byte(`{"LinuxContainerRuntime":"containerd"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	err := p.Enable(AddonEnableConfig{Name: "gpu-node", Params: map[string]string{"node": "gpu-1"}})

	if !errors.Is(err, ErrNotSupported) || !strings.Contains(err.Error(), "CRI-O runtime only") {
		t.Fatalf("expected a not-supported error naming CRI-O, got: %v", err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("Enable-GpuNode.sh must not run on a containerd cluster")
	}
	if names := enabledAddonNames(t, configDir); len(names) != 0 {
		t.Fatalf("expected no addon to be recorded as enabled, got %v", names)
	}
}

func TestEnableGpuNode_AlreadyEnabledAllowsAdditionalNodeAndPreservesTimeSlicing(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args")
	p, configDir := newGpuNodeTestProvider(t, map[string]string{
		"Enable-GpuNode.sh": "#!/usr/bin/env bash\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\n",
	})
	writeSetupConfig(t, configDir, "gpu-node", "metrics")

	if err := p.Enable(AddonEnableConfig{Name: "gpu-node", Params: map[string]string{"node": "gpu-2"}}); err != nil {
		t.Fatalf("additional node preparation failed: %v", err)
	}

	recorded, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Fields(string(recorded))
	if !slices.Contains(args, "--node") || !slices.Contains(args, "gpu-2") || !slices.Contains(args, "--preserve-time-slicing") {
		t.Fatalf("expected node preparation to preserve time-slicing configuration, got %v", args)
	}
	if names := enabledAddonNames(t, configDir); !slices.Equal(names, []string{"gpu-node", "metrics"}) {
		t.Fatalf("an already-enabled addon must not be recorded again, got %v", names)
	}
}

func TestEnableGpuNode_AlreadyEnabledExplicitTimeSlicesAreApplied(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args")
	p, configDir := newGpuNodeTestProvider(t, map[string]string{
		"Enable-GpuNode.sh": "#!/usr/bin/env bash\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\n",
	})
	writeSetupConfig(t, configDir, "gpu-node")

	if err := p.Enable(AddonEnableConfig{Name: "gpu-node", Params: map[string]string{"node": "gpu-2", "timeslices": "4"}}); err != nil {
		t.Fatalf("additional node preparation failed: %v", err)
	}

	recorded, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Fields(string(recorded))
	if !slices.Contains(args, "--time-slices") || !slices.Contains(args, "4") || slices.Contains(args, "--preserve-time-slicing") {
		t.Fatalf("expected explicit time-slicing configuration to be applied, got %v", args)
	}
}

func TestEnableGpuNode_ScriptFailureIsReportedAndAddonIsNotRecorded(t *testing.T) {
	p, configDir := newGpuNodeTestProvider(t, map[string]string{
		"Enable-GpuNode.sh": "#!/usr/bin/env bash\necho 'No node is prepared for GPU workloads.' >&2\nexit 1\n",
	})
	writeSetupConfig(t, configDir)

	err := p.Enable(AddonEnableConfig{Name: "gpu-node"})

	if err == nil || !strings.Contains(err.Error(), "No node is prepared for GPU workloads.") {
		t.Fatalf("expected the reason of the script, got: %v", err)
	}
	if names := enabledAddonNames(t, configDir); len(names) != 0 {
		t.Fatalf("a failed enable must not be recorded, got %v", names)
	}
}

func TestEnableGpuNode_NodeSelectionReachesScript(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args")
	p, configDir := newGpuNodeTestProvider(t, map[string]string{
		"Enable-GpuNode.sh": "#!/usr/bin/env bash\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\n",
	})
	writeSetupConfig(t, configDir)

	if err := p.Enable(AddonEnableConfig{Name: "gpu-node", Params: map[string]string{"node": "gpu-1,gpu-2"}}); err != nil {
		t.Fatalf("enable failed: %v", err)
	}

	recorded, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Fields(string(recorded))
	if !slices.Contains(args, "--node") || !slices.Contains(args, "gpu-1,gpu-2") || !slices.Contains(args, configDir) {
		t.Fatalf("expected --node gpu-1,gpu-2 and --config-dir %s to reach the script, got %v", configDir, args)
	}
}

func TestDisableGpuNode_RunsScriptAndRemovesAddonFromConfig(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args")
	p, configDir := newGpuNodeTestProvider(t, map[string]string{
		"Disable-GpuNode.sh": "#!/usr/bin/env bash\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\n",
	})
	writeSetupConfig(t, configDir, "gpu-node", "metrics")

	if err := p.RunCommand(AddonRunCommandConfig{AddonName: "gpu-node", CommandName: "disable"}); err != nil {
		t.Fatalf("disable failed: %v", err)
	}

	if _, err := os.Stat(argsFile); err != nil {
		t.Fatalf("expected Disable-GpuNode.sh to run: %v", err)
	}
	if names := enabledAddonNames(t, configDir); !slices.Equal(names, []string{"metrics"}) {
		t.Fatalf("expected only metrics to stay enabled, got %v", names)
	}
}
