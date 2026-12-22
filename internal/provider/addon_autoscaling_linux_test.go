// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"

	"github.com/k2s-project/k2s/internal/definitions"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Linux autoscaling addon", func() {
	BeforeEach(func() { stubSystemRunning(true) })

	It("applies KEDA server-side, waits for its deployments and records the addon", func() {
		t := newAddonBackupTestT()
		p := newBackupTestProvider(t)
		kubectl := stubAddonCommands(t, func([]string) ([]byte, error) { return nil, nil })

		Expect(p.RunCommand(AddonRunCommandConfig{AddonName: "autoscaling", Implementation: "autoscaling", CommandName: "enable"})).To(Succeed())

		Expect(nativeAddonKubectlCalls(kubectl)).To(Equal([]string{
			"apply --server-side -f " + p.autoscalingManifest(),
			"rollout status deployment/keda-operator -n autoscaling --timeout=<n>s",
			"rollout status deployment/keda-metrics-apiserver -n autoscaling --timeout=<n>s",
			"rollout status deployment/keda-admission -n autoscaling --timeout=<n>s",
		}))
		Expect(enabledAddonEntries(p)).To(Equal([]map[string]any{{"Name": "autoscaling", "Implementation": ""}}))
	})

	It("rejects enabling twice without touching the cluster", func() {
		t := newAddonBackupTestT()
		p := newBackupTestProvider(t, map[string]string{"Name": "autoscaling", "Implementation": ""})
		kubectl := stubAddonCommands(t, nil)

		err := p.Enable(AddonEnableConfig{Name: "autoscaling"})

		Expect(err).To(MatchError(ContainSubstring("already enabled")))
		Expect(kubectl.calls).To(BeEmpty())
	})

	It("refuses to change the addon while the system is not running", func() {
		stubSystemRunning(false)
		t := newAddonBackupTestT()
		p := newBackupTestProvider(t, map[string]string{"Name": "autoscaling", "Implementation": ""})
		kubectl := stubAddonCommands(t, nil)

		expectSystemNotRunning(p.Enable(AddonEnableConfig{Name: "autoscaling"}))
		expectSystemNotRunning(p.Disable(AddonDisableConfig{Name: "autoscaling"}))

		Expect(kubectl.calls).To(BeEmpty())
		Expect(enabledAddonEntries(p)).To(HaveLen(1))
	})

	It("does not record the addon if KEDA does not become ready", func() {
		t := newAddonBackupTestT()
		p := newBackupTestProvider(t)
		stubAddonCommands(t, func(args []string) ([]byte, error) {
			if args[0] == "rollout" {
				return nil, errors.New("timed out waiting for the condition")
			}
			return nil, nil
		})

		err := p.Enable(AddonEnableConfig{Name: "autoscaling"})

		Expect(err).To(MatchError(ContainSubstring("deployment 'keda-operator' in namespace 'autoscaling' did not become ready")))
		Expect(enabledAddonEntries(p)).To(BeEmpty())
	})

	It("removes KEDA and the record of the addon", func() {
		t := newAddonBackupTestT()
		p := newBackupTestProvider(t,
			map[string]string{"Name": "autoscaling", "Implementation": ""},
			map[string]string{"Name": "registry", "Implementation": ""})
		kubectl := stubAddonCommands(t, func([]string) ([]byte, error) { return nil, nil })

		Expect(p.RunCommand(AddonRunCommandConfig{AddonName: "autoscaling", Implementation: "autoscaling", CommandName: "disable"})).To(Succeed())

		Expect(nativeAddonKubectlCalls(kubectl)).To(Equal([]string{"delete -f " + p.autoscalingManifest() + " --ignore-not-found"}))
		Expect(enabledAddonEntries(p)).To(Equal([]map[string]any{{"Name": "registry", "Implementation": ""}}))
	})

	It("treats an addon without record and without Pods as disabled", func() {
		t := newAddonBackupTestT()
		p := newBackupTestProvider(t)
		kubectl := stubAddonCommands(t, func([]string) ([]byte, error) { return nil, nil })

		err := p.Disable(AddonDisableConfig{Name: "autoscaling"})

		Expect(err).To(MatchError(ContainSubstring("already disabled")))
		Expect(nativeAddonKubectlCalls(kubectl)).To(Equal([]string{"get pods -n autoscaling -o name"}))
	})

	It("removes KEDA that is deployed without a record", func() {
		t := newAddonBackupTestT()
		p := newBackupTestProvider(t)
		kubectl := stubAddonCommands(t, func(args []string) ([]byte, error) {
			if args[0] == "get" {
				return []byte("pod/keda-operator-5c7d\n"), nil
			}
			return nil, nil
		})

		Expect(p.Disable(AddonDisableConfig{Name: "autoscaling"})).To(Succeed())

		Expect(nativeAddonKubectlCalls(kubectl)).To(ContainElement("delete -f " + p.autoscalingManifest() + " --ignore-not-found"))
	})

	It("reports the KEDA status of the enabled addon only", func() {
		t := newAddonBackupTestT()
		stubAddonCommands(t, func(args []string) ([]byte, error) {
			if args[0] == "wait" {
				return nil, errors.New("timed out waiting for the condition")
			}
			return nil, nil
		})

		disabled, err := newBackupTestProvider(t).Status(AddonStatusConfig{Name: "autoscaling"})
		Expect(err).NotTo(HaveOccurred())
		Expect(disabled.Addons).To(Equal([]AddonStatusInfo{{Name: "autoscaling"}}))

		enabled, err := newBackupTestProvider(t, map[string]string{"Name": "autoscaling", "Implementation": ""}).Status(AddonStatusConfig{Name: "autoscaling"})
		Expect(err).NotTo(HaveOccurred())
		Expect(enabled.Addons).To(HaveLen(1))
		Expect(enabled.Addons[0].Enabled).To(BeTrue())
		Expect(enabled.Addons[0].Props).To(HaveLen(1))
		Expect(enabled.Addons[0].Props[0].Name).To(Equal("IsKedaRunning"))
		Expect(enabled.Addons[0].Props[0].Value).To(Equal(false))
		Expect(*enabled.Addons[0].Props[0].Message).To(HavePrefix("KEDA is not working"))
	})
})

