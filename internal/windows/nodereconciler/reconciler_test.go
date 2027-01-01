// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package nodereconciler_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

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
	mu                sync.Mutex
	forwardedIPs      []string
	removedLoopback   []string
	addedRoutes       map[string]string
	ensureRouteCalls  int
	deletedRoutes     []string
	deletedVfpRules   []string
	hnsReconcileCount int
	hnsErr            error
	ensureRouteErr    error
	deleteRouteErr    error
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
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensureRouteCalls++
	if f.ensureRouteErr != nil {
		return f.ensureRouteErr
	}
	f.addedRoutes[podCIDR] = nextHopIP
	return nil
}

func (f *fakeHostNetworking) DeleteStaticRoute(podCIDR string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteRouteErr != nil {
		return f.deleteRouteErr
	}
	f.deletedRoutes = append(f.deletedRoutes, podCIDR)
	delete(f.addedRoutes, podCIDR)
	return nil
}

func (f *fakeHostNetworking) snapshotDeletedRoutes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deletedRoutes...)
}

func (f *fakeHostNetworking) hasRoute(podCIDR string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.addedRoutes[podCIDR]
	return ok
}

func (f *fakeHostNetworking) ReconcileExistingHnsEndpoints() error {
	f.hnsReconcileCount++
	return f.hnsErr
}

func (f *fakeHostNetworking) DeleteVfpRuleOnHnsEndpoints(ruleName string) error {
	f.deletedVfpRules = append(f.deletedVfpRules, ruleName)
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

		var rawDoc map[string]json.RawMessage
		Expect(json.Unmarshal(raw, &rawDoc)).To(Succeed())
		Expect(rawDoc).To(HaveKey("hnsproxyconfig"))
		Expect(string(rawDoc["hnsproxyconfig"])).To(ContainSubstring(`"inboundproxyport": "4143"`))

		Expect(reconciler.ReconcileNode(node)).To(Succeed())
		Expect(fakeNet.ensureRouteCalls).To(Equal(2))
		Expect(fakeNet.hnsReconcileCount).To(Equal(1))
		raw, err = os.ReadFile(vfpRulesPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(json.Unmarshal(raw, &vfp)).To(Succeed())
		Expect(vfp.Routes).To(HaveLen(2))

		// Simulate a concurrent writer dropping the worker's VFP route; resync should repair it.
		vfp.Routes = vfp.Routes[:1]
		reencoded, err := json.Marshal(vfp)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(vfpRulesPath, reencoded, 0644)).To(Succeed())

		Expect(reconciler.ReconcileNode(node)).To(Succeed())
		Expect(fakeNet.hnsReconcileCount).To(Equal(2))
		raw, err = os.ReadFile(vfpRulesPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(json.Unmarshal(raw, &vfp)).To(Succeed())
		Expect(vfp.Routes).To(HaveLen(2))
	})

	It("cleans up static and VFP routes when a managed node is deleted while preserving cluster.json cache", func() {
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
		Expect(fakeNet.deletedVfpRules).To(Equal([]string{"worker-to-delete"}))

		var vfp nodereconciler.VfpRoutesFile
		raw, err := os.ReadFile(vfpRulesPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(json.Unmarshal(raw, &vfp)).To(Succeed())
		Expect(vfp.Routes).To(HaveLen(1))

		cached, err := clusterconfig.Read(configDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cached.Nodes).To(HaveLen(1))
		Expect(cached.Nodes[0].Name).To(Equal("worker-to-delete"))
	})

	It("restores a static route removed out-of-band when an unchanged node is resynced", func() {
		node := newManagedNode("route-repair", "172.20.10.0/24", "192.168.10.90")

		Expect(reconciler.ReconcileNode(node)).To(Succeed())
		delete(fakeNet.addedRoutes, "172.20.10.0/24")

		Expect(reconciler.ReconcileNode(node)).To(Succeed())
		Expect(fakeNet.addedRoutes).To(HaveKeyWithValue("172.20.10.0/24", "192.168.10.90"))

		fakeNet.ensureRouteErr = errors.New("route add failed")
		Expect(reconciler.ReconcileNode(node)).NotTo(Succeed())

		fakeNet.ensureRouteErr = nil
		forwardedBefore := len(fakeNet.forwardedIPs)
		Expect(reconciler.ReconcileNode(node)).To(Succeed())
		Expect(fakeNet.forwardedIPs).To(HaveLen(forwardedBefore + 1))
	})

	It("retries failed delete cleanup until it succeeds", func() {
		node := newManagedNode("delete-retry", "172.20.11.0/24", "192.168.10.91")

		Expect(reconciler.ReconcileNode(node)).To(Succeed())
		fakeNet.deleteRouteErr = errors.New("route delete failed")
		Expect(reconciler.DeleteNode(node)).NotTo(Succeed())
		Expect(fakeNet.addedRoutes).To(HaveKey("172.20.11.0/24"))

		reconciler.RetryPendingDeletes()
		Expect(fakeNet.addedRoutes).To(HaveKey("172.20.11.0/24"))

		fakeNet.deleteRouteErr = nil
		reconciler.RetryPendingDeletes()
		Expect(fakeNet.addedRoutes).NotTo(HaveKey("172.20.11.0/24"))
		deletedCount := len(fakeNet.deletedRoutes)

		reconciler.RetryPendingDeletes()
		Expect(fakeNet.deletedRoutes).To(HaveLen(deletedCount))
	})

	It("does not delete a shared PodCIDR static route when another tracked node still uses it (rename)", func() {
		oldNode := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "worker-old",
				Labels: map[string]string{clusterconfig.LabelManaged: clusterconfig.LabelManagedValue},
			},
			Spec:   corev1.NodeSpec{PodCIDR: "172.20.7.0/24"},
			Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.10.70"}}},
		}
		newNode := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "worker-new",
				Labels: map[string]string{clusterconfig.LabelManaged: clusterconfig.LabelManagedValue},
			},
			Spec:   corev1.NodeSpec{PodCIDR: "172.20.7.0/24"},
			Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.10.70"}}},
		}

		Expect(reconciler.ReconcileNode(oldNode)).To(Succeed())
		Expect(reconciler.ReconcileNode(newNode)).To(Succeed())
		Expect(reconciler.DeleteNode(oldNode)).To(Succeed())

		Expect(fakeNet.deletedRoutes).To(BeEmpty())
		Expect(fakeNet.addedRoutes).To(HaveKeyWithValue("172.20.7.0/24", "192.168.10.70"))
	})

	It("respects k2s.io/stopped=true and retries failed HNS endpoint reconciliation on resync", func() {
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "worker-pause",
				Labels: map[string]string{clusterconfig.LabelManaged: clusterconfig.LabelManagedValue},
			},
			Spec:   corev1.NodeSpec{PodCIDR: "172.20.8.0/24"},
			Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.10.80"}}},
		}

		fakeNet.hnsErr = errors.New("hns busy")
		Expect(reconciler.ReconcileNode(node)).To(Succeed())
		Expect(fakeNet.hnsReconcileCount).To(Equal(1))

		fakeNet.hnsErr = nil
		Expect(reconciler.ReconcileNode(node)).To(Succeed())
		Expect(fakeNet.hnsReconcileCount).To(Equal(2))

		stoppedNode := node.DeepCopy()
		stoppedNode.Annotations = map[string]string{clusterconfig.AnnotationStopped: "true"}
		Expect(reconciler.ReconcileNode(stoppedNode)).To(Succeed())
		Expect(fakeNet.deletedRoutes).To(Equal([]string{"172.20.8.0/24"}))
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

