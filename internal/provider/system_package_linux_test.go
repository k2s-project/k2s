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

func TestFullPackageArgsProfileAndAddons(t *testing.T) {
	args, err := fullPackageArgs(SystemPackageConfig{OutputDir: "/o", PackageName: "k.zip", Profile: "Lite", AddonsList: "ingress nginx,monitoring"})
	if err != nil || len(args) != 8 || args[4] != "--profile" || args[5] != "Lite" || args[7] != "ingress nginx,monitoring" {
		t.Fatalf("unexpected: %v %v", args, err)
	}
}

func TestPackageUnsupportedOptions(t *testing.T) {
	if err := (&linuxSystemProvider{}).Package(SystemPackageConfig{NodePackage: true, CertificatePath: "c.pfx"}); err == nil {
		t.Fatal("expected error for certificate without password")
	}
	if _, err := deltaPackageArgs(SystemPackageConfig{OutputDir: "/o", PackageName: "d.zip", BasePackagePath: "a", TargetPackagePath: "b", ForDeltaPackage: true, K8sBinsPath: "/x"}); err == nil {
		t.Fatal("expected error for k8s-bins")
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

func TestDeltaPackageArgsCertificate(t *testing.T) {
	cfg := SystemPackageConfig{OutputDir: "/o", PackageName: "d.zip", BasePackagePath: "/a.zip", TargetPackagePath: "/b.zip", ForDeltaPackage: true, CertificatePath: "/cert.pfx", CertificatePassword: "secret"}
	args, err := deltaPackageArgs(cfg)
	if err != nil || len(args) != 10 || args[8] != "--certificate" || args[9] != "/cert.pfx" {
		t.Fatalf("unexpected: %v %v", args, err)
	}
	cfg.CertificatePassword = ""
	if _, err := deltaPackageArgs(cfg); err == nil {
		t.Fatal("expected error for certificate without password")
	}
}

func TestFullPackageArgsK8sBins(t *testing.T) {
	args, err := fullPackageArgs(SystemPackageConfig{OutputDir: "/o", PackageName: "k.zip", K8sBinsPath: "/bins"})
	if err != nil || len(args) != 6 || args[4] != "--k8s-bins" || args[5] != "/bins" {
		t.Fatalf("unexpected: %v %v", args, err)
	}
}

func TestFullPackageArgsOfflineInstallation(t *testing.T) {
	args, err := fullPackageArgs(SystemPackageConfig{OutputDir: "/o", PackageName: "k.zip", ForOfflineInstallation: true})
	if err != nil || len(args) != 5 || args[4] != "--for-offline-installation" {
		t.Fatalf("unexpected: %v %v", args, err)
	}
}

func TestFullPackageArgsCertificate(t *testing.T) {
	args, err := fullPackageArgs(SystemPackageConfig{OutputDir: "/o", PackageName: "k.zip", CertificatePath: "/cert.pfx", CertificatePassword: "secret"})
	if err != nil || len(args) != 6 || args[4] != "--certificate" || args[5] != "/cert.pfx" {
		t.Fatalf("unexpected: %v %v", args, err)
	}
}

func TestFullPackageArgsCertificateRequiresPassword(t *testing.T) {
	for _, cfg := range []SystemPackageConfig{
		{OutputDir: "/o", PackageName: "k.zip", CertificatePath: "/cert.pfx"},
		{OutputDir: "/o", PackageName: "k.zip", CertificatePassword: "secret"},
		{OutputDir: "/o", PackageName: "k.zip", CertificatePath: "/cert.pfx", CertificatePassword: "line\nbreak"},
	} {
		if _, err := fullPackageArgs(cfg); err == nil {
			t.Fatal("expected error for invalid certificate credentials")
		}
	}
}
