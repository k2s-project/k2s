// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package proxy_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/k2s-project/k2s/internal/cli"
	"github.com/k2s-project/k2s/internal/definitions"
	"github.com/k2s-project/k2s/internal/providers/ssh"
	"github.com/k2s-project/k2s/test/framework"
)

var suite *framework.K2sTestSuite

func TestProxy(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "system proxy CLI Commands Acceptance Tests", Label("cli", "system", "proxy", "acceptance", "setup-required", "system-running"))
}

var _ = BeforeSuite(func(ctx context.Context) {
	suite = framework.Setup(ctx, framework.SystemMustBeRunning, framework.ClusterTestStepPollInterval(100*time.Millisecond))
})

var _ = AfterSuite(func(ctx context.Context) {
	suite.TearDown(ctx)
})

var _ = Describe("system proxy", func() {
	Describe("read-only commands", Label("cli", "system", "proxy", "acceptance", "setup-required", "system-running"), func() {
		It("show prints proxy information", func(ctx context.Context) {
			output := suite.K2sCli().MustExec(ctx, "system", "proxy", "show")

			Expect(output).To(SatisfyAll(
				ContainSubstring("Proxy:"),
				ContainSubstring("Proxy Overrides:"),
			))
		})

		It("get exits successfully", func(ctx context.Context) {
			suite.K2sCli().MustExec(ctx, "system", "proxy", "get")
		})

		It("override ls exits successfully", func(ctx context.Context) {
			suite.K2sCli().MustExec(ctx, "system", "proxy", "override", "ls")
		})
	})

	Describe("argument validation", Label("cli", "system", "proxy", "acceptance", "setup-required", "system-running"), func() {
		It("set with no args prints error", func(ctx context.Context) {
			output, _ := suite.K2sCli().ExpectedExitCode(cli.ExitCodeFailure).Exec(ctx, "system", "proxy", "set")

			Expect(output).To(ContainSubstring("incorrect number of arguments"))
		})

		It("override add with no args prints error", func(ctx context.Context) {
			output, _ := suite.K2sCli().ExpectedExitCode(cli.ExitCodeFailure).Exec(ctx, "system", "proxy", "override", "add")

			Expect(output).To(ContainSubstring("incorrect number of arguments"))
		})

		It("override delete with no args prints error", func(ctx context.Context) {
			output, _ := suite.K2sCli().ExpectedExitCode(cli.ExitCodeFailure).Exec(ctx, "system", "proxy", "override", "delete")

			Expect(output).To(ContainSubstring("incorrect number of arguments"))
		})
	})

	Describe("round-trip", Ordered, Label("cli", "system", "proxy", "acceptance", "setup-required", "system-running", "invasive"), func() {
		var savedProxy string
		var connOpts ssh.ConnectionOptions
		// services of the Linux container runtime that pull images through the proxy, the runtime itself first
		var runtimeServices []string

		BeforeAll(func(ctx context.Context) {
			if suite.SetupInfo().RuntimeConfig.InstallConfig().LinuxOnly() {
				Skip("Linux-only setup, proxy round-trip tests not supported")
			}

			runtimeServices = []string{"crio"}
			if suite.SetupInfo().RuntimeConfig.InstallConfig().LinuxContainerRuntime() == definitions.LinuxRuntimeContainerd {
				runtimeServices = []string{"containerd", "buildkit"}
			}

			connOpts = ssh.ConnectionOptions{
				IpAddress:         suite.SetupInfo().Config.ControlPlane().IpAddress(),
				Port:              definitions.SSHDefaultPort,
				RemoteUser:        definitions.SSHRemoteUser,
				SshPrivateKeyPath: suite.SetupInfo().Config.Host().SshConfig().CurrentPrivateKeyPath(),
				Timeout:           2 * time.Minute,
			}

			output := suite.K2sCli().MustExec(ctx, "system", "proxy", "get")
			savedProxy = strings.TrimSpace(output)
			GinkgoWriter.Println("Saved original proxy config:", savedProxy)
		})

		AfterAll(func(ctx context.Context) {
			if savedProxy != "" {
				GinkgoWriter.Println("Restoring original proxy config:", savedProxy)
				suite.K2sCli().MustExec(ctx, "system", "proxy", "set", savedProxy)
			} else {
				GinkgoWriter.Println("No proxy was configured before test, resetting")
				suite.K2sCli().MustExec(ctx, "system", "proxy", "reset")
			}
		})

		It("set configures the proxy", func(ctx context.Context) {
			suite.K2sCli().MustExec(ctx, "system", "proxy", "set", "http://test-proxy:8080")
		})

		It("set updates Linux guest proxy files to use transparent proxy", func() {
			buf := new(bytes.Buffer)
			opts := connOpts
			opts.StdOutWriter = buf

			Expect(ssh.NewSSH(opts).Exec("sudo cat /etc/apt/apt.conf.d/proxy.conf")).To(Succeed())
			Expect(buf.String()).To(ContainSubstring(":8181"))

			for _, service := range runtimeServices {
				buf.Reset()
				Expect(ssh.NewSSH(opts).Exec("sudo cat /etc/systemd/system/" + service + ".service.d/http-proxy.conf")).To(Succeed())
				Expect(buf.String()).To(ContainSubstring(":8181"))
			}

			buf.Reset()
			Expect(ssh.NewSSH(opts).Exec("sudo cat /etc/containers/containers.conf")).To(Succeed())
			Expect(buf.String()).To(ContainSubstring(":8181"))

			// use Eventually in case the restart of the container runtime is briefly lagging
			Eventually(func(g Gomega) {
				runtimeEnvBuf := new(bytes.Buffer)
				runtimeOpts := connOpts
				runtimeOpts.StdOutWriter = runtimeEnvBuf
				g.Expect(ssh.NewSSH(runtimeOpts).Exec("sudo systemctl show " + runtimeServices[0] + " --property=Environment")).To(Succeed())
				g.Expect(runtimeEnvBuf.String()).To(ContainSubstring(":8181"))
			}, 30*time.Second, time.Second).Should(Succeed())
		})

		It("get returns the configured proxy", func(ctx context.Context) {
			output := suite.K2sCli().MustExec(ctx, "system", "proxy", "get")

			Expect(output).To(ContainSubstring("http://test-proxy:8080"))
		})

		It("show displays the configured proxy", func(ctx context.Context) {
			output := suite.K2sCli().MustExec(ctx, "system", "proxy", "show")

			Expect(output).To(ContainSubstring("http://test-proxy:8080"))
		})

		It("override add adds an override", func(ctx context.Context) {
			suite.K2sCli().MustExec(ctx, "system", "proxy", "override", "add", "test.local")
		})

		It("override ls lists the added override", func(ctx context.Context) {
			output := suite.K2sCli().MustExec(ctx, "system", "proxy", "override", "ls")

			Expect(output).To(ContainSubstring("test.local"))
		})

		It("override delete removes the override", func(ctx context.Context) {
			suite.K2sCli().MustExec(ctx, "system", "proxy", "override", "delete", "test.local")
		})

		It("override ls no longer lists the removed override", func(ctx context.Context) {
			output := suite.K2sCli().MustExec(ctx, "system", "proxy", "override", "ls")

			Expect(output).NotTo(ContainSubstring("test.local"))
		})

		It("reset clears the proxy configuration", func(ctx context.Context) {
			suite.K2sCli().MustExec(ctx, "system", "proxy", "reset")
		})

		It("reset removes Linux guest proxy files", func() {
			// file deletion is synchronous — plain assertions are safe
			Expect(ssh.NewSSH(connOpts).Exec("sudo test ! -f /etc/apt/apt.conf.d/proxy.conf")).To(Succeed())
			for _, service := range runtimeServices {
				Expect(ssh.NewSSH(connOpts).Exec("sudo test ! -f /etc/systemd/system/" + service + ".service.d/http-proxy.conf")).To(Succeed())
			}
			Expect(ssh.NewSSH(connOpts).Exec("sudo test ! -f /etc/containers/containers.conf")).To(Succeed())

			if runtimeServices[0] == "crio" {
				// the CRI-O image retention drop-in shares the directory and must survive a proxy reset
				Expect(ssh.NewSSH(connOpts).Exec("sudo test -f /etc/systemd/system/crio.service.d/99-k2s-image-retention.conf")).To(Succeed())
			}

			// use Eventually in case the restart of the container runtime is briefly lagging
			Eventually(func(g Gomega) {
				buf := new(bytes.Buffer)
				opts := connOpts
				opts.StdOutWriter = buf
				g.Expect(ssh.NewSSH(opts).Exec("sudo systemctl show " + runtimeServices[0] + " --property=Environment")).To(Succeed())
				g.Expect(buf.String()).NotTo(ContainSubstring("HTTP_PROXY"))
				g.Expect(buf.String()).NotTo(ContainSubstring("HTTPS_PROXY"))
			}, 30*time.Second, time.Second).Should(Succeed())
		})

		It("show confirms proxy is cleared after reset", func(ctx context.Context) {
			output := suite.K2sCli().MustExec(ctx, "system", "proxy", "show")

			Expect(output).To(ContainSubstring("Proxy: <not configured>"))
		})
	})
})
