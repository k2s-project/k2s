// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package certificate

import "context"

// execOnControlPlane runs a shell command on the native control plane, which is this host, and returns its output.
func execOnControlPlane(ctx context.Context, command string) string {
	return suite.Cli("bash").MustExec(ctx, "-c", command)
}
