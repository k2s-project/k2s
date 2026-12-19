// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package nodereconciler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"github.com/k2s-project/k2s/internal/core/clusterconfig"
	kos "github.com/k2s-project/k2s/internal/os"
)

// HostNetworking abstracts Windows host-level networking operations so the reconciler
// can be tested deterministically on any OS.
type HostNetworking interface {
	EnableIPv4ForwardingForTarget(targetIP string) error
	RemoveConflictingLoopbackRoute(podCIDR string) error
	EnsureStaticRoute(podCIDR, nextHopIP string) error
	DeleteStaticRoute(podCIDR string) error
	ReconcileExistingHnsEndpoints() error
	DeleteVfpRuleOnHnsEndpoints(ruleName string) error
}

type VfpRoute struct {
	Name     string `json:"name"`
	Subnet   string `json:"subnet"`
	Gateway  string `json:"gateway"`
	Priority string `json:"priority"`
}

type VfpRoutesFile struct {
	Routes []VfpRoute                 `json:"routes"`
	VfpApi []string                   `json:"vfpapi,omitempty"`
	Extra  map[string]json.RawMessage `json:"-"`
}

type Config struct {
	VfpRulesPath string
	VfpGatewayIP string
	ConfigDir    string
	ResyncPeriod time.Duration
}

type nodeState struct {
	node         clusterconfig.Node
	routeApplied bool
	vfpApplied   bool
}

// pendingDelete records host cleanup of a deleted node that failed and must be retried.
// routeOnly marks that the node name was reused by a new node, so only the stale static route remains.
type pendingDelete struct {
	podCIDR   string
	routeOnly bool
}

// Reconciler watches Kubernetes Nodes labeled k2s.io/managed=true and keeps Windows host
// routes, Loopbackk2s conflict cleanup, VFP rules, and the cluster.json cache in sync.
type Reconciler struct {
	cfg     Config
	hostNet HostNetworking

	mu             sync.Mutex
	nodes          map[string]nodeState
	pendingDeletes map[string]pendingDelete
}

func New(cfg Config, hostNet HostNetworking) *Reconciler {
	if cfg.ResyncPeriod <= 0 {
		cfg.ResyncPeriod = 60 * time.Second
	}
	return &Reconciler{
		cfg:     cfg,
		hostNet: hostNet,
		nodes:   make(map[string]nodeState),

		pendingDeletes: make(map[string]pendingDelete),
	}
}

func (r *Reconciler) isPodCIDRUsedByOtherLocked(excludeName, podCIDR string) bool {
	if podCIDR == "" {
		return false
	}
	for name, st := range r.nodes {
		if name != excludeName && st.routeApplied && st.node.PodCIDR == podCIDR {
			return true
		}
	}
	return false
}

