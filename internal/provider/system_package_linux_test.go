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

func TestPackageDeltaNotSupported(t *testing.T) {
	p := &linuxSystemProvider{}
	if err := p.Package(SystemPackageConfig{ForDeltaPackage: true}); err == nil {
		t.Fatal("expected NotSupported")
	}
}