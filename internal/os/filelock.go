// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package os

import (
	"fmt"
	bos "os"
	"path/filepath"
	"time"
)

const (
	FileLockSuffix         = ".lock"
	fileLockRetryInterval  = 100 * time.Millisecond
	fileLockAcquireTimeout = 30 * time.Second
	fileLockStaleAfter     = 60 * time.Second
)

// WithFileLock runs fn while holding '<path>.lock', an exclusively created lock file shared with the
// PowerShell (Invoke-WithFileLock) and Bash (k2s_node_with_config_lock) writers, so read-modify-write
// transactions on the same file from different processes cannot lose each other's updates.
// A lock file older than one minute is treated as left behind by a crashed writer and removed.
func WithFileLock(path string, fn func() error) error {
	lockPath := path + FileLockSuffix
	if err := bos.MkdirAll(filepath.Dir(lockPath), 0755); err != nil {
		return fmt.Errorf("create lock directory for '%s': %w", lockPath, err)
	}

	deadline := time.Now().Add(fileLockAcquireTimeout)
	for {
		lockFile, err := bos.OpenFile(lockPath, bos.O_CREATE|bos.O_EXCL|bos.O_WRONLY, 0600)
		if err == nil {
			defer func() {
				lockFile.Close()
				bos.Remove(lockPath)
			}()
			return fn()
		}
		if info, statErr := bos.Stat(lockPath); statErr == nil && time.Since(info.ModTime()) > fileLockStaleAfter {
			if bos.Remove(lockPath) == nil {
				continue
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for lock file '%s': %w", lockPath, err)
		}
		time.Sleep(fileLockRetryInterval)
	}
}
