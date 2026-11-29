// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("linuxSystemProvider.renewWebhookClientCertificate", func() {
	var (
		original func(string, ...string) ([]byte, error)
		calls    [][]string
		output   []byte
		runErr   error
	)

	BeforeEach(func() {
		original = linuxRunCombinedOutput
		calls = nil
		output = []byte("K2S-WEBHOOK-AUTH-OK:renew\n")
		runErr = nil
		linuxRunCombinedOutput = func(name string, args ...string) ([]byte, error) {
			calls = append(calls, append([]string{name}, args...))
			return output, runErr
		}
		DeferCleanup(func() { linuxRunCombinedOutput = original })
	})

	It("runs renew of the installed script without --force", func() {
		installDir := GinkgoT().TempDir()
		script := writeWebhookAuthScript(installDir)

		err := (&linuxSystemProvider{installDir: installDir}).renewWebhookClientCertificate(false)

		Expect(err).ToNot(HaveOccurred())
		Expect(calls).To(Equal([][]string{{"bash", script, "renew"}}))
	})

	It("passes --force for a forced renewal", func() {
		installDir := GinkgoT().TempDir()
		script := writeWebhookAuthScript(installDir)

		err := (&linuxSystemProvider{installDir: installDir}).renewWebhookClientCertificate(true)

		Expect(err).ToNot(HaveOccurred())
		Expect(calls).To(Equal([][]string{{"bash", script, "renew", "--force"}}))
	})

	It("reports a restored previous certificate as failure", func() {
		installDir := GinkgoT().TempDir()
		writeWebhookAuthScript(installDir)
		output = []byte("verification failed\n")
		runErr = fakeExitError{code: 5}

		err := (&linuxSystemProvider{installDir: installDir}).renewWebhookClientCertificate(true)

		Expect(err).To(MatchError(ContainSubstring("previous client certificate was restored and verified")))
	})

	It("fails without the success marker", func() {
		installDir := GinkgoT().TempDir()
		writeWebhookAuthScript(installDir)
		output = []byte("done\n")

		err := (&linuxSystemProvider{installDir: installDir}).renewWebhookClientCertificate(false)

		Expect(err).To(MatchError(ContainSubstring("ended without its success marker")))
	})

	It("runs nothing when the script is missing", func() {
		err := (&linuxSystemProvider{installDir: GinkgoT().TempDir()}).renewWebhookClientCertificate(false)

		Expect(err).To(MatchError(ContainSubstring("provisioning script not available")))
		Expect(calls).To(BeEmpty())
	})
})
