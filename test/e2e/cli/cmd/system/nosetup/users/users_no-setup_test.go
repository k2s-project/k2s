// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package users

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/k2s-project/k2s/internal/cli"
	"github.com/k2s-project/k2s/internal/definitions"
	"github.com/k2s-project/k2s/internal/logging"
	"github.com/k2s-project/k2s/test/framework"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestSystemUsersNotInstalled(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "system users no setup Acceptance Tests", Label("cli", "ci", "system", "users", "acceptance", "no-setup", "linux-host"))
}

var suite *framework.K2sTestSuite

var _ = BeforeSuite(func(ctx context.Context) {
	suite = framework.Setup(ctx,
		framework.NoSetupInstalled,
		framework.ClusterTestStepPollInterval(100*time.Millisecond),
		framework.ClusterTestStepTimeout(time.Minute))
	DeferCleanup(suite.TearDown)
})

var _ = Describe("users add without an installed cluster", func() {
	BeforeEach(func() {
		_, err := os.Stat(filepath.Join(suite.SetupInfo().Config.Host().K2sSetupConfigDir(), definitions.K2sRuntimeConfigFileName))
		Expect(err).To(MatchError(fs.ErrNotExist), "K2s must not be installed")
	})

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
					Not(ContainSubstring("not installed")),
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

		DescribeTable("warns that the system is not installed",
			func(ctx SpecContext, flag string) {
				output, _ := suite.K2sCli().ExpectedExitCode(cli.ExitCodeFailure).Exec(ctx, "system", "users", "add", flag, "non-existent")

				Expect(output).To(SatisfyAll(
					ContainSubstring("WARNING"),
					ContainSubstring("not installed"),
				))
			},
			Entry("by name", "--username"),
			Entry("by ID", "--id"),
		)
	})
})
