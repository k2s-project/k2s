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
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"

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
			r.syncNodeCacheLocked(mapped)
			return nil
		}
		if prev.node != mapped {
			prev.node = mapped
			r.nodes[mapped.Name] = prev
		}
		// Retried on every resync because an earlier cache write may have failed; MergeIntoCache skips unchanged content.
		r.syncNodeCacheLocked(mapped)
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
	r.syncNodeCacheLocked(mapped)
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

// Run lists and watches managed Nodes until ctx is cancelled. It uses plain list/watch instead of a
// client-go informer, which keeps k8s.io/client-go/tools/cache (and its go-difflib dependency) out of the build.
func (r *Reconciler) Run(ctx context.Context, client kubernetes.Interface) error {
	known := make(map[string]*corev1.Node)
	ticker := time.NewTicker(r.cfg.ResyncPeriod)
	defer ticker.Stop()

	staleCleaned := false
	backoff := minRetryBackoff
	for ctx.Err() == nil {
		resourceVersion, err := r.listAndReconcile(ctx, client, known)
		if err == nil {
			if !staleCleaned {
				staleCleaned = r.cleanupStaleCachedNodes(ctx, client, known)
			}
			backoff = minRetryBackoff
			err = r.watchNodes(ctx, client, resourceVersion, known, ticker.C)
		}
		if ctx.Err() != nil {
			return nil
		}
		slog.Warn("[NodeReconciler] Node list/watch failed, retrying", "err", err, "backoff", backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxRetryBackoff)
	}
	return nil
}

// cleanupStaleCachedNodes removes the host networking of workers that were deleted while no reconciler was running.
// A restarted reconciler has no memory of them, but the cluster.json cache keeps every node the host once knew
// until 'k2s node remove' succeeds, and the routes and VFP rules are named after those nodes. The cache is
// therefore the record of what this controller may own: base routes and rules of the installation are never in it.
// A cached node counts as deleted only if the API answers NotFound; a node that exists without the managed label
// (not yet migrated) and a node that is merely stopped keep their networking. It reports whether every cached
// node could be judged; false asks for another try after the next successful list.
func (r *Reconciler) cleanupStaleCachedNodes(ctx context.Context, client kubernetes.Interface, known map[string]*corev1.Node) bool {
	if r.cfg.ConfigDir == "" {
		return true
	}
	cluster, err := clusterconfig.Read(r.cfg.ConfigDir)
	if err != nil {
		slog.Warn("[NodeReconciler] Cannot read cluster.json to find stale nodes; will retry", "err", err)
		return false
	}
	if cluster == nil {
		return true
	}

	complete := true
	for _, cached := range cluster.Nodes {
		if cached.Role == clusterconfig.RoleControlPlane || cached.Name == "" {
			continue
		}
		if _, listed := known[cached.Name]; listed {
			continue
		}
		_, err := client.CoreV1().Nodes().Get(ctx, cached.Name, metav1.GetOptions{})
		switch {
		case err == nil:
			continue
		case apierrors.IsNotFound(err):
			slog.Info("[NodeReconciler] Node was deleted while the reconciler was not running; removing its host networking", "node", cached.Name, "podCIDR", cached.PodCIDR)
			r.deleteNode(&corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: cached.Name},
				Spec:       corev1.NodeSpec{PodCIDR: cached.PodCIDR},
			})
		default:
			slog.Warn("[NodeReconciler] Cannot check whether a cached node still exists; will retry", "node", cached.Name, "err", err)
			complete = false
		}
	}
	return complete
}

const (
	minRetryBackoff = time.Second
	maxRetryBackoff = 30 * time.Second
	watchTimeoutSec = int64(300)
)

// listAndReconcile reconciles every managed Node and cleans up Nodes that disappeared while no watch was active.
func (r *Reconciler) listAndReconcile(ctx context.Context, client kubernetes.Interface, known map[string]*corev1.Node) (string, error) {
	list, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: clusterconfig.ManagedLabelSelector})
	if err != nil {
		return "", fmt.Errorf("list managed nodes: %w", err)
	}

	listed := make(map[string]struct{}, len(list.Items))
	for i := range list.Items {
		node := &list.Items[i]
		listed[node.Name] = struct{}{}
		known[node.Name] = node
		r.reconcileNode(node)
	}
	for name, node := range known {
		if _, ok := listed[name]; !ok {
			delete(known, name)
			r.deleteNode(node)
		}
	}
	return list.ResourceVersion, nil
}

// watchNodes returns an error when the caller has to list again, e.g. after the resource version expired.
func (r *Reconciler) watchNodes(ctx context.Context, client kubernetes.Interface, resourceVersion string, known map[string]*corev1.Node, resync <-chan time.Time) error {
	for ctx.Err() == nil {
		timeout := watchTimeoutSec
		w, err := client.CoreV1().Nodes().Watch(ctx, metav1.ListOptions{
			LabelSelector:       clusterconfig.ManagedLabelSelector,
			ResourceVersion:     resourceVersion,
			AllowWatchBookmarks: true,
			TimeoutSeconds:      &timeout,
		})
		if err != nil {
			return fmt.Errorf("watch managed nodes: %w", err)
		}

		resourceVersion, err = r.consumeEvents(ctx, w, resourceVersion, known, resync)
		w.Stop()
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *Reconciler) consumeEvents(ctx context.Context, w watch.Interface, resourceVersion string, known map[string]*corev1.Node, resync <-chan time.Time) (string, error) {
	for {
		select {
		case <-ctx.Done():
			return resourceVersion, nil
		case <-resync:
			r.RetryPendingDeletes()
			for _, node := range known {
				r.reconcileNode(node)
			}
		case event, ok := <-w.ResultChan():
			if !ok {
				return resourceVersion, nil
			}
			if event.Type == watch.Error {
				return resourceVersion, fmt.Errorf("watch error event: %w", apierrors.FromObject(event.Object))
			}
			node, isNode := event.Object.(*corev1.Node)
			if !isNode {
				continue
			}
			resourceVersion = node.ResourceVersion
			switch event.Type {
			case watch.Added, watch.Modified:
				known[node.Name] = node
				r.reconcileNode(node)
			case watch.Deleted:
				delete(known, node.Name)
				r.deleteNode(node)
			}
		}
	}
}

func (r *Reconciler) reconcileNode(node *corev1.Node) {
	if err := r.ReconcileNode(node); err != nil {
		slog.Error("[NodeReconciler] Reconcile failed", "node", node.Name, "err", err)
	}
}

func (r *Reconciler) deleteNode(node *corev1.Node) {
	if err := r.DeleteNode(node); err != nil {
		slog.Error("[NodeReconciler] Cleanup on delete failed", "node", node.Name, "err", err)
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

func (r *Reconciler) syncNodeCacheLocked(node clusterconfig.Node) {
	if r.cfg.ConfigDir == "" {
		return
	}
	if err := clusterconfig.MergeIntoCache(r.cfg.ConfigDir, []clusterconfig.Node{node}); err != nil {
		slog.Warn("[NodeReconciler] Failed to refresh cluster.json cache", "node", node.Name, "err", err)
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
	return kos.WriteFileAtomic(path, data)
}
