// SPDX-FileCopyrightText: © 2026 The K2s Authors
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/workqueue"
)

const (
	// defaultReconcileWindow bounds how long after its creation a Service whose
	// clusterIP was defaulted to the Linux subnet may still be moved to the
	// Windows subnet.
	defaultReconcileWindow = 5 * time.Minute

	// recreateTimeout bounds the delete and create of a Service, including the
	// rollback. It ends well within the default termination grace period of 30s.
	recreateTimeout = 20 * time.Second

	// reconcilerShutdownTimeout lets an ongoing recreate finish on shutdown.
	reconcilerShutdownTimeout = recreateTimeout + time.Second

	reconcilePassTimeout = 30 * time.Second
	sweepTimeout         = 30 * time.Second
)

// defaultPassDelays are the delays after a workload admission at which its
// namespace is reconciled. The admitted workload is persisted only after the
// admission, so the first pass is delayed; later passes retry.
var defaultPassDelays = []time.Duration{1 * time.Second, 5 * time.Second, 15 * time.Second, 45 * time.Second}

// recreateBudget bounds the critical section of a recreate, from the delete of
// the Service to its last create.
type recreateBudget struct {
	// timeout bounds the delete, the creates of the replacement and the rollback.
	timeout time.Duration
	// rollbackReserve is the part of timeout that the creates of the replacement
	// leave to the rollback. Only a delete that takes longer than
	// timeout-rollbackReserve shortens it.
	rollbackReserve time.Duration
	// retryDelay is the delay before the first retry of a failed create. It
	// doubles with every retry up to maxRetryDelay.
	retryDelay    time.Duration
	maxRetryDelay time.Duration
	// minAttemptTime is the least time that the deadline must leave a retry
	// after its delay, so that the kube-apiserver can answer it and its error
	// tells why the create failed.
	minAttemptTime time.Duration
}

// defaultRecreateBudget lets the replacement retry for up to 12s and the
// rollback for the rest of the 20s, e.g. until the quota controller accounts
// for the delete, which usually takes seconds. Each retry is left at least 1s.
var defaultRecreateBudget = recreateBudget{
	timeout:         recreateTimeout,
	rollbackReserve: 8 * time.Second,
	retryDelay:      250 * time.Millisecond,
	maxRetryDelay:   2 * time.Second,
	minAttemptTime:  time.Second,
}

// reconcileKey identifies one pass. The delaying queue keeps only the earliest
// of equal waiting items, so every pass of a trigger needs its own key.
type reconcileKey struct {
	namespace string
	pass      int
}

// reconciler moves Services whose clusterIP the webhook defaulted to the Linux
// subnet to the Windows subnet once only Windows workloads back them. It only
// acts on objects read from the API server: an admission request merely names
// the namespace to look at.
type reconciler struct {
	clientset  kubernetes.Interface
	allocator  *IPAllocator
	markers    *markerKeys
	window     time.Duration
	now        func() time.Time
	passDelays []time.Duration
	budget     recreateBudget

	queue   workqueue.TypedDelayingInterface[reconcileKey]
	stopCtx context.Context
	stop    context.CancelFunc
	started atomic.Bool
	done    chan struct{}
}

func newReconciler(clientset kubernetes.Interface, allocator *IPAllocator, markers *markerKeys, window time.Duration) *reconciler {
	stopCtx, stop := context.WithCancel(context.Background())
	return &reconciler{
		clientset:  clientset,
		allocator:  allocator,
		markers:    markers,
		window:     window,
		now:        time.Now,
		passDelays: defaultPassDelays,
		budget:     defaultRecreateBudget,
		queue:      workqueue.NewTypedDelayingQueueWithConfig(workqueue.TypedDelayingQueueConfig[reconcileKey]{}),
		stopCtx:    stopCtx,
		stop:       stop,
		done:       make(chan struct{}),
	}
}

// trigger schedules the passes of namespace. Repeated triggers are merged.
func (r *reconciler) trigger(namespace string) {
	if namespace == "" || isExcludedNamespace(namespace) {
		slog.Warn("[Reconcile] Refusing to reconcile namespace", "namespace", namespace)
		return
	}
	for pass, delay := range r.passDelays {
		r.queue.AddAfter(reconcileKey{namespace: namespace, pass: pass}, delay)
	}
}

// start runs the single worker, which serializes all passes.
func (r *reconciler) start() {
	if r.started.CompareAndSwap(false, true) {
		go r.work()
	}
}

