// SPDX-FileCopyrightText: © 2026 The K2s Authors
//
// SPDX-License-Identifier: Apache-2.0

package windowsexporter

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/k2s-project/k2s/test/e2e/addons/windows-exporter/monitoringcommand"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gexec"
)

// Monitoring has multiple readiness waits followed by updates and addon registration.
const monitoringEnableTimeout = 20 * time.Minute

var monitoringEnable monitoringcommand.Command

func enableMonitoring(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, monitoringEnableTimeout)
	defer cancel()
	Expect(ctx.Err()).To(Succeed())

	command := exec.Command(suite.K2sCli().Path(), "addons", "enable", "monitoring", "-o")
	GinkgoWriter.Printf(">>> EXEC: %s (timeout: %s)\n", command, monitoringEnableTimeout)
	session, err := gexec.Start(command, GinkgoWriter, GinkgoWriter)
	Expect(err).NotTo(HaveOccurred())
	monitoringEnable = monitoringcommand.New(session.Exited)

	if err := monitoringEnable.Wait(ctx); err != nil {
		collectMonitoringRolloutDiagnostics(context.WithoutCancel(ctx))
		// Killing the CLI alone may leave its PowerShell child changing the cluster.
		AbortSuite(fmt.Sprintf("Monitoring enable did not complete within the test budget: %v", err))
	}
	if exitCode := session.ExitCode(); exitCode != 0 {
		collectMonitoringRolloutDiagnostics(context.WithoutCancel(ctx))
		Fail(fmt.Sprintf("Monitoring enable exited with code %d", exitCode))
	}
}

func disableMonitoring(ctx context.Context) bool {
	if monitoringEnable.Running() {
		GinkgoWriter.Println("Skipping monitoring cleanup: monitoring enable is still running")
		return false
	}
	suite.K2sCli().MustExec(ctx, "addons", "disable", "monitoring", "-o")
	return true
}

func collectMonitoringRolloutDiagnostics(ctx context.Context) {
	for _, args := range [][]string{
		{"get", "deployments,daemonsets,statefulsets,pods", "-n", "monitoring", "-o", "wide"},
		{"describe", "pods", "-n", "monitoring"},
		{"get", "events", "-n", "monitoring", "--sort-by=.metadata.creationTimestamp"},
	} {
		output, err := exporterDiagnosticCommand(ctx, suite.Kubectl().Path(), args...)
		GinkgoWriter.Printf("[MonitoringDiag] kubectl %s\n%s\n", strings.Join(args, " "), output)
		if err != nil {
			GinkgoWriter.Printf("[MonitoringDiag] Collection failed: %v\n", err)
		}
	}
}
