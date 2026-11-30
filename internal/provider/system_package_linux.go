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