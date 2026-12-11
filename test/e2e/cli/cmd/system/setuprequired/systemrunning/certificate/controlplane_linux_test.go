// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package certificate

import (
	"context"
	"os"
	"os/user"
	"path/filepath"

	. "github.com/onsi/gomega"
)

// execOnControlPlane runs a shell command on the native control plane, which is this host, and returns its output.
func execOnControlPlane(ctx context.Context, command string) string {
	return suite.Cli("bash").MustExec(ctx, "-c", command)
}

// userKubeconfigPath returns the kubeconfig that 'k2s system certificate renew' refreshes: the one of the user who
// invoked sudo.
func userKubeconfigPath() string {
	account, err := user.Current()
	if name := os.Getenv("SUDO_USER"); name != "" {
		account, err = user.Lookup(name)
	}
	Expect(err).ToNot(HaveOccurred())
	return filepath.Join(account.HomeDir, ".kube", "config")
}
