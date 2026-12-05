// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package nodeupgrade

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/k2s-project/k2s/internal/core/clusterconfig"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

const (
	defaultWorkloadImage          = "docker.io/curlimages/curl:8.5.0"
	metadataKey                   = "upgrade.e2e.k2s.io/test"
	workerWorkloadName            = "worker-workload"
	canaryWorkloadName            = "cp-canary"
	nodeLeaseNamespace            = "kube-node-lease"
	syntheticNodeHeartbeatPeriod  = 5 * time.Second
	syntheticNodeLeaseDurationSec = int32(40)
	maxConsecutiveWatchFailures   = 5
	maxRecordedCanaryViolations   = 20
)

// Preferred CI worker names checked first when K2S_NODE_UPGRADE_NODE is unset.
var preferredWorkerNames = []string{"node-deb13", "k2s-nodepkg-debian13"}

type kubeletState struct {
	Active                  string
	MainPID                 string
	StartTimestampMonotonic string
}

func isManagedLinuxWorker(node clusterconfig.Node) bool {
	if node.Role != clusterconfig.RoleWorker || node.OS != clusterconfig.OsTypeLinux {
		return false
	}
	if node.NodeType != clusterconfig.NodeTypeHost && node.NodeType != clusterconfig.NodeTypeVMExisting {
		return false
	}
	return strings.TrimSpace(node.Name) != "" &&
		strings.TrimSpace(node.IpAddress) != "" &&
		strings.TrimSpace(node.Username) != ""
}

// kubernetesNodeName returns the Kubernetes Node name for a cluster.json worker.
// Add-LinuxWorkerNode keeps the supplied casing in cluster.json but joins the
// node with a lowercased hostname, so all API lookups must use the lowercase form.
func kubernetesNodeName(node clusterconfig.Node) string {
	return strings.ToLower(strings.TrimSpace(node.Name))
}

func selectTargetLinuxWorker(config *clusterconfig.Cluster, overrideName string) (clusterconfig.Node, error) {
	if config == nil {
		return clusterconfig.Node{}, fmt.Errorf("cluster.json is missing")
	}

	targetName := strings.TrimSpace(overrideName)
	if targetName != "" {
		var matches []clusterconfig.Node
		for _, node := range config.Nodes {
			if strings.EqualFold(strings.TrimSpace(node.Name), targetName) {
				matches = append(matches, node)
			}
		}
		if len(matches) == 0 {
			return clusterconfig.Node{}, fmt.Errorf("requested worker %q not found in cluster.json", targetName)
		}
		if len(matches) > 1 {
			return clusterconfig.Node{}, fmt.Errorf("requested worker %q has %d duplicate entries in cluster.json", targetName, len(matches))
		}
		if !isManagedLinuxWorker(matches[0]) {
			return clusterconfig.Node{}, fmt.Errorf("node %q in cluster.json is not a managed Linux worker with SSH details (role=%s, os=%s, type=%s)",
				matches[0].Name, matches[0].Role, matches[0].OS, matches[0].NodeType)
		}
		return matches[0], nil
	}

	for _, preferred := range preferredWorkerNames {
		for _, node := range config.Nodes {
			if strings.EqualFold(strings.TrimSpace(node.Name), preferred) && isManagedLinuxWorker(node) {
				return node, nil
			}
		}
	}

	for _, node := range config.Nodes {
		if isManagedLinuxWorker(node) {
			return node, nil
		}
	}

	return clusterconfig.Node{}, fmt.Errorf("no managed Linux worker node (HOST or VM-EXISTING with IP and Username) found in cluster.json")
}

func findLinuxControlPlane(nodes []corev1.Node) (string, error) {
	for _, node := range nodes {
		if node.Labels["kubernetes.io/os"] != "linux" {
			continue
		}
		if _, ok := node.Labels["node-role.kubernetes.io/control-plane"]; ok {
			return node.Name, nil
		}
		if _, ok := node.Labels["node-role.kubernetes.io/master"]; ok {
			return node.Name, nil
		}
	}
	return "", fmt.Errorf("no Linux control-plane Node found in cluster")
}

func isNodeReady(node *corev1.Node) bool {
	return node != nil && slices.ContainsFunc(node.Status.Conditions, func(c corev1.NodeCondition) bool {
		return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
	})
}