var _ = Describe("Run", func() {
	It("reconciles listed nodes, then applies watched adds and deletes", func() {
		tempDir := GinkgoT().TempDir()
		vfpRulesPath := filepath.Join(tempDir, "vfprules.json")
		Expect(os.WriteFile(vfpRulesPath, []byte(`{"routes":[],"vfpapi":[]}`), 0644)).To(Succeed())
		configDir := filepath.Join(tempDir, "cfg")
		Expect(os.MkdirAll(configDir, 0755)).To(Succeed())

		listed := newManagedNode("listed-worker", "172.20.5.0/24", "192.168.10.51")
		added := newManagedNode("added-worker", "172.20.6.0/24", "192.168.10.52")
		client := fake.NewSimpleClientset(listed)
		watcher := watch.NewFake()
		client.PrependWatchReactor("nodes", k8stesting.DefaultWatchReactor(watcher, nil))

		fakeNet := newFakeHostNetworking()
		reconciler := nodereconciler.New(nodereconciler.Config{
			VfpRulesPath: vfpRulesPath,
			VfpGatewayIP: "172.20.1.2",
			ConfigDir:    configDir,
		}, fakeNet)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- reconciler.Run(ctx, client) }()

		// The fake watcher is unbuffered, so a send only returns once the previous event was fully handled.
		watcher.Add(added)
		watcher.Delete(listed)
		watcher.Modify(added)
		cancel()
		Eventually(done).Should(Receive(BeNil()))

		Expect(fakeNet.addedRoutes).To(HaveKeyWithValue("172.20.6.0/24", "192.168.10.52"))
		Expect(fakeNet.deletedRoutes).To(Equal([]string{"172.20.5.0/24"}))
	})
})

