// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package restore

import "archive/zip"

func openZipReader(path string, _ bool) (*zip.Reader, func() error, error) {
	reader, err := zip.OpenReader(path)
	if err != nil {
		return nil, nil, err
	}
	return &reader.Reader, reader.Close, nil
}
