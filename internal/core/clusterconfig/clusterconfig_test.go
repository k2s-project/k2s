// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package clusterconfig_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/k2s-project/k2s/internal/core/clusterconfig"
)

func TestClusterConfig(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "clusterconfig Unit Tests", Label("unit", "ci", "clusterconfig"))
}

var _ = BeforeSuite(func() {
	slog.SetDefault(slog.New(logr.ToSlogHandler(GinkgoLogr)))
})

var _ = Describe("ReadFromClientOrCache", func() {
	var (
		ctx       context.Context
		configDir string
	)

	BeforeEach(func() {
		ctx = context.Background()
		configDir = GinkgoT().TempDir()
	})

	When("the Kubernetes API is reachable and has managed nodes", func() {
		It("returns managed nodes from the API and refreshes cluster.json cache", func() {
			managedWorker := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "worker-1",
					Labels: map[string]string{
						clusterconfig.LabelManaged:  clusterconfig.LabelManagedValue,
						clusterconfig.LabelNodeType: string(clusterconfig.NodeTypeVMExisting),
						"kubernetes.io/os":          "linux",
					},
					Annotations: map[string]string{
						clusterconfig.AnnotationSSHUser: "remote",
						clusterconfig.AnnotationVmName:  "K2sWorker1",
						clusterconfig.AnnotationProxy:   "http://172.19.1.1:8181",
					},
				},
				Spec: corev1.NodeSpec{
					PodCIDR: "172.20.2.0/24",
				},
				Status: corev1.NodeStatus{
					Addresses: []corev1.NodeAddress{
						{Type: corev1.NodeInternalIP, Address: "172.19.1.105"},
					},
				},
			}
			selfJoinedWorker := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "self-joined-1",
					Labels: map[string]string{
						clusterconfig.LabelManaged: clusterconfig.LabelManagedValue,
						"kubernetes.io/os":         "linux",
					},
				},
				Spec: corev1.NodeSpec{
					PodCIDR: "172.20.3.0/24",
				},
				Status: corev1.NodeStatus{
					Addresses: []corev1.NodeAddress{
						{Type: corev1.NodeInternalIP, Address: "10.0.0.50"},
					},
				},
			}
			controlPlane := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "kubemaster",
					Labels: map[string]string{
						"node-role.kubernetes.io/control-plane": "",
						"kubernetes.io/os":                      "linux",
					},
				},
			}

			client := fake.NewSimpleClientset(managedWorker, selfJoinedWorker, controlPlane)

			cluster, err := clusterconfig.ReadFromClientOrCache(ctx, client, configDir)
			Expect(err).NotTo(HaveOccurred())
			Expect(cluster).NotTo(BeNil())
			Expect(cluster.Nodes).To(ConsistOf(
				clusterconfig.Node{
					Name:      "worker-1",
					IpAddress: "172.19.1.105",
					Username:  "remote",
					PodCIDR:   "172.20.2.0/24",
					NodeType:  clusterconfig.NodeTypeVMExisting,
					Proxy:     "http://172.19.1.1:8181",
					Role:      clusterconfig.RoleWorker,
					OS:        clusterconfig.OsTypeLinux,
				},
				clusterconfig.Node{
					Name:      "self-joined-1",
					IpAddress: "10.0.0.50",
					Username:  "",
					PodCIDR:   "172.20.3.0/24",
					NodeType:  clusterconfig.NodeTypeHost,
					Role:      clusterconfig.RoleWorker,
					OS:        clusterconfig.OsTypeLinux,
				},
			))

			cached, cacheErr := clusterconfig.Read(configDir)
			Expect(cacheErr).NotTo(HaveOccurred())
			Expect(cached).NotTo(BeNil())
			Expect(cached.Nodes).To(HaveLen(2))
		})
	})

	When("the Kubernetes API is unreachable", func() {
		It("falls back to reading cluster.json cache", func() {
			cacheContent := `{"nodes":[{"Name":"cached-node","IpAddress":"192.168.1.50","Username":"debian","NodeType":"HOST","Role":"worker","OS":"linux","PodCIDR":"172.20.4.0/24"}]}`
			Expect(os.WriteFile(filepath.Join(configDir, clusterconfig.ConfigFileName), []byte(cacheContent), 0644)).To(Succeed())

			client := fake.NewSimpleClientset()
			client.PrependReactor("list", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("connection refused")
			})

			cluster, err := clusterconfig.ReadFromClientOrCache(ctx, client, configDir)
			Expect(err).NotTo(HaveOccurred())
			Expect(cluster).NotTo(BeNil())
			Expect(cluster.Nodes).To(Equal([]clusterconfig.Node{
				{
					Name:      "cached-node",
					IpAddress: "192.168.1.50",
					Username:  "debian",
					NodeType:  clusterconfig.NodeTypeHost,
					Role:      clusterconfig.RoleWorker,
					OS:        clusterconfig.OsTypeLinux,
					PodCIDR:   "172.20.4.0/24",
				},
			}))
		})
	})

	When("the Kubernetes API has a mix of labeled nodes, live unmigrated legacy nodes, and deleted cache entries", func() {
		It("returns labeled and live unmigrated nodes while excluding deleted cache entries without wiping the cache", func() {
			cacheContent := `{"nodes":[{"Name":"legacy-node","IpAddress":"192.168.1.60","Username":"remote","NodeType":"HOST","Role":"worker","OS":"linux","PodCIDR":"172.20.5.0/24"},{"Name":"deleted-node","IpAddress":"192.168.1.61","Username":"remote","NodeType":"HOST","Role":"worker","OS":"linux","PodCIDR":"172.20.6.0/24"}]}`
			Expect(os.WriteFile(filepath.Join(configDir, clusterconfig.ConfigFileName), []byte(cacheContent), 0644)).To(Succeed())

			liveLegacyNode := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "legacy-node"},
			}
			selfJoinedNode := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "self-joined-live",
					Labels: map[string]string{clusterconfig.LabelManaged: clusterconfig.LabelManagedValue},
				},
				Spec:   corev1.NodeSpec{PodCIDR: "172.20.7.0/24"},
				Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.1.70"}}},
			}
			client := fake.NewSimpleClientset(liveLegacyNode, selfJoinedNode)

			cluster, err := clusterconfig.ReadFromClientOrCache(ctx, client, configDir)
			Expect(err).NotTo(HaveOccurred())
			Expect(cluster).NotTo(BeNil())
			Expect(cluster.Nodes).To(HaveLen(2))
			Expect([]string{cluster.Nodes[0].Name, cluster.Nodes[1].Name}).To(ConsistOf("legacy-node", "self-joined-live"))

			cached, cacheErr := clusterconfig.Read(configDir)
			Expect(cacheErr).NotTo(HaveOccurred())
			Expect(cached).NotTo(BeNil())
			Expect(cached.Nodes).To(HaveLen(3))
		})
	})

	Describe("NodeFromK8s sanitization", func() {
		It("rejects option-smuggling SSH usernames, invalid IPs, and strips credentials from proxy URLs", func() {
			node := corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "untrusted-worker",
					UID:  "uid-1234",
					Labels: map[string]string{
						clusterconfig.LabelManaged: clusterconfig.LabelManagedValue,
					},
					Annotations: map[string]string{
						clusterconfig.AnnotationSSHUser: "-oProxyCommand=id",
						clusterconfig.AnnotationProxy:   "http://user:secret@proxy.example.com:8080",
					},
				},
				Status: corev1.NodeStatus{
					Addresses: []corev1.NodeAddress{
						{Type: corev1.NodeInternalIP, Address: "1.2.3.4; whoami"},
					},
				},
			}

			mapped := clusterconfig.NodeFromK8s(node)
			Expect(mapped.Uid).To(Equal("uid-1234"))
			Expect(mapped.IpAddress).To(BeEmpty())
			Expect(mapped.Username).To(BeEmpty())
			Expect(mapped.Proxy).To(Equal("http://proxy.example.com:8080"))
			Expect(clusterconfig.SanitizeProxyURL("user:pass@proxy.example.com:8080")).To(Equal("proxy.example.com:8080"))
		})
	})

	When("a cached API entry with a Uid collides by name with a new unlabeled node", func() {
		It("does not treat the unlabeled replacement as a legacy worker", func() {
			cacheContent := `{"nodes":[{"Name":"reused-name","Uid":"old-uid-1","IpAddress":"192.168.1.90","Username":"remote","NodeType":"HOST","Role":"worker","OS":"linux","PodCIDR":"172.20.9.0/24"}]}`
			Expect(os.WriteFile(filepath.Join(configDir, clusterconfig.ConfigFileName), []byte(cacheContent), 0644)).To(Succeed())

			replacement := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "reused-name", UID: "new-uid-2"},
			}
			client := fake.NewSimpleClientset(replacement)

			cluster, err := clusterconfig.ReadFromClientOrCache(ctx, client, configDir)
			Expect(err).NotTo(HaveOccurred())
			Expect(cluster.Nodes).To(BeEmpty())
		})
	})

	When("a node claims a VM name through its annotation", func() {
		It("ignores the node-writable annotation and keeps only the host-recorded VM binding", func() {
			cacheContent := `{"nodes":[{"Name":"host-bound","IpAddress":"172.19.1.110","NodeType":"VM-EXISTING","Role":"worker","OS":"linux","VmName":"HostRecordedVm"}]}`
			Expect(os.WriteFile(filepath.Join(configDir, clusterconfig.ConfigFileName), []byte(cacheContent), 0644)).To(Succeed())

			hostBound := managedNode("host-bound", "uid-host-bound", "OtherVm")
			spoofing := managedNode("spoofing", "uid-spoofing", "KubeMaster")
			client := fake.NewSimpleClientset(hostBound, spoofing)

			cluster, err := clusterconfig.ReadFromClientOrCache(ctx, client, configDir)
			Expect(err).NotTo(HaveOccurred())
			vmNames := map[string]string{}
			for _, n := range cluster.Nodes {
				vmNames[n.Name] = n.VmName
			}
			Expect(vmNames).To(Equal(map[string]string{"host-bound": "HostRecordedVm", "spoofing": ""}))

			cached, cacheErr := clusterconfig.Read(configDir)
			Expect(cacheErr).NotTo(HaveOccurred())
			for _, n := range cached.Nodes {
				Expect(n.VmName).To(Equal(vmNames[n.Name]))
			}
		})
	})
})

