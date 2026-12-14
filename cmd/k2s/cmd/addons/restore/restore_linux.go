// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package restore

import (
	"archive/zip"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	ac "github.com/k2s-project/k2s/cmd/k2s/cmd/addons/common"
)

func openZipReader(path string, trustedDefault bool) (*zip.Reader, func() error, error) {
	if !trustedDefault {
		reader, err := zip.OpenReader(path)
		if err != nil {
			return nil, nil, err
		}
		return &reader.Reader, reader.Close, nil
	}

	defaultDir, err := ac.EnsureDefaultBackupDir()
	if err != nil {
		return nil, nil, err
	}
	if filepath.Clean(filepath.Dir(path)) != filepath.Clean(defaultDir) {
		return nil, nil, fmt.Errorf("default backup archive is outside the private backup directory")
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("opening default backup archive without following symlinks failed: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || stat.Uid != 0 || info.Mode().Perm()&0o022 != 0 {
		_ = file.Close()
		return nil, nil, fmt.Errorf("default backup archive '%s' must be a root-owned regular file that is not group- or world-writable", path)
	}
	reader, err := zip.NewReader(file, info.Size())
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	return reader, file.Close, nil
}
