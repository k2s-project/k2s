// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package restore

import (
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Addon restore", func() {
	It("reads legacy and selector-bearing backup manifests", func() {
		for _, tc := range []struct {
			name     string
			content  string
			selector string
		}{
			{name: "legacy", content: `{"k2sVersion":"1.0","addon":"metrics","files":[]}`},
			{
				name:     "with selector",
				content:  `{"k2sVersion":"1.0","addon":"metrics","files":[],"infraNodeSelector":"kubernetes.io/hostname=infra-1"}`,
				selector: "kubernetes.io/hostname=infra-1",
			},
		} {
			manifestPath := filepath.Join(GinkgoT().TempDir(), "backup.json")
			Expect(os.WriteFile(manifestPath, []byte(tc.content), 0o600)).To(Succeed())

			manifest, err := readAndValidateManifest(manifestPath)
			Expect(err).NotTo(HaveOccurred())
			Expect(manifest.InfraNodeSelector).To(Equal(tc.selector))
		}
	})

	It("replays owner options with infrastructure placement", func() {
		omitTrue := true
		manifest := backupManifest{
			InfraNodeSelector: "pool=infra",
			StorageNode:       "worker1",
			Ingress:           "nginx",
			OmitGrafana:       &omitTrue,
		}
		joined := strings.Join(selectorEnableParams("logging", manifest), "")
		for _, want := range []string{"-InfraNodeSelector", "-StorageNode", "worker1", "-Ingress", "nginx", "-OmitGrafana:$true"} {
			Expect(joined).To(ContainSubstring(want))
		}
	})

	It("omits unset owner options", func() {
		params := selectorEnableParams("logging", backupManifest{InfraNodeSelector: "pool=infra"})
		Expect(params).To(HaveLen(1))
	})

	It("does not replay dashboard ingress", func() {
		params := strings.Join(selectorEnableParams("dashboard", backupManifest{
			InfraNodeSelector: "pool=infra",
			Ingress:           "nginx",
		}), "")
		Expect(params).To(ContainSubstring("-InfraNodeSelector"))
		Expect(params).NotTo(ContainSubstring("-Ingress"))
	})

	It("replays ingress cert-manager setting without placement", func() {
		omitCertMgr := true
		params := strings.Join(selectorEnableParams("ingress", backupManifest{OmitCertMgr: &omitCertMgr}), "")
		Expect(params).To(ContainSubstring("-OmitCertMgr:$true"))
	})

	It("limits selector arguments to supported addons", func() {
		manifest := backupManifest{InfraNodeSelector: "kubernetes.io/hostname=infra-1"}
		for _, addon := range []string{"metrics", "dashboard", "monitoring", "logging", "registry", "ingress"} {
			Expect(selectorEnableParams(addon, manifest)).To(HaveLen(1), addon)
		}
		for _, addon := range []string{"kubevirt", "autoscaling", "viewer", "dicom", "rollout", "security", "storage", "gpu-node"} {
			Expect(selectorEnableParams(addon, manifest)).To(BeEmpty(), addon)
		}
	})

	It("rejects dropping unintegrated placement", func() {
		manifest := backupManifest{Addon: "gpu-node", InfraNodeSelector: "kubernetes.io/hostname=kubemaster"}
		Expect(validateManifestTargets(manifest, "gpu-node", "gpu-node")).To(HaveOccurred())
		manifest.Addon = "metrics"
		Expect(validateManifestTargets(manifest, "metrics", "metrics")).To(Succeed())
	})

	It("rejects conflicting identity and invalid placement", func() {
		Expect(validateManifestTargets(
			backupManifest{Addon: "storage", Implementation: "ceph", InfraNodeSelector: "pool=infra"},
			"storage", "ceph",
		)).To(HaveOccurred())
		for _, manifest := range []backupManifest{
			{Addon: "ingress", Implementation: "traefik", InfraNodeSelector: "pool=infra"},
			{Addon: "ingress", Implementation: "nginx", InfraNodeSelector: "pool=infra,pool=other"},
		} {
			Expect(validateManifestTargets(manifest, "ingress", "nginx")).To(HaveOccurred())
		}
	})
})