var _ = Describe("MergeIntoCache", func() {
	var configDir string

	BeforeEach(func() {
		configDir = GinkgoT().TempDir()
	})

	It("does not reinsert nodes whose UID was tombstoned by node removal and preserves the tombstones", func() {
		cacheContent := `{"nodes":[],"removedUids":["uid-removed"]}`
		Expect(os.WriteFile(filepath.Join(configDir, clusterconfig.ConfigFileName), []byte(cacheContent), 0644)).To(Succeed())

		err := clusterconfig.MergeIntoCache(configDir, []clusterconfig.Node{
			{Name: "removed", Uid: "uid-removed"},
			{Name: "kept", Uid: "uid-kept"},
		})
		Expect(err).NotTo(HaveOccurred())

		cached, readErr := clusterconfig.Read(configDir)
		Expect(readErr).NotTo(HaveOccurred())
		Expect(cached.Nodes).To(HaveLen(1))
		Expect(cached.Nodes[0].Name).To(Equal("kept"))
		Expect(cached.RemovedUids).To(ConsistOf("uid-removed"))
	})

	It("leaves cluster.json untouched when merged nodes already match cached entries", func() {
		cachePath := filepath.Join(configDir, clusterconfig.ConfigFileName)
		originalBytes := []byte(`{"nodes":[{"VmName":"node-debian13","Name":"worker-1","Uid":"uid-1","IpAddress":"172.19.1.102","Proxy":"http://172.19.1.1:8181","Username":"admin","PodCIDR":"172.20.2.0/24","NodeType":"VM-EXISTING","Role":"worker","OS":"linux"}]}`)
		Expect(os.WriteFile(cachePath, originalBytes, 0644)).To(Succeed())

		err := clusterconfig.MergeIntoCache(configDir, []clusterconfig.Node{
			{
				Name:      "worker-1",
				Uid:       "uid-1",
				IpAddress: "172.19.1.102",
				Proxy:     "http://172.19.1.1:8181",
				Username:  "admin",
				PodCIDR:   "172.20.2.0/24",
				NodeType:  clusterconfig.NodeTypeVMExisting,
				Role:      clusterconfig.RoleWorker,
				OS:        clusterconfig.OsTypeLinux,
			},
		})
		Expect(err).NotTo(HaveOccurred())

		afterBytes, readErr := os.ReadFile(cachePath)
		Expect(readErr).NotTo(HaveOccurred())
		Expect(afterBytes).To(Equal(originalBytes))
	})

	It("reads a BOM-prefixed cache, retains its VmName and unknown properties, and matches names case-insensitively", func() {
		cachePath := filepath.Join(configDir, clusterconfig.ConfigFileName)
		content := "\xEF\xBB\xBF" + `{"custom":1,"nodes":[{"Name":"Worker-1","VmName":"vm-1","Extra":"keep","IpAddress":"10.0.0.1"},{"Name":"other","Note":"n"}]}`
		Expect(os.WriteFile(cachePath, []byte(content), 0644)).To(Succeed())

		err := clusterconfig.MergeIntoCache(configDir, []clusterconfig.Node{
			{Name: "worker-1", Uid: "uid-1", IpAddress: "10.0.0.2"},
		})
		Expect(err).NotTo(HaveOccurred())

		cached, readErr := clusterconfig.Read(configDir)
		Expect(readErr).NotTo(HaveOccurred())
		Expect(cached.Nodes).To(HaveLen(2))
		Expect(cached.Nodes[0].Name).To(Equal("other"))
		Expect(cached.Nodes[1].Name).To(Equal("worker-1"))
		Expect(cached.Nodes[1].VmName).To(Equal("vm-1"))
		Expect(cached.Nodes[1].IpAddress).To(Equal("10.0.0.2"))

		raw, rawErr := os.ReadFile(cachePath)
		Expect(rawErr).NotTo(HaveOccurred())
		Expect(string(raw)).To(ContainSubstring(`"custom": 1`))
		Expect(string(raw)).To(ContainSubstring(`"Extra": "keep"`))
		Expect(string(raw)).To(ContainSubstring(`"Note": "n"`))
	})

	It("keeps an undecodable cache untouched", func() {
		cachePath := filepath.Join(configDir, clusterconfig.ConfigFileName)
		Expect(os.WriteFile(cachePath, []byte("{not-json"), 0644)).To(Succeed())

		err := clusterconfig.MergeIntoCache(configDir, []clusterconfig.Node{{Name: "a", Uid: "u"}})

		Expect(err).To(HaveOccurred())
		raw, _ := os.ReadFile(cachePath)
		Expect(string(raw)).To(Equal("{not-json"))
	})

	It("serializes concurrent writers so no update is lost", func() {
		const writers = 10
		done := make(chan error, writers)
		for i := range writers {
			go func(i int) {
				done <- clusterconfig.MergeIntoCache(configDir, []clusterconfig.Node{
					{Name: fmt.Sprintf("node-%d", i), Uid: fmt.Sprintf("uid-%d", i)},
				})
			}(i)
		}
		for range writers {
			Expect(<-done).To(Succeed())
		}

		cached, err := clusterconfig.Read(configDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cached.Nodes).To(HaveLen(writers))
		Expect(filepath.Join(configDir, clusterconfig.ConfigFileName+".lock")).NotTo(BeAnExistingFile())
	})
})

func managedNode(name, uid, vmNameAnnotation string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			UID:         types.UID(uid),
			Labels:      map[string]string{clusterconfig.LabelManaged: clusterconfig.LabelManagedValue},
			Annotations: map[string]string{clusterconfig.AnnotationVmName: vmNameAnnotation},
		},
	}
}
