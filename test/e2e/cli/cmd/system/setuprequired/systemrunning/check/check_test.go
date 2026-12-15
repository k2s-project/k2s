// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package check

import (
	"context"
	"encoding/json"
	"regexp"
	"runtime"
	"strconv"
	"testing"
	"time"

	checkCmd "github.com/k2s-project/k2s/cmd/k2s/cmd/system/check"
	"github.com/k2s-project/k2s/internal/healthcheck"
	"github.com/k2s-project/k2s/test/framework"
	"github.com/k2s-project/k2s/test/framework/regex"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestSystemCheck(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "system check Acceptance Tests", Label("cli", "system", "check", "acceptance", "setup-required", "system-running", "linux-host"))
}

var suite *framework.K2sTestSuite

var _ = BeforeSuite(func(ctx context.Context) {
	suite = framework.Setup(ctx, framework.SystemMustBeRunning, framework.ClusterTestStepTimeout(20*time.Minute))
	DeferCleanup(suite.TearDown)
})

var _ = Describe("system check", func() {
	It("reports applicable checks in JSON with the corresponding exit code", func(ctx context.Context) {
		output, code := suite.K2sCli().Exec(ctx, "system", "check", "-o", "json")
		var report checkCmd.PrintCheck
		Expect(json.Unmarshal([]byte(output), &report)).To(Succeed(), output)
		Expect(report.Summary).NotTo(BeNil())
		Expect(report.Results).NotTo(BeEmpty())
		expectExitCode(code, report.Summary.Failed)
		if report.Summary.Failed > 0 {
			Expect(report.Error).NotTo(BeNil())
			Expect(*report.Error).To(Equal("system-check-failed"))
		} else {
			Expect(report.Error).To(BeNil())
		}

		results := make(map[string]healthcheck.Result)
		counts := make(map[healthcheck.Status]int)
		for _, result := range report.Results {
			Expect(result.Message).NotTo(BeEmpty())
			Expect(results).NotTo(HaveKey(result.Name))
			results[result.Name] = result
			counts[result.Status]++
		}
		Expect(report.Summary.Passed).To(Equal(counts[healthcheck.StatusPass]))
		Expect(report.Summary.Warnings).To(Equal(counts[healthcheck.StatusWarn]))
		Expect(report.Summary.Failed).To(Equal(counts[healthcheck.StatusFail]))
		Expect(report.Summary.Skipped).To(Equal(counts[healthcheck.StatusSkip]))
		Expect(results).To(HaveKey("host-disk-space"))
		Expect(results).To(HaveKey("cluster-certificates"))

		setup := suite.SetupInfo().RuntimeConfig.InstallConfig()
		if runtime.GOOS == "linux" {
			for _, name := range []string{"linux-service-crio", "linux-service-kubelet", "linux-service-k2s-httpproxy", "linux-service-k2s-dnsproxy"} {
				Expect(results).To(HaveKey(name))
				Expect(results[name].Status).To(Equal(healthcheck.StatusPass), name)
				Expect(results[name].Message).To(Equal("running"), name)
			}
			Expect(results["linux-service-crio"].Description).To(Equal("CRI-O service"))
			for _, name := range []string{"linux-kvm", "linux-libvirt", "linux-worker-network", "linux-windows-worker"} {
				Expect(results).To(HaveKey(name))
				if setup.LinuxOnly() {
					Expect(results[name].Status).To(Equal(healthcheck.StatusSkip), name)
				} else {
					Expect(results[name].Status).To(Or(Equal(healthcheck.StatusPass), Equal(healthcheck.StatusSkip)), name)
				}
			}
		} else {
			Expect(results).To(HaveKey("apipa-address"))
			Expect(results).To(HaveKey("hyperv-vmms"))
			if setup.LinuxOnly() {
				Expect(results["apipa-address"].Status).To(Equal(healthcheck.StatusSkip))
			}
			if setup.WslEnabled() {
				Expect(results["hyperv-vmms"].Status).To(Equal(healthcheck.StatusSkip))
			}
		}

	})

	It("reports applicable checks in text with the corresponding exit code", func(ctx context.Context) {
		text, textCode := suite.K2sCli().Exec(ctx, "system", "check")
		text = regex.StripAnsi(text)
		Expect(text).To(ContainSubstring("K2s SYSTEM CHECK"))
		Expect(text).To(ContainSubstring("free"))
		Expect(text).To(ContainSubstring("certificate"))
		if runtime.GOOS == "linux" {
			for _, service := range []string{"CRI-O", "kubelet", "k2s-httpproxy", "k2s-dnsproxy"} {
				Expect(text).To(ContainSubstring("[PASS] " + service + " service: running"))
			}
			if suite.SetupInfo().RuntimeConfig.InstallConfig().LinuxOnly() {
				for _, description := range []string{"KVM device", "System libvirt connection", "K2s libvirt network", "Managed Windows worker VM"} {
					Expect(text).To(ContainSubstring("[SKIP] " + description + ": not applicable (no managed worker node)"))
				}
			}
		} else {
			Expect(text).To(ContainSubstring("APIPA"))
			Expect(text).To(MatchRegexp("Hyper-V|vmms"))
		}
		matches := regexp.MustCompile(`(\d+) failed`).FindStringSubmatch(text)
		Expect(matches).To(HaveLen(2), text)
		failures, err := strconv.Atoi(matches[1])
		Expect(err).NotTo(HaveOccurred())
		expectExitCode(textCode, failures)
	})
})

func expectExitCode(code, failures int) {
	if failures > 0 {
		ExpectWithOffset(1, code).NotTo(BeZero())
	} else {
		ExpectWithOffset(1, code).To(BeZero())
	}
}
