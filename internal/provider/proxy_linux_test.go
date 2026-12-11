// SPDX-FileCopyrightText: © 2026 The K2s Authors
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"errors"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("linuxProxyProvider", func() {
	var (
		configDir string
		p         *linuxProxyProvider
		calls     []proxyScriptCall
	)

	BeforeEach(func() {
		configDir = GinkgoT().TempDir()
		calls = nil
		p = newLinuxProxyProvider(ProviderConfig{InstallDir: "/opt/k2s", ConfigDir: configDir})
		p.runScriptFn = func(script string, showOutput bool, args ...string) error {
			call := proxyScriptCall{script: script, showOutput: showOutput, args: args}
			for i, arg := range args {
				if arg == "--proxy-file" && i+1 < len(args) {
					info, err := os.Stat(args[i+1])
					Expect(err).NotTo(HaveOccurred())
					call.proxyFileMode = info.Mode().Perm()
					content, err := os.ReadFile(args[i+1])
					Expect(err).NotTo(HaveOccurred())
					call.proxyFileContent = string(content)
				}
			}
			calls = append(calls, call)
			return nil
		}
	})

	Describe("reading the proxy configuration", func() {
		It("returns empty settings when proxy.conf does not exist", func() {
			settings, err := p.Show(ProxyQueryConfig{})

			Expect(err).NotTo(HaveOccurred())
			Expect(settings.Proxy).To(BeEmpty())
			Expect(settings.ProxyOverrides).To(BeEmpty())
		})

		It("parses proxy and no-proxy entries like the Bash readers", func() {
			writeProxyConf(configDir, "http_proxy=\"http://proxy.example.com:8080\"\r\nhttps_proxy=http://proxy.example.com:8080\nno_proxy='localhost, .svc,,10.0.0.0/8'\n")

			proxy, err := p.Get(ProxyQueryConfig{})
			Expect(err).NotTo(HaveOccurred())
			Expect(proxy).To(Equal("http://proxy.example.com:8080"))

			overrides, err := p.ListOverrides(ProxyQueryConfig{})
			Expect(err).NotTo(HaveOccurred())
			Expect(overrides).To(Equal([]string{"localhost", ".svc", "10.0.0.0/8"}))

			settings, err := p.Show(ProxyQueryConfig{})
			Expect(err).NotTo(HaveOccurred())
			Expect(settings.Proxy).To(Equal("http://proxy.example.com:8080"))
			Expect(settings.ProxyOverrides).To(Equal(overrides))
		})

		It("does not run a script for read operations", func() {
			_, err := p.Show(ProxyQueryConfig{ShowOutput: true})

			Expect(err).NotTo(HaveOccurred())
			Expect(calls).To(BeEmpty())
		})
	})

	Describe("Set", func() {
		It("passes the URI in a private file that is removed afterwards", func() {
			err := p.Set(ProxySetConfig{Uri: "http://proxy.example.com:8080", LinuxOnly: false, ShowOutput: true})

			Expect(err).NotTo(HaveOccurred())
			Expect(calls).To(HaveLen(1))
			Expect(calls[0].script).To(Equal(filepath.Join("/opt/k2s", "lib", "scripts", "linux", "debian", "host", "system", "proxy", "Update-Proxy.sh")))
			Expect(calls[0].showOutput).To(BeTrue())
			Expect(calls[0].args[:3]).To(Equal([]string{"set", "--config-dir", configDir}))
			Expect(calls[0].args).To(ContainElement("--linux-only=false"))
			Expect(calls[0].args).NotTo(ContainElement("http://proxy.example.com:8080"))
			Expect(calls[0].proxyFileMode).To(Equal(os.FileMode(0o600)))
			Expect(calls[0].proxyFileContent).To(Equal("http://proxy.example.com:8080\n"))

			entries, err := os.ReadDir(configDir)
			Expect(err).NotTo(HaveOccurred())
			Expect(entries).To(BeEmpty())
		})

		DescribeTable("rejects invalid URIs without running the script",
			func(uri string) {
				err := p.Set(ProxySetConfig{Uri: uri})

				Expect(err).To(HaveOccurred())
				Expect(calls).To(BeEmpty())
			},
			Entry("missing scheme", "proxy.example.com:8080"),
			Entry("unsupported scheme", "socks5://proxy.example.com:1080"),
			Entry("missing host", "http://"),
			Entry("shell metacharacter", "http://proxy.example.com:8080/$(id)"),
			Entry("quote", "http://proxy.example.com:8080/'"),
		)

		It("does not reveal credentials in validation errors", func() {
			uri := "http://" + "k2s-user:" + "secret" + "@proxy.example.com:8080/;"
			err := p.Set(ProxySetConfig{Uri: uri})

			Expect(err).To(HaveOccurred())
			Expect(err.Error()).NotTo(ContainSubstring("secret"))
		})

		It("returns script failures", func() {
			p.runScriptFn = func(string, bool, ...string) error { return errors.New("boom") }

			Expect(p.Set(ProxySetConfig{Uri: "http://proxy.example.com:8080"})).To(MatchError("boom"))
		})
	})

	Describe("Reset", func() {
		It("runs the reset action", func() {
			Expect(p.Reset(ProxyResetConfig{LinuxOnly: true})).To(Succeed())

			Expect(calls).To(HaveLen(1))
			Expect(calls[0].args).To(Equal([]string{"reset", "--config-dir", configDir, "--linux-only=true"}))
		})
	})

	Describe("overrides", func() {
		It("passes added overrides after the option terminator", func() {
			Expect(p.AddOverrides(ProxyOverridesConfig{Overrides: []string{".corp.example", "10.1.0.0/16"}})).To(Succeed())

			Expect(calls).To(HaveLen(1))
			Expect(calls[0].args).To(Equal([]string{"add-overrides", "--config-dir", configDir, "--linux-only=false", "--", ".corp.example", "10.1.0.0/16"}))
		})

		It("passes deleted overrides after the option terminator", func() {
			Expect(p.DeleteOverrides(ProxyOverridesConfig{Overrides: []string{"*.example.com", "[::1]"}, LinuxOnly: true})).To(Succeed())

			Expect(calls).To(HaveLen(1))
			Expect(calls[0].args).To(Equal([]string{"delete-overrides", "--config-dir", configDir, "--linux-only=true", "--", "*.example.com", "[::1]"}))
		})

		DescribeTable("rejects invalid overrides without running the script",
			func(overrides []string) {
				Expect(p.AddOverrides(ProxyOverridesConfig{Overrides: overrides})).NotTo(Succeed())
				Expect(p.DeleteOverrides(ProxyOverridesConfig{Overrides: overrides})).NotTo(Succeed())
				Expect(calls).To(BeEmpty())
			},
			Entry("no overrides", []string{}),
			Entry("comma", []string{"a.example,b.example"}),
			Entry("whitespace", []string{"a example"}),
			Entry("quote", []string{"a'b"}),
			Entry("option", []string{"--config-dir=/tmp"}),
		)
	})
})

type proxyScriptCall struct {
	script           string
	showOutput       bool
	args             []string
	proxyFileMode    os.FileMode
	proxyFileContent string
}

func writeProxyConf(configDir, content string) {
	Expect(os.WriteFile(filepath.Join(configDir, linuxProxyConfigFile), []byte(content), 0o600)).To(Succeed())
}
