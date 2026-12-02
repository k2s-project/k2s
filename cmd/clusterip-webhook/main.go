// SPDX-FileCopyrightText: © 2026 The K2s Authors
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/k2s-project/k2s/internal/cli"
	ve "github.com/k2s-project/k2s/internal/version"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const (
	cliName = "clusterip-webhook"

	nodeOSKey = "kubernetes.io/os"

	defaultLinuxSubnet   = "172.21.0.0/24"
	defaultWindowsSubnet = "172.21.1.0/24"
	defaultReservedIPs   = 50 // IPs 0-49 are reserved by K2s

	// defaultWebhookName is the MutatingWebhookConfiguration of the webhook.
	defaultWebhookName = "k2s-webhook"

	certFile = "/certs/tls.crt"
	keyFile  = "/certs/tls.key"

	// inFlightTTL: hold time between webhook response and API persistence. 10s is conservative; normal < 1s.
	inFlightTTL = 10 * time.Second

	// inFlightCleanupInterval is how often the background cleanup goroutine runs.
	inFlightCleanupInterval = 5 * time.Second
)

func main() {
	var addr string
	var healthAddr string
	var linuxSubnet string
	var windowsSubnet string
	var reservedIPs int
	var tlsCert string
	var tlsKey string
	var clientCAFile string
	var reconcileWindow time.Duration

	var initCert bool
	var webhookName string
	var serviceName string
	var namespace string

	versionFlag := cli.NewVersionFlag(cliName)
	flag.StringVar(&addr, "addr", ":8443", "address to listen on")
	flag.StringVar(&healthAddr, "health-addr", defaultHealthAddr, "address of the plain HTTP listener that serves /healthz")
	flag.StringVar(&linuxSubnet, "linux-subnet", defaultLinuxSubnet, "CIDR for Linux service ClusterIPs")
	flag.StringVar(&windowsSubnet, "windows-subnet", defaultWindowsSubnet, "CIDR for Windows service ClusterIPs")
	flag.IntVar(&reservedIPs, "reserved-ips", defaultReservedIPs, "number of IPs reserved at the start of each subnet")
	flag.StringVar(&tlsCert, "tls-cert", certFile, "path to TLS certificate")
	flag.StringVar(&tlsKey, "tls-key", keyFile, "path to TLS private key")
	flag.StringVar(&clientCAFile, "client-ca-file", defaultClientCAFile, "path to the CA certificate that the client certificate of the kube-apiserver must chain to")
	flag.DurationVar(&reconcileWindow, "reconcile-window", defaultReconcileWindow, "how long after its creation a Service whose ClusterIP was defaulted to the Linux subnet is moved to the Windows subnet when only Windows workloads back it; 0 disables the reconciliation")
	flag.BoolVar(&initCert, "init-cert", false, "generate TLS certificate and patch webhook config, then exit")
	flag.StringVar(&webhookName, "webhook-name", defaultWebhookName, "name of the MutatingWebhookConfiguration to patch (init-cert mode) and to publish the marker keys on")
	flag.StringVar(&serviceName, "service-name", "clusterip-webhook", "service name for TLS certificate SANs (init-cert mode)")
	flag.StringVar(&namespace, "namespace", "k2s-webhook", "namespace of the webhook service (init-cert mode)")
	flag.Parse()

	if *versionFlag {
		ve.GetVersion().Print(cliName)
		return
	}

	if initCert {
		slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})))
		if err := runCertGen(certGenConfig{
			CertPath:    tlsCert,
			KeyPath:     tlsKey,
			ServiceName: serviceName,
			Namespace:   namespace,
			WebhookName: webhookName,
		}); err != nil {
			slog.Error("Certificate generation failed", "error", err)
			os.Exit(1)
		}
		slog.Info("Init-cert completed successfully")
		return
	}

	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})))
	slog.Info("Starting", "name", cliName, "version", ve.GetVersion().String(), "addr", addr,
		"linuxSubnet", linuxSubnet, "windowsSubnet", windowsSubnet, "reservedIPs", reservedIPs,
		"reconcileWindow", reconcileWindow.String())

	if reconcileWindow < 0 {
		slog.Error("Invalid reconcile window, it must not be negative", "reconcileWindow", reconcileWindow.String())
		os.Exit(1)
	}

	clientCAs, err := loadClientCAs(clientCAFile)
	if err != nil {
		slog.Error("Failed to load client CA", "error", err, "clientCA", clientCAFile)
		os.Exit(1)
	}

	config, err := rest.InClusterConfig()
	if err != nil {
		slog.Error("Failed to create in-cluster config", "error", err)
		os.Exit(1)
	}

	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		slog.Error("Failed to create Kubernetes clientset", "error", err)
		os.Exit(1)
	}

	allocator, err := NewIPAllocator(linuxSubnet, windowsSubnet, reservedIPs)
	if err != nil {
		slog.Error("Failed to create IP allocator", "error", err)
		os.Exit(1)
	}

	backgroundCtx, cancelBackground := context.WithCancel(context.Background())
	defer cancelBackground()
	allocator.StartCleanupLoop(backgroundCtx)

	handler := &WebhookHandler{
		clientset: clientset,
		allocator: allocator,
	}

	tlsCertPair, err := tls.LoadX509KeyPair(tlsCert, tlsKey)
	if err != nil {
		slog.Error("Failed to load TLS certificate", "error", err, "cert", tlsCert, "key", tlsKey)
		os.Exit(1)
	}

	server, err := newAdmissionServer(addr, handler, tlsCertPair, clientCAs)
	if err != nil {
		slog.Error("Failed to create admission server", "error", err)
		os.Exit(1)
	}
	healthServer := newHealthServer(healthAddr)

	if reconcileWindow > 0 {
		signer, err := newMarkerSigner()
		if err != nil {
			slog.Error("Failed to create marker key", "error", err)
			os.Exit(1)
		}
		handler.markers = newMarkerKeys(signer, clientset, webhookName)
		if err := handler.markers.publish(backgroundCtx); err != nil {
			slog.Warn("[Marker] Failed to publish marker key, serving without marker issuance",
				"error", err, "keyID", signer.id, "webhookName", webhookName)
		}
		go handler.markers.run(backgroundCtx)

		handler.reconciler = newReconciler(clientset, allocator, handler.markers, reconcileWindow)
		handler.reconciler.start()
		go handler.reconciler.startupSweep()
	} else {
		slog.Warn("[Reconcile] Reconciliation of defaulted ClusterIPs is disabled")
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		slog.Info("Listening", "addr", addr)
		if err := server.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
			slog.Error("Server failed", "error", err)
			os.Exit(1)
		}
	}()

	go func() {
		slog.Info("Serving health checks", "addr", healthAddr)
		if err := healthServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("Health server failed", "error", err)
			os.Exit(1)
		}
	}()

	<-stop
	slog.Info("Shutting down")

	// The reconciler stops first: a recreate in progress needs the admission
	// server for the create of the Service.
	if handler.reconciler != nil {
		handler.reconciler.shutdown(reconcilerShutdownTimeout)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := server.Shutdown(ctx); err != nil {
		slog.Error("Shutdown error", "error", err)
	}
}

