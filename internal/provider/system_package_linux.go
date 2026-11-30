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

func fullPackageArgs(cfg SystemPackageConfig) ([]string, error) {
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