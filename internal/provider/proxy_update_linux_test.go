// SPDX-FileCopyrightText: © 2026 The K2s Authors
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// These specs run the functions of Update-Proxy.sh and lib/modules/linux/infra/proxy.sh in Bash,
// with the system tools stubbed and the system configuration redirected to a temporary directory.
var _ = Describe("Update-Proxy.sh", Label("unit", "ci", "provider"), func() {
	const (
		proxyUri = "http://alice:" + "s3cr3t" + "@proxy.example:3128"
		defaults = "localhost,127.0.0.1,::1,172.20.0.0/16,172.21.0.0/16,.svc,.cluster.local"
	)

	var (
		configDir  string
		etcDir     string
		installDir string
		binDir     string
		stubLog    string
	)

	unitPath := func() string { return filepath.Join(etcDir, "systemd", "system", "k2s-httpproxy.service") }
	crioDropin := func() string {
		return filepath.Join(etcDir, "systemd", "system", "crio.service.d", "http-proxy.conf")
	}
	containersDropin := func() string {
		return filepath.Join(etcDir, "containers", "containers.conf.d", "20-k2s-proxy.conf")
	}
	forwardFile := func() string { return filepath.Join(configDir, "httpproxy-forwardproxy.conf") }

	writeFile := func(path, content string, mode os.FileMode) {
		Expect(os.MkdirAll(filepath.Dir(path), 0o755)).To(Succeed())
		Expect(os.WriteFile(path, []byte(content), mode)).To(Succeed())
	}
	readFile := func(path string) string {
		content, err := os.ReadFile(path)
		Expect(err).ToNot(HaveOccurred())
		return string(content)
	}
	stub := func(name, body string) {
		writeFile(filepath.Join(binDir, name), "#!/usr/bin/env bash\n"+body+"\n", 0o700)
	}

	BeforeEach(func() {
		for _, tool := range []string{"bash", "jq"} {
			if _, err := exec.LookPath(tool); err != nil {
				Skip(tool + " is not available")
			}
		}
		root, err := filepath.Abs(repositoryRoot)
		Expect(err).ToNot(HaveOccurred())

		tmp := GinkgoT().TempDir()
		configDir = filepath.Join(tmp, "config")
		etcDir = filepath.Join(tmp, "etc")
		installDir = filepath.Join(tmp, "install")
		binDir = filepath.Join(tmp, "stubs")
		stubLog = filepath.Join(tmp, "stub.log")
		Expect(os.MkdirAll(configDir, 0o755)).To(Succeed())
		Expect(os.MkdirAll(filepath.Dir(unitPath()), 0o755)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(installDir, "bin"), 0o755)).To(Succeed())
		Expect(os.Symlink(filepath.Join(root, "lib"), filepath.Join(installDir, "lib"))).To(Succeed())
		Expect(os.Symlink(filepath.Join(root, "cfg"), filepath.Join(installDir, "cfg"))).To(Succeed())
		writeFile(filepath.Join(installDir, "bin", "httpproxy"), "#!/bin/sh\n", 0o755)

		stub("systemctl", `printf 'systemctl %s\n' "$*" >> "$STUB_LOG"`)
		stub("ip", `[[ ${STUB_NO_ROUTE:-} == true ]] && exit 0
printf '1.1.1.1 via 10.0.0.1 dev eth0 src 10.0.0.5 uid 0\n'`)
		stub("virsh", `case "${STUB_DOMSTATE:-running}" in
  fail) exit 1 ;;
  *) printf '%s\n' "$STUB_DOMSTATE" ;;
esac`)
	})

	// run sources Update-Proxy.sh with the given arguments and runs the snippet afterwards.
	run := func(env []string, args []string, snippet string) (string, error) {
		script := filepath.Join(repositoryRoot, "lib/scripts/linux/debian/host/system/proxy/Update-Proxy.sh")
		body := "set -euo pipefail\nsource \"$1\" \"${@:2}\"\n" +
			"k2s_windows_worker_update_no_proxy() { printf 'worker no-proxy: %s\\n' \"$1\"; }\n" + snippet
		cmd := exec.Command("bash", append([]string{"-c", body, "bash", script}, args...)...)
		cmd.Env = append(os.Environ(), append([]string{
			"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"K2S_INSTALL_DIR=" + installDir,
			"K2S_ETC_DIR=" + etcDir,
			"K2S_HTTPPROXY_LOG_DIR=" + filepath.Join(filepath.Dir(configDir), "httpproxy-logs"),
			"K2S_LOG_FILE=" + filepath.Join(filepath.Dir(configDir), "k2s.log"),
			"STUB_LOG=" + stubLog,
		}, env...)...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		if err != nil {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
		}
		return strings.TrimSpace(stdout.String()), err
	}
	update := func(action string, linuxOnly bool, env []string, extra ...string) (string, error) {
		args := append([]string{action, "--config-dir", configDir, fmt.Sprintf("--linux-only=%t", linuxOnly)}, extra...)
		return run(env, args, "k2s_proxy_update")
	}
	withProxyFile := func(uri string) []string {
		file := filepath.Join(GinkgoT().TempDir(), "proxy-file")
		writeFile(file, uri+"\n", 0o600)
		return []string{"--proxy-file", file}
	}

	Describe("set", func() {
		It("persists the proxy and hands it to httpproxy through a private file, not the command line", func() {
			_, err := update("set", true, nil, withProxyFile(proxyUri)...)

			Expect(err).ToNot(HaveOccurred())
			Expect(readFile(filepath.Join(configDir, "proxy.conf"))).To(Equal(
				"http_proxy=" + proxyUri + "\nhttps_proxy=" + proxyUri + "\nno_proxy=" + defaults + "\n"))
			Expect(readFile(forwardFile())).To(Equal(proxyUri + "\n"))
			info, err := os.Stat(forwardFile())
			Expect(err).ToNot(HaveOccurred())
			Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)))

			unit := readFile(unitPath())
			Expect(unit).To(ContainSubstring("--forwardproxy-file " + forwardFile()))
			Expect(unit).ToNot(ContainSubstring("alice"))
			Expect(unit).ToNot(ContainSubstring("s3cr3t"))
			Expect(unit).To(ContainSubstring(`Environment="NO_PROXY=` + defaults + `"`))
			Expect(readFile(stubLog)).To(ContainSubstring("systemctl try-restart k2s-httpproxy"))
		})

		It("rejects an invalid proxy URI", func() {
			_, err := update("set", true, nil, withProxyFile("proxy.example:3128")...)

			Expect(err).To(HaveOccurred())
			Expect(filepath.Join(configDir, "proxy.conf")).ToNot(BeAnExistingFile())
		})
	})

	Describe("overrides", func() {
		BeforeEach(func() {
			writeFile(filepath.Join(configDir, "proxy.conf"), "http_proxy="+proxyUri+"\nhttps_proxy="+proxyUri+"\nno_proxy=repo.corp,localhost\n", 0o600)
		})

		It("adds overrides without duplicates and keeps the K2s defaults", func() {
			_, err := update("add-overrides", true, nil, "--", "repo.corp", "10.0.0.0/8", "*.example.com")

			Expect(err).ToNot(HaveOccurred())
			Expect(readFile(filepath.Join(configDir, "proxy.conf"))).To(ContainSubstring(
				"no_proxy=repo.corp,localhost,10.0.0.0/8,*.example.com,127.0.0.1,::1,172.20.0.0/16,172.21.0.0/16,.svc,.cluster.local\n"))
			Expect(readFile(unitPath())).To(ContainSubstring("--forwardproxy-file"))
		})

		It("deletes user entries but never the K2s defaults", func() {
			_, err := update("delete-overrides", true, nil, "--", "repo.corp", ".svc")

			Expect(err).ToNot(HaveOccurred())
			Expect(readFile(filepath.Join(configDir, "proxy.conf"))).To(ContainSubstring("no_proxy=" + defaults + "\n"))
		})
	})

	Describe("reset", func() {
		It("removes the proxy and the user entries, and the file with the credentials", func() {
			writeFile(filepath.Join(configDir, "proxy.conf"), "http_proxy="+proxyUri+"\nhttps_proxy="+proxyUri+"\nno_proxy=repo.corp\n", 0o600)
			writeFile(forwardFile(), proxyUri+"\n", 0o600)

			_, err := update("reset", true, nil)

			Expect(err).ToNot(HaveOccurred())
			Expect(readFile(filepath.Join(configDir, "proxy.conf"))).To(Equal("http_proxy=\nhttps_proxy=\nno_proxy=" + defaults + "\n"))
			Expect(forwardFile()).ToNot(BeAnExistingFile())
			Expect(readFile(unitPath())).ToNot(ContainSubstring("--forwardproxy"))
		})
	})

	Describe("runtime drop-ins", func() {
		It("updates the NO_PROXY of existing CRI-O and containers drop-ins only", func() {
			writeFile(crioDropin(), "[Service]\n", 0o644)

			_, err := update("add-overrides", true, nil, "--", "repo.corp")

			Expect(err).ToNot(HaveOccurred())
			Expect(readFile(crioDropin())).To(ContainSubstring("Environment='NO_PROXY=repo.corp," + defaults[:strings.Index(defaults, ",172")]))
			Expect(containersDropin()).ToNot(BeAnExistingFile())
		})
	})

	Describe("failures while applying", func() {
		It("keeps the previous settings when the service configuration cannot be generated", func() {
			previous := "http_proxy=\nhttps_proxy=\nno_proxy=repo.corp\n"
			writeFile(filepath.Join(configDir, "proxy.conf"), previous, 0o600)
			writeFile(unitPath(), "previous unit\n", 0o644)

			_, err := update("add-overrides", true, []string{"STUB_NO_ROUTE=true"}, "--", "other.corp")

			Expect(err).To(HaveOccurred())
			Expect(readFile(filepath.Join(configDir, "proxy.conf"))).To(Equal(previous))
			Expect(readFile(unitPath())).To(Equal("previous unit\n"))
		})

		It("restores the previous settings when a service cannot be restarted", func() {
			previous := "http_proxy=\nhttps_proxy=\nno_proxy=repo.corp\n"
			writeFile(filepath.Join(configDir, "proxy.conf"), previous, 0o600)
			writeFile(unitPath(), "previous unit\n", 0o644)
			stub("systemctl", `printf 'systemctl %s\n' "$*" >> "$STUB_LOG"
[[ $1 == try-restart && $2 == crio && ${STUB_CRIO_FAILS:-} == true ]] && exit 1
exit 0`)

			_, err := update("add-overrides", true, []string{"STUB_CRIO_FAILS=true"}, "--", "other.corp")

			Expect(err).To(HaveOccurred())
			Expect(readFile(filepath.Join(configDir, "proxy.conf"))).To(Equal(previous))
			Expect(readFile(unitPath())).To(Equal("previous unit\n"))
		})
	})

	Describe("Windows worker", func() {
		It("is updated while it is running", func() {
			out, err := update("add-overrides", false, []string{"STUB_DOMSTATE=running"}, "--", "repo.corp")

			Expect(err).ToNot(HaveOccurred())
			Expect(out).To(ContainSubstring("worker no-proxy: repo.corp," + defaults[:strings.Index(defaults, ",172")]))
		})

		It("is left for the next start while it is stopped", func() {
			out, err := update("add-overrides", false, []string{"STUB_DOMSTATE=shut off"}, "--", "repo.corp")

			Expect(err).ToNot(HaveOccurred())
			Expect(out).ToNot(ContainSubstring("worker no-proxy"))
		})

		It("is not touched on a Linux-only installation", func() {
			out, err := update("add-overrides", true, []string{"STUB_DOMSTATE=running"}, "--", "repo.corp")

			Expect(err).ToNot(HaveOccurred())
			Expect(out).ToNot(ContainSubstring("worker no-proxy"))
		})

		It("fails when the domain state cannot be determined", func() {
			_, err := update("add-overrides", false, []string{"STUB_DOMSTATE=fail"}, "--", "repo.corp")

			Expect(err).To(HaveOccurred())
		})
	})
})