// WebhookHandler handles admission review requests for Services and workloads.
type WebhookHandler struct {
	clientset kubernetes.Interface
	allocator *IPAllocator
	// markers and reconciler are nil if the reconciliation is disabled.
	markers    *markerKeys
	reconciler *reconciler
}

func (h *WebhookHandler) getUsedClusterIPs() (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	services, err := h.clientset.CoreV1().Services("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing services: %w", err)
	}

	used := make(map[string]bool, len(services.Items))
	for _, svc := range services.Items {
		if svc.Spec.ClusterIP != "" && svc.Spec.ClusterIP != "None" {
			used[svc.Spec.ClusterIP] = true
		}
	}

	// Also include IPs tracked by the API server's internal allocator.
	// This catches stale bitmap entries and IPs allocated during webhook downtime.
	ipAddresses, err := h.clientset.NetworkingV1().IPAddresses().List(ctx, metav1.ListOptions{})
	if err != nil {
		slog.Warn("Failed to list IPAddress objects, relying on service list only", "error", err)
	} else {
		for _, ipa := range ipAddresses.Items {
			used[ipa.Name] = true
		}
	}

	return used, nil
}

// detectTargetOS discovers the OS for a Service from persisted state, checking in order:
//  1. Existing workloads' nodeSelector (Deployments/StatefulSets/DaemonSets)
//  2. Running Pods → their Node's kubernetes.io/os label
//  3. Defaults to "linux"
//
// evidence reports whether the OS was derived from a workload or a Pod; it is
// false if the OS was defaulted.
func (h *WebhookHandler) detectTargetOS(namespace string, selector map[string]string) (targetOS string, evidence bool) {
	if len(selector) == 0 {
		slog.Info("Service has no selector, defaulting to linux", "namespace", namespace)
		return "linux", false
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Strategy 1: Check workload nodeSelectors
	if os := h.detectOSFromWorkloads(ctx, namespace, selector); os != "" {
		return os, true
	}

	// Strategy 2: Check running pods → node labels
	if os := h.detectOSFromPods(ctx, namespace, selector); os != "" {
		return os, true
	}

	slog.Info("No OS detected from workloads or pods, defaulting to linux", "namespace", namespace)
	return "linux", false
}

// detectOSFromWorkloads checks Deployments, StatefulSets, and DaemonSets in the
// namespace for a pod template whose labels are a superset of the Service selector
// and whose nodeSelector contains kubernetes.io/os.
func (h *WebhookHandler) detectOSFromWorkloads(ctx context.Context, namespace string, selector map[string]string) string {
	selectorSet := labels.Set(selector)

	deployments, err := h.clientset.AppsV1().Deployments(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		slog.Warn("Failed to list Deployments", "error", err, "namespace", namespace)
	} else {
		if os := osFromPodSpecs(deployments.Items, selectorSet); os != "" {
			return os
		}
	}

	statefulSets, err := h.clientset.AppsV1().StatefulSets(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		slog.Warn("Failed to list StatefulSets", "error", err, "namespace", namespace)
	} else {
		if os := osFromPodSpecs(statefulSets.Items, selectorSet); os != "" {
			return os
		}
	}

	daemonSets, err := h.clientset.AppsV1().DaemonSets(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		slog.Warn("Failed to list DaemonSets", "error", err, "namespace", namespace)
	} else {
		if os := osFromPodSpecs(daemonSets.Items, selectorSet); os != "" {
			return os
		}
	}

	return ""
}

// workload is satisfied by Deployment, StatefulSet, and DaemonSet.
type workload interface {
	appsv1.Deployment | appsv1.StatefulSet | appsv1.DaemonSet
}

func osFromPodSpecs[T workload](items []T, selectorSet labels.Set) string {
	for i := range items {
		var podLabels map[string]string
		var nodeSelector map[string]string
		switch w := any(&items[i]).(type) {
		case *appsv1.Deployment:
			podLabels = w.Spec.Template.Labels
			nodeSelector = w.Spec.Template.Spec.NodeSelector
		case *appsv1.StatefulSet:
			podLabels = w.Spec.Template.Labels
			nodeSelector = w.Spec.Template.Spec.NodeSelector
		case *appsv1.DaemonSet:
			podLabels = w.Spec.Template.Labels
			nodeSelector = w.Spec.Template.Spec.NodeSelector
		}
		if !selectorSet.AsSelector().Matches(labels.Set(podLabels)) {
			continue
		}
		if os, ok := nodeSelector[nodeOSKey]; ok {
			return strings.ToLower(os)
		}
	}
	return ""
}

// detectOSFromPods finds pods matching the selector, then checks their node's
// kubernetes.io/os label.
func (h *WebhookHandler) detectOSFromPods(ctx context.Context, namespace string, selector map[string]string) string {
	labelParts := make([]string, 0, len(selector))
	for k, v := range selector {
		labelParts = append(labelParts, k+"="+v)
	}
	labelSelector := strings.Join(labelParts, ",")

	pods, err := h.clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: labelSelector})
	if err != nil {
		slog.Warn("Failed to list Pods", "error", err, "namespace", namespace)
		return ""
	}

	for _, pod := range pods.Items {
		if pod.Spec.NodeName == "" {
			continue
		}
		node, err := h.clientset.CoreV1().Nodes().Get(ctx, pod.Spec.NodeName, metav1.GetOptions{})
		if err != nil {
			slog.Warn("Failed to get Node", "error", err, "node", pod.Spec.NodeName)
			continue
		}
		if os, ok := node.Labels[nodeOSKey]; ok {
			return strings.ToLower(os)
		}
	}

	return ""
}

