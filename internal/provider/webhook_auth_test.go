// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package provider

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("ClusterIP webhook client authentication", func() {
	Describe("webhookAuthScriptPath", func() {
		It("returns the regular script below the installation directory", func() {
			installDir := GinkgoT().TempDir()
			script := writeWebhookAuthScript(installDir)

			path, err := webhookAuthScriptPath(installDir)

			Expect(err).ToNot(HaveOccurred())
			Expect(path).To(Equal(script))
		})

		It("fails when the script is missing", func() {
			_, err := webhookAuthScriptPath(GinkgoT().TempDir())

			Expect(err).To(MatchError(ContainSubstring("provisioning script not available")))
		})

		It("refuses a directory in place of the script", func() {
			installDir := GinkgoT().TempDir()
			Expect(os.MkdirAll(filepath.Join(installDir, filepath.FromSlash(webhookAuthScriptRelativePath)), 0o755)).To(Succeed())

			_, err := webhookAuthScriptPath(installDir)

			Expect(err).To(MatchError(ContainSubstring("not a regular file")))
		})

		It("refuses a symbolic link in place of the script", func() {
			installDir := GinkgoT().TempDir()
			target := filepath.Join(GinkgoT().TempDir(), "other.sh")
			Expect(os.WriteFile(target, []byte("#!/bin/bash\n"), 0o600)).To(Succeed())
			link := filepath.Join(installDir, filepath.FromSlash(webhookAuthScriptRelativePath))
			Expect(os.MkdirAll(filepath.Dir(link), 0o755)).To(Succeed())
			if err := os.Symlink(target, link); err != nil {
				Skip(fmt.Sprintf("symbolic links are not available: %v", err))
			}

			_, err := webhookAuthScriptPath(installDir)

			Expect(err).To(MatchError(ContainSubstring("not a regular file")))
		})

		It("points to the committed provisioning script", func() {
			info, err := os.Lstat(filepath.Join("..", "..", filepath.FromSlash(webhookAuthScriptRelativePath)))

			Expect(err).ToNot(HaveOccurred())
			Expect(info.Mode().IsRegular()).To(BeTrue())
		})
	})

	Describe("webhookAuthRenewArgs", func() {
		It("renews only when required without force", func() {
			Expect(webhookAuthRenewArgs("/opt/k2s/auth.sh", false)).To(Equal([]string{"/opt/k2s/auth.sh", "renew"}))
		})

		It("passes --force when forced", func() {
			Expect(webhookAuthRenewArgs("/opt/k2s/auth.sh", true)).To(Equal([]string{"/opt/k2s/auth.sh", "renew", "--force"}))
		})
	})

	Describe("webhookAuthOutcome", func() {
		It("succeeds with exit code 0 and the success marker on the last non-empty line", func() {
			Expect(webhookAuthOutcome("renew", []byte("renewing\nK2S-WEBHOOK-AUTH-OK:renew\n\n"), nil)).To(Succeed())
		})

		It("accepts CRLF output", func() {
			Expect(webhookAuthOutcome("renew", []byte("renewing\r\nK2S-WEBHOOK-AUTH-OK:renew\r\n"), nil)).To(Succeed())
		})

		It("fails with exit code 0 but without the marker", func() {
			err := webhookAuthOutcome("renew", []byte("renewing\n"), nil)

			Expect(err).To(MatchError(ContainSubstring("ended without its success marker")))
		})

		It("fails when the marker belongs to another command", func() {
			err := webhookAuthOutcome("renew", []byte("K2S-WEBHOOK-AUTH-OK:verify\n"), nil)

			Expect(err).To(HaveOccurred())
		})

		It("fails when the marker is not on the last line", func() {
			err := webhookAuthOutcome("renew", []byte("K2S-WEBHOOK-AUTH-OK:renew\nlater output\n"), nil)

			Expect(err).To(HaveOccurred())
		})

		DescribeTable("explains the exit codes",
			func(command string, exitCode int, expected string) {
				runErr := fakeExitError{code: exitCode}

				err := webhookAuthOutcome(command, []byte("details\n"), runErr)

				Expect(err).To(MatchError(ContainSubstring(expected)))
				Expect(err).To(MatchError(ContainSubstring(fmt.Sprintf("exit code %d", exitCode))))
				Expect(err).To(MatchError(ContainSubstring("details")))
				Expect(errors.Is(err, runErr)).To(BeTrue())
			},
			Entry("failure", "renew", 1, "failed"),
			Entry("usage", "renew", 2, "usage error"),
			Entry("conflict", "renew", 3, "nothing was changed"),
			Entry("prerequisite", "renew", 4, "missing prerequisite"),
			Entry("renew recovered", "renew", 5, "previous client certificate was restored and verified"),
			Entry("renew recovery unconfirmed", "renew", 6, "previous client certificate could NOT be confirmed"),
			Entry("other recovered", "ensure-apiserver", 5, "previous configuration was restored and verified"),
			Entry("other recovery unconfirmed", "ensure-apiserver", 6, "previous configuration could NOT be confirmed"),
			Entry("unexpected", "renew", 9, "unexpected exit code"),
		)

		It("fails with a nonzero exit code even if the marker was printed", func() {
			err := webhookAuthOutcome("renew", []byte("K2S-WEBHOOK-AUTH-OK:renew\n"), fakeExitError{code: 1})

			Expect(err).To(HaveOccurred())
		})

		It("reports a script that could not be started", func() {
			runErr := errors.New("bash: not found")

			err := webhookAuthOutcome("renew", nil, runErr)

			Expect(err).To(MatchError(ContainSubstring("could not be run")))
			Expect(errors.Is(err, runErr)).To(BeTrue())
		})
	})
})

type fakeExitError struct{ code int }

func (e fakeExitError) Error() string { return fmt.Sprintf("exit status %d", e.code) }

func (e fakeExitError) ExitCode() int { return e.code }

func writeWebhookAuthScript(installDir string) string {
	script := filepath.Join(installDir, filepath.FromSlash(webhookAuthScriptRelativePath))
	Expect(os.MkdirAll(filepath.Dir(script), 0o755)).To(Succeed())
	Expect(os.WriteFile(script, []byte("#!/bin/bash\n"), 0o600)).To(Succeed())
	return script
}