var _ = Describe("Run recovery", func() {
	It("re-lists after an expired watch and cleans up nodes deleted in the meantime", func() {
		tempDir := GinkgoT().TempDir()
		vfpRulesPath := filepath.Join(tempDir, "vfprules.json")
		Expect(os.WriteFile(vfpRulesPath, []byte(`{"routes":[],"vfpapi":[]}`), 0644)).To(Succeed())
		configDir := filepath.Join(tempDir, "cfg")
		Expect(os.MkdirAll(configDir, 0755)).To(Succeed())

		kept := newManagedNode("kept-worker", "172.20.7.0/24", "192.168.10.71")
		vanished := newManagedNode("vanished-worker", "172.20.8.0/24", "192.168.10.72")
		client := fake.NewSimpleClientset(kept, vanished)

		expiredWatcher := watch.NewFake()
		var watchCalls atomic.Int32
		client.PrependWatchReactor("nodes", func(k8stesting.Action) (bool, watch.Interface, error) {
			if watchCalls.Add(1) == 1 {
				return true, expiredWatcher, nil
			}
			return true, watch.NewFake(), nil
		})

		fakeNet := newFakeHostNetworking()
		reconciler := nodereconciler.New(nodereconciler.Config{
			VfpRulesPath: vfpRulesPath,
			VfpGatewayIP: "172.20.1.2",
			ConfigDir:    configDir,
		}, fakeNet)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- reconciler.Run(ctx, client) }()
		Eventually(func() int32 { return watchCalls.Load() }, 5*time.Second).Should(Equal(int32(1)))

		// Deleted while the watch is about to fail, so only the re-list can notice it.
		Expect(client.CoreV1().Nodes().Delete(ctx, vanished.Name, metav1.DeleteOptions{})).To(Succeed())
		expiredWatcher.Error(&metav1.Status{Status: metav1.StatusFailure, Code: 410, Reason: metav1.StatusReasonExpired})

		Eventually(func() int32 { return watchCalls.Load() }, 10*time.Second).Should(BeNumerically(">=", 2))
		Eventually(func() []string { return fakeNet.snapshotDeletedRoutes() }, 5*time.Second).Should(Equal([]string{"172.20.8.0/24"}))
		cancel()
		Eventually(done).Should(Receive(BeNil()))
		Expect(fakeNet.addedRoutes).To(HaveKey("172.20.7.0/24"))
	})

	It("keeps running when listing nodes fails and recovers on the next attempt", func() {
		tempDir := GinkgoT().TempDir()
		vfpRulesPath := filepath.Join(tempDir, "vfprules.json")
		Expect(os.WriteFile(vfpRulesPath, []byte(`{"routes":[],"vfpapi":[]}`), 0644)).To(Succeed())
		configDir := filepath.Join(tempDir, "cfg")
		Expect(os.MkdirAll(configDir, 0755)).To(Succeed())

		client := fake.NewSimpleClientset(newManagedNode("late-worker", "172.20.9.0/24", "192.168.10.91"))
		var listCalls atomic.Int32
		client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			if listCalls.Add(1) == 1 {
				return true, nil, apierrors.NewServiceUnavailable("api server restarting")
			}
			return false, nil, nil
		})
		client.PrependWatchReactor("nodes", k8stesting.DefaultWatchReactor(watch.NewFake(), nil))

		fakeNet := newFakeHostNetworking()
		reconciler := nodereconciler.New(nodereconciler.Config{
			VfpRulesPath: vfpRulesPath,
			VfpGatewayIP: "172.20.1.2",
			ConfigDir:    configDir,
		}, fakeNet)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- reconciler.Run(ctx, client) }()

		Eventually(func() int32 { return listCalls.Load() }, 10*time.Second).Should(BeNumerically(">=", 2))
		Eventually(func() bool { return fakeNet.hasRoute("172.20.9.0/24") }, 5*time.Second).Should(BeTrue())
		cancel()
		Eventually(done).Should(Receive(BeNil()))
	})
})

