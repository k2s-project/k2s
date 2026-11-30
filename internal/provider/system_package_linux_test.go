// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"testing"
)

func TestFullPackageArgs(t *testing.T) {
	args, err := fullPackageArgs(SystemPackageConfig{OutputDir: "/o", PackageName: "k.zip", IncludeGPU: true})
	if err != nil || len(args) != 5 || args[4] != "--include-gpu" {
		t.Fatalf("unexpected: %v %v", args, err)
	}
	if _, err := fullPackageArgs(SystemPackageConfig{PackageName: "k.zip"}); err == nil {
		t.Fatal("expected error for missing output dir")
	}
}

func TestDeltaPackageArgs(t *testing.T) {
	cfg := SystemPackageConfig{OutputDir: "/o", PackageName: "d.zip", BasePackagePath: "/a.zip", TargetPackagePath: "/b.zip"}
	args, err := deltaPackageArgs(cfg)
	if err != nil || len(args) != 8 || args[5] != "/a.zip" || args[7] != "/b.zip" {
		t.Fatalf("unexpected: %v %v", args, err)
	}
	cfg.TargetPackagePath = ""
	if _, err := deltaPackageArgs(cfg); err == nil {
		t.Fatal("expected error for missing target package")
	}
}