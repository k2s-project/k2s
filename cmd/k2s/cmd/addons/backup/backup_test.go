// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package backup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestBackup(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "addons backup cmd Unit Tests", Label("unit", "ci", "addons", "backup"))
}

var _ = Describe("backup pkg", func() {
	Describe("addPlacementMetadata", func() {
		It("preserves legacy backups without placement metadata", func() {
			configPath, manifestPath, original := writePlacementTestFiles(`{"EnabledAddons":[{"Name":"ingress","Implementation":"nginx"}]}`)

			Expect(addPlacementMetadata(manifestPath, configPath, "ingress", "nginx")).To(Succeed())

			data, err := os.ReadFile(manifestPath)
			Expect(err).NotTo(HaveOccurred())
			Expect(data).To(Equal(original))
			Expect(placementMetadata(data)["custom"]).To(MatchJSON(`{"preserved":true}`))
		})

		It("uses the matching implementation and ignores legacy records", func() {
			for _, config := range []string{
				`{"EnabledAddons":[{"Name":"ingress","Implementation":"traefik","InfraNodeSelector":"pool=other"},{"Name":"ingress","Implementation":"nginx","InfraNodeSelector":"pool=infra"}]}`,
				`{"EnabledAddons":[{"Name":"ingress","InfraNodeSelector":"pool=legacy"},{"Name":"ingress","Implementation":"nginx","InfraNodeSelector":"pool=infra"}]}`,
			} {
				configPath, manifestPath, _ := writePlacementTestFiles(config)

				Expect(addPlacementMetadata(manifestPath, configPath, "ingress", "nginx")).To(Succeed())
				Expect(placementMetadataFromFile(manifestPath)["infraNodeSelector"]).To(MatchJSON(`"pool=infra"`))
			}
		})

		It("is best effort when runtime config is missing or invalid", func() {
			for _, config := range []*string{nil, ptr("not json")} {
				directory := GinkgoT().TempDir()
				configPath := filepath.Join(directory, "setup.json")
				manifestPath := filepath.Join(directory, "backup.json")
				original := []byte(`{"k2sVersion":"1.0","addon":"metrics","files":[]}`)
				if config != nil {
					Expect(os.WriteFile(configPath, []byte(*config), 0o600)).To(Succeed())
				}
				Expect(os.WriteFile(manifestPath, original, 0o600)).To(Succeed())

				Expect(addPlacementMetadata(manifestPath, configPath, "metrics", "metrics")).To(Succeed())

				data, err := os.ReadFile(manifestPath)
				Expect(err).NotTo(HaveOccurred())
				Expect(data).To(Equal(original))
			}
		})

		It("rejects a corrupt backup manifest", func() {
			directory := GinkgoT().TempDir()
			configPath := filepath.Join(directory, "setup.json")
			manifestPath := filepath.Join(directory, "backup.json")
			Expect(os.WriteFile(configPath, []byte(`{"EnabledAddons":[{"Name":"metrics","InfraNodeSelector":"pool=infra"}]}`), 0o600)).To(Succeed())
			Expect(os.WriteFile(manifestPath, []byte("not json"), 0o600)).To(Succeed())

			Expect(addPlacementMetadata(manifestPath, configPath, "metrics", "metrics")).To(HaveOccurred())
		})

		It("persists owner options including false boolean values", func() {
			directory := GinkgoT().TempDir()
			configPath := filepath.Join(directory, "setup.json")
			manifestPath := filepath.Join(directory, "backup.json")
			config := `{"EnabledAddons":[{"Name":"logging","InfraNodeSelector":"pool=infra","StorageNode":"worker1","Ingress":"nginx","OmitOpensearch":false}]}`
			original := []byte(`{"k2sVersion":"1.0","addon":"logging","files":[]}`)
			Expect(os.WriteFile(configPath, []byte(config), 0o600)).To(Succeed())
			Expect(os.WriteFile(manifestPath, original, 0o600)).To(Succeed())

			Expect(addPlacementMetadata(manifestPath, configPath, "logging", "logging")).To(Succeed())

			metadata := placementMetadataFromFile(manifestPath)
			Expect(metadata["storageNode"]).To(MatchJSON(`"worker1"`))
			Expect(metadata["ingress"]).To(MatchJSON(`"nginx"`))
			Expect(metadata["omitOpensearch"]).To(MatchJSON(`false`))
		})
	})

	Describe("createZipFile", func() {
		It("restricts permissions and truncates an existing file", func() {
			zipPath := filepath.Join(GinkgoT().TempDir(), "backup.zip")
			Expect(os.WriteFile(zipPath, []byte("stale content"), 0o644)).To(Succeed())

			_, _, cleanup, err := createZipFile(zipPath)
			Expect(err).NotTo(HaveOccurred())
			cleanup()

			info, err := os.Stat(zipPath)
			Expect(err).NotTo(HaveOccurred())
			if runtime.GOOS != "windows" {
				Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)))
			}
			data, err := os.ReadFile(zipPath)
			Expect(err).NotTo(HaveOccurred())
			Expect(data).NotTo(Equal([]byte("stale content")))
		})
	})
})

func placementMetadata(data []byte) map[string]json.RawMessage {
	var manifest map[string]json.RawMessage
	Expect(json.Unmarshal(data, &manifest)).To(Succeed())
	return manifest
}

func placementMetadataFromFile(path string) map[string]json.RawMessage {
	data, err := os.ReadFile(path)
	Expect(err).NotTo(HaveOccurred())
	return placementMetadata(data)
}

func writePlacementTestFiles(config string) (string, string, []byte) {
	directory := GinkgoT().TempDir()
	configPath := filepath.Join(directory, "setup.json")
	manifestPath := filepath.Join(directory, "backup.json")
	original := []byte(`{"k2sVersion":"1.0","addon":"ingress","implementation":"nginx","files":[],"custom":{"preserved":true}}`)
	Expect(os.WriteFile(configPath, append([]byte{0xef, 0xbb, 0xbf}, []byte(config)...), 0o600)).To(Succeed())
	Expect(os.WriteFile(manifestPath, original, 0o600)).To(Succeed())
	return configPath, manifestPath, original
}

func ptr(value string) *string { return &value }