func (r *Reconciler) ReconcileNode(k8sNode *corev1.Node) error {
	if k8sNode == nil {
		return nil
	}
	if k8sNode.Labels[clusterconfig.LabelManaged] != clusterconfig.LabelManagedValue {
		slog.Debug("[NodeReconciler] Skipping unmanaged node", "node", k8sNode.Name)
		return nil
	}

	if k8sNode.Annotations[clusterconfig.AnnotationStopped] == "true" {
		return r.pauseNode(k8sNode)
	}

	mapped := clusterconfig.NodeFromK8s(*k8sNode)
	if mapped.PodCIDR == "" || mapped.IpAddress == "" {
		slog.Debug("[NodeReconciler] Skipping node without PodCIDR or InternalIP", "node", mapped.Name, "podCIDR", mapped.PodCIDR, "ip", mapped.IpAddress)
		return nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if pending, ok := r.pendingDeletes[mapped.Name]; ok {
		if pending.podCIDR == "" || pending.podCIDR == mapped.PodCIDR {
			delete(r.pendingDeletes, mapped.Name)
		} else {
			r.pendingDeletes[mapped.Name] = pendingDelete{podCIDR: pending.podCIDR, routeOnly: true}
		}
	}

	prev, hadPrev := r.nodes[mapped.Name]
	unchanged := hadPrev && prev.routeApplied &&
		prev.node.PodCIDR == mapped.PodCIDR &&
		prev.node.IpAddress == mapped.IpAddress

	if unchanged {
		// Routes can be removed out-of-band (e.g. 'route delete' or adapter reset); verify on every resync.
		if err := r.hostNet.EnsureStaticRoute(mapped.PodCIDR, mapped.IpAddress); err != nil {
			prev.routeApplied = false
			r.nodes[mapped.Name] = prev
			return fmt.Errorf("verify static route for %s (%s via %s): %w", mapped.Name, mapped.PodCIDR, mapped.IpAddress, err)
		}
	}

	if unchanged && prev.vfpApplied {
		vfpChanged, vfpErr := r.ensureVfpRouteLocked(mapped.Name, mapped.PodCIDR)
		if vfpErr != nil {
			return fmt.Errorf("verify VFP route for %s: %w", mapped.Name, vfpErr)
		}
		if vfpChanged {
			if err := r.hostNet.ReconcileExistingHnsEndpoints(); err != nil {
				slog.Warn("[NodeReconciler] Failed to repair existing HNS endpoints; will retry on resync", "node", mapped.Name, "err", err)
				prev.vfpApplied = false
			}
			prev.node = mapped
			r.nodes[mapped.Name] = prev
			r.syncCacheLocked()
			return nil
		}
		if prev.node != mapped {
			prev.node = mapped
			r.nodes[mapped.Name] = prev
			r.syncCacheLocked()
		}
		return nil
	}

	if hadPrev && prev.node.PodCIDR != "" && prev.node.PodCIDR != mapped.PodCIDR &&
		!r.isPodCIDRUsedByOtherLocked(mapped.Name, prev.node.PodCIDR) {
		if err := r.hostNet.DeleteStaticRoute(prev.node.PodCIDR); err != nil {
			slog.Warn("[NodeReconciler] Failed to delete previous static route", "node", mapped.Name, "podCIDR", prev.node.PodCIDR, "err", err)
		}
	}

	if !unchanged {
		if err := r.hostNet.EnableIPv4ForwardingForTarget(mapped.IpAddress); err != nil {
			return fmt.Errorf("enable IPv4 forwarding for %s (%s): %w", mapped.Name, mapped.IpAddress, err)
		}

		if err := r.hostNet.RemoveConflictingLoopbackRoute(mapped.PodCIDR); err != nil {
			slog.Warn("[NodeReconciler] Failed to remove conflicting Loopbackk2s route", "node", mapped.Name, "podCIDR", mapped.PodCIDR, "err", err)
		}

		if err := r.hostNet.EnsureStaticRoute(mapped.PodCIDR, mapped.IpAddress); err != nil {
			return fmt.Errorf("ensure static route for %s (%s via %s): %w", mapped.Name, mapped.PodCIDR, mapped.IpAddress, err)
		}
	}

	vfpChanged, err := r.ensureVfpRouteLocked(mapped.Name, mapped.PodCIDR)
	if err != nil {
		return fmt.Errorf("ensure VFP route for %s: %w", mapped.Name, err)
	}

	vfpApplied := prev.vfpApplied
	if vfpChanged || !unchanged || !prev.vfpApplied {
		if err := r.hostNet.ReconcileExistingHnsEndpoints(); err != nil {
			slog.Warn("[NodeReconciler] Failed to reconcile existing HNS endpoints; will retry on resync", "node", mapped.Name, "err", err)
			vfpApplied = false
		} else {
			vfpApplied = true
		}
	}

	r.nodes[mapped.Name] = nodeState{
		node:         mapped,
		routeApplied: true,
		vfpApplied:   vfpApplied,
	}
	r.syncCacheLocked()
	return nil
}

func (r *Reconciler) pauseNode(k8sNode *corev1.Node) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	podCIDR := k8sNode.Spec.PodCIDR
	if prev, ok := r.nodes[k8sNode.Name]; ok && podCIDR == "" {
		podCIDR = prev.node.PodCIDR
	}

	if podCIDR != "" && !r.isPodCIDRUsedByOtherLocked(k8sNode.Name, podCIDR) {
		if err := r.hostNet.DeleteStaticRoute(podCIDR); err != nil {
			slog.Warn("[NodeReconciler] Failed to delete static route for stopped node", "node", k8sNode.Name, "podCIDR", podCIDR, "err", err)
		}
	}

	if err := r.removeVfpRouteLocked(k8sNode.Name); err != nil {
		return fmt.Errorf("remove VFP route for stopped node %s: %w", k8sNode.Name, err)
	}
	if err := r.hostNet.DeleteVfpRuleOnHnsEndpoints(k8sNode.Name); err != nil {
		slog.Warn("[NodeReconciler] Failed to delete live VFP rule for stopped node", "node", k8sNode.Name, "err", err)
	}

	delete(r.nodes, k8sNode.Name)
	return nil
}