var _ = Describe("Run after a restart", func() {
	var (
		tempDir      string
		vfpRulesPath string
		configDir    string
		fakeNet      *fakeHostNetworking
		reconciler   *nodereconciler.Reconciler
	)

	const baseAndStaleVfp = `{"routes":[` +
		`{"name":"PA_ROUTE_k2s_1","subnet":"172.19.1.0/24","gateway":"172.20.1.2","priority":"200"},` +
		`{"name":"stale-worker","subnet":"172.20.20.0/24","gateway":"172.20.1.2","priority":"201"}],"vfpapi":[]}`
	const cachedStaleWorker = `{"nodes":[{"Name":"stale-worker","IpAddress":"192.168.10.80","Username":"remote","NodeType":"HOST","Role":"worker","OS":"linux","PodCIDR":"172.20.20.0/24"}]}`

	BeforeEach(func() {
		tempDir = GinkgoT().TempDir()
		vfpRulesPath = filepath.Join(tempDir, "vfprules.json")
		Expect(os.WriteFile(vfpRulesPath, []byte(baseAndStaleVfp), 0644)).To(Succeed())
		configDir = filepath.Join(tempDir, "cfg")
		Expect(os.MkdirAll(configDir, 0755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(configDir, clusterconfig.ConfigFileName), []byte(cachedStaleWorker), 0644)).To(Succeed())

		fakeNet = newFakeHostNetworking()
		reconciler = nodereconciler.New(nodereconciler.Config{
			VfpRulesPath: vfpRulesPath,
			VfpGatewayIP: "172.20.1.2",
			ConfigDir:    configDir,
		}, fakeNet)
	})

	runUntilStopped := func(client *fake.Clientset, until func() bool) {
		client.PrependWatchReactor("nodes", k8stesting.DefaultWatchReactor(watch.NewFake(), nil))
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- reconciler.Run(ctx, client) }()
		Eventually(until, 5*time.Second).Should(BeTrue())
		cancel()
		Eventually(done).Should(Receive(BeNil()))
	}

	It("removes the networking of a node that was deleted while the reconciler was stopped, but keeps base routes and the cache entry", func() {
		client := fake.NewSimpleClientset(newManagedNode("kept-worker", "172.20.21.0/24", "192.168.10.81"))

		runUntilStopped(client, func() bool { return len(fakeNet.snapshotDeletedRoutes()) > 0 })

		Expect(fakeNet.snapshotDeletedRoutes()).To(Equal([]string{"172.20.20.0/24"}))
		Expect(fakeNet.deletedVfpRules).To(Equal([]string{"stale-worker"}))
		vfp, err := os.ReadFile(vfpRulesPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(vfp)).To(ContainSubstring("PA_ROUTE_k2s_1"))
		Expect(string(vfp)).NotTo(ContainSubstring("stale-worker"))
		cached, err := clusterconfig.Read(configDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cached.Nodes).To(ContainElement(HaveField("Name", "stale-worker")), "the cache entry stays until 'k2s node remove' succeeds")
	})

	It("keeps the networking of a cached node that still exists without the managed label", func() {
		legacy := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "stale-worker"}, Spec: corev1.NodeSpec{PodCIDR: "172.20.20.0/24"}}
		client := fake.NewSimpleClientset(newManagedNode("kept-worker", "172.20.21.0/24", "192.168.10.81"), legacy)

		runUntilStopped(client, func() bool { return fakeNet.hasRoute("172.20.21.0/24") })

		Expect(fakeNet.snapshotDeletedRoutes()).To(BeEmpty())
		Expect(fakeNet.deletedVfpRules).To(BeEmpty())
	})

	It("removes nothing as long as the nodes cannot be listed", func() {
		client := fake.NewSimpleClientset()
		client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewServiceUnavailable("api server is down")
		})
		var listCalls atomic.Int32
		client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			listCalls.Add(1)
			return false, nil, nil
		})
		client.PrependWatchReactor("nodes", k8stesting.DefaultWatchReactor(watch.NewFake(), nil))

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- reconciler.Run(ctx, client) }()
		Eventually(func() int32 { return listCalls.Load() }, 5*time.Second).Should(BeNumerically(">=", 1))
		Consistently(func() []string { return fakeNet.snapshotDeletedRoutes() }, 1500*time.Millisecond).Should(BeEmpty())
		cancel()
		Eventually(done).Should(Receive(BeNil()))
	})
})

func newFakeHostNetworking() *fakeHostNetworking {
	return &fakeHostNetworking{
		addedRoutes: map[string]string{},
	}
}

func newManagedNode(name, podCIDR, ip string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{clusterconfig.LabelManaged: clusterconfig.LabelManagedValue},
		},
		Spec: corev1.NodeSpec{PodCIDR: podCIDR},
		Status: corev1.NodeStatus{
			Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}},
		},
	}
}
