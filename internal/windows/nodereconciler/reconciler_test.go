// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package nodereconciler_test

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/k2s-project/k2s/internal/core/clusterconfig"
	"github.com/k2s-project/k2s/internal/windows/nodereconciler"
)

func TestNodeReconciler(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "nodereconciler Unit Tests", Label("unit", "ci", "nodereconciler"))
}

var _ = BeforeSuite(func() {
	slog.SetDefault(slog.New(logr.ToSlogHandler(GinkgoLogr)))
})

type fakeHostNetworking struct {
	forwardedIPs      []string
	removedLoopback   []string
	addedRoutes       map[string]string
	deletedRoutes     []string
	hnsReconcileCount int
}

func (f *fakeHostNetworking) EnableIPv4ForwardingForTarget(targetIP string) error {
	f.forwardedIPs = append(f.forwardedIPs, targetIP)
	return nil
}

func (f *fakeHostNetworking) RemoveConflictingLoopbackRoute(podCIDR string) error {
	f.removedLoopback = append(f.removedLoopback, podCIDR)
	return nil
}

func (f *fakeHostNetworking) EnsureStaticRoute(podCIDR, nextHopIP string) error {
	f.addedRoutes[podCIDR] = nextHopIP
	return nil
}

func (f *fakeHostNetworking) DeleteStaticRoute(podCIDR string) error {
	f.deletedRoutes = append(f.deletedRoutes, podCIDR)
	delete(f.addedRoutes, podCIDR)
	return nil
}

func (f *fakeHostNetworking) ReconcileExistingHnsEndpoints() error {
	f.hnsReconcileCount++
	return nil
}