// daemonPodTargetsNode reports whether a DaemonSet-controlled Pod belongs
// exclusively to nodeName: either it is bound to that node, or it is still
// pending with a single required node-affinity term pinning only that node.
func daemonPodTargetsNode(pod *corev1.Pod, nodeName string) bool {
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.Kind != "DaemonSet" || owner.APIVersion != "apps/v1" {
		return false
	}
	if pod.Spec.NodeName != "" {
		return pod.Spec.NodeName == nodeName
	}
	affinity := pod.Spec.Affinity
	if affinity == nil || affinity.NodeAffinity == nil || affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return false
	}
	terms := affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) != 1 {
		return false
	}
	return slices.ContainsFunc(terms[0].MatchFields, func(field corev1.NodeSelectorRequirement) bool {
		return field.Key == "metadata.name" && field.Operator == corev1.NodeSelectorOpIn &&
			len(field.Values) == 1 && field.Values[0] == nodeName
	})
}

func workerWorkloadDeployment(namespace, workerName, image string) *appsv1.Deployment {
	labels := map[string]string{"app": workerWorkloadName}
	replicas := int32(1)
	grace := int64(3)
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: workerWorkloadName, Namespace: namespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					NodeSelector: map[string]string{
						"kubernetes.io/os":       "linux",
						"kubernetes.io/hostname": workerName,
					},
					Tolerations: []corev1.Toleration{
						{Key: metadataKey, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
					},
					TerminationGracePeriodSeconds: &grace,
					Containers: []corev1.Container{{
						Name:            "workload",
						Image:           image,
						ImagePullPolicy: corev1.PullIfNotPresent,
						Command:         []string{"sh", "-c", "touch /tmp/ready && while true; do sleep 60; done"},
						ReadinessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								Exec: &corev1.ExecAction{Command: []string{"test", "-f", "/tmp/ready"}},
							},
							PeriodSeconds:    2,
							FailureThreshold: 1,
						},
					}},
				},
			},
		},
	}
}

func controlPlaneCanaryDeployment(namespace, controlPlane, image string) *appsv1.Deployment {
	labels := map[string]string{"app": canaryWorkloadName}
	replicas := int32(1)
	grace := int64(3)
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: canaryWorkloadName, Namespace: namespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					NodeSelector: map[string]string{
						"kubernetes.io/os":       "linux",
						"kubernetes.io/hostname": controlPlane,
					},
					Tolerations: []corev1.Toleration{
						{Key: "node-role.kubernetes.io/control-plane", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
						{Key: "node-role.kubernetes.io/master", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
					},
					TerminationGracePeriodSeconds: &grace,
					Containers: []corev1.Container{{
						Name:            "canary",
						Image:           image,
						ImagePullPolicy: corev1.PullIfNotPresent,
						Command:         []string{"sh", "-c", "touch /tmp/ready && while true; do sleep 60; done"},
						ReadinessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								Exec: &corev1.ExecAction{Command: []string{"test", "-f", "/tmp/ready"}},
							},
							PeriodSeconds:    2,
							FailureThreshold: 1,
						},
					}},
				},
			},
		},
	}
}