// DeleteNode removes host routes and VFP config for a deleted managed node without removing
// its cluster.json cache entry, so 'k2s node remove' retains fallback metadata after manual
// 'kubectl delete node'. Failed cleanup is queued and retried by RetryPendingDeletes until it succeeds.
func (r *Reconciler) DeleteNode(k8sNode *corev1.Node) error {
	if k8sNode == nil {
		return nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	podCIDR := k8sNode.Spec.PodCIDR
	if prev, ok := r.nodes[k8sNode.Name]; ok && podCIDR == "" {
		podCIDR = prev.node.PodCIDR
	}
	if pending, ok := r.pendingDeletes[k8sNode.Name]; ok && podCIDR == "" {
		podCIDR = pending.podCIDR
	}

	delete(r.nodes, k8sNode.Name)
	pending := pendingDelete{podCIDR: podCIDR}
	if err := r.cleanupDeletedNodeLocked(k8sNode.Name, pending); err != nil {
		r.pendingDeletes[k8sNode.Name] = pending
		return fmt.Errorf("clean up deleted node %s (queued for retry): %w", k8sNode.Name, err)
	}
	delete(r.pendingDeletes, k8sNode.Name)
	return nil
}

// RetryPendingDeletes retries host cleanup of deleted nodes whose previous cleanup failed.
func (r *Reconciler) RetryPendingDeletes() {
	r.mu.Lock()
	defer r.mu.Unlock()

	for name, pending := range r.pendingDeletes {
		if err := r.cleanupDeletedNodeLocked(name, pending); err != nil {
			slog.Warn("[NodeReconciler] Cleanup of deleted node failed; will retry", "node", name, "err", err)
			continue
		}
		slog.Info("[NodeReconciler] Completed deferred cleanup of deleted node", "node", name)
		delete(r.pendingDeletes, name)
	}
}

func (r *Reconciler) cleanupDeletedNodeLocked(name string, pending pendingDelete) error {
	var errs []error
	if pending.podCIDR != "" && !r.isPodCIDRUsedByOtherLocked(name, pending.podCIDR) {
		if err := r.hostNet.DeleteStaticRoute(pending.podCIDR); err != nil {
			errs = append(errs, fmt.Errorf("delete static route %s: %w", pending.podCIDR, err))
		}
	}
	if pending.routeOnly {
		return errors.Join(errs...)
	}
	if err := r.removeVfpRouteLocked(name); err != nil {
		errs = append(errs, fmt.Errorf("remove VFP route: %w", err))
	}
	if err := r.hostNet.DeleteVfpRuleOnHnsEndpoints(name); err != nil {
		errs = append(errs, fmt.Errorf("delete live VFP rule: %w", err))
	}
	return errors.Join(errs...)
}

func (r *Reconciler) Run(ctx context.Context, client kubernetes.Interface) error {
	factory := informers.NewSharedInformerFactoryWithOptions(
		client,
		r.cfg.ResyncPeriod,
		informers.WithTweakListOptions(func(opts *metav1.ListOptions) {
			opts.LabelSelector = clusterconfig.ManagedLabelSelector
		}),
	)

	nodeInformer := factory.Core().V1().Nodes().Informer()
	_, err := nodeInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			if n, ok := obj.(*corev1.Node); ok {
				if err := r.ReconcileNode(n); err != nil {
					slog.Error("[NodeReconciler] Reconcile on add failed", "node", n.Name, "err", err)
				}
			}
		},
		UpdateFunc: func(_, newObj any) {
			if n, ok := newObj.(*corev1.Node); ok {
				if err := r.ReconcileNode(n); err != nil {
					slog.Error("[NodeReconciler] Reconcile on update failed", "node", n.Name, "err", err)
				}
			}
		},
		DeleteFunc: func(obj any) {
			n, ok := obj.(*corev1.Node)
			if !ok {
				if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
					n, _ = tombstone.Obj.(*corev1.Node)
				}
			}
			if n != nil {
				if err := r.DeleteNode(n); err != nil {
					slog.Error("[NodeReconciler] Cleanup on delete failed", "node", n.Name, "err", err)
				}
			}
		},
	})
	if err != nil {
		return fmt.Errorf("register node informer handlers: %w", err)
	}

	factory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), nodeInformer.HasSynced) {
		return errors.New("node informer cache failed to sync before context cancellation")
	}

	ticker := time.NewTicker(r.cfg.ResyncPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			r.RetryPendingDeletes()
		}
	}
}