var _ = Describe("Reconciler", func() {
	var (
		tempDir      string
		vfpRulesPath string
		configDir    string
		fakeNet      *fakeHostNetworking
		reconciler   *nodereconciler.Reconciler
	)

	BeforeEach(func() {
		tempDir = GinkgoT().TempDir()
		vfpRulesPath = filepath.Join(tempDir, "vfprules.json")
		configDir = filepath.Join(tempDir, "cfg")
		Expect(os.MkdirAll(configDir, 0755)).To(Succeed())

		initialVfp := `{"routes":[{"name":"PA_ROUTE_k2s_1","subnet":"172.19.1.0/24","gateway":"172.20.1.2","priority":"200"}],"vfpapi":[],"hnsproxyconfig":{"inboundproxyport":"4143","outboundproxyport":"4140"}}`
		Expect(os.WriteFile(vfpRulesPath, []byte(initialVfp), 0644)).To(Succeed())

		fakeNet = newFakeHostNetworking()
		reconciler = nodereconciler.New(nodereconciler.Config{
			VfpRulesPath: vfpRulesPath,
			VfpGatewayIP: "172.20.1.2",
			ConfigDir:    configDir,
		}, fakeNet)
	})

	It("programs forwarding, removes Loopbackk2s conflict, adds static & VFP routes, and reconciles HNS endpoints on join", func() {
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "self-joined-worker",
				Labels: map[string]string{
					clusterconfig.LabelManaged: clusterconfig.LabelManagedValue,
				},
			},
			Spec: corev1.NodeSpec{PodCIDR: "172.20.3.0/24"},
			Status: corev1.NodeStatus{
				Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.10.25"}},
			},
		}

		Expect(reconciler.ReconcileNode(node)).To(Succeed())

		Expect(fakeNet.forwardedIPs).To(Equal([]string{"192.168.10.25"}))
		Expect(fakeNet.removedLoopback).To(Equal([]string{"172.20.3.0/24"}))
		Expect(fakeNet.addedRoutes).To(HaveKeyWithValue("172.20.3.0/24", "192.168.10.25"))
		Expect(fakeNet.hnsReconcileCount).To(Equal(1))

		// Verify VFP route was added with incremented priority
		var vfp nodereconciler.VfpRoutesFile
		raw, err := os.ReadFile(vfpRulesPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(json.Unmarshal(raw, &vfp)).To(Succeed())
		Expect(vfp.Routes).To(ContainElement(nodereconciler.VfpRoute{
			Name:     "self-joined-worker",
			Subnet:   "172.20.3.0/24",
			Gateway:  "172.20.1.2",
			Priority: "201",
		}))

		// Verify hnsproxyconfig and other top-level keys in vfprules.json are preserved
		var rawDoc map[string]json.RawMessage
		Expect(json.Unmarshal(raw, &rawDoc)).To(Succeed())
		Expect(rawDoc).To(HaveKey("hnsproxyconfig"))
		Expect(string(rawDoc["hnsproxyconfig"])).To(ContainSubstring(`"inboundproxyport": "4143"`))

		// Reconciling the same node again does not duplicate the VFP route
		Expect(reconciler.ReconcileNode(node)).To(Succeed())
		raw, err = os.ReadFile(vfpRulesPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(json.Unmarshal(raw, &vfp)).To(Succeed())
		Expect(vfp.Routes).To(HaveLen(2))
	})

	It("cleans up static and VFP routes when a managed node is deleted", func() {
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "worker-to-delete",
				Labels: map[string]string{
					clusterconfig.LabelManaged: clusterconfig.LabelManagedValue,
				},
			},
			Spec: corev1.NodeSpec{PodCIDR: "172.20.4.0/24"},
			Status: corev1.NodeStatus{
				Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.10.30"}},
			},
		}

		Expect(reconciler.ReconcileNode(node)).To(Succeed())
		Expect(reconciler.DeleteNode(node)).To(Succeed())

		Expect(fakeNet.deletedRoutes).To(Equal([]string{"172.20.4.0/24"}))

		var vfp nodereconciler.VfpRoutesFile
		raw, err := os.ReadFile(vfpRulesPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(json.Unmarshal(raw, &vfp)).To(Succeed())
		Expect(vfp.Routes).To(HaveLen(1))
	})

	It("skips unmanaged nodes and preserves legacy unmigrated entries in cluster.json cache", func() {
		legacyCache := `{"nodes":[{"Name":"legacy-worker","IpAddress":"192.168.10.40","Username":"remote","NodeType":"HOST","Role":"worker","OS":"linux","PodCIDR":"172.20.5.0/24"}]}`
		Expect(os.WriteFile(filepath.Join(configDir, clusterconfig.ConfigFileName), []byte(legacyCache), 0644)).To(Succeed())

		unmanagedNode := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "kubemaster"},
			Spec:       corev1.NodeSpec{PodCIDR: "172.20.0.0/24"},
			Status: corev1.NodeStatus{
				Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "172.19.1.100"}},
			},
		}
		Expect(reconciler.ReconcileNode(unmanagedNode)).To(Succeed())
		Expect(fakeNet.addedRoutes).To(BeEmpty())

		managedNode := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "self-joined-2",
				Labels: map[string]string{clusterconfig.LabelManaged: clusterconfig.LabelManagedValue},
			},
			Spec: corev1.NodeSpec{PodCIDR: "172.20.6.0/24"},
			Status: corev1.NodeStatus{
				Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.10.45"}},
			},
		}
		Expect(reconciler.ReconcileNode(managedNode)).To(Succeed())

		cached, err := clusterconfig.Read(configDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cached.Nodes).To(HaveLen(2))

		Expect(reconciler.DeleteNode(managedNode)).To(Succeed())
		cachedAfterDelete, err := clusterconfig.Read(configDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cachedAfterDelete.Nodes).To(HaveLen(1))
		Expect(cachedAfterDelete.Nodes[0].Name).To(Equal("legacy-worker"))
	})

	It("skips reconciliation safely when PodCIDR or InternalIP is not yet assigned", func() {
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "pending-node",
				Labels: map[string]string{
					clusterconfig.LabelManaged: clusterconfig.LabelManagedValue,
				},
			},
		}

		Expect(reconciler.ReconcileNode(node)).To(Succeed())
		Expect(fakeNet.forwardedIPs).To(BeEmpty())
		Expect(fakeNet.addedRoutes).To(BeEmpty())
		Expect(fakeNet.hnsReconcileCount).To(Equal(0))
	})
})

func newFakeHostNetworking() *fakeHostNetworking {
	return &fakeHostNetworking{
		addedRoutes: map[string]string{},
	}
}
