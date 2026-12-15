// SPDX-FileCopyrightText: © 2026 The K2s Authors
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"slices"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// maxAdmissionReviewSize is the request size limit of controller-runtime
	// admission webhooks.
	maxAdmissionReviewSize = 7 << 20

	markerRemovedWarning = "annotation " + markerAnnotation + " removed: only the ClusterIP webhook may set it"
)

// excludedNamespaces mirrors the namespaceSelector of both webhooks in
// lib/manifests/clusterip-webhook/webhook-config.yaml. The webhook never acts on
// these namespaces, even if a request claims one of them.
var excludedNamespaces = []string{"kube-system", "k2s-webhook"}

func isExcludedNamespace(namespace string) bool {
	return slices.Contains(excludedNamespaces, namespace)
}

var (
	serviceKind     = metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Service"}
	serviceResource = metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "services"}

	workloadTypes = map[metav1.GroupVersionKind]workloadType{
		{Group: "apps", Version: "v1", Kind: "Deployment"}: {
			resource:  metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
			newObject: func() admittedObject { return &appsv1.Deployment{} },
		},
		{Group: "apps", Version: "v1", Kind: "StatefulSet"}: {
			resource:  metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"},
			newObject: func() admittedObject { return &appsv1.StatefulSet{} },
		},
		{Group: "apps", Version: "v1", Kind: "DaemonSet"}: {
			resource:  metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "daemonsets"},
			newObject: func() admittedObject { return &appsv1.DaemonSet{} },
		},
	}

	// markerPatchPath is the JSON pointer of the marker annotation (RFC 6901).
	markerPatchPath = "/metadata/annotations/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(markerAnnotation)
)

type workloadType struct {
	resource  metav1.GroupVersionResource
	newObject func() admittedObject
}

// admittedObject is the typed object of an admission request.
type admittedObject interface {
	metav1.Object
	GetObjectKind() schema.ObjectKind
}

type jsonPatchOperation struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

// readAdmissionReview returns the request of a well-formed admission.k8s.io/v1
// AdmissionReview. Otherwise it writes an error response and returns nil.
func readAdmissionReview(w http.ResponseWriter, r *http.Request) *admissionv1.AdmissionRequest {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return nil
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		http.Error(w, "content type must be application/json", http.StatusUnsupportedMediaType)
		return nil
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAdmissionReviewSize))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return nil
		}
		slog.Warn("[Admission] Failed to read request body", "error", err)
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return nil
	}

	var review admissionv1.AdmissionReview
	if err := json.Unmarshal(body, &review); err != nil {
		slog.Warn("[Admission] Failed to decode AdmissionReview", "error", err)
		http.Error(w, "failed to decode AdmissionReview", http.StatusBadRequest)
		return nil
	}
	if review.APIVersion != admissionv1.SchemeGroupVersion.String() || review.Kind != "AdmissionReview" ||
		review.Request == nil || review.Request.UID == "" {
		slog.Warn("[Admission] Rejecting malformed AdmissionReview", "apiVersion", review.APIVersion, "kind", review.Kind)
		http.Error(w, "expected an admission.k8s.io/v1 AdmissionReview with a request UID", http.StatusBadRequest)
		return nil
	}
	return review.Request
}