var readinessTimeoutPattern = regexp.MustCompile(`--timeout=\d+s`)

// stubSystemRunning replaces the running-state check of addon operations for a spec.
func stubSystemRunning(running bool) {
	original := linuxAddonSystemRunning
	linuxAddonSystemRunning = func(*linuxAddonProvider) bool { return running }
	DeferCleanup(func() { linuxAddonSystemRunning = original })
}

func expectSystemNotRunning(err error) {
	GinkgoHelper()
	var failure *ProviderFailure
	Expect(errors.As(err, &failure)).To(BeTrue(), "expected a provider failure, got: %v", err)
	Expect(failure.Severity).To(Equal(SeverityWarning))
	Expect(failure.Code).To(Equal("system-not-running"))
	Expect(failure.Message).To(ContainSubstring("not running"))
}

// nativeAddonKubectlCalls returns the kubectl calls without the time that is left for readiness waits.
func nativeAddonKubectlCalls(commands *fakeAddonCommands) []string {
	calls := []string{}
	for _, call := range commands.kubectlCalls() {
		calls = append(calls, readinessTimeoutPattern.ReplaceAllString(call, "--timeout=<n>s"))
	}
	return calls
}

func enabledAddonEntries(p *linuxAddonProvider) []map[string]any {
	GinkgoHelper()
	data, err := os.ReadFile(filepath.Join(p.configDir, definitions.K2sRuntimeConfigFileName))
	Expect(err).NotTo(HaveOccurred())
	var config struct {
		EnabledAddons []map[string]any
	}
	Expect(json.Unmarshal(data, &config)).To(Succeed())
	return config.EnabledAddons
}