func isPodRunningAndReady(pod corev1.Pod) bool {
	if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning {
		return false
	}
	return slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

func validateSinglePodOnNode(pods []corev1.Pod, expectedNode string, forbiddenUID types.UID) (corev1.Pod, error) {
	var active []corev1.Pod
	for _, pod := range pods {
		if pod.DeletionTimestamp != nil {
			continue
		}
		active = append(active, pod)
	}
	if len(active) != 1 {
		return corev1.Pod{}, fmt.Errorf("expected exactly 1 active pod on %s, got %d", expectedNode, len(active))
	}
	pod := active[0]
	if pod.Spec.NodeName != expectedNode {
		return corev1.Pod{}, fmt.Errorf("pod %s is scheduled on %q, expected %q", pod.Name, pod.Spec.NodeName, expectedNode)
	}
	if !isPodRunningAndReady(pod) {
		return corev1.Pod{}, fmt.Errorf("pod %s on %s is not Running and Ready (phase=%s)", pod.Name, expectedNode, pod.Status.Phase)
	}
	if forbiddenUID != "" && pod.UID == forbiddenUID {
		return corev1.Pod{}, fmt.Errorf("pod %s on %s kept pre-upgrade UID %s; expected drain eviction and rescheduling", pod.Name, expectedNode, pod.UID)
	}
	return pod, nil
}

func validateCanaryPodUnchanged(pods []corev1.Pod, controlPlane string, expectedUID types.UID, baselineRestarts map[string]int32) error {
	pod, err := validateSinglePodOnNode(pods, controlPlane, "")
	if err != nil {
		return fmt.Errorf("control-plane canary check failed: %w", err)
	}
	if pod.UID != expectedUID {
		return fmt.Errorf("control-plane canary pod UID changed from %s to %s during worker upgrade", expectedUID, pod.UID)
	}
	if violations := restartViolations(pod, baselineRestarts); len(violations) > 0 {
		return fmt.Errorf("control-plane canary check failed: %s", strings.Join(violations, "; "))
	}
	return nil
}

func parseKubeletState(raw string) (kubeletState, error) {
	var state kubeletState
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		k, v, ok := strings.Cut(trimmed, "=")
		if !ok {
			continue
		}
		switch k {
		case "ActiveState":
			state.Active = strings.TrimSpace(v)
		case "MainPID":
			state.MainPID = strings.TrimSpace(v)
		case "ExecMainStartTimestampMonotonic":
			state.StartTimestampMonotonic = strings.TrimSpace(v)
		}
	}
	if state.Active == "" || state.StartTimestampMonotonic == "" {
		return kubeletState{}, fmt.Errorf("incomplete kubelet state output: %q", raw)
	}
	return state, nil
}

func validateKubeletRestarted(before, after kubeletState) error {
	if after.Active != "active" {
		return fmt.Errorf("kubelet ActiveState after upgrade is %q, want \"active\"", after.Active)
	}
	if after.StartTimestampMonotonic == before.StartTimestampMonotonic &&
		(after.MainPID == "" || after.MainPID == before.MainPID) {
		return fmt.Errorf("kubelet did not restart during upgrade (StartTimestampMonotonic=%s, MainPID=%s)",
			after.StartTimestampMonotonic, after.MainPID)
	}
	return nil
}

// resumableWatch consumes a Kubernetes watch and reopens it from the last
// consumed resourceVersion whenever the server closes the stream, so events
// between two watch sessions are never skipped by a fresh re-list. When the
// server can no longer serve history from that version (410 Gone/Expired), an
// explicit observation gap is recorded instead of silently losing events.
type resumableWatch struct {
	description string
	open        func(ctx context.Context, resourceVersion string) (watch.Interface, error)
	handle      func(watch.EventType, k8sruntime.Object)
	retryDelay  time.Duration
	cancel      context.CancelFunc
	done        chan struct{}

	mu     sync.Mutex
	lastRV string
	err    error
}

func startResumableWatch(
	ctx context.Context,
	description string,
	initialResourceVersion string,
	open func(ctx context.Context, resourceVersion string) (watch.Interface, error),
	handle func(watch.EventType, k8sruntime.Object),
) (*resumableWatch, error) {
	watchCtx, cancel := context.WithCancel(ctx)
	watcher, err := open(watchCtx, initialResourceVersion)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("start %s at resourceVersion %q: %w", description, initialResourceVersion, err)
	}
	w := &resumableWatch{
		description: description,
		open:        open,
		handle:      handle,
		retryDelay:  time.Second,
		cancel:      cancel,
		done:        make(chan struct{}),
		lastRV:      initialResourceVersion,
	}
	go w.run(watchCtx, watcher)
	return w, nil
}

func isWatchHistoryExpired(err error) bool {
	return apierrors.IsResourceExpired(err) || apierrors.IsGone(err)
}