func (r *reconciler) work() {
	defer close(r.done)
	for {
		key, shutdown := r.queue.Get()
		if shutdown {
			return
		}
		// Get returns queued items even after the shutdown started.
		if r.stopCtx.Err() == nil {
			r.process(key)
		}
		r.queue.Done(key)
	}
}

func (r *reconciler) process(key reconcileKey) {
	defer func() {
		if recovered := recover(); recovered != nil {
			slog.Error("[Reconcile] Reconciliation pass panicked",
				"namespace", key.namespace, "pass", key.pass, "panic", fmt.Sprint(recovered))
		}
	}()
	r.reconcileNamespace(key.namespace)
}

// shutdown drops all pending passes and waits up to timeout for an ongoing
// recreate to finish.
func (r *reconciler) shutdown(timeout time.Duration) {
	r.stop()
	r.queue.ShutDown()
	if !r.started.Load() {
		return
	}
	select {
	case <-r.done:
	case <-time.After(timeout):
		slog.Warn("[Reconcile] Timed out waiting for the reconciler to stop", "timeout", timeout.String())
	}
}

// reconcileNamespace recreates every Service of namespace that the webhook
// defaulted to the Linux subnet recently and that only Windows backends serve.
func (r *reconciler) reconcileNamespace(namespace string) {
	if namespace == "" || isExcludedNamespace(namespace) {
		return
	}
	ctx, cancel := context.WithTimeout(r.stopCtx, reconcilePassTimeout)
	defer cancel()

	services, err := r.clientset.CoreV1().Services(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		slog.Warn("[Reconcile] Failed to list Services", "error", err, "namespace", namespace)
		return
	}
	now := r.now()
	var marked []*corev1.Service
	for i := range services.Items {
		if r.recentlyMarked(&services.Items[i], now) {
			marked = append(marked, &services.Items[i])
		}
	}
	if len(marked) == 0 {
		return
	}

	keys := r.markers.verificationKeys(ctx)
	var candidates []*corev1.Service
	for _, svc := range marked {
		if r.eligible(svc, keys) {
			candidates = append(candidates, svc)
		}
	}
	if len(candidates) == 0 {
		return
	}

	backends, err := r.listBackends(ctx, namespace)
	if err != nil {
		slog.Warn("[Reconcile] Failed to list backends", "error", err, "namespace", namespace)
		return
	}
	nodeOS := map[string]string{}
	for _, svc := range candidates {
		if r.stopCtx.Err() != nil {
			return
		}
		windows, err := r.windowsOnly(ctx, svc, backends, nodeOS)
		if err != nil {
			slog.Warn("[Reconcile] Failed to determine the backends of Service", "error", err,
				"name", svc.Name, "namespace", svc.Namespace)
			continue
		}
		if windows {
			r.recreate(svc)
		}
	}
}

// recentlyMarked reports whether svc carries a marker and was created within
// the reconcile window.
func (r *reconciler) recentlyMarked(svc *corev1.Service, now time.Time) bool {
	if _, ok := svc.Annotations[markerAnnotation]; !ok || svc.CreationTimestamp.IsZero() {
		return false
	}
	age := now.Sub(svc.CreationTimestamp.Time)
	return age >= -markerIssueBinding && age <= r.window
}

// eligible reports whether the persisted svc is a Service whose clusterIP the
// webhook defaulted to the Linux subnet at its creation, as proven by a marker
// that verifies for its persisted identity, clusterIP and selector.
func (r *reconciler) eligible(svc *corev1.Service, keys map[string]ed25519.PublicKey) bool {
	spec := &svc.Spec
	switch {
	case isExcludedNamespace(svc.Namespace),
		svc.DeletionTimestamp != nil,
		len(svc.Finalizers) > 0,
		spec.Type != "" && spec.Type != corev1.ServiceTypeClusterIP && spec.Type != corev1.ServiceTypeNodePort,
		spec.ClusterIP == "" || spec.ClusterIP == corev1.ClusterIPNone,
		len(spec.ClusterIPs) > 1 || (len(spec.ClusterIPs) == 1 && spec.ClusterIPs[0] != spec.ClusterIP),
		len(spec.Selector) == 0,
		!r.allocator.IsInLinuxSubnet(spec.ClusterIP):
		return false
	}

	issuedAt, err := verifyMarker(svc.Annotations[markerAnnotation], keys, svc.Namespace, svc.Name, spec.ClusterIP, spec.Selector)
	if err != nil {
		slog.Warn("[Reconcile] Ignoring Service with an invalid marker", "error", err,
			"name", svc.Name, "namespace", svc.Namespace)
		return false
	}
	if !within(issuedAt, svc.CreationTimestamp.Time, markerIssueBinding) {
		slog.Warn("[Reconcile] Ignoring Service whose marker was not issued at its creation",
			"name", svc.Name, "namespace", svc.Namespace)
		return false
	}
	return true
}

