// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const fullPackageScript = "lib/scripts/linux/debian/host/system/package/New-K2sPackage.sh"
const deltaPackageScript = "lib/scripts/linux/debian/host/system/package/New-K2sDeltaPackage.sh"
const nodeSigningScript = "lib/scripts/linux/debian/host/system/package/Sign-K2sNodePackage.sh"
const nodeDeltaPackageScript = "lib/scripts/linux/debian/host/system/package/New-K2sNodeDeltaPackage.sh"

func unsupportedPackageOptions(cfg SystemPackageConfig) error {
	if cfg.CertificatePath != "" && cfg.CertificatePassword == "" {
		return errors.New("password is required when using a certificate")
	}
	if cfg.CertificatePath == "" && cfg.CertificatePassword != "" {
		return errors.New("certificate is required when providing a password")
	}
	if strings.ContainsAny(cfg.CertificatePassword, "\r\n") {
		return errors.New("certificate password must not contain line breaks")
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
	if cfg.CertificatePath != "" {
		args = append(args, "--certificate", cfg.CertificatePath)
	}
	return args, nil
}

func (p *linuxSystemProvider) buildFullPackage(cfg SystemPackageConfig) error {
	args, err := fullPackageArgs(cfg)
	if err != nil {
		return err
	}
	return p.runPackageScript(cfg, fullPackageScript, args)
}

func (p *linuxSystemProvider) runPackageScript(cfg SystemPackageConfig, scriptPath string, args []string) error {
	env := map[string]string{"K2S_INSTALL_DIR": p.installDir}
	if cfg.Proxy != "" {
		env["K2S_PACKAGE_PROXY"] = cfg.Proxy
	}
	script := filepath.Join(p.installDir, filepath.FromSlash(scriptPath))
	if cfg.CertificatePath != "" {
		cmd := exec.CommandContext(context.Background(), "bash", append([]string{script}, args...)...)
		cmd.Env = environmentWithOverrides(env)
		cmd.Stdin = io.MultiReader(strings.NewReader(cfg.CertificatePassword), strings.NewReader("\n"))
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		return cmd.Run()
	}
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
	args := []string{"--target-dir", cfg.OutputDir, "--name", cfg.PackageName,
		"--base-package", cfg.BasePackagePath, "--target-package", cfg.TargetPackagePath}
	if cfg.CertificatePath != "" {
		args = append(args, "--certificate", cfg.CertificatePath)
	}
	return args, nil
}

func (p *linuxSystemProvider) buildDeltaPackage(cfg SystemPackageConfig) error {
	args, err := deltaPackageArgs(cfg)
	if err != nil {
		return err
	}
	return p.runPackageScript(cfg, deltaPackageScript, args)
}

func (p *linuxSystemProvider) signNodePackage(cfg SystemPackageConfig, roots ...string) error {
	args := append([]string{cfg.CertificatePath}, roots...)
	if err := p.runPackageScript(cfg, nodeSigningScript, args); err != nil {
		return fmt.Errorf("node package signing failed: %w", err)
	}
	return nil
}

func (p *linuxSystemProvider) buildNodeDeltaPackage(cfg SystemPackageConfig) error {
	args, err := deltaPackageArgs(cfg)
	if err != nil {
		return err
	}
	if cfg.OS != "" {
		args = append(args, "--os", cfg.OS)
	}
	return p.runPackageScript(cfg, nodeDeltaPackageScript, args)
}