// writeAdmissionResponse writes a new AdmissionReview with response for the
// request uid. Nothing of the request is echoed.
func writeAdmissionResponse(w http.ResponseWriter, uid types.UID, response *admissionv1.AdmissionResponse) {
	response.UID = uid
	data, err := json.Marshal(admissionv1.AdmissionReview{
		TypeMeta: metav1.TypeMeta{APIVersion: admissionv1.SchemeGroupVersion.String(), Kind: "AdmissionReview"},
		Response: response,
	})
	if err != nil {
		slog.Error("[Admission] Failed to encode AdmissionReview", "error", err)
		http.Error(w, "failed to encode response", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write(data); err != nil {
		slog.Warn("[Admission] Failed to write AdmissionReview", "error", err)
	}
}

// validateCreate checks that request admits the CREATE of an object of kind
// through resource in a namespace the webhook serves, and decodes the object
// into obj. A request that fails the validation must not have any effect.
func validateCreate(request *admissionv1.AdmissionRequest, kind metav1.GroupVersionKind, resource metav1.GroupVersionResource, obj admittedObject) error {
	if request.Kind != kind {
		return fmt.Errorf("unexpected kind %q", request.Kind.String())
	}
	if request.Resource != resource || request.SubResource != "" {
		return fmt.Errorf("unexpected resource %q, subresource %q", request.Resource.String(), request.SubResource)
	}
	if request.Operation != admissionv1.Create {
		return fmt.Errorf("unexpected operation %q", request.Operation)
	}
	if request.Namespace == "" || isExcludedNamespace(request.Namespace) {
		return fmt.Errorf("namespace %q is not served", request.Namespace)
	}
	if len(request.Object.Raw) == 0 {
		return errors.New("request has no object")
	}
	if len(request.OldObject.Raw) != 0 {
		return errors.New("CREATE request has an old object")
	}

	if err := json.Unmarshal(request.Object.Raw, obj); err != nil {
		return fmt.Errorf("decode %s: %w", kind.Kind, err)
	}
	if gvk := obj.GetObjectKind().GroupVersionKind(); !gvk.Empty() &&
		(gvk.Group != kind.Group || gvk.Version != kind.Version || gvk.Kind != kind.Kind) {
		return fmt.Errorf("object kind %q does not match the request kind", gvk.String())
	}
	if obj.GetNamespace() != "" && obj.GetNamespace() != request.Namespace {
		return fmt.Errorf("object namespace %q does not match the request namespace", obj.GetNamespace())
	}
	switch {
	case obj.GetName() != "":
		if obj.GetName() != request.Name {
			return fmt.Errorf("object name %q does not match the request name %q", obj.GetName(), request.Name)
		}
	case request.Name != "":
		return fmt.Errorf("object has no name, but the request name is %q", request.Name)
	case obj.GetGenerateName() == "":
		return errors.New("object has neither name nor generateName")
	}
	return nil
}

// isDryRun reports whether the admitted object will not be persisted. Options
// that cannot be decoded count as dry-run.
func isDryRun(request *admissionv1.AdmissionRequest) bool {
	if request.DryRun != nil && *request.DryRun {
		return true
	}
	if len(request.Options.Raw) == 0 {
		return false
	}
	var options metav1.CreateOptions
	if err := json.Unmarshal(request.Options.Raw, &options); err != nil {
		return true
	}
	return len(options.DryRun) > 0
}

func (h *WebhookHandler) handleMutate(w http.ResponseWriter, r *http.Request) {
	request := readAdmissionReview(w, r)
	if request == nil {
		return
	}
	h.reconciler.admissionReached()

	slog.Info("Received admission request",
		"uid", request.UID,
		"kind", request.Kind.Kind,
		"namespace", request.Namespace,
		"name", request.Name,
		"operation", request.Operation)

	writeAdmissionResponse(w, request.UID, h.mutateService(request))
}

func (h *WebhookHandler) mutateService(request *admissionv1.AdmissionRequest) *admissionv1.AdmissionResponse {
	var service corev1.Service
	if err := validateCreate(request, serviceKind, serviceResource, &service); err != nil {
		slog.Warn("[Admission] Ignoring invalid Service admission request", "error", err, "uid", request.UID)
		return &admissionv1.AdmissionResponse{Allowed: true}
	}
	namespace, name := request.Namespace, request.Name
	dryRun := isDryRun(request)

	// Skip if clusterIP is already set explicitly
	if service.Spec.ClusterIP != "" && service.Spec.ClusterIP != corev1.ClusterIPNone {
		if h.keepsMarker(request, &service, dryRun) {
			slog.Info("Service was reinvoked with the clusterIP assigned by the webhook, skipping",
				"name", name, "namespace", namespace, "clusterIP", service.Spec.ClusterIP)
			return &admissionv1.AdmissionResponse{Allowed: true}
		}
		slog.Info("Service already has clusterIP, skipping",
			"name", name, "namespace", namespace, "clusterIP", service.Spec.ClusterIP)
		return markerResponse(&service, nil, "")
	}

	// Skip headless services (check both singular and plural fields)
	if service.Spec.ClusterIP == corev1.ClusterIPNone || containsNone(service.Spec.ClusterIPs) {
		slog.Info("Service is headless, skipping", "name", name, "namespace", namespace)
		return markerResponse(&service, nil, "")
	}

	// Skip non-ClusterIP service types (ExternalName has no clusterIP)
	if service.Spec.Type == corev1.ServiceTypeExternalName {
		slog.Info("Service is ExternalName, skipping", "name", name, "namespace", namespace)
		return markerResponse(&service, nil, "")
	}

	// Determine target OS by inspecting persisted workloads and pods that match the Service selector
	targetOS, evidence := h.detectTargetOS(namespace, service.Spec.Selector)
	slog.Info("Detected target OS", "os", targetOS, "evidence", evidence, "name", name, "namespace", namespace)

	// Serialize with concurrent admissions to prevent duplicate IP allocation.
	h.allocator.mu.Lock()

	usedIPs, err := h.getUsedClusterIPs()
	if err != nil {
		h.allocator.mu.Unlock()
		slog.Error("Failed to list existing services", "error", err)
		return &admissionv1.AdmissionResponse{
			Allowed: false,
			Result: &metav1.Status{
				Message: fmt.Sprintf("failed to list existing services: %v", err),
			},
		}
	}

	// Include IPs allocated by concurrent in-flight admissions not yet persisted.
	// A dry-run Service is never persisted, so it must leave the reservations untouched.
	if !dryRun {
		h.allocator.cleanupExpiredInFlight()
	}
	for ip := range h.allocator.inFlight {
		usedIPs[ip] = true
	}

	ip, err := h.allocator.AllocateIP(targetOS, usedIPs)
	if err != nil {
		h.allocator.mu.Unlock()
		slog.Error("Failed to allocate IP", "error", err, "os", targetOS, "name", name, "namespace", namespace)
		return &admissionv1.AdmissionResponse{
			Allowed: false,
			Result: &metav1.Status{
				Message: fmt.Sprintf("failed to allocate ClusterIP for %s service: %v", targetOS, err),
			},
		}
	}

	if !dryRun {
		h.allocator.markInFlight(ip)
	}
	h.allocator.mu.Unlock()

	slog.Info("Allocating ClusterIP", "name", name, "namespace", namespace, "os", targetOS, "clusterIP", ip)

	ops := []jsonPatchOperation{{Op: "add", Path: "/spec/clusterIP", Value: ip}}
	return markerResponse(&service, ops, h.issueMarker(request, &service, ip, evidence, dryRun))
}

// markerResponse returns an allowing response that applies ops and sets the
// marker annotation to marker. If marker is empty, the annotation is removed:
// only the webhook may issue a marker, so a client-supplied one is never kept.
func markerResponse(service *corev1.Service, ops []jsonPatchOperation, marker string) *admissionv1.AdmissionResponse {
	response := &admissionv1.AdmissionResponse{Allowed: true}

	current, present := service.Annotations[markerAnnotation]
	switch {
	case marker != "" && service.Annotations == nil:
		ops = append(ops, jsonPatchOperation{Op: "add", Path: "/metadata/annotations", Value: map[string]string{markerAnnotation: marker}})
	case marker != "":
		ops = append(ops, jsonPatchOperation{Op: "add", Path: markerPatchPath, Value: marker})
	case present:
		ops = append(ops, jsonPatchOperation{Op: "remove", Path: markerPatchPath})
	}
	// The client-supplied value is not kept unless it is the issued marker itself.
	if present && (marker == "" || current != marker) {
		slog.Warn("[Admission] Removed client-supplied marker annotation",
			"name", service.Name, "namespace", service.Namespace, "annotation", markerAnnotation)
		response.Warnings = []string{markerRemovedWarning}
	}
	if len(ops) == 0 {
		return response
	}

	patch, err := json.Marshal(ops)
	if err != nil {
		slog.Error("[Admission] Failed to encode JSON patch", "error", err)
		return &admissionv1.AdmissionResponse{
			Allowed: false,
			Result:  &metav1.Status{Message: fmt.Sprintf("failed to encode patch: %v", err)},
		}
	}
	patchType := admissionv1.PatchTypeJSONPatch
	response.PatchType = &patchType
	response.Patch = patch
	return response
}

// issueMarker returns the marker of a Service whose clusterIP was defaulted to
// the Linux subnet because no persisted workload or pod revealed its target OS.
// It returns "" if no marker may be issued.
func (h *WebhookHandler) issueMarker(request *admissionv1.AdmissionRequest, service *corev1.Service, clusterIP string, evidence, dryRun bool) string {
	if h.markers == nil || dryRun || evidence || request.Name == "" || len(service.Spec.Selector) == 0 || !h.markers.canIssue() {
		return ""
	}
	marker, err := h.markers.signer.sign(request.Namespace, request.Name, clusterIP, service.Spec.Selector, h.markers.now())
	if err != nil {
		slog.Warn("[Marker] Failed to issue marker", "error", err, "name", request.Name, "namespace", request.Namespace)
		return ""
	}
	return marker
}

// keepsMarker reports whether a Service with a clusterIP carries a marker that
// the webhook issued for exactly this Service moments ago, i.e. whether the
// kube-apiserver reinvoked the webhook after another plugin changed the Service.
func (h *WebhookHandler) keepsMarker(request *admissionv1.AdmissionRequest, service *corev1.Service, dryRun bool) bool {
	value, ok := service.Annotations[markerAnnotation]
	if !ok || h.markers == nil || dryRun || request.Name == "" {
		return false
	}
	issuedAt, err := verifyMarker(value, h.markers.admissionKeys(context.Background()),
		request.Namespace, request.Name, service.Spec.ClusterIP, service.Spec.Selector)
	if err != nil {
		return false
	}
	age := h.markers.now().Sub(issuedAt)
	return age >= -markerReinvocationAge && age <= markerReinvocationAge
}

func (h *WebhookHandler) handleMutateWorkload(w http.ResponseWriter, r *http.Request) {
	request := readAdmissionReview(w, r)
	if request == nil {
		return
	}
	h.reconciler.admissionReached()

	slog.Info("Received workload admission request",
		"uid", request.UID,
		"kind", request.Kind.Kind,
		"namespace", request.Namespace,
		"name", request.Name,
		"operation", request.Operation)

	h.admitWorkload(request)
	writeAdmissionResponse(w, request.UID, &admissionv1.AdmissionResponse{Allowed: true})
}

// admitWorkload triggers the reconciliation of the namespace of a valid,
// non-dry-run workload CREATE and reports whether it did. Nothing of the request
// but its namespace is used: the reconciler only acts on persisted objects.
func (h *WebhookHandler) admitWorkload(request *admissionv1.AdmissionRequest) bool {
	workload, ok := workloadTypes[request.Kind]
	if !ok {
		slog.Warn("[Admission] Ignoring workload admission request of unexpected kind",
			"kind", request.Kind.String(), "uid", request.UID)
		return false
	}
	if err := validateCreate(request, request.Kind, workload.resource, workload.newObject()); err != nil {
		slog.Warn("[Admission] Ignoring invalid workload admission request", "error", err, "uid", request.UID)
		return false
	}
	if isDryRun(request) {
		slog.Info("[Admission] Ignoring dry-run workload admission request",
			"kind", request.Kind.Kind, "name", request.Name, "namespace", request.Namespace)
		return false
	}
	if h.reconciler == nil {
		return false
	}

	h.reconciler.trigger(request.Namespace)
	return true
}
