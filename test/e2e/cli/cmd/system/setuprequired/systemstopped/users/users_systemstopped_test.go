// SPDX-FileCopyrightText:  © 2025 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package users

import (
	"context"
	"runtime"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/k2s-project/k2s/internal/cli"
	"github.com/k2s-project/k2s/internal/logging"
	"github.com/k2s-project/k2s/test/framework"
)

var suite *framework.K2sTestSuite

func TestUsers(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "system users Acceptance Tests", Label("cli", "system", "users", "acceptance", "setup-required", "system-stopped", "linux-host"))
}

var _ = BeforeSuite(func(ctx context.Context) {
	suite = framework.Setup(ctx, framework.SystemMustBeStopped, framework.ClusterTestStepPollInterval(100*time.Millisecond))
})

var _ = AfterSuite(func(ctx context.Context) {
	suite.TearDown(ctx)
})

var _ = Describe("system users", func() {
	When("system stopped", func() {
		When("running on a Linux host", func() {
			BeforeEach(func() {
				if runtime.GOOS != "linux" {
					Skip("Linux host only")
				}
				GinkgoT().Setenv(logging.LogRootEnvVar, GinkgoT().TempDir())
			})

			DescribeTable("warns that admission is unsupported",
				func(ctx SpecContext, flag string) {
					output, _ := suite.K2sCli().ExpectedExitCode(cli.ExitCodeFailure).Exec(ctx, "system", "users", "add", flag, "non-existent")

					Expect(output).To(SatisfyAll(
						ContainSubstring("WARNING"),
						ContainSubstring("Adding K2s users is not supported on Linux hosts"),
						ContainSubstring("No changes were made"),
						Not(ContainSubstring("system is stopped")),
						Not(ContainSubstring("completed in")),
					))
				},
				Entry("by name", "--username"),
				Entry("by ID", "--id"),
			)
		})

		When("running on a Windows host", func() {
			BeforeEach(func() {
				if runtime.GOOS != "windows" {
					Skip("Windows host only")
				}
			})

			DescribeTable("warns that the system is stopped",
				func(ctx SpecContext, flag string) {
					output, _ := suite.K2sCli().ExpectedExitCode(cli.ExitCodeFailure).Exec(ctx, "system", "users", "add", flag, "non-existent")

					Expect(output).To(SatisfyAll(
						ContainSubstring("WARNING"),
						ContainSubstring("system is stopped"),
					))
				},
				Entry("by name", "--username"),
				Entry("by ID", "--id"),
			)
		})
	})
})
