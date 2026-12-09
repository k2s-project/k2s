// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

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

var _ = Describe("linuxSystemProvider.renewWebhookCertificates", func() {
	const (
		query   = "kubectl --kubeconfig /etc/kubernetes/admin.conf get deployment clusterip-webhook -n k2s-webhook --ignore-not-found -o name"
		restart = "kubectl --kubeconfig /etc/kubernetes/admin.conf rollout restart deployment/clusterip-webhook -n k2s-webhook"
		status  = "kubectl --kubeconfig /etc/kubernetes/admin.conf rollout status deployment/clusterip-webhook -n k2s-webhook --timeout=120s"
	)
	var (
		original   func(string, ...string) ([]byte, error)
		calls      []string
		results    map[string]commandResult
		installDir string
		renew      string
	)

	BeforeEach(func() {
		original = linuxRunCombinedOutput
		calls = nil
		installDir = GinkgoT().TempDir()
		renew = "bash " + writeWebhookAuthScript(installDir) + " renew"
		results = map[string]commandResult{
			query:   {output: "deployment.apps/clusterip-webhook\n"},
			restart: {output: "deployment.apps/clusterip-webhook restarted\n"},
			status:  {output: "deployment \"clusterip-webhook\" successfully rolled out\n"},
			renew:   {output: "K2S-WEBHOOK-AUTH-OK:renew\n"},
		}
		linuxRunCombinedOutput = func(name string, args ...string) ([]byte, error) {
			call := strings.Join(append([]string{name}, args...), " ")
			calls = append(calls, call)
			result, ok := results[call]
			if !ok {
				return nil, fmt.Errorf("unexpected command: %s", call)
			}
			return []byte(result.output), result.err
		}
		DeferCleanup(func() { linuxRunCombinedOutput = original })
	})

	It("restarts the webhook and then renews the client certificate when the deployment exists", func() {
		err := (&linuxSystemProvider{installDir: installDir}).renewWebhookCertificates(false)

		Expect(err).ToNot(HaveOccurred())
		Expect(calls).To(Equal([]string{query, restart, status, renew}))
	})

	It("passes --force to the client certificate renewal", func() {
		results[renew+" --force"] = commandResult{output: "K2S-WEBHOOK-AUTH-OK:renew\n"}

		err := (&linuxSystemProvider{installDir: installDir}).renewWebhookCertificates(true)

		Expect(err).ToNot(HaveOccurred())
		Expect(calls).To(Equal([]string{query, restart, status, renew + " --force"}))
	})

	It("uses the local admin kubeconfig even when KUBECONFIG of the caller points to another cluster", func() {
		GinkgoT().Setenv("KUBECONFIG", filepath.Join(GinkgoT().TempDir(), "other-cluster.conf"))

		err := (&linuxSystemProvider{installDir: installDir}).renewWebhookCertificates(false)

		Expect(err).ToNot(HaveOccurred())
		Expect(calls).To(Equal([]string{query, restart, status, renew}))
	})

	It("finds the deployment next to warnings of kubectl", func() {
		results[query] = commandResult{output: "Warning: some deprecation\r\ndeployment.apps/clusterip-webhook\r\n"}

		err := (&linuxSystemProvider{installDir: installDir}).renewWebhookCertificates(false)

		Expect(err).ToNot(HaveOccurred())
		Expect(calls).To(Equal([]string{query, restart, status, renew}))
	})

	It("skips both renewals without error when the deployment does not exist", func() {
		results[query] = commandResult{output: "\n"}

		err := (&linuxSystemProvider{installDir: installDir}).renewWebhookCertificates(false)

		Expect(err).ToNot(HaveOccurred())
		Expect(calls).To(Equal([]string{query}))
	})

	DescribeTable("reports failure and renews nothing when the deployment state is unknown",
		func(result commandResult, detail string) {
			results[query] = result

			err := (&linuxSystemProvider{installDir: installDir}).renewWebhookCertificates(true)

			Expect(err).To(MatchError(ContainSubstring("the clusterip-webhook certificates were NOT renewed")))
			Expect(err).To(MatchError(ContainSubstring("run 'k2s system certificate renew' again")))
			Expect(err).To(MatchError(ContainSubstring(detail)))
			Expect(calls).To(Equal([]string{query}))
		},
		Entry("kubectl fails with exit code 1, which is not 'not found'",
			commandResult{output: "The connection to the server 172.19.1.100:6443 was refused\n", err: fakeExitError{code: 1}},
			"was refused"),
		Entry("kubectl fails with another exit code",
			commandResult{output: "error: You must be logged in to the server (Unauthorized)\n", err: fakeExitError{code: 2}},
			"Unauthorized"),
		Entry("kubectl cannot be run",
			commandResult{err: exec.ErrNotFound},
			exec.ErrNotFound.Error()),
		Entry("kubectl succeeds with unexpected output",
			commandResult{output: "deployment.apps/other\n"},
			"unexpected output of kubectl get: deployment.apps/other"),
	)

	It("does not renew the client certificate when the restart fails", func() {
		results[restart] = commandResult{output: "forbidden\n", err: fakeExitError{code: 1}}

		err := (&linuxSystemProvider{installDir: installDir}).renewWebhookCertificates(false)

		Expect(err).To(MatchError(ContainSubstring("failed to restart clusterip-webhook deployment")))
		Expect(calls).To(Equal([]string{query, restart}))
	})

	It("does not renew the client certificate when the webhook does not become ready", func() {
		results[status] = commandResult{output: "timed out\n", err: fakeExitError{code: 1}}

		err := (&linuxSystemProvider{installDir: installDir}).renewWebhookCertificates(false)

		Expect(err).To(MatchError(ContainSubstring("clusterip-webhook deployment did not become ready")))
		Expect(calls).To(Equal([]string{query, restart, status}))
	})

	It("reports a failed client certificate renewal", func() {
		results[renew] = commandResult{output: "restore failed\n", err: fakeExitError{code: 6}}

		err := (&linuxSystemProvider{installDir: installDir}).renewWebhookCertificates(false)

		Expect(err).To(MatchError(ContainSubstring("restoring the previous client certificate could NOT be confirmed")))
		Expect(calls).To(Equal([]string{query, restart, status, renew}))
	})
})

type commandResult struct {
	output string
	err    error
}