// IsInLinuxSubnet checks whether the given IP falls within the Linux ClusterIP range.
func (a *IPAllocator) IsInLinuxSubnet(ip string) bool {
	return inRange(ip, a.linuxStart, a.linuxEnd)
}

// IsInWindowsSubnet checks whether the given IP falls within the Windows ClusterIP range.
func (a *IPAllocator) IsInWindowsSubnet(ip string) bool {
	return inRange(ip, a.windowsStart, a.windowsEnd)
}

// inRange reports whether ip is an IPv4 address from start to end.
func inRange(ip string, start, end net.IP) bool {
	parsed := net.ParseIP(ip).To4()
	if parsed == nil {
		return false
	}
	return !bytesGreater(dupIP(start), parsed) && !bytesGreater(parsed, dupIP(end))
}

// IPAllocator manages IP allocation from Linux and Windows subnets.
//
// Thread safety: mu serializes all allocation; inFlight bridges the gap between webhook response and API persistence, expiring after inFlightTTL.
// It also holds the clusterIP of a Service that the reconciler deleted until the Service is replaced or restored.
//
// Single-replica only -- inFlight is in-process; scale to >1 requires a shared store (e.g. IPPool CRD).
type IPAllocator struct {
	mu           sync.Mutex
	inFlight     map[string]time.Time
	linuxStart   net.IP
	linuxEnd     net.IP
	windowsStart net.IP
	windowsEnd   net.IP
}

