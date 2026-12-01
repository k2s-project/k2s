// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"context"
	"errors"
	"path/filepath"
)

const fullPackageScript = "lib/scripts/linux/debian/host/system/package/New-K2sPackage.sh"
const deltaPackageScript = "lib/scripts/linux/debian/host/system/package/New-K2sDeltaPackage.sh"

func unsupportedPackageOptions(cfg SystemPackageConfig) error {
	if cfg.CertificatePath != "" {
		return NotSupportedError("system package --certificate",
			"Authenticode code signing is Windows-only; the Linux package ships SHA256SUMS instead")
	}
	if cfg.K8sBinsPath != "" && cfg.ForDeltaPackage {
		return NotSupportedError("system package --k8s-bins",
			"local Kubernetes binaries are only supported for full packages")
	}
	return nil
}

func fullPackageArgs(cfg SystemPackageConfig) ([]string, error) {
	if err := unsupportedPackageOptions(cfg); err != nil {
		return nil, err
	}
	if cfg.OutputDir == "" {
		return nil, errors.New("output directory must be set")
	}
	if cfg.PackageName == "" {
		return nil, errors.New("package name must be set")
	}
	args := []string{"--target-dir", cfg.OutputDir, "--name", cfg.PackageName}
	if cfg.IncludeGPU {
		args = append(args, "--include-gpu")
	}
	if cfg.Profile != "" {
		args = append(args, "--profile", cfg.Profile)
	}
	if cfg.AddonsList != "" {
		args = append(args, "--addons-list", cfg.AddonsList)
	}
	if cfg.K8sBinsPath != "" {
		args = append(args, "--k8s-bins", cfg.K8sBinsPath)
	}
	if cfg.ForOfflineInstallation {
		args = append(args, "--for-offline-installation")
	}
	return args, nil
}

func (p *linuxSystemProvider) buildFullPackage(cfg SystemPackageConfig) error {
	args, err := fullPackageArgs(cfg)
	if err != nil {
		return err
	}
	env := map[string]string{"K2S_INSTALL_DIR": p.installDir}
	if cfg.Proxy != "" {
		env["K2S_PACKAGE_PROXY"] = cfg.Proxy
	}
	script := filepath.Join(p.installDir, filepath.FromSlash(fullPackageScript))
	return runLoggedWithEnv(context.Background(), env, "bash", append([]string{script}, args...)...)
}
func deltaPackageArgs(cfg SystemPackageConfig) ([]string, error) {
	if err := unsupportedPackageOptions(cfg); err != nil {
		return nil, err
	}
	if cfg.OutputDir == "" {
		return nil, errors.New("output directory must be set")
	}
	if cfg.PackageName == "" {
		return nil, errors.New("package name must be set")
	}
	if cfg.BasePackagePath == "" || cfg.TargetPackagePath == "" {
		return nil, errors.New("base and target package paths must be set")
	}
	return []string{"--target-dir", cfg.OutputDir, "--name", cfg.PackageName,
		"--base-package", cfg.BasePackagePath, "--target-package", cfg.TargetPackagePath}, nil
}

func (p *linuxSystemProvider) buildDeltaPackage(cfg SystemPackageConfig) error {
	args, err := deltaPackageArgs(cfg)
	if err != nil {
		return err
	}
	env := map[string]string{"K2S_INSTALL_DIR": p.installDir}
	script := filepath.Join(p.installDir, filepath.FromSlash(deltaPackageScript))
	return runLoggedWithEnv(context.Background(), env, "bash", append([]string{script}, args...)...)
}
