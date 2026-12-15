// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"errors"
	"testing"

	cconfig "github.com/k2s-project/k2s/internal/contracts/config"
	"github.com/k2s-project/k2s/internal/core/config"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/spf13/cobra"
)

func TestCmd(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "cmd Unit Tests", Label("unit", "ci"))
}

var _ = Describe("resolveInstallDirFromPath", func() {
	const exeDir = `C:\ws\K2s\delta`

	var originalErr error

	// stubResolveInstalledK2s replaces the PATH-based discovery for the current spec.
	stubResolveInstalledK2s := func(installed *config.InstalledK2s, err error) {
		original := resolveInstalledK2s
		DeferCleanup(func() { resolveInstalledK2s = original })

		resolveInstalledK2s = func() (*config.InstalledK2s, error) {
			return installed, err
		}
	}

	BeforeEach(func() {
		originalErr = errors.New("setup.json not found")
	})

	// A corrupted installation is still an existing installation: its install dir must
	// be used instead of falling back to the executable's directory.
	When("an installation is discovered together with the corrupted-state error", func() {
		It("returns the discovered install dir", func() {
			stubResolveInstalledK2s(&config.InstalledK2s{InstallDir: `D:\ws\K2s\1.6.0`}, cconfig.ErrSystemInCorruptedState)

			actual, err := resolveInstallDirFromPath(exeDir, originalErr)

			Expect(err).ToNot(HaveOccurred())
			Expect(actual).To(Equal(`D:\ws\K2s\1.6.0`))
		})
	})

	When("an installation is discovered without any error", func() {
		It("returns the discovered install dir", func() {
			stubResolveInstalledK2s(&config.InstalledK2s{InstallDir: `D:\ws\K2s\1.6.0`}, nil)

			actual, err := resolveInstallDirFromPath(exeDir, originalErr)

			Expect(err).ToNot(HaveOccurred())
			Expect(actual).To(Equal(`D:\ws\K2s\1.6.0`))
		})
	})

	When("no installation was found", func() {
		It("returns the exe dir and the original error", func() {
			stubResolveInstalledK2s(nil, cconfig.ErrSystemNotInstalled)

			actual, err := resolveInstallDirFromPath(exeDir, originalErr)

			Expect(err).To(MatchError(originalErr))
			Expect(actual).To(Equal(exeDir))
		})
	})

	When("discovery fails with the corrupted-state error but without an installation", func() {
		It("returns the exe dir and the original error", func() {
			stubResolveInstalledK2s(nil, cconfig.ErrSystemInCorruptedState)

			actual, err := resolveInstallDirFromPath(exeDir, originalErr)

			Expect(err).To(MatchError(originalErr))
			Expect(actual).To(Equal(exeDir))
		})
	})
})

var _ = Describe("formatLinuxCLIInvocation", func() {
	It("uses POSIX-safe quoting for Linux command arguments", func() {
		args := []string{"/opt/k2s/k2s", "install", "--windows-qcow2-path", "/tmp/Windows 11's.qcow2", "--proxy", "http://proxy:81"}

		actual := formatLinuxCLIInvocation(args)

		Expect(actual).To(Equal("/opt/k2s/k2s install --windows-qcow2-path '/tmp/Windows 11'\"'\"'s.qcow2' --proxy http://proxy:81"))
	})
})

var _ = Describe("formatCLIInvocation", func() {
	DescribeTable("redacts credentials of proxy URIs",
		func(proxy, want string) {
			actual := formatCLIInvocation([]string{"k2s", "system", "proxy", "set", proxy})

			Expect(actual).To(ContainSubstring(want))
			Expect(actual).ToNot(ContainSubstring("secret"))
		},
		Entry("with scheme", "http://user:"+"secret"+"@proxy.example:3128", "http://[REDACTED]@proxy.example:3128"),
		Entry("without scheme", "user:secret@proxy.example:3128", "[REDACTED]@proxy.example:3128"),
	)

	It("keeps arguments without credentials", func() {
		Expect(formatCLIInvocation([]string{"k2s", "system", "proxy", "set", "http://proxy.example:3128"})).To(HaveSuffix(" http://proxy.example:3128"))
	})
})
var _ = Describe("formatLoggedInvocation", func() {
	It("omits package arguments when a password flag is supplied", func() {
		root := &cobra.Command{Use: "k2s"}
		system := &cobra.Command{Use: "system"}
		pkg := &cobra.Command{Use: "package"}
		root.AddCommand(system)
		system.AddCommand(pkg)
		pkg.Flags().StringP("password", "w", "", "")
		Expect(pkg.ParseFlags([]string{"-wsecret", "--password=another"})).To(Succeed())
		Expect(formatLoggedInvocation(pkg, []string{"k2s", "system", "package", "-wsecret", "--password=another"})).
			To(Equal("k2s system package [arguments redacted]"))
	})

	It("preserves normal command logging without a password", func() {
		cmd := &cobra.Command{Use: "status"}
		Expect(formatLoggedInvocation(cmd, []string{"k2s", "status"})).To(Equal("k2s status"))
	})
})
