// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package certificate

import (
	"context"
	"path/filepath"
)

// execOnControlPlane runs a shell command on the control-plane VM over SSH and returns its output.
func execOnControlPlane(ctx context.Context, command string) string {
	controlPlaneIp := suite.SetupInfo().Config.ControlPlane().IpAddress()
	return suite.K2sCli().MustExec(ctx, "node", "exec", "-i", controlPlaneIp, "-u", "remote", "-c", command, "-r")
}

// userKubeconfigPath returns the kubeconfig that 'k2s system certificate renew' refreshes.
func userKubeconfigPath() string {
	return filepath.Join(suite.SetupInfo().Config.Host().KubeConfig().CurrentDir(), "config")
}