// backendWorkload is the part of a persisted workload the reconciler uses.
type backendWorkload struct {
	kind         string
	name         string
	podLabels    map[string]string
	nodeSelector map[string]string
	created      time.Time
	deleting     bool
}

type backends struct {
	workloads []backendWorkload
	pods      []corev1.Pod
}

// listBackends reads all workloads and pods of namespace. Any error aborts the
// pass, so that a partial view never leads to a recreate.
func (r *reconciler) listBackends(ctx context.Context, namespace string) (*backends, error) {
	apps := r.clientset.AppsV1()
	result := &backends{}

	deployments, err := apps.Deployments(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list Deployments: %w", err)
	}
	for i := range deployments.Items {
		d := &deployments.Items[i]
		result.workloads = append(result.workloads, newBackendWorkload("Deployment", &d.ObjectMeta, &d.Spec.Template))
	}

	statefulSets, err := apps.StatefulSets(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list StatefulSets: %w", err)
	}
	for i := range statefulSets.Items {
		s := &statefulSets.Items[i]
		result.workloads = append(result.workloads, newBackendWorkload("StatefulSet", &s.ObjectMeta, &s.Spec.Template))
	}

	daemonSets, err := apps.DaemonSets(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list DaemonSets: %w", err)
	}
	for i := range daemonSets.Items {
		d := &daemonSets.Items[i]
		result.workloads = append(result.workloads, newBackendWorkload("DaemonSet", &d.ObjectMeta, &d.Spec.Template))
	}

	pods, err := r.clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list Pods: %w", err)
	}
	result.pods = pods.Items
	return result, nil
}

func newBackendWorkload(kind string, meta *metav1.ObjectMeta, template *corev1.PodTemplateSpec) backendWorkload {
	return backendWorkload{
		kind:         kind,
		name:         meta.Name,
		podLabels:    template.Labels,
		nodeSelector: template.Spec.NodeSelector,
		created:      meta.CreationTimestamp.Time,
		deleting:     meta.DeletionTimestamp != nil,
	}
}

// windowsOnly reports whether every persisted backend of svc targets Windows
// and at least one live workload that selects Windows nodes was created within
// the reconcile window of svc. Any other backend makes the target OS ambiguous.
func (r *reconciler) windowsOnly(ctx context.Context, svc *corev1.Service, b *backends, nodeOS map[string]string) (bool, error) {
	selector := labels.SelectorFromSet(svc.Spec.Selector)

	recentWindowsWorkload := false
	for _, w := range b.workloads {
		if !selector.Matches(labels.Set(w.podLabels)) {
			continue
		}
		if !strings.EqualFold(w.nodeSelector[nodeOSKey], "windows") {
			return false, nil
		}
		if !w.deleting && !w.created.IsZero() && within(w.created, svc.CreationTimestamp.Time, r.window) {
			recentWindowsWorkload = true
		}
	}
	if !recentWindowsWorkload {
		return false, nil
	}

	for i := range b.pods {
		pod := &b.pods[i]
		if !selector.Matches(labels.Set(pod.Labels)) {
			continue
		}
		if pod.Spec.NodeName == "" {
			if !strings.EqualFold(pod.Spec.NodeSelector[nodeOSKey], "windows") {
				return false, nil
			}
			continue
		}
		osLabel, err := r.nodeOS(ctx, pod.Spec.NodeName, nodeOS)
		if err != nil {
			return false, err
		}
		if !strings.EqualFold(osLabel, "windows") {
			return false, nil
		}
	}
	return true, nil
}

// nodeOS returns the OS label of a node; cache holds the nodes read in a pass.
func (r *reconciler) nodeOS(ctx context.Context, name string, cache map[string]string) (string, error) {
	if osLabel, ok := cache[name]; ok {
		return osLabel, nil
	}
	node, err := r.clientset.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("get Node %q: %w", name, err)
	}
	osLabel := node.Labels[nodeOSKey]
	cache[name] = osLabel
	return osLabel, nil
}

