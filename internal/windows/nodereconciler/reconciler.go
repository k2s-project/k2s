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
	"sort"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"github.com/k2s-project/k2s/internal/core/clusterconfig"
)

// HostNetworking abstracts Windows host-level networking operations so the reconciler
// can be tested deterministically on any OS.
type HostNetworking interface {
	EnableIPv4ForwardingForTarget(targetIP string) error
	RemoveConflictingLoopbackRoute(podCIDR string) error
	EnsureStaticRoute(podCIDR, nextHopIP string) error
	DeleteStaticRoute(podCIDR string) error
	ReconcileExistingHnsEndpoints() error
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
	podCIDR   string
	ipAddress string
	node      clusterconfig.Node
}

// Reconciler watches Kubernetes Nodes labeled k2s.io/managed=true and keeps Windows host
// routes, Loopbackk2s conflict cleanup, VFP rules, and the cluster.json cache in sync.
type Reconciler struct {
	cfg     Config
	hostNet HostNetworking

	mu    sync.Mutex
	nodes map[string]nodeState
}

func New(cfg Config, hostNet HostNetworking) *Reconciler {
	if cfg.ResyncPeriod <= 0 {
		cfg.ResyncPeriod = 60 * time.Second
	}
	return &Reconciler{
		cfg:     cfg,
		hostNet: hostNet,
		nodes:   make(map[string]nodeState),
	}
}

// ReconcileNode ensures host forwarding, Loopbackk2s conflict removal, static route,
// VFP route, and cluster.json cache entry are up to date for a managed node.
func (r *Reconciler) ReconcileNode(k8sNode *corev1.Node) error {
	if k8sNode == nil {
		return nil
	}
	if k8sNode.Labels[clusterconfig.LabelManaged] != clusterconfig.LabelManagedValue {
		slog.Debug("[NodeReconciler] Skipping unmanaged node", "node", k8sNode.Name)
		return nil
	}
	mapped := clusterconfig.NodeFromK8s(*k8sNode)
	if mapped.PodCIDR == "" || mapped.IpAddress == "" {
		slog.Debug("[NodeReconciler] Skipping node without PodCIDR or InternalIP", "node", mapped.Name, "podCIDR", mapped.PodCIDR, "ip", mapped.IpAddress)
		return nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	prev, hadPrev := r.nodes[mapped.Name]
	if hadPrev && prev.podCIDR != "" && prev.podCIDR != mapped.PodCIDR {
		if err := r.hostNet.DeleteStaticRoute(prev.podCIDR); err != nil {
			slog.Warn("[NodeReconciler] Failed to delete previous static route", "node", mapped.Name, "podCIDR", prev.podCIDR, "err", err)
		}
	}

	if err := r.hostNet.EnableIPv4ForwardingForTarget(mapped.IpAddress); err != nil {
		return fmt.Errorf("enable IPv4 forwarding for %s (%s): %w", mapped.Name, mapped.IpAddress, err)
	}

	if err := r.hostNet.RemoveConflictingLoopbackRoute(mapped.PodCIDR); err != nil {
		slog.Warn("[NodeReconciler] Failed to remove conflicting Loopbackk2s route", "node", mapped.Name, "podCIDR", mapped.PodCIDR, "err", err)
	}

	if err := r.hostNet.EnsureStaticRoute(mapped.PodCIDR, mapped.IpAddress); err != nil {
		return fmt.Errorf("ensure static route for %s (%s via %s): %w", mapped.Name, mapped.PodCIDR, mapped.IpAddress, err)
	}

	vfpChanged, err := r.ensureVfpRouteLocked(mapped.Name, mapped.PodCIDR)
	if err != nil {
		return fmt.Errorf("ensure VFP route for %s: %w", mapped.Name, err)
	}

	if vfpChanged || !hadPrev || prev.podCIDR != mapped.PodCIDR {
		if err := r.hostNet.ReconcileExistingHnsEndpoints(); err != nil {
			slog.Warn("[NodeReconciler] Failed to reconcile existing HNS endpoints", "node", mapped.Name, "err", err)
		}
	}

	r.nodes[mapped.Name] = nodeState{
		podCIDR:   mapped.PodCIDR,
		ipAddress: mapped.IpAddress,
		node:      mapped,
	}
	r.syncCacheLocked()
	return nil
}

// DeleteNode removes the static route, VFP route, and cache entry for a deleted managed node.
func (r *Reconciler) DeleteNode(k8sNode *corev1.Node) error {
	if k8sNode == nil {
		return nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	podCIDR := k8sNode.Spec.PodCIDR
	if prev, ok := r.nodes[k8sNode.Name]; ok && podCIDR == "" {
		podCIDR = prev.podCIDR
	}

	if podCIDR != "" {
		if err := r.hostNet.DeleteStaticRoute(podCIDR); err != nil {
			slog.Warn("[NodeReconciler] Failed to delete static route", "node", k8sNode.Name, "podCIDR", podCIDR, "err", err)
		}
	}

	if err := r.removeVfpRouteLocked(k8sNode.Name); err != nil {
		return fmt.Errorf("remove VFP route for %s: %w", k8sNode.Name, err)
	}

	delete(r.nodes, k8sNode.Name)
	if r.cfg.ConfigDir != "" {
		if err := clusterconfig.RemoveFromCache(r.cfg.ConfigDir, k8sNode.Name); err != nil {
			slog.Warn("[NodeReconciler] Failed to remove deleted node from cluster.json cache", "node", k8sNode.Name, "err", err)
		}
	}
	return nil
}

// Run starts a Kubernetes Node informer filtered by k2s.io/managed=true and reconciles
// until ctx is cancelled.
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

	<-ctx.Done()
	return nil
}

func (r *Reconciler) ensureVfpRouteLocked(name, subnet string) (bool, error) {
	if r.cfg.VfpRulesPath == "" || r.cfg.VfpGatewayIP == "" {
		return false, nil
	}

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
	sort.Slice(nodes, func(i, j int) bool {
		return nodes[i].Name < nodes[j].Name
	})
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