func (w *resumableWatch) run(ctx context.Context, watcher watch.Interface) {
	defer close(w.done)
	failures := 0
	for {
		if watcher == nil {
			rv := w.resourceVersion()
			var err error
			watcher, err = w.open(ctx, rv)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				if isWatchHistoryExpired(err) {
					w.fail(fmt.Errorf("%s: observation gap, history after resourceVersion %q is no longer available: %w", w.description, rv, err))
					return
				}
				failures++
				if failures >= maxConsecutiveWatchFailures {
					w.fail(fmt.Errorf("%s: reopening from resourceVersion %q failed %d consecutive times: %w", w.description, rv, failures, err))
					return
				}
				if !w.sleep(ctx, time.Duration(failures)*w.retryDelay) {
					return
				}
				continue
			}
		}

		received, streamErr := w.consume(ctx, watcher)
		watcher.Stop()
		watcher = nil
		if ctx.Err() != nil {
			return
		}
		if streamErr != nil {
			if isWatchHistoryExpired(streamErr) {
				w.fail(fmt.Errorf("%s: observation gap, history after resourceVersion %q is no longer available: %w", w.description, w.resourceVersion(), streamErr))
				return
			}
			failures++
			if failures >= maxConsecutiveWatchFailures {
				w.fail(fmt.Errorf("%s: watch stream failed %d consecutive times: %w", w.description, failures, streamErr))
				return
			}
			if !w.sleep(ctx, time.Duration(failures)*w.retryDelay) {
				return
			}
			continue
		}
		if received {
			failures = 0
		} else if !w.sleep(ctx, w.retryDelay) {
			// Avoid a hot reopen loop when the server keeps closing idle streams.
			return
		}
	}
}

// consume forwards events until the stream closes, the context ends, or the
// server reports an error event. It returns whether any event was consumed.
func (w *resumableWatch) consume(ctx context.Context, watcher watch.Interface) (bool, error) {
	received := false
	for {
		select {
		case <-ctx.Done():
			return received, nil
		case event, ok := <-watcher.ResultChan():
			if !ok {
				return received, nil
			}
			if event.Type == watch.Error {
				return received, apierrors.FromObject(event.Object)
			}
			received = true
			if event.Type != watch.Bookmark {
				w.handle(event.Type, event.Object)
			}
			w.advance(event.Object)
		}
	}
}

func (w *resumableWatch) sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (w *resumableWatch) advance(obj k8sruntime.Object) {
	accessor, err := meta.Accessor(obj)
	if err != nil || accessor.GetResourceVersion() == "" {
		return
	}
	w.mu.Lock()
	w.lastRV = accessor.GetResourceVersion()
	w.mu.Unlock()
}

func (w *resumableWatch) resourceVersion() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lastRV
}

func (w *resumableWatch) fail(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err == nil {
		w.err = err
	}
}

func (w *resumableWatch) failure() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// waitForResourceVersion blocks until the watch has handled every event up to
// target, so assertions never race queued events.
func (w *resumableWatch) waitForResourceVersion(ctx context.Context, target string, timeout time.Duration) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	stopped := false
	for {
		w.mu.Lock()
		current, err := w.lastRV, w.err
		w.mu.Unlock()
		if err != nil {
			return err
		}
		reached, cmpErr := resourceVersionReached(current, target)
		if cmpErr != nil {
			return fmt.Errorf("%s: %w", w.description, cmpErr)
		}
		if reached {
			return nil
		}
		if stopped {
			return fmt.Errorf("%s stopped at resourceVersion %q before reaching %q", w.description, current, target)
		}
		select {
		case <-w.done:
			stopped = true
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("%s did not consume resourceVersion %q within %s (last consumed %q)", w.description, target, timeout, current)
		case <-ticker.C:
		}
	}
}

func (w *resumableWatch) stop() {
	w.cancel()
	select {
	case <-w.done:
	case <-time.After(10 * time.Second):
	}
}

func resourceVersionReached(current, target string) (bool, error) {
	if target == "" || current == target {
		return true, nil
	}
	if current == "" {
		return false, nil
	}
	cur, err := strconv.ParseUint(current, 10, 64)
	if err != nil {
		return false, fmt.Errorf("cannot compare non-numeric resourceVersion %q", current)
	}
	tgt, err := strconv.ParseUint(target, 10, 64)
	if err != nil {
		return false, fmt.Errorf("cannot compare non-numeric resourceVersion %q", target)
	}
	return cur >= tgt, nil
}

func maxPodResourceVersion(pods []corev1.Pod) string {
	var latest uint64
	found := false
	for _, pod := range pods {
		rv, err := strconv.ParseUint(pod.ResourceVersion, 10, 64)
		if err != nil {
			continue
		}
		if !found || rv > latest {
			latest = rv
			found = true
		}
	}
	if !found {
		return ""
	}
	return strconv.FormatUint(latest, 10)
}