// within reports whether a and b are at most d apart.
func within(a, b time.Time, d time.Duration) bool {
	diff := a.Sub(b)
	return diff >= -d && diff <= d
}

// recreate replaces svc with a copy without clusterIP, so that the admission of
// the copy assigns an IP of the Windows subnet. All fields but the identity,
// the status, the clusterIP and the marker are preserved. The delete only
// succeeds if svc is unchanged; if the copy cannot be created, svc is created
// again with its original clusterIP, which the webhook assigns to no other
// Service meanwhile. Only creates follow the delete, so a Service that another
// client creates with the same name meanwhile is never changed.
func (r *reconciler) recreate(svc *corev1.Service) {
	if r.stopCtx.Err() != nil {
		return
	}
	// A shutdown must not interrupt the critical section between the delete and
	// the create, so it uses its own bounded context. No lock is held meanwhile:
	// the create is admitted by this webhook.
	ctx, cancel := context.WithTimeout(context.Background(), r.budget.timeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	// The admission assigns the lowest free IP, so once svc is deleted, it could
	// assign the clusterIP of svc to another Service and fail the restore. The
	// clusterIP is reserved before the delete and as long as a restore may run.
	release := r.allocator.reserve(svc.Spec.ClusterIP, deadline)
	defer release()
	logArgs := []any{"name", svc.Name, "namespace", svc.Namespace, "clusterIP", svc.Spec.ClusterIP}

	uid, resourceVersion := svc.UID, svc.ResourceVersion
	err := r.clientset.CoreV1().Services(svc.Namespace).Delete(ctx, svc.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &resourceVersion},
	})
	switch {
	case k8serrors.IsConflict(err), k8serrors.IsNotFound(err):
		slog.Info("[Reconcile] Service changed or was deleted concurrently, skipping", append(logArgs, "reason", err.Error())...)
		return
	case err != nil:
		slog.Error("[Reconcile] Failed to delete Service", append(logArgs, "error", err)...)
		return
	}
	slog.Info("[Reconcile] Deleted Service with a defaulted Linux clusterIP that only Windows workloads back", logArgs...)

	// The deadline of the replacement is derived from the start of the recreate,
	// so the delete uses up the time of the replacement first. The reserve of the
	// rollback only shrinks if the delete takes longer than timeout-rollbackReserve.
	replaceCtx, replaceCancel := context.WithDeadline(ctx, deadline.Add(-r.budget.rollbackReserve))
	replacement := replacementService(svc)
	created, err := r.createService(replaceCtx, replacement, "replace")
	replaceCancel()
	switch {
	case err == nil:
		slog.Info("[Reconcile] Recreated Service", append(logArgs, "newClusterIP", created.Spec.ClusterIP)...)
		return
	case k8serrors.IsAlreadyExists(err):
		slog.Warn("[Reconcile] Service was created concurrently, leaving it unchanged",
			append(logArgs, "error", err, "restored", false)...)
		return
	}
	logArgs = append(logArgs, "error", err)
	slog.Warn("[Reconcile] Failed to recreate Service, restoring its original clusterIP", logArgs...)

	rollback := replacement.DeepCopy()
	rollback.Spec.ClusterIP = svc.Spec.ClusterIP
	rollback.Spec.ClusterIPs = slices.Clone(svc.Spec.ClusterIPs)
	_, restoreErr := r.createService(ctx, rollback, "restore")
	switch {
	case restoreErr == nil:
		slog.Warn("[Reconcile] Restored Service with its original clusterIP", append(logArgs, "restored", true)...)
	case k8serrors.IsAlreadyExists(restoreErr):
		slog.Warn("[Reconcile] Service was created concurrently, skipping the restore",
			append(logArgs, "restoreError", restoreErr, "restored", false)...)
	default:
		slog.Error("[Reconcile] Failed to restore Service, it must be recreated manually",
			append(logArgs, "restoreError", restoreErr, "restored", false)...)
	}
}