// NewIPAllocator creates an allocator for the given CIDR ranges,
// skipping the first reservedIPs addresses in each subnet.
func NewIPAllocator(linuxCIDR, windowsCIDR string, reservedIPs int) (*IPAllocator, error) {
	linuxStart, linuxEnd, err := subnetRange(linuxCIDR, reservedIPs)
	if err != nil {
		return nil, fmt.Errorf("invalid linux CIDR %q: %w", linuxCIDR, err)
	}

	windowsStart, windowsEnd, err := subnetRange(windowsCIDR, reservedIPs)
	if err != nil {
		return nil, fmt.Errorf("invalid windows CIDR %q: %w", windowsCIDR, err)
	}

	return &IPAllocator{
		inFlight:     make(map[string]time.Time),
		linuxStart:   linuxStart,
		linuxEnd:     linuxEnd,
		windowsStart: windowsStart,
		windowsEnd:   windowsEnd,
	}, nil
}

// AllocateIP returns the next available IP in the appropriate subnet.
// The caller is responsible for marking the returned IP as in-flight before releasing the mutex.
func (a *IPAllocator) AllocateIP(osType string, usedIPs map[string]bool) (string, error) {
	var start, end net.IP
	if osType == "windows" {
		start = a.windowsStart
		end = a.windowsEnd
	} else {
		start = a.linuxStart
		end = a.linuxEnd
	}

	for ip := dupIP(start); ; incIP(ip) {
		candidate := ip.String()
		if !usedIPs[candidate] {
			return candidate, nil
		}
		if ip.Equal(end) {
			break
		}
	}

	return "", fmt.Errorf("no free IPs in %s subnet (range %s - %s)", osType, start, end)
}

