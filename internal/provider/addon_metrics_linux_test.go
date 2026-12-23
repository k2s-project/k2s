// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/k2s-project/k2s/internal/definitions"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const metricsServerTestManifest = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: metrics-server
  namespace: metrics
spec:
  template:
    spec:
      nodeSelector:
        kubernetes.io/os: linux
      containers:
        - name: metrics-server
          image: registry.k8s.io/metrics-server/metrics-server
`

var _ = Describe("Linux metrics addon", func() {
	BeforeEach(func() { stubSystemRunning(true) })

	It("refuses to change the addon while the system is not running", func() {
		stubSystemRunning(false)
		t := newAddonBackupTestT()
		p := newBackupTestProvider(t, map[string]string{"Name": "metrics", "Implementation": ""})
		kubectl := stubAddonCommands(t, nil)

		expectSystemNotRunning(p.Enable(AddonEnableConfig{Name: "metrics"}))
		expectSystemNotRunning(p.Disable(AddonDisableConfig{Name: "metrics"}))

		Expect(kubectl.calls).To(BeEmpty())
		Expect(enabledAddonEntries(p)).To(HaveLen(1))
	})

	It("reports its progress on the console as on a Windows host", func() {
		t := newAddonBackupTestT()
		p := newBackupTestProvider(t)
		console := &recordingWriter{}
		p.stdWriter = console
		stubAddonCommands(t, func([]string) ([]byte, error) { return nil, nil })

		Expect(p.Enable(AddonEnableConfig{Name: "metrics"})).To(Succeed())
		Expect(p.Disable(AddonDisableConfig{Name: "metrics"})).To(Succeed())

		Expect(console.stdOut).To(Equal([]string{
			"Checking cluster status",
			"Installing Kubernetes Metrics Server",
			"Deploying Windows Exporter for Windows node metrics",
			"All metric server pods are up and ready.",
			"Installation of Kubernetes Metrics Server finished.",
			"Checking cluster status",
			"Uninstalling Kubernetes Metrics Server",
			"Removing Windows Exporter (no longer needed by any addon)",
			"Uninstallation of Kubernetes Metrics Server finished",
		}))
	})

	Describe("enable", func() {
		It("applies the metrics server and the Windows Exporter and records the addon", func() {
			t := newAddonBackupTestT()
			p := newBackupTestProvider(t)
			kubectl := stubAddonCommands(t, func(args []string) ([]byte, error) {
				if args[0] == "apply" && args[1] == "-k" {
					return nil, errors.New(`no matches for kind "ServiceMonitor" in version "monitoring.coreos.com/v1"`)
				}
				return nil, nil
			})

			Expect(p.Enable(AddonEnableConfig{Name: "metrics"})).To(Succeed())

			Expect(nativeAddonKubectlCalls(kubectl)).To(Equal([]string{
				"apply -f " + p.metricsManifest(),
				"apply -k " + p.windowsExporterManifests(),
				"rollout status deployment/metrics-server -n metrics --timeout=<n>s",
			}))
			Expect(enabledAddonEntries(p)).To(Equal([]map[string]any{{"Name": "metrics", "Implementation": ""}}))
		})

		It("places the metrics server on the nodes of the infrastructure node selector", func() {
			t := newAddonBackupTestT()
			p := newBackupTestProvider(t)
			writeTestFile(t, p.metricsManifest(), metricsServerTestManifest)
			var appliedFile, appliedManifest string
			kubectl := stubAddonCommands(t, func(args []string) ([]byte, error) {
				switch {
				case args[0] == "get" && args[1] == "nodes":
					return []byte("node/infra-1\n"), nil
				case args[0] == "apply" && args[1] == "-f":
					content, err := os.ReadFile(args[2])
					Expect(err).NotTo(HaveOccurred())
					appliedFile, appliedManifest = args[2], string(content)
				}
				return nil, nil
			})

			Expect(p.RunCommand(AddonRunCommandConfig{
				AddonName:       "metrics",
				CommandName:     "enable",
				ParameterValues: map[string]string{"InfraNodeSelector": "pool=infra"},
			})).To(Succeed())

			Expect(nativeAddonKubectlCalls(kubectl)[0]).To(Equal("get nodes -l kubernetes.io/os=linux,pool=infra -o name"))
			Expect(appliedFile).NotTo(Equal(p.metricsManifest()))
			Expect(appliedFile).NotTo(BeAnExistingFile())
			Expect(appliedManifest).To(SatisfyAll(ContainSubstring("pool: infra"), ContainSubstring("kubernetes.io/os: linux")))
			Expect(enabledAddonEntries(p)).To(Equal([]map[string]any{{"Name": "metrics", "Implementation": "", "InfraNodeSelector": "pool=infra"}}))
		})

		It("does not wait for Pods that no node can run yet", func() {
			t := newAddonBackupTestT()
			p := newBackupTestProvider(t)
			writeTestFile(t, p.metricsManifest(), metricsServerTestManifest)
			kubectl := stubAddonCommands(t, func([]string) ([]byte, error) { return nil, nil })

			Expect(p.Enable(AddonEnableConfig{Name: "metrics", Params: map[string]string{"infranodeselector": "pool=infra"}})).To(Succeed())

			Expect(nativeAddonKubectlCalls(kubectl)).NotTo(ContainElement(HavePrefix("rollout status")))
			Expect(enabledAddonEntries(p)).To(Equal([]map[string]any{{"Name": "metrics", "Implementation": "", "InfraNodeSelector": "pool=infra"}}))
		})

		It("removes the metrics server again if it does not become ready", func() {
			t := newAddonBackupTestT()
			p := newBackupTestProvider(t)
			kubectl := stubAddonCommands(t, func(args []string) ([]byte, error) {
				if args[0] == "rollout" {
					return nil, errors.New("timed out waiting for the condition")
				}
				return nil, nil
			})

			err := p.Enable(AddonEnableConfig{Name: "metrics"})

			Expect(err).To(MatchError(ContainSubstring("installation of metrics-server failed")))
			calls := nativeAddonKubectlCalls(kubectl)
			Expect(calls[len(calls)-1]).To(Equal("delete deployment metrics-server -n metrics --ignore-not-found"))
			Expect(enabledAddonEntries(p)).To(BeEmpty())
		})

		It("keeps a failed installation recorded so that disable removes what it left behind", func() {
			t := newAddonBackupTestT()
			p := newBackupTestProvider(t)
			kubectl := stubAddonCommands(t, func(args []string) ([]byte, error) {
				if args[0] == "rollout" {
					return nil, errors.New("timed out waiting for the condition")
				}
				return nil, nil
			})

			Expect(p.Enable(AddonEnableConfig{Name: "metrics"})).To(MatchError(ContainSubstring("k2s addons disable metrics")))
			Expect(addonInstallIntents(p)).To(Equal([]map[string]any{{"Name": "metrics", "Implementation": ""}}))

			Expect(p.Disable(AddonDisableConfig{Name: "metrics"})).To(Succeed())

			Expect(nativeAddonKubectlCalls(kubectl)).To(ContainElement("delete -f " + p.metricsManifest() + " --ignore-not-found"))
			Expect(addonInstallIntents(p)).To(BeEmpty())
		})

		It("retries an installation that was not completed with its recorded placement only", func() {
			t := newAddonBackupTestT()
			p := newBackupTestProvider(t)
			writeTestFile(t, p.metricsManifest(), metricsServerTestManifest)
			var applied []string
			becomesReady := false
			kubectl := stubAddonCommands(t, func(args []string) ([]byte, error) {
				switch {
				case args[0] == "get" && args[1] == "nodes":
					return []byte("node/infra-1\n"), nil
				case args[0] == "apply" && args[1] == "-f":
					content, err := os.ReadFile(args[2])
					Expect(err).NotTo(HaveOccurred())
					applied = append(applied, string(content))
				case args[0] == "rollout" && !becomesReady:
					return nil, errors.New("timed out waiting for the condition")
				}
				return nil, nil
			})
			Expect(p.Enable(AddonEnableConfig{Name: "metrics", Params: map[string]string{"infranodeselector": "pool=infra"}})).NotTo(Succeed())
			callsOfFailedInstallation := len(kubectl.calls)

			err := p.Enable(AddonEnableConfig{Name: "metrics", Params: map[string]string{"infranodeselector": "pool=other"}})

			Expect(err).To(MatchError(ContainSubstring("incomplete installation intent 'pool=infra'")))
			Expect(kubectl.calls).To(HaveLen(callsOfFailedInstallation))

			becomesReady = true
			Expect(p.Enable(AddonEnableConfig{Name: "metrics"})).To(Succeed())

			Expect(applied).To(HaveLen(2))
			Expect(applied[1]).To(ContainSubstring("pool: infra"))
			Expect(enabledAddonEntries(p)).To(Equal([]map[string]any{{"Name": "metrics", "Implementation": "", "InfraNodeSelector": "pool=infra"}}))
			Expect(addonInstallIntents(p)).To(BeEmpty())
		})

		DescribeTable("does not change the placement of the enabled addon",
			func(savedSelector, requestedSelector, expectedMessage string) {
				t := newAddonBackupTestT()
				saved := map[string]string{"Name": "metrics", "Implementation": ""}
				if savedSelector != "" {
					saved["InfraNodeSelector"] = savedSelector
				}
				p := newBackupTestProvider(t, saved)
				kubectl := stubAddonCommands(t, nil)

				err := p.Enable(AddonEnableConfig{Name: "metrics", Params: map[string]string{"infranodeselector": requestedSelector}})

				Expect(err).To(MatchError(ContainSubstring(expectedMessage)))
				Expect(kubectl.calls).To(BeEmpty())
			},
			Entry("another selector", "pool=infra", "pool=other", "already enabled with infrastructure node selector 'pool=infra'"),
			Entry("a selector for an addon without placement", "", "pool=infra", "already enabled without saved infrastructure placement"),
			Entry("the same selector in another order", "pool=infra,zone=a", "zone=a,pool=infra", "already enabled, nothing to do"),
			Entry("no selector", "pool=infra", "", "already enabled, nothing to do"),
		)
	})

	Describe("disable", func() {
		It("removes the metrics server and the Windows Exporter", func() {
			t := newAddonBackupTestT()
			p := newBackupTestProvider(t, map[string]string{"Name": "metrics", "Implementation": ""})
			kubectl := stubAddonCommands(t, func([]string) ([]byte, error) { return nil, nil })

			Expect(p.Disable(AddonDisableConfig{Name: "metrics"})).To(Succeed())

			Expect(nativeAddonKubectlCalls(kubectl)).To(Equal([]string{
				"delete -f " + p.metricsManifest() + " --ignore-not-found",
				"get pods -n monitoring -o name",
				"delete -k " + p.windowsExporterManifests() + " --ignore-not-found",
			}))
			Expect(enabledAddonEntries(p)).To(BeEmpty())
		})

		It("keeps the Windows Exporter while the monitoring addon is deployed", func() {
			t := newAddonBackupTestT()
			p := newBackupTestProvider(t, map[string]string{"Name": "metrics", "Implementation": ""})
			kubectl := stubAddonCommands(t, func(args []string) ([]byte, error) {
				if args[0] == "get" && args[1] == "pods" {
					return []byte("pod/prometheus-0\n"), nil
				}
				return nil, nil
			})

			Expect(p.Disable(AddonDisableConfig{Name: "metrics"})).To(Succeed())

			Expect(nativeAddonKubectlCalls(kubectl)).NotTo(ContainElement(HavePrefix("delete -k")))
			Expect(enabledAddonEntries(p)).To(BeEmpty())
		})
	})

	Describe("status", func() {
		It("reports the metrics server and its placement", func() {
			t := newAddonBackupTestT()
			p := newBackupTestProvider(t, map[string]string{"Name": "metrics", "Implementation": "", "InfraNodeSelector": "pool=infra"})
			stubAddonCommands(t, func(args []string) ([]byte, error) {
				switch {
				case args[0] == "get" && args[1] == "deployment":
					return []byte(`{"spec":{"template":{"spec":{"nodeSelector":{"pool":"infra","kubernetes.io/os":"linux"}}}}}`), nil
				case args[0] == "get" && args[1] == "nodes":
					return []byte("node/infra-1\n"), nil
				}
				return nil, nil
			})

			props := p.metricsStatus()

			Expect(props).To(HaveLen(3))
			Expect(props[0].Name).To(Equal("IsMetricsServerRunning"))
			Expect(props[0].Value).To(Equal(true))
			Expect(*props[0].Message).To(Equal("The metrics server is working"))
			Expect(props[1]).To(Equal(AddonStatusProp{Name: "Infrastructure node selector", Value: "pool=infra"}))
			Expect(props[2].Name).To(Equal("Infrastructure placement - metrics-server"))
			Expect(props[2].Value).To(Equal("Matching nodes for kubernetes.io/os=linux,pool=infra"))
			Expect(*props[2].Okay).To(BeTrue())
		})

		It("reports a metrics server that does not enforce the saved selector", func() {
			t := newAddonBackupTestT()
			p := newBackupTestProvider(t, map[string]string{"Name": "metrics", "Implementation": "", "InfraNodeSelector": "pool=infra"})
			stubAddonCommands(t, func(args []string) ([]byte, error) {
				if args[0] == "get" && args[1] == "deployment" {
					return []byte(`{"spec":{"template":{"spec":{"nodeSelector":{"kubernetes.io/os":"linux"}}}}}`), nil
				}
				return nil, nil
			})

			props := p.metricsStatus()

			Expect(props).To(HaveLen(3))
			Expect(props[2].Value).To(Equal("Incorrect placement"))
			Expect(*props[2].Okay).To(BeFalse())
			Expect(*props[2].Message).To(ContainSubstring("missing or weakened requirements: pool=infra."))
		})
	})
})

func addonInstallIntents(p *linuxAddonProvider) []map[string]any {
	GinkgoHelper()
	data, err := os.ReadFile(filepath.Join(p.configDir, definitions.K2sRuntimeConfigFileName))
	Expect(err).NotTo(HaveOccurred())
	var config struct {
		AddonPlacementIntents []map[string]any
	}
	Expect(json.Unmarshal(data, &config)).To(Succeed())
	return config.AddonPlacementIntents
}