// ensureVfpRouteLocked and removeVfpRouteLocked hold the cross-process vfprules.json lock for the
// whole read-modify-write, shared with the PowerShell Add-VfpRoute/Remove-VfpRoute writers.
func (r *Reconciler) ensureVfpRouteLocked(name, subnet string) (bool, error) {
	if r.cfg.VfpRulesPath == "" || r.cfg.VfpGatewayIP == "" {
		return false, nil
	}

	changed := false
	err := kos.WithFileLock(r.cfg.VfpRulesPath, func() error {
		var txErr error
		changed, txErr = r.ensureVfpRouteInFile(name, subnet)
		return txErr
	})
	return changed, err
}

func (r *Reconciler) ensureVfpRouteInFile(name, subnet string) (bool, error) {
	vfp, err := readVfpRoutesFile(r.cfg.VfpRulesPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}

	maxPriority := 200
	for i := range vfp.Routes {
		if p, parseErr := strconv.Atoi(vfp.Routes[i].Priority); parseErr == nil && p > maxPriority {
			maxPriority = p
		}
		if vfp.Routes[i].Name == name {
			if vfp.Routes[i].Subnet == subnet && vfp.Routes[i].Gateway == r.cfg.VfpGatewayIP {
				return false, nil
			}
			vfp.Routes[i].Subnet = subnet
			vfp.Routes[i].Gateway = r.cfg.VfpGatewayIP
			return true, writeVfpRoutesFileAtomic(r.cfg.VfpRulesPath, vfp)
		}
	}

	vfp.Routes = append(vfp.Routes, VfpRoute{
		Name:     name,
		Subnet:   subnet,
		Gateway:  r.cfg.VfpGatewayIP,
		Priority: strconv.Itoa(maxPriority + 1),
	})
	return true, writeVfpRoutesFileAtomic(r.cfg.VfpRulesPath, vfp)
}

func (r *Reconciler) removeVfpRouteLocked(name string) error {
	if r.cfg.VfpRulesPath == "" {
		return nil
	}
	return kos.WithFileLock(r.cfg.VfpRulesPath, func() error {
		return r.removeVfpRouteFromFile(name)
	})
}

func (r *Reconciler) removeVfpRouteFromFile(name string) error {
	vfp, err := readVfpRoutesFile(r.cfg.VfpRulesPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	filtered := make([]VfpRoute, 0, len(vfp.Routes))
	removed := false
	for _, rt := range vfp.Routes {
		if rt.Name == name {
			removed = true
			continue
		}
		filtered = append(filtered, rt)
	}
	if !removed {
		return nil
	}
	vfp.Routes = filtered
	return writeVfpRoutesFileAtomic(r.cfg.VfpRulesPath, vfp)
}

func (r *Reconciler) syncCacheLocked() {
	if r.cfg.ConfigDir == "" {
		return
	}
	nodes := make([]clusterconfig.Node, 0, len(r.nodes))
	for _, st := range r.nodes {
		nodes = append(nodes, st.node)
	}
	if err := clusterconfig.MergeIntoCache(r.cfg.ConfigDir, nodes); err != nil {
		slog.Warn("[NodeReconciler] Failed to refresh cluster.json cache", "err", err)
	}
}

func readVfpRoutesFile(path string) (*VfpRoutesFile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var allFields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &allFields); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}

	vfp := &VfpRoutesFile{
		Extra: make(map[string]json.RawMessage),
	}
	for k, v := range allFields {
		switch k {
		case "routes":
			if err := json.Unmarshal(v, &vfp.Routes); err != nil {
				return nil, fmt.Errorf("parse routes in %s: %w", path, err)
			}
		case "vfpapi":
			if err := json.Unmarshal(v, &vfp.VfpApi); err != nil {
				return nil, fmt.Errorf("parse vfpapi in %s: %w", path, err)
			}
		default:
			vfp.Extra[k] = v
		}
	}
	return vfp, nil
}

func writeVfpRoutesFileAtomic(path string, vfp *VfpRoutesFile) error {
	out := make(map[string]any, len(vfp.Extra)+2)
	for k, v := range vfp.Extra {
		out[k] = v
	}
	out["routes"] = vfp.Routes
	if vfp.VfpApi != nil {
		out["vfpapi"] = vfp.VfpApi
	}

	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal vfprules: %w", err)
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "vfprules.json.*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return nil
}