// markInFlight records ip as in-flight. Must be called with mu held.
func (a *IPAllocator) markInFlight(ip string) {
	a.inFlight[ip] = time.Now().Add(inFlightTTL)
}

// reserve keeps ip from being allocated until expiry. release ends the hold
// and restores a shorter hold that it extended; a hold that outlasts this one,
// e.g. that of an admission after this hold expired, stays untouched.
func (a *IPAllocator) reserve(ip string, expiry time.Time) (release func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	previous, held := a.inFlight[ip]
	if held && !previous.Before(expiry) {
		return func() {}
	}
	a.inFlight[ip] = expiry
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if current, ok := a.inFlight[ip]; !ok || current.After(expiry) {
			return
		}
		if held {
			a.inFlight[ip] = previous
		} else {
			delete(a.inFlight, ip)
		}
	}
}

// cleanupExpiredInFlight evicts in-flight entries whose TTL has elapsed.
// Must be called with mu held.
func (a *IPAllocator) cleanupExpiredInFlight() {
	now := time.Now()
	for ip, expiry := range a.inFlight {
		if now.After(expiry) {
			slog.Info("Evicted stale in-flight IP", "ip", ip)
			delete(a.inFlight, ip)
		}
	}
}

// StartCleanupLoop runs a background goroutine that periodically evicts expired
// in-flight entries. It exits when ctx is cancelled (e.g. on webhook shutdown).
func (a *IPAllocator) StartCleanupLoop(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(inFlightCleanupInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				a.mu.Lock()
				a.cleanupExpiredInFlight()
				a.mu.Unlock()
			case <-ctx.Done():
				return
			}
		}
	}()
}

// subnetRange returns the allocatable IP range [start, end] for a CIDR,
// skipping the network address and the first reservedIPs host addresses,
// and excluding the broadcast address.
func subnetRange(cidr string, reservedIPs int) (net.IP, net.IP, error) {
	_, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		return nil, nil, err
	}

	// Start = network + reservedIPs (skip .0 through .reservedIPs-1)
	start := dupIP(ipNet.IP)
	for i := 0; i < reservedIPs; i++ {
		incIP(start)
	}

	// End = broadcast - 1
	end := broadcastAddr(ipNet)
	decIP(end)

	if start.Equal(end) || bytesGreater(start, end) {
		return nil, nil, fmt.Errorf("subnet %s too small for %d reserved IPs", cidr, reservedIPs)
	}

	return start, end, nil
}

func broadcastAddr(n *net.IPNet) net.IP {
	ip := dupIP(n.IP)
	for i := range ip {
		ip[i] |= ^n.Mask[i]
	}
	return ip
}

func dupIP(ip net.IP) net.IP {
	dup := make(net.IP, len(ip))
	copy(dup, ip)
	return dup
}

func incIP(ip net.IP) {
	for j := len(ip) - 1; j >= 0; j-- {
		ip[j]++
		if ip[j] > 0 {
			break
		}
	}
}

func decIP(ip net.IP) {
	for j := len(ip) - 1; j >= 0; j-- {
		ip[j]--
		if ip[j] < 255 {
			break
		}
	}
}

func bytesGreater(a, b net.IP) bool {
	for i := range a {
		if a[i] > b[i] {
			return true
		}
		if a[i] < b[i] {
			return false
		}
	}
	return false
}

func containsNone(clusterIPs []string) bool {
	for _, ip := range clusterIPs {
		if ip == "None" {
			return true
		}
	}
	return false
}
