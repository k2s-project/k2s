// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package certificate

import (
	"context"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/k2s-project/k2s/internal/cli"
	"github.com/k2s-project/k2s/test/framework"
)

func TestCertificateRenew(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "system certificate renew Acceptance Tests", Label("cli", "system", "certificate", "acceptance", "setup-required", "system-stopped", "linux-host"))
}

var suite *framework.K2sTestSuite

var _ = BeforeSuite(func(ctx context.Context) {
	suite = framework.Setup(ctx, framework.SystemMustBeStopped, framework.ClusterTestStepPollInterval(100*time.Millisecond))
})

var _ = AfterSuite(func(ctx context.Context) {
	suite.TearDown(ctx)
})

var _ = Describe("system certificate renew", func() {
	When("system stopped", func() {
		It("prints a system-not-running warning and exits with non-zero", func(ctx context.Context) {
			output, _ := suite.K2sCli().ExpectedExitCode(cli.ExitCodeFailure).Exec(ctx, "system", "certificate", "renew")

			Expect(output).To(SatisfyAll(
				ContainSubstring("WARNING"),
				MatchRegexp(`(?i)system is stopped|K2s is not running`),
			))
		})
	})
})
