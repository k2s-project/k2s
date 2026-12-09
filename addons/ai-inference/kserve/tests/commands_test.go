// SPDX-FileCopyrightText: (c) 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package kserve_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/k2s-project/k2s/cmd/k2s/cmd/addons/generic"
	"github.com/k2s-project/k2s/cmd/k2s/cmd/addons/status"
	"github.com/k2s-project/k2s/internal/core/addons"
	"github.com/spf13/cobra"
)

func TestGroupedAddonCommands(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	all, err := addons.LoadAddons(root)
	if err != nil {
		t.Fatal(err)
	}
	var selected addons.Addons
	for _, addon := range all {
		if addon.Metadata.Name == "kserve" {
			t.Fatal("standalone kserve command is still registered")
		}
		if addon.Metadata.Name == "ai-inference" {
			selected = append(selected, addon)
		}
	}
	if len(selected) != 1 || len(selected[0].Spec.Implementations) != 1 {
		t.Fatalf("expected one inference category and implementation, got %+v", selected)
	}
	addon := selected[0]
	implementation := addon.Spec.Implementations[0]
	expectedDirectory := filepath.Join(root, "addons", "ai-inference", "kserve")
	if implementation.Directory != expectedDirectory || implementation.ExportDirectoryName != "ai-inference-kserve" {
		t.Fatalf("incorrect implementation paths: %+v", implementation)
	}
	for _, command := range *implementation.Commands {
		if _, err := os.Stat(filepath.Join(addon.Directory, command.Script.SubPath)); err != nil {
			t.Fatal(err)
		}
	}
	for _, relative := range implementation.OfflineUsage.LinuxResources.AdditionalImagesFiles {
		if _, err := os.Stat(filepath.Join(implementation.Directory, relative)); err != nil {
			t.Fatal(err)
		}
	}

	commands, err := generic.NewCommands(selected)
	if err != nil {
		t.Fatal(err)
	}
	parent := &cobra.Command{Use: "addons"}
	parent.AddCommand(commands...)
	parent.AddCommand(status.NewCommand(selected))
	for _, verb := range []string{"enable", "disable", "status"} {
		t.Run(verb, func(t *testing.T) {
			command, remaining, err := parent.Find([]string{verb, "ai-inference", "kserve"})
			if err != nil || len(remaining) != 0 || command == nil || command.Name() != "kserve" || command.RunE == nil {
				t.Fatalf("grouped command did not resolve: command=%v, remaining=%v, err=%v", command, remaining, err)
			}
			if verb == "enable" {
				if err := command.ParseFlags([]string{"--model", "qwen-cpu"}); err != nil {
					t.Fatal(err)
				}
				model, err := command.Flags().GetString("model")
				if err != nil || model != "qwen-cpu" {
					t.Fatalf("model flag did not resolve: model=%q, err=%v", model, err)
				}
			}
		})
	}
}