// upgradeObserver watches Kubernetes Node API events during a live node upgrade
// to verify the exact in-place transition sequence: cordoned -> uncordoned -> Ready,
// without deleting the Node or mutating its UID.
type upgradeObserver struct {
	workerName  string
	originalUID types.UID
	watch       *resumableWatch

	mu                    sync.Mutex
	sawCordoned           bool
	sawUncordoned         bool
	sawReadyAfterUncordon bool
	sawDeleted            bool
	uidChanged            bool
	observedUID           types.UID
}

func newUpgradeObserver(workerName string, originalUID types.UID) *upgradeObserver {
	return &upgradeObserver{workerName: workerName, originalUID: originalUID}
}

func observeNodeUpgrade(ctx context.Context, kubeClient kubernetes.Interface, workerName string, originalUID types.UID) (*upgradeObserver, error) {
	selector := fields.OneTermEqualSelector("metadata.name", workerName).String()
	list, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{FieldSelector: selector})
	if err != nil {
		return nil, fmt.Errorf("list node %s before watching upgrade: %w", workerName, err)
	}
	obs := newUpgradeObserver(workerName, originalUID)
	obs.watch, err = startResumableWatch(ctx, fmt.Sprintf("node %s watch", workerName), list.ResourceVersion,
		func(ctx context.Context, resourceVersion string) (watch.Interface, error) {
			return kubeClient.CoreV1().Nodes().Watch(ctx, metav1.ListOptions{
				FieldSelector:       selector,
				ResourceVersion:     resourceVersion,
				AllowWatchBookmarks: true,
			})
		},
		func(eventType watch.EventType, obj k8sruntime.Object) {
			if node, ok := obj.(*corev1.Node); ok && node != nil {
				obs.observe(eventType, node)
			}
		})
	if err != nil {
		return nil, err
	}
	return obs, nil
}

func (o *upgradeObserver) observe(eventType watch.EventType, node *corev1.Node) {
	if node.Name != o.workerName {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()

	if eventType == watch.Deleted {
		o.sawDeleted = true
		return
	}
	if o.originalUID != "" && node.UID != "" && node.UID != o.originalUID {
		o.uidChanged = true
		o.observedUID = node.UID
	}
	if node.Spec.Unschedulable {
		o.sawCordoned = true
		return
	}
	if o.sawCordoned && !node.Spec.Unschedulable {
		o.sawUncordoned = true
		if isNodeReady(node) {
			o.sawReadyAfterUncordon = true
		}
	}
}

func (o *upgradeObserver) waitForResourceVersion(ctx context.Context, target string, timeout time.Duration) error {
	if o.watch == nil {
		return fmt.Errorf("node %s observer has no active watch", o.workerName)
	}
	return o.watch.waitForResourceVersion(ctx, target, timeout)
}

func (o *upgradeObserver) stop() {
	if o.watch != nil {
		o.watch.stop()
	}
}

// verify checks the recorded lifecycle. Callers must first wait until the
// watch consumed the final Node resourceVersion via waitForResourceVersion.
func (o *upgradeObserver) verify() error {
	if o.watch != nil {
		if err := o.watch.failure(); err != nil {
			return err
		}
	}
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.sawDeleted {
		return fmt.Errorf("node %s was unexpectedly deleted during in-place upgrade", o.workerName)
	}
	if o.uidChanged {
		return fmt.Errorf("node %s UID changed from %s to %s during in-place upgrade", o.workerName, o.originalUID, o.observedUID)
	}
	if !o.sawCordoned {
		return fmt.Errorf("node %s was never observed cordoned (Unschedulable=true) during upgrade", o.workerName)
	}
	if !o.sawUncordoned {
		return fmt.Errorf("node %s was never observed uncordoned (Unschedulable=false) after cordon", o.workerName)
	}
	if !o.sawReadyAfterUncordon {
		return fmt.Errorf("node %s was never observed Ready after uncordon", o.workerName)
	}
	return nil
}

func containerRestartCounts(pod corev1.Pod) map[string]int32 {
	counts := make(map[string]int32, len(pod.Status.ContainerStatuses))
	for _, status := range pod.Status.ContainerStatuses {
		counts[status.Name] = status.RestartCount
	}
	return counts
}

func restartViolations(pod corev1.Pod, baseline map[string]int32) []string {
	var violations []string
	for _, status := range pod.Status.ContainerStatuses {
		if status.RestartCount > baseline[status.Name] {
			violations = append(violations, fmt.Sprintf("canary container %s/%s restarted (restartCount %d -> %d)",
				pod.Name, status.Name, baseline[status.Name], status.RestartCount))
		}
	}
	return violations
}

// canaryMonitor watches the control-plane canary Pod for the whole worker
// upgrade, so a transient restart or readiness loss that recovers with the
// same Pod UID is still reported.
type canaryMonitor struct {
	controlPlane     string
	expectedUID      types.UID
	baselineRestarts map[string]int32
	watch            *resumableWatch

	mu         sync.Mutex
	violations []string
	seen       map[string]bool
}

func newCanaryMonitor(controlPlane string, expectedUID types.UID, baselineRestarts map[string]int32) *canaryMonitor {
	return &canaryMonitor{
		controlPlane:     controlPlane,
		expectedUID:      expectedUID,
		baselineRestarts: baselineRestarts,
		seen:             map[string]bool{},
	}
}

func monitorCanaryContinuity(ctx context.Context, kubeClient kubernetes.Interface, namespace, labelSelector, controlPlane string, expectedUID types.UID) (*canaryMonitor, error) {
	list, err := kubeClient.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: labelSelector})
	if err != nil {
		return nil, fmt.Errorf("list canary pods before upgrade: %w", err)
	}
	pod, err := validateSinglePodOnNode(list.Items, controlPlane, "")
	if err != nil {
		return nil, fmt.Errorf("control-plane canary baseline check failed: %w", err)
	}
	if pod.UID != expectedUID {
		return nil, fmt.Errorf("control-plane canary pod UID is %s before upgrade, expected %s", pod.UID, expectedUID)
	}
	m := newCanaryMonitor(controlPlane, expectedUID, containerRestartCounts(pod))
	m.watch, err = startResumableWatch(ctx, "control-plane canary pod watch", list.ResourceVersion,
		func(ctx context.Context, resourceVersion string) (watch.Interface, error) {
			return kubeClient.CoreV1().Pods(namespace).Watch(ctx, metav1.ListOptions{
				LabelSelector:       labelSelector,
				ResourceVersion:     resourceVersion,
				AllowWatchBookmarks: true,
			})
		},
		func(eventType watch.EventType, obj k8sruntime.Object) {
			if p, ok := obj.(*corev1.Pod); ok && p != nil {
				m.observe(eventType, p)
			}
		})
	if err != nil {
		return nil, err
	}
	return m, nil
}

