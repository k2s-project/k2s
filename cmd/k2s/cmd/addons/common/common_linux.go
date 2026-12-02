// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package common

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func validateDefaultBackupDir(dir string) error {
	for current := filepath.Clean(dir); ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil {
			return fmt.Errorf("inspecting default addons backup directory failed: %w", err)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 ||
			stat.Uid != 0 || info.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("default addons backup directory '%s' and its parents must be root-owned directories not writable by group or others", current)
		}
		if current == "/" {
			break
		}
	}
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("inspecting default addons backup directory failed: %w", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("default addons backup directory '%s' must have mode 0700", dir)
	}
	return nil
}
