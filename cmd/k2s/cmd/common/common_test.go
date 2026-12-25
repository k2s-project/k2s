// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package common

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/go-logr/logr"
	"github.com/k2s-project/k2s/internal/core/clusterconfig"
	"github.com/k2s-project/k2s/internal/contracts/config"
	"github.com/k2s-project/k2s/internal/definitions"
	"github.com/k2s-project/k2s/internal/providers/kubeconfig"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v2"
)

func Test(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "cmd common Unit Tests", Label("ci", "cmd"))
}

var _ = BeforeSuite(func() {
	slog.SetDefault(slog.New(logr.ToSlogHandler(GinkgoLogr)))
})

var _ = Describe("common", func() {
	Describe("NodeSelector", Label("unit"), func() {
		It("prefers a non-empty nodes flag and trims surrounding whitespace", func() {
			cmd := &cobra.Command{}
			cmd.Flags().String("node", "worker-1", "")
			cmd.Flags().String("nodes", "  worker-2,worker-3  ", "")

			selector, err := ParseNodeSelector(cmd, "node", "nodes")

			Expect(err).ToNot(HaveOccurred())
			Expect(selector).To(Equal("worker-2,worker-3"))
		})

		It("treats comma-only selectors as empty and falls back to node", func() {
			cmd := &cobra.Command{}
			cmd.Flags().String("node", "worker-1", "")
			cmd.Flags().String("nodes", " , , ", "")

			selector, err := ParseNodeSelector(cmd, "node", "nodes")

			Expect(err).ToNot(HaveOccurred())
			Expect(selector).To(Equal("worker-1"))
		})

		It("does not append an empty node selector", func() {
			params := AppendNodesParam([]string{" -ImagePath 'image.tar'"}, " , , ")

			Expect(params).To(Equal([]string{" -ImagePath 'image.tar'"}))
		})

		It("validates Linux-only node selectors without false-positiving on 'darwin'", func() {
			installConfig := config.NewK2sInstallConfig("k2s", true, "1.0.0", false, false)
			cpConfig := config.NewK2sControlPlaneConfig("darwin")
			runtimeConfig := config.NewK2sRuntimeConfig(nil, installConfig, cpConfig)

			Expect(ValidateNodeSelector("darwin", runtimeConfig)).To(Succeed())
			Expect(ValidateNodeSelector("windows", runtimeConfig)).To(HaveOccurred())
			Expect(ValidateNodeSelector("win-worker", runtimeConfig)).To(HaveOccurred())
			Expect(ValidateNodeSelector("k2s-win-worker", runtimeConfig)).To(HaveOccurred())
		})

		It("allows configured external Linux workers and multi-node selectors from cluster.json on Linux-only setups", func() {
			installConfig := config.NewK2sInstallConfig("k2s", true, "1.0.0", false, false)
			cpConfig := config.NewK2sControlPlaneConfig("k2s-cp")
			runtimeConfig := config.NewK2sRuntimeConfig(nil, installConfig, cpConfig)
			clusterCfg := &clusterconfig.Cluster{
				Nodes: []clusterconfig.Node{
					{Name: "debian-worker-01", OS: clusterconfig.OsTypeLinux, Role: clusterconfig.RoleWorker},
				},
			}

			Expect(validateNodeSelectorWithClusterConfig("debian-worker-01", runtimeConfig, clusterCfg)).To(Succeed())
			Expect(validateNodeSelectorWithClusterConfig("k2s-cp,debian-worker-01", runtimeConfig, clusterCfg)).To(Succeed())
			Expect(validateNodeSelectorWithClusterConfig("unknown-node", runtimeConfig, clusterCfg)).To(HaveOccurred())
			Expect(validateNodeSelectorWithClusterConfig("k2s-cp,windows", runtimeConfig, clusterCfg)).To(HaveOccurred())
		})

		It("prefers the kubeadm admin kubeconfig over the configured user kubeconfig when it exists", func() {
			dir := GinkgoT().TempDir()
			originalAdminPath := linuxAdminKubeconfigPath
			linuxAdminKubeconfigPath = filepath.Join(dir, "admin.conf")
			DeferCleanup(func() { linuxAdminKubeconfigPath = originalAdminPath })

			userKubeconfig := filepath.Join(dir, "config")
			Expect(os.WriteFile(userKubeconfig, []byte("user"), 0o600)).To(Succeed())
			Expect(resolveLocalKubeconfigPath(userKubeconfig)).To(Equal(userKubeconfig))

			Expect(os.WriteFile(linuxAdminKubeconfigPath, []byte("admin"), 0o600)).To(Succeed())
			Expect(resolveLocalKubeconfigPath(userKubeconfig)).To(Equal(linuxAdminKubeconfigPath))
		})

		It("uses a user kubeconfig only when its current context belongs to the local K2s cluster", func() {
			dir := GinkgoT().TempDir()
			originalAdminPath := linuxAdminKubeconfigPath
			linuxAdminKubeconfigPath = filepath.Join(dir, "missing-admin.conf")
			DeferCleanup(func() { linuxAdminKubeconfigPath = originalAdminPath })

			kubeconfigContent := func(current string) []byte {
				return []byte("current-context: " + current + "\ncontexts:\n- name: k2s-ctx\n  context:\n    cluster: k2s-cluster\n    user: u\n- name: other-ctx\n  context:\n    cluster: other-cluster\n    user: u\n")
			}
			userKubeconfig := filepath.Join(dir, "config")

			Expect(os.WriteFile(userKubeconfig, kubeconfigContent("k2s-ctx"), 0o600)).To(Succeed())
			Expect(resolveK2sKubeconfigPath(userKubeconfig, "k2s-cluster")).To(Equal(userKubeconfig))

			Expect(os.WriteFile(userKubeconfig, kubeconfigContent("other-ctx"), 0o600)).To(Succeed())
			Expect(resolveK2sKubeconfigPath(userKubeconfig, "k2s-cluster")).To(BeEmpty())
		})
	})

	Describe("CmdFailure", Label("unit"), func() {
		Describe("Error", func() {
			It("implements the error interface", func() {
				sut := &CmdFailure{
					Code:    "my-code",
					Message: "my-msg",
				}

				result := sut.Error()

				Expect(result).To(Equal("my-code: my-msg"))
			})
		})
	})

	Describe("FailureSeverity", Label("unit"), func() {
		DescribeTable("String - implements the stringer interface", func(input FailureSeverity, expected string) {
			sut := FailureSeverity(input)

			result := sut.String()

			Expect(result).To(Equal(expected))
		},
			Entry("warning", FailureSeverity(3), "warning"),
			Entry("error", FailureSeverity(4), "error"),
			Entry("unknown", FailureSeverity(123), "unknown"))
	})

	Describe("CreateSystemNotInstalledCmdResult", Label("unit"), func() {
		It("works", func() {
			result := CreateSystemNotInstalledCmdResult()

			Expect(result.Failure.Code).To(Equal(config.ErrSystemNotInstalled.Error()))
		})
	})

	Describe("CreateSystemNotInstalledCmdFailure", Label("unit"), func() {
		It("works", func() {
			result := CreateSystemNotInstalledCmdFailure()

			Expect(result.Severity).To(Equal(SeverityWarning))
			Expect(result.Code).To(Equal(config.ErrSystemNotInstalled.Error()))
			Expect(result.Message).To(Equal(ErrSystemNotInstalledMsg))
		})
	})

	Describe("CmdContext", Label("integration"), func() {
		Describe("EnsureK2sK8sContext", func() {
			var kubeConfigDir string

			BeforeEach(func() {
				kubeConfigDir = GinkgoT().TempDir()
				originalAdminPath := linuxAdminKubeconfigPath
				linuxAdminKubeconfigPath = filepath.Join(kubeConfigDir, "admin.conf")
				DeferCleanup(func() { linuxAdminKubeconfigPath = originalAdminPath })
				GinkgoT().Setenv("KUBECONFIG", "")
			})

			writeKubeConfig := func(currentContext, contextName, clusterName string) {
				content := map[string]any{
					"current-context": currentContext,
					"contexts": []map[string]any{
						{
							"name": contextName,
							"context": map[string]any{
								"cluster": clusterName,
								"user":    "test-user",
							},
						},
					},
				}

				bytes, err := yaml.Marshal(content)
				Expect(err).ToNot(HaveOccurred())

				kubeConfigPath := filepath.Join(kubeConfigDir, kubeconfig.DefaultFileName)
				Expect(os.WriteFile(kubeConfigPath, bytes, os.ModePerm)).To(Succeed())
				if runtime.GOOS == "linux" && kubeConfigPath != linuxAdminKubeconfigPath {
					Expect(os.WriteFile(linuxAdminKubeconfigPath, bytes, 0o600)).To(Succeed())
				}
			}

			newSut := func() *CmdContext {
				hostConfig := config.NewHostConfig(config.NewKubeConfig(kubeConfigDir, "", ""), nil, "", "", "")
				k2sConfig := config.NewK2sConfig(hostConfig, nil)

				return NewCmdContext(k2sConfig, nil, nil)
			}

			When("kubeconfig file cannot be read", func() {
				It("returns error", func() {
					sut := newSut()

					err := sut.EnsureK2sK8sContext("my-cluster")

					Expect(err).To(MatchError(ContainSubstring("could not read kubeconfig")))
				})
			})

			When("no context exists for the cluster", func() {
				It("returns error", func() {
					writeKubeConfig("other-context", "other-context", "other-cluster")

					sut := newSut()

					err := sut.EnsureK2sK8sContext("my-cluster")

					Expect(err).To(MatchError(ContainSubstring("could not find context for cluster 'my-cluster'")))
				})
			})

			When("cluster matches legacy cluster name (kubernetes)", func() {
				It("falls back to legacy cluster context and succeeds", func() {
					writeKubeConfig("kubernetes-admin@kubernetes", "kubernetes-admin@kubernetes", definitions.LegacyClusterName)

					sut := newSut()

					err := sut.EnsureK2sK8sContext("k2s-cluster")

					Expect(err).ToNot(HaveOccurred())
				})
			})

			When("the cluster context is already the current context", func() {
				It("returns nil", func() {
					writeKubeConfig("my-context", "my-context", "my-cluster")

					sut := newSut()

					err := sut.EnsureK2sK8sContext("my-cluster")

					Expect(err).ToNot(HaveOccurred())
				})
			})

			It("binds Linux kubectl to the validated kubeconfig", Label("unit"), func() {
				if runtime.GOOS != "linux" {
					Skip("Linux-specific kubeconfig binding")
				}
				writeKubeConfig("remote-context", "remote-context", "kubernetes")
				adminContent := map[string]any{
					"current-context": "my-context",
					"contexts": []map[string]any{
						{
							"name": "my-context",
							"context": map[string]any{
								"cluster": "my-cluster",
								"user":    "admin",
							},
						},
					},
				}
				adminBytes, err := yaml.Marshal(adminContent)
				Expect(err).ToNot(HaveOccurred())
				Expect(os.WriteFile(linuxAdminKubeconfigPath, adminBytes, 0o600)).To(Succeed())
				GinkgoT().Setenv("KUBECONFIG", filepath.Join(kubeConfigDir, "other-config"))

				sut := newSut()
				err = sut.EnsureK2sK8sContext("my-cluster")

				Expect(err).ToNot(HaveOccurred())
				Expect(os.Getenv("KUBECONFIG")).To(Equal(linuxAdminKubeconfigPath))
			})

			When("the cluster context is not the current context", func() {
				It("returns a CmdFailure hinting at the required context switch", func() {
					writeKubeConfig("other-context", "my-context", "my-cluster")

					sut := newSut()

					err := sut.EnsureK2sK8sContext("my-cluster")

					var cmdFailure *CmdFailure
					Expect(errors.As(err, &cmdFailure)).To(BeTrue())
					Expect(cmdFailure.Severity).To(Equal(SeverityWarning))
					Expect(cmdFailure.Code).To(Equal("not-k2s-context"))
					Expect(cmdFailure.Message).To(ContainSubstring("kubectl config use-context my-context"))
				})
			})
		})
	})
})