func (m *canaryMonitor) observe(eventType watch.EventType, pod *corev1.Pod) {
	if pod.UID != m.expectedUID {
		m.violate(fmt.Sprintf("replacement canary pod %s (UID %s) appeared during the worker upgrade", pod.Name, pod.UID))
		return
	}
	if eventType == watch.Deleted {
		m.violate(fmt.Sprintf("canary pod %s was deleted during the worker upgrade", pod.Name))
		return
	}
	if pod.DeletionTimestamp != nil {
		m.violate(fmt.Sprintf("canary pod %s was marked for deletion during the worker upgrade", pod.Name))
	}
	if pod.Spec.NodeName != m.controlPlane {
		m.violate(fmt.Sprintf("canary pod %s moved to node %q, expected %q", pod.Name, pod.Spec.NodeName, m.controlPlane))
	}
	if !isPodRunningAndReady(*pod) {
		m.violate(fmt.Sprintf("canary pod %s was not Running and Ready during the worker upgrade (phase=%s)", pod.Name, pod.Status.Phase))
	}
	for _, v := range restartViolations(*pod, m.baselineRestarts) {
		m.violate(v)
	}
}

func (m *canaryMonitor) violate(msg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.seen[msg] || len(m.violations) >= maxRecordedCanaryViolations {
		return
	}
	m.seen[msg] = true
	m.violations = append(m.violations, msg)
}

func (m *canaryMonitor) waitForResourceVersion(ctx context.Context, target string, timeout time.Duration) error {
	if m.watch == nil {
		return errors.New("canary monitor has no active watch")
	}
	return m.watch.waitForResourceVersion(ctx, target, timeout)
}

func (m *canaryMonitor) stop() {
	if m.watch != nil {
		m.watch.stop()
	}
}

