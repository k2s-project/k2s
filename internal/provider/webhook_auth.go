// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package provider

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// webhookAuthScriptRelativePath is the script that provisions, verifies and renews the client certificate with which
// kube-apiserver authenticates to the ClusterIP webhook (mutual TLS).
const webhookAuthScriptRelativePath = "lib/modules/windows/node/k2s.node.module/linuxnode/distros/scripts/clusterip-webhook-auth.sh"

const webhookAuthSuccessMarker = "K2S-WEBHOOK-AUTH-OK:"

// webhookAuthScriptPath returns the script below installDir; it must be a regular file, not a symbolic link.
func webhookAuthScriptPath(installDir string) (string, error) {
	path := filepath.Join(installDir, filepath.FromSlash(webhookAuthScriptRelativePath))
	info, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("[ClusterIP-Webhook] provisioning script not available: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("[ClusterIP-Webhook] provisioning script is not a regular file: %s", path)
	}
	return path, nil
}

// webhookAuthRenewArgs returns the bash arguments of the renew command. Without force the script renews only a
// certificate that expires within 30 days; it never creates a new client CA.
func webhookAuthRenewArgs(scriptPath string, force bool) []string {
	args := []string{scriptPath, "renew"}
	if force {
		args = append(args, "--force")
	}
	return args
}

// webhookAuthOutcome maps the result of a clusterip-webhook-auth.sh run to an error. A run succeeds only with exit
// code 0 and the success marker of the command on the last non-empty output line.
func webhookAuthOutcome(command string, output []byte, runErr error) error {
	if runErr == nil {
		if lastNonEmptyLine(string(output)) == webhookAuthSuccessMarker+command {
			return nil
		}
		return fmt.Errorf("[ClusterIP-Webhook] clusterip-webhook-auth.sh %s ended without its success marker; treating it as failed\n%s", command, output)
	}
	var exitErr interface{ ExitCode() int }
	if !errors.As(runErr, &exitErr) {
		return fmt.Errorf("[ClusterIP-Webhook] clusterip-webhook-auth.sh %s could not be run: %w", command, runErr)
	}
	return fmt.Errorf("[ClusterIP-Webhook] clusterip-webhook-auth.sh %s: %s (exit code %d): %w\n%s",
		command, webhookAuthExitReason(command, exitErr.ExitCode()), exitErr.ExitCode(), runErr, output)
}

func webhookAuthExitReason(command string, exitCode int) string {
	switch exitCode {
	case 1:
		return "failed"
	case 2:
		return "usage error"
	case 3:
		return "conflict with existing configuration; nothing was changed"
	case 4:
		return "missing prerequisite"
	case 5:
		if command == "renew" {
			return "failed; the previous client certificate was restored and verified"
		}
		return "failed; the previous configuration was restored and verified"
	case 6:
		if command == "renew" {
			return "failed; restoring the previous client certificate could NOT be confirmed (backup in /etc/kubernetes/k2s-webhook-auth-backup/client.crt)"
		}
		return "failed; restoring the previous configuration could NOT be confirmed"
	default:
		return "failed with an unexpected exit code"
	}
}

func lastNonEmptyLine(text string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}
