// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package clusterconfig_test

import (
	"context"
	"errors"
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
					VmName:    "K2sWorker1",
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

	When("the Kubernetes API is reachable but has no labeled nodes yet (unmigrated cluster)", func() {
		It("preserves and returns legacy cluster.json entries without overwriting the file", func() {
			cacheContent := `{"nodes":[{"Name":"legacy-node","IpAddress":"192.168.1.60","Username":"remote","NodeType":"HOST","Role":"worker","OS":"linux","PodCIDR":"172.20.5.0/24"}]}`
			Expect(os.WriteFile(filepath.Join(configDir, clusterconfig.ConfigFileName), []byte(cacheContent), 0644)).To(Succeed())

			client := fake.NewSimpleClientset()

			cluster, err := clusterconfig.ReadFromClientOrCache(ctx, client, configDir)
			Expect(err).NotTo(HaveOccurred())
			Expect(cluster).NotTo(BeNil())
			Expect(cluster.Nodes).To(HaveLen(1))
			Expect(cluster.Nodes[0].Name).To(Equal("legacy-node"))

			cached, cacheErr := clusterconfig.Read(configDir)
			Expect(cacheErr).NotTo(HaveOccurred())
			Expect(cached).NotTo(BeNil())
			Expect(cached.Nodes).To(HaveLen(1))
		})
	})
})