func (m *canaryMonitor) verify() error {
	if m.watch != nil {
		if err := m.watch.failure(); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.violations) > 0 {
		return fmt.Errorf("control-plane canary continuity violated during worker upgrade: %s", strings.Join(m.violations, "; "))
	}
	return nil
}

func upsertReadyCondition(conditions []corev1.NodeCondition, now, transitionTime metav1.Time) []corev1.NodeCondition {
	updated := corev1.NodeCondition{
		Type:               corev1.NodeReady,
		Status:             corev1.ConditionTrue,
		LastHeartbeatTime:  now,
		LastTransitionTime: transitionTime,
		Reason:             "KubeletReady",
		Message:            "synthetic node ready for upgrade validation",
	}
	result := make([]corev1.NodeCondition, 0, len(conditions)+1)
	replaced := false
	for _, c := range conditions {
		if c.Type == corev1.NodeReady {
			result = append(result, updated)
			replaced = true
		} else {
			result = append(result, c)
		}
	}
	if !replaced {
		result = append(result, updated)
	}
	return result
}

func refreshSyntheticNodeReady(ctx context.Context, kubeClient kubernetes.Interface, nodeName string, nodeUID types.UID, transitionTime metav1.Time) error {
	now := metav1.Now()
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := kubeClient.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		if err != nil {
			return err
		}
		current.Status.Conditions = upsertReadyCondition(current.Status.Conditions, now, transitionTime)
		_, err = kubeClient.CoreV1().Nodes().UpdateStatus(ctx, current, metav1.UpdateOptions{})
		return err
	}); err != nil {
		return fmt.Errorf("update Ready status on synthetic Node %s: %w", nodeName, err)
	}

	leaseDuration := syntheticNodeLeaseDurationSec
	microNow := metav1.NewMicroTime(now.Time)
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		leases := kubeClient.CoordinationV1().Leases(nodeLeaseNamespace)
		existing, err := leases.Get(ctx, nodeName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			lease := &coordinationv1.Lease{
				ObjectMeta: metav1.ObjectMeta{
					Name:      nodeName,
					Namespace: nodeLeaseNamespace,
				},
				Spec: coordinationv1.LeaseSpec{
					HolderIdentity:       &nodeName,
					LeaseDurationSeconds: &leaseDuration,
					RenewTime:            &microNow,
				},
			}
			if nodeUID != "" {
				lease.OwnerReferences = []metav1.OwnerReference{{
					APIVersion: corev1.SchemeGroupVersion.String(),
					Kind:       "Node",
					Name:       nodeName,
					UID:        nodeUID,
				}}
			}
			_, createErr := leases.Create(ctx, lease, metav1.CreateOptions{})
			if apierrors.IsAlreadyExists(createErr) {
				existing, err = leases.Get(ctx, nodeName, metav1.GetOptions{})
				if err != nil {
					return err
				}
			} else {
				return createErr
			}
		} else if err != nil {
			return err
		}

		existing.Spec.HolderIdentity = &nodeName
		existing.Spec.LeaseDurationSeconds = &leaseDuration
		existing.Spec.RenewTime = &microNow
		_, err = leases.Update(ctx, existing, metav1.UpdateOptions{})
		return err
	}); err != nil {
		return fmt.Errorf("renew Lease for synthetic Node %s: %w", nodeName, err)
	}

	return nil
}

// startSyntheticNodeHeartbeat marks a synthetic Node Ready and periodically
// renews both its Ready condition LastHeartbeatTime and kube-node-lease Lease
// until stop is called, preventing Kubernetes' node lifecycle controller from
// flipping the node to Unknown before validation commands complete.
func startSyntheticNodeHeartbeat(ctx context.Context, kubeClient kubernetes.Interface, node *corev1.Node, interval time.Duration) (func(), error) {
	if node == nil || node.Name == "" {
		return nil, fmt.Errorf("synthetic node is required")
	}
	if interval <= 0 {
		interval = syntheticNodeHeartbeatPeriod
	}
	transitionTime := metav1.Now()
	if err := refreshSyntheticNodeReady(ctx, kubeClient, node.Name, node.UID, transitionTime); err != nil {
		return nil, err
	}

	hbCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				_ = refreshSyntheticNodeReady(hbCtx, kubeClient, node.Name, node.UID, transitionTime)
			}
		}
	}()

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			cancel()
			<-done
		})
	}
	return stop, nil
}
