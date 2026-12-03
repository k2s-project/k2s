// SPDX-FileCopyrightText: © 2026 The K2s Authors
//
// SPDX-License-Identifier: Apache-2.0

package windowsexporter

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gexec"
)

// Monitoring has multiple readiness waits followed by updates and addon registration.
const monitoringEnableTimeout = 20 * time.Minute

var monitoringEnable monitoringCommand

func TestMonitoringTimeoutDoesNotMarkCommandExited(t *testing.T) {
	exited := make(chan struct{})
	command := monitoringCommand{exited: exited}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	if err := command.wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait returned %v, want deadline exceeded", err)
	}
	if !command.running() {
		t.Fatal("cleanup must not run while the timed-out command is still active")
	}
	close(exited)
	if command.running() {
		t.Fatal("cleanup should be allowed once the command exits")
	}
	if err := command.wait(context.Background()); err != nil {
		t.Fatalf("wait failed after the command exited: %v", err)
	}
}

type monitoringCommand struct {
	exited <-chan struct{}
}

func (c monitoringCommand) wait(ctx context.Context) error {
	select {
	case <-c.exited:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c monitoringCommand) running() bool {
	if c.exited == nil {
		return false
	}
	select {
	case <-c.exited:
		return false
	default:
		return true
	}
}

func enableMonitoring(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, monitoringEnableTimeout)
	defer cancel()
	Expect(ctx.Err()).To(Succeed())

	command := exec.Command(suite.K2sCli().Path(), "addons", "enable", "monitoring", "-o")
	GinkgoWriter.Printf(">>> EXEC: %s (timeout: %s)\n", command, monitoringEnableTimeout)
	session, err := gexec.Start(command, GinkgoWriter, GinkgoWriter)
	Expect(err).NotTo(HaveOccurred())
	monitoringEnable = monitoringCommand{exited: session.Exited}

	if err := monitoringEnable.wait(ctx); err != nil {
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
	if monitoringEnable.running() {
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