// createService creates svc for step of a recreate. It retries transient errors
// and exhausted ResourceQuotas with an exponential backoff as long as the
// deadline of ctx leaves a retry at least minAttemptTime after its delay. It
// never retries AlreadyExists. It returns the error of the last attempt.
func (r *reconciler) createService(ctx context.Context, svc *corev1.Service, step string) (*corev1.Service, error) {
	services := r.clientset.CoreV1().Services(svc.Namespace)
	delay := r.budget.retryDelay
	var err error
	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			if err == nil {
				err = ctx.Err()
			}
			return nil, err
		}
		var created *corev1.Service
		created, err = services.Create(ctx, svc.DeepCopy(), metav1.CreateOptions{FieldManager: webhookFieldManager})
		if err == nil {
			return created, nil
		}
		if !isRetryableCreateError(err) || !leavesTime(ctx, delay+r.budget.minAttemptTime) {
			return nil, err
		}
		slog.Info("[Reconcile] Retrying to create Service", "name", svc.Name, "namespace", svc.Namespace,
			"step", step, "attempt", attempt, "retryIn", delay, "error", err)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, err
		case <-timer.C:
		}
		delay = min(2*delay, r.budget.maxRetryDelay)
	}
}

// leavesTime reports whether the deadline of ctx is more than d away. Without a
// deadline nothing bounds the retries, so there are none.
func leavesTime(ctx context.Context, d time.Duration) bool {
	deadline, ok := ctx.Deadline()
	return ok && time.Until(deadline) > d
}

// isRetryableCreateError reports whether a failed create may succeed when
// retried: the error is transient, or a ResourceQuota of the namespace is used
// up, e.g. until the quota controller accounts for a deleted Service.
func isRetryableCreateError(err error) bool {
	return isTransientError(err) || isQuotaExceeded(err)
}

// isQuotaExceeded reports whether the ResourceQuota admission rejected a
// request because a quota of the namespace is used up or its usage is not yet
// known. The admission reports both only in the message of a Forbidden error.
func isQuotaExceeded(err error) bool {
	if !k8serrors.IsForbidden(err) {
		return false
	}
	message := err.Error()
	return strings.Contains(message, "exceeded quota: ") || strings.Contains(message, "status unknown for quota: ")
}

// isTransientError reports whether a failed request may succeed when retried.
func isTransientError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	if k8serrors.IsServerTimeout(err) || k8serrors.IsTimeout(err) || k8serrors.IsTooManyRequests(err) ||
		k8serrors.IsServiceUnavailable(err) || k8serrors.IsInternalError(err) {
		return true
	}
	// Errors without API status, e.g. a broken connection, did not reach a decision.
	var status k8serrors.APIStatus
	return !errors.As(err, &status)
}

// replacementService returns a copy of svc that can be created: identity,
// server-managed metadata, status, clusterIP and marker are cleared, all other
// fields such as owner references, ports, node ports, session affinity, IP
// families and traffic policies are preserved.
func replacementService(svc *corev1.Service) *corev1.Service {
	replacement := svc.DeepCopy()
	replacement.UID = ""
	replacement.ResourceVersion = ""
	replacement.CreationTimestamp = metav1.Time{}
	replacement.DeletionTimestamp = nil
	replacement.DeletionGracePeriodSeconds = nil
	replacement.Generation = 0
	replacement.ManagedFields = nil
	replacement.Status = corev1.ServiceStatus{}
	replacement.Spec.ClusterIP = ""
	replacement.Spec.ClusterIPs = nil
	delete(replacement.Annotations, markerAnnotation)
	return replacement
}

// sweep schedules the passes of every namespace with a Service that may still
// need a recreate. It recovers the triggers that a terminated instance did not
// process and the workloads admitted while no instance was ready.
func (r *reconciler) sweep() {
	ctx, cancel := context.WithTimeout(r.stopCtx, sweepTimeout)
	defer cancel()

	services, err := r.clientset.CoreV1().Services(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		slog.Warn("[Reconcile] Startup sweep failed to list Services", "error", err)
		return
	}
	now := r.now()
	var keys map[string]ed25519.PublicKey
	namespaces := map[string]bool{}
	for i := range services.Items {
		svc := &services.Items[i]
		if namespaces[svc.Namespace] || isExcludedNamespace(svc.Namespace) || !r.recentlyMarked(svc, now) {
			continue
		}
		if keys == nil {
			keys = r.markers.verificationKeys(ctx)
		}
		if r.eligible(svc, keys) {
			namespaces[svc.Namespace] = true
		}
	}
	for _, namespace := range slices.Sorted(maps.Keys(namespaces)) {
		r.trigger(namespace)
	}
	slog.Info("[Reconcile] Startup sweep completed", "namespaces", len(namespaces))
}
