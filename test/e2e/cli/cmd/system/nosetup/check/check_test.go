// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package check

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	checkCmd "github.com/k2s-project/k2s/cmd/k2s/cmd/system/check"
	"github.com/k2s-project/k2s/internal/cli"
	"github.com/k2s-project/k2s/internal/definitions"
	"github.com/k2s-project/k2s/test/framework"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestSystemCheckNotInstalled(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "system check no setup Acceptance Tests", Label("cli", "system", "check", "acceptance", "no-setup", "linux-host"))
}

var suite *framework.K2sTestSuite

var _ = BeforeSuite(func(ctx context.Context) {
	suite = framework.Setup(ctx, framework.NoSetupInstalled)
	DeferCleanup(suite.TearDown)
	_, err := os.Stat(filepath.Join(suite.SetupInfo().Config.Host().K2sSetupConfigDir(), definitions.K2sRuntimeConfigFileName))
	if err == nil {
		Skip("K2s is installed")
	}
	Expect(errors.Is(err, os.ErrNotExist)).To(BeTrue(), "K2s must not be installed: %v", err)
})

var _ = Describe("system check when K2s is not installed", func() {
	It("reports that K2s is not installed in text output", func(ctx context.Context) {
		output, _ := suite.K2sCli().ExpectedExitCode(cli.ExitCodeFailure).Exec(ctx, "system", "check")
		Expect(output).To(ContainSubstring("not installed"))
	})

	It("reports the not-installed error in JSON output", func(ctx context.Context) {
		output, _ := suite.K2sCli().ExpectedExitCode(cli.ExitCodeFailure).Exec(ctx, "system", "check", "-o", "json")
		var report checkCmd.PrintCheck
		Expect(json.Unmarshal([]byte(output), &report)).To(Succeed(), output)
		Expect(report.Error).NotTo(BeNil())
		Expect(*report.Error).To(Equal("system-not-installed"))
		Expect(report.Results).To(BeNil())
		Expect(report.Summary).To(BeNil())
	})
})
