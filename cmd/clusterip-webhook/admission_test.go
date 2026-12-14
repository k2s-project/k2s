// SPDX-FileCopyrightText: © 2026 The K2s Authors
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing/iotest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionv1 "k8s.io/api/admission/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// dryRunOptions are the options of a CREATE with kubectl --dry-run=server.
const dryRunOptions = `{"kind":"CreateOptions","apiVersion":"meta.k8s.io/v1","dryRun":["All"]}`

var _ = Describe("admission requests", func() {
	windows := map[string]string{nodeOSKey: "windows"}
	linux := map[string]string{nodeOSKey: "linux"}
	sel := map[string]string{"app": "web"}
	dnsPods := map[string]string{"k8s-app": "kube-dns"}

	var f *clusterFixture

	BeforeEach(func() {
		f = newClusterFixture()
	})

	Describe("envelope", func() {
		DescribeTable("rejects a malformed request at both endpoints before it has any effect",
			func(method, contentType string, body func(endpoint string) io.Reader, status int) {
				for endpoint, handle := range admissionEndpoints(f.handler) {
					recorder := serve(handle, method, contentType, body(endpoint))

					Expect(recorder.Code).To(Equal(status), endpoint)
					Expect(recorder.Header().Get("Content-Type")).To(HavePrefix("text/plain"), endpoint)
					if status == http.StatusMethodNotAllowed {
						Expect(recorder.Header().Get("Allow")).To(Equal(http.MethodPost), endpoint)
					}
				}

				Expect(f.clientset.Actions()).To(BeEmpty())
				Expect(f.drainQueue()).To(BeEmpty())
				Expect(inFlightIPs(f.handler.allocator)).To(BeEmpty())
			},
			Entry("sent with GET", http.MethodGet, "application/json", reviewBody(nil), http.StatusMethodNotAllowed),
			Entry("sent with PUT", http.MethodPut, "application/json", reviewBody(nil), http.StatusMethodNotAllowed),
			Entry("without content type", http.MethodPost, "", reviewBody(nil), http.StatusUnsupportedMediaType),
			Entry("of content type text/plain", http.MethodPost, "text/plain", reviewBody(nil), http.StatusUnsupportedMediaType),
			Entry("of content type application/json-patch+json", http.MethodPost, "application/json-patch+json", reviewBody(nil),
				http.StatusUnsupportedMediaType),
			Entry("with a malformed content type", http.MethodPost, "application/json; charset", reviewBody(nil),
				http.StatusUnsupportedMediaType),
			Entry("larger than 7 MiB", http.MethodPost, "application/json", paddedBody(maxAdmissionReviewSize+1),
				http.StatusRequestEntityTooLarge),
			Entry("whose body cannot be read", http.MethodPost, "application/json", failingBody, http.StatusBadRequest),
			Entry("that is not JSON", http.MethodPost, "application/json", rawBody("{"), http.StatusBadRequest),
			Entry("that is null", http.MethodPost, "application/json", rawBody("null"), http.StatusBadRequest),
			Entry("of admission.k8s.io/v1beta1", http.MethodPost, "application/json", reviewBody(func(review *admissionv1.AdmissionReview) {
				review.APIVersion = "admission.k8s.io/v1beta1"
			}), http.StatusBadRequest),
			Entry("without apiVersion", http.MethodPost, "application/json", reviewBody(func(review *admissionv1.AdmissionReview) {
				review.APIVersion = ""
			}), http.StatusBadRequest),
			Entry("of another kind", http.MethodPost, "application/json", reviewBody(func(review *admissionv1.AdmissionReview) {
				review.Kind = "ConversionReview"
			}), http.StatusBadRequest),
			Entry("without request", http.MethodPost, "application/json", reviewBody(func(review *admissionv1.AdmissionReview) {
				review.Request = nil
			}), http.StatusBadRequest),
			Entry("without request UID", http.MethodPost, "application/json", reviewBody(func(review *admissionv1.AdmissionReview) {
				review.Request.UID = ""
			}), http.StatusBadRequest),
		)

		It("accepts a request of exactly 7 MiB", func() {
			for endpoint, handle := range admissionEndpoints(f.handler) {
				recorder := serve(handle, http.MethodPost, "application/json", paddedBody(maxAdmissionReviewSize)(endpoint))

				Expect(recorder.Code).To(Equal(http.StatusOK), endpoint)
			}

			Expect(inFlightIPs(f.handler.allocator)).To(Equal([]string{"172.21.0.50"}))
			Expect(f.drainQueue()).To(Equal([]reconcileKey{{namespace: "default"}}))
		})

		It("answers with a new AdmissionReview that carries only the response for the request UID", func() {
			service := serviceReview(false)
			service.Request.UID = "service-request"
			Expect(clusterIPOf(postReview(f.handler.handleMutate, service))).To(Equal("172.21.0.50"))

			workload := workloadReview(false)
			workload.Request.UID = "workload-request"
			recorder := serve(f.handler.handleMutateWorkload, http.MethodPost, "application/json; charset=utf-8",
				bytes.NewReader(encodeReview(workload)))

			Expect(recorder.Code).To(Equal(http.StatusOK))
			Expect(recorder.Header().Get("Content-Type")).To(Equal("application/json"))
			Expect(recorder.Body.String()).To(MatchJSON(
				`{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","response":{"uid":"workload-request","allowed":true}}`))
			Expect(f.drainQueue()).To(Equal([]reconcileKey{{namespace: "default"}}))
		})
	})

	Describe("of a Service", func() {
		DescribeTable("ignores an invalid request",
			func(change func(*admissionv1.AdmissionRequest)) {
				review := serviceReview(false)
				change(review.Request)

				Expect(postReview(f.handler.handleMutate, review)).To(Equal(&admissionv1.AdmissionResponse{UID: "test", Allowed: true}))
				Expect(f.clientset.Actions()).To(BeEmpty())
				Expect(inFlightIPs(f.handler.allocator)).To(BeEmpty())
				Expect(f.drainQueue()).To(BeEmpty())
			},
			invalidCreateEntries(),
		)

		It("defaults a Service without backends to the Linux subnet and issues a marker for exactly this Service", func() {
			svc := newService("team-a", "web", sel)

			response := f.admit(svc)

			Expect(patchPaths(response)).To(Equal([]string{"/spec/clusterIP", "/metadata/annotations"}))
			Expect(response.Warnings).To(BeEmpty())
			admitted := applyPatch(svc, response)
			Expect(admitted.Spec.ClusterIP).To(Equal("172.21.0.50"))
			Expect(admitted.Annotations).To(HaveLen(1))
			issuedAt, err := verifyMarker(admitted.Annotations[markerAnnotation], map[string]ed25519.PublicKey{f.signer.id: f.signer.pub},
				"team-a", "web", "172.21.0.50", sel)
			Expect(err).NotTo(HaveOccurred())
			Expect(issuedAt).To(BeTemporally("==", fixtureStart))
			Expect(inFlightIPs(f.handler.allocator)).To(Equal([]string{"172.21.0.50"}))
			Expect(f.writes()).To(BeEmpty())
		})

		It("adds the marker next to the other annotations of a Service", func() {
			svc := newService("team-a", "web", sel)
			svc.Annotations = map[string]string{"example.com/team": "a"}

			response := f.admit(svc)

			Expect(patchPaths(response)).To(Equal([]string{"/spec/clusterIP", "/metadata/annotations/clusterip.k2s.io~1defaulted-ip"}))
			admitted := applyPatch(svc, response)
			Expect(admitted.Annotations).To(HaveLen(2))
			Expect(admitted.Annotations).To(HaveKeyWithValue("example.com/team", "a"))
			Expect(admitted.Annotations).To(HaveKey(markerAnnotation))
		})

		DescribeTable("assigns a clusterIP without a marker",
			func(prepare func(svc *corev1.Service), ip string) {
				svc := newService("team-a", "web", sel)
				prepare(svc)

				response := f.admit(svc)

				Expect(patchOperations(response)).To(Equal([]jsonPatchOperation{{Op: "add", Path: "/spec/clusterIP", Value: ip}}))
				Expect(response.Warnings).To(BeEmpty())
				Expect(inFlightIPs(f.handler.allocator)).To(Equal([]string{ip}))
				Expect(f.writes()).To(BeEmpty())
			},
			Entry("for a Windows Deployment", func(*corev1.Service) {
				f.add(newDeployment("team-a", "backend", sel, windows, f.clock.Now()))
			}, "172.21.1.50"),
			Entry("for a Linux Deployment", func(*corev1.Service) {
				f.add(newDeployment("team-a", "backend", sel, linux, f.clock.Now()))
			}, "172.21.0.50"),
			Entry("for a pod on a Windows node", func(*corev1.Service) {
				f.add(newPod("team-a", "backend-1", sel, "win-1", nil))
			}, "172.21.1.50"),
			Entry("for a pod on a Linux node", func(*corev1.Service) {
				f.add(newPod("team-a", "backend-1", sel, "linux-1", nil))
			}, "172.21.0.50"),
			Entry("for a Service with generateName", func(svc *corev1.Service) {
				svc.Name, svc.GenerateName = "", "web-"
			}, "172.21.0.50"),
			Entry("for a Service without selector", func(svc *corev1.Service) {
				svc.Spec.Selector = nil
			}, "172.21.0.50"),
			Entry("while the own marker key is not published", func(*corev1.Service) {
				f.markers.setPublished(false)
			}, "172.21.0.50"),
		)

		DescribeTable("assigns a clusterIP without a marker or a reservation to a Service that is not persisted",
			func(change func(*admissionv1.AdmissionRequest)) {
				request := newReview(false, newService("team-a", "web", sel)).Request
				change(request)

				response := f.handler.mutateService(request)

				Expect(patchOperations(response)).To(Equal([]jsonPatchOperation{{Op: "add", Path: "/spec/clusterIP", Value: "172.21.0.50"}}))
				Expect(response.Warnings).To(BeEmpty())
				Expect(inFlightIPs(f.handler.allocator)).To(BeEmpty())
				Expect(f.writes()).To(BeEmpty())
			},
			Entry("in a dry run", func(request *admissionv1.AdmissionRequest) { request.DryRun = new(true) }),
			Entry("with dry-run options", withOptions(dryRunOptions)),
			Entry("with options that cannot be decoded", withOptions(`{"dryRun":"All"}`)),
		)

		Describe("with a client-supplied marker", func() {
			var svc *corev1.Service

			BeforeEach(func() {
				// The marker is valid, but the webhook issued it for another Service.
				marker, err := f.signer.sign("team-a", "web", "172.21.0.50", sel, f.clock.Now())
				Expect(err).NotTo(HaveOccurred())
				svc = newService("team-a", "api", sel)
				svc.Annotations = map[string]string{"example.com/team": "a", markerAnnotation: marker}
			})

			It("replaces it with the marker that the webhook issues", func() {
				response := f.admit(svc)

				Expect(patchPaths(response)).To(Equal([]string{"/spec/clusterIP", markerPatchPath}))
				Expect(response.Warnings).To(Equal([]string{markerRemovedWarning}))
				admitted := applyPatch(svc, response)
				Expect(admitted.Annotations).To(HaveKeyWithValue("example.com/team", "a"))
				_, err := verifyMarker(admitted.Annotations[markerAnnotation], map[string]ed25519.PublicKey{f.signer.id: f.signer.pub},
					"team-a", "api", "172.21.0.50", sel)
				Expect(err).NotTo(HaveOccurred())
				Expect(f.writes()).To(BeEmpty())
			})

			DescribeTable("removes it when the webhook issues no marker",
				func(prepare func(), dryRun bool, ip string) {
					prepare()

					response := f.handler.mutateService(newReview(dryRun, svc).Request)

					var expected []jsonPatchOperation
					if ip != "" {
						expected = append(expected, jsonPatchOperation{Op: "add", Path: "/spec/clusterIP", Value: ip})
					}
					expected = append(expected, jsonPatchOperation{Op: "remove", Path: markerPatchPath})
					Expect(patchOperations(response)).To(Equal(expected))
					Expect(response.Warnings).To(Equal([]string{markerRemovedWarning}))
					Expect(applyPatch(svc, response).Annotations).To(Equal(map[string]string{"example.com/team": "a"}))
					Expect(f.writes()).To(BeEmpty())
				},
				Entry("for an explicit clusterIP", func() { svc.Spec.ClusterIP = "172.21.0.60" }, false, ""),
				Entry("for the explicit clusterIP of the marker", func() { svc.Spec.ClusterIP = "172.21.0.50" }, false, ""),
				Entry("that is empty, for an explicit clusterIP", func() {
					svc.Spec.ClusterIP = "172.21.0.60"
					svc.Annotations[markerAnnotation] = ""
				}, false, ""),
				Entry("for a headless Service", func() { svc.Spec.ClusterIP = corev1.ClusterIPNone }, false, ""),
				Entry("for a Service with headless clusterIPs", func() { svc.Spec.ClusterIPs = []string{corev1.ClusterIPNone} }, false, ""),
				Entry("for an ExternalName Service", func() {
					svc.Spec.Type, svc.Spec.ExternalName = corev1.ServiceTypeExternalName, "example.com"
				}, false, ""),
				Entry("for a Windows Deployment", func() {
					f.add(newDeployment("team-a", "web", sel, windows, f.clock.Now()))
				}, false, "172.21.1.50"),
				Entry("for a pod on a Linux node", func() {
					f.add(newPod("team-a", "web-1", sel, "linux-1", nil))
				}, false, "172.21.0.50"),
				Entry("in a dry run", func() {}, true, "172.21.0.50"),
				Entry("for a Service with generateName", func() { svc.Name, svc.GenerateName = "", "api-" }, false, "172.21.0.50"),
				Entry("for a Service without selector", func() { svc.Spec.Selector = nil }, false, "172.21.0.50"),
				Entry("while the own marker key is not published", func() { f.markers.setPublished(false) }, false, "172.21.0.50"),
			)
		})

		Describe("on reinvocation", func() {
			var admitted *corev1.Service

			BeforeEach(func() {
				svc := newService("team-a", "web", sel)
				svc.Annotations = map[string]string{"example.com/team": "a"}
				admitted = applyPatch(svc, f.admit(svc))
				Expect(admitted.Annotations).To(HaveKey(markerAnnotation))
			})

			DescribeTable("keeps the marker that the webhook issued for the Service moments ago",
				func(elapsed time.Duration) {
					f.clock.Advance(elapsed)
					f.clientset.ClearActions()

					Expect(f.handler.mutateService(newReview(false, admitted).Request)).To(Equal(&admissionv1.AdmissionResponse{Allowed: true}))
					Expect(f.writes()).To(BeEmpty())
				},
				Entry("at once", time.Duration(0)),
				Entry("10 seconds later", 10*time.Second),
				Entry("30 seconds later", 30*time.Second),
				Entry("30 seconds before its issue time", -30*time.Second),
			)

			It("keeps the marker that another published replica issued", func() {
				other := f.newInstance(true)
				svc := newService("team-a", "api", sel)
				reinvoked := applyPatch(svc, other.admit(svc))
				Expect(reinvoked.Annotations).To(HaveKey(markerAnnotation))
				f.clientset.ClearActions()

				Expect(f.handler.mutateService(newReview(false, reinvoked).Request)).To(Equal(&admissionv1.AdmissionResponse{Allowed: true}))
				Expect(f.writes()).To(BeEmpty())
			})

			DescribeTable("removes a marker that does not prove that the webhook defaulted the Service moments ago",
				func(change func(svc *corev1.Service), dryRun bool) {
					change(admitted)
					f.clientset.ClearActions()

					response := f.handler.mutateService(newReview(dryRun, admitted).Request)

					Expect(patchOperations(response)).To(Equal([]jsonPatchOperation{{Op: "remove", Path: markerPatchPath}}))
					Expect(response.Warnings).To(Equal([]string{markerRemovedWarning}))
					Expect(applyPatch(admitted, response).Annotations).To(Equal(map[string]string{"example.com/team": "a"}))
					Expect(f.writes()).To(BeEmpty())
				},
				Entry("31 seconds later", func(*corev1.Service) { f.clock.Advance(31 * time.Second) }, false),
				Entry("31 seconds before its issue time", func(*corev1.Service) { f.clock.Advance(-31 * time.Second) }, false),
				Entry("for another clusterIP", func(svc *corev1.Service) { svc.Spec.ClusterIP = "172.21.0.51" }, false),
				Entry("for another selector", func(svc *corev1.Service) { svc.Spec.Selector = map[string]string{"app": "other"} }, false),
				Entry("for another name", func(svc *corev1.Service) { svc.Name = "other" }, false),
				Entry("for another namespace", func(svc *corev1.Service) { svc.Namespace = "team-b" }, false),
				Entry("for a Service with generateName", func(svc *corev1.Service) { svc.Name, svc.GenerateName = "", "web-" }, false),
				Entry("in a dry run", func(*corev1.Service) {}, true),
				Entry("with a forged signature", func(svc *corev1.Service) {
					svc.Annotations[markerAnnotation] = forgeSignature(svc.Annotations[markerAnnotation])
				}, false),
				Entry("of an unpublished key", func(svc *corev1.Service) {
					marker, err := f.newInstance(false).signer.sign(svc.Namespace, svc.Name, svc.Spec.ClusterIP, svc.Spec.Selector, f.clock.Now())
					Expect(err).NotTo(HaveOccurred())
					svc.Annotations[markerAnnotation] = marker
				}, false),
				Entry("of another format version", func(svc *corev1.Service) {
					svc.Annotations[markerAnnotation] = "v2" + strings.TrimPrefix(svc.Annotations[markerAnnotation], markerVersion)
				}, false),
				Entry("that is malformed", func(svc *corev1.Service) { svc.Annotations[markerAnnotation] = "garbage" }, false),
				Entry("that is empty", func(svc *corev1.Service) { svc.Annotations[markerAnnotation] = "" }, false),
			)
		})
	})

	Describe("of a workload", func() {
		DescribeTable("schedules a pass for the namespace of a CREATE and uses nothing else of the request",
			func(object func() admittedObject) {
				review := newReview(false, object())

				Expect(postReview(f.handler.handleMutateWorkload, review)).To(Equal(&admissionv1.AdmissionResponse{UID: "test", Allowed: true}))
				Expect(f.drainQueue()).To(Equal([]reconcileKey{{namespace: "team-a"}}))
				Expect(f.clientset.Actions()).To(BeEmpty())
			},
			Entry("of a Deployment", func() admittedObject {
				return newDeployment("team-a", "web", sel, windows, time.Time{})
			}),
			Entry("of a StatefulSet", func() admittedObject {
				return &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "team-a"}}
			}),
			Entry("of a DaemonSet", func() admittedObject {
				return &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "team-a"}}
			}),
			Entry("of a Deployment with generateName", func() admittedObject {
				deployment := newDeployment("team-a", "", sel, windows, time.Time{})
				deployment.GenerateName = "web-"
				return deployment
			}),
		)

		DescribeTable("ignores a request",
			func(change func(*admissionv1.AdmissionRequest)) {
				review := newReview(false, newDeployment("team-a", "web", sel, windows, time.Time{}))
				change(review.Request)

				Expect(f.handler.admitWorkload(review.Request)).To(BeFalse())
				Expect(postReview(f.handler.handleMutateWorkload, review)).To(Equal(&admissionv1.AdmissionResponse{UID: "test", Allowed: true}))
				Expect(f.drainQueue()).To(BeEmpty())
				Expect(f.clientset.Actions()).To(BeEmpty())
			},
			append(invalidCreateEntries(),
				Entry("of a ReplicaSet", func(request *admissionv1.AdmissionRequest) {
					request.Kind.Kind, request.Resource.Resource = "ReplicaSet", "replicasets"
				}),
				Entry("of a Job", func(request *admissionv1.AdmissionRequest) {
					request.Kind = metav1.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"}
					request.Resource = metav1.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}
				}),
				Entry("of a Service", func(request *admissionv1.AdmissionRequest) {
					request.Kind, request.Resource = serviceKind, serviceResource
				}),
				Entry("of a Deployment through the statefulsets resource", func(request *admissionv1.AdmissionRequest) {
					request.Resource.Resource = "statefulsets"
				}),
				Entry("in a dry run", func(request *admissionv1.AdmissionRequest) { request.DryRun = new(true) }),
				Entry("with dry-run options", withOptions(dryRunOptions)),
				Entry("with options that cannot be decoded", withOptions(`{"dryRun":"All"}`)),
			),
		)

		It("ignores the forged kube-dns workload of the reported exploit and leaves kube-dns untouched", func() {
			dns := newService("kube-system", "kube-dns", dnsPods)
			dns.Spec.ClusterIP = "172.21.0.10"
			f.resign(dns, f.clock.Now())
			f.persist(dns)
			f.add(newPod("kube-system", "coredns-1", dnsPods, "win-1", windows))
			before := f.services()
			f.clientset.ClearActions()

			forged := newReview(false, newDeployment("kube-system", "coredns", dnsPods, windows, time.Time{}))
			Expect(postReview(f.handler.handleMutateWorkload, forged)).To(Equal(&admissionv1.AdmissionResponse{UID: "test", Allowed: true}))

			Expect(f.drainQueue()).To(BeEmpty())
			Expect(f.clientset.Actions()).To(BeEmpty())
			Expect(f.services()).To(Equal(before))
		})

		It("is not driven by concurrent forged, dry-run and unpersisted workload requests", func() {
			f.defaultedService("team-a", "web", sel)
			dns := newService("kube-system", "kube-dns", dnsPods)
			dns.Spec.ClusterIP = "172.21.0.10"
			f.resign(dns, f.clock.Now())
			f.persist(dns)
			f.clock.Advance(20 * time.Second)
			before := f.services()
			f.clientset.ClearActions()

			reviews := []*admissionv1.AdmissionReview{
				newReview(false, newDeployment("kube-system", "coredns", dnsPods, windows, time.Time{})),
				newReview(true, newDeployment("team-a", "web", sel, windows, time.Time{})),
				newReview(false, newDeployment("team-a", "web", sel, windows, time.Time{})),
			}
			var wg sync.WaitGroup
			for range 10 {
				for _, review := range reviews {
					wg.Go(func() {
						defer GinkgoRecover()
						Expect(postReview(f.handler.handleMutateWorkload, review)).To(Equal(&admissionv1.AdmissionResponse{UID: "test", Allowed: true}))
					})
				}
			}
			wg.Wait()

			// Only the namespace of the valid request is scheduled, and only once.
			Expect(f.reconciler.queue.Len()).To(Equal(1))
			f.runPasses()
			Expect(f.writes()).To(BeEmpty())
			Expect(f.services()).To(Equal(before))
			// Nothing of the requests was retained: the next Service of the selector is defaulted to Linux.
			Expect(clusterIPOf(f.admit(newService("team-a", "api", sel)))).To(Equal("172.21.0.51"))
		})
	})

	Describe("with reconciliation disabled", func() {
		var handler *WebhookHandler

		BeforeEach(func() {
			allocator, err := NewIPAllocator(defaultLinuxSubnet, defaultWindowsSubnet, defaultReservedIPs)
			Expect(err).NotTo(HaveOccurred())
			// main() wires neither markers nor a reconciler if --reconcile-window is 0.
			handler = &WebhookHandler{clientset: f.clientset, allocator: allocator}
		})

		It("assigns clusterIPs without markers", func() {
			response := handler.mutateService(newReview(false, newService("team-a", "web", sel)).Request)

			Expect(patchOperations(response)).To(Equal([]jsonPatchOperation{{Op: "add", Path: "/spec/clusterIP", Value: "172.21.0.50"}}))
			Expect(response.Warnings).To(BeEmpty())
		})

		It("removes every marker, even one that the webhook just issued", func() {
			svc := newService("team-a", "web", sel)
			admitted := applyPatch(svc, f.admit(svc))

			response := handler.mutateService(newReview(false, admitted).Request)

			Expect(patchOperations(response)).To(Equal([]jsonPatchOperation{{Op: "remove", Path: markerPatchPath}}))
			Expect(response.Warnings).To(Equal([]string{markerRemovedWarning}))
		})

		It("ignores workload requests", func() {
			review := newReview(false, newDeployment("team-a", "web", sel, windows, time.Time{}))

			Expect(handler.admitWorkload(review.Request)).To(BeFalse())
			Expect(postReview(handler.handleMutateWorkload, review)).To(Equal(&admissionv1.AdmissionResponse{UID: "test", Allowed: true}))
			Expect(f.drainQueue()).To(BeEmpty())
			Expect(f.writes()).To(BeEmpty())
		})
	})
})

// admissionEndpoints returns the handlers of the admission endpoints by path.
func admissionEndpoints(handler *WebhookHandler) map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"/mutate":          handler.handleMutate,
		"/mutate-workload": handler.handleMutateWorkload,
	}
}

// serve passes a request with body to handle and records the answer.
func serve(handle http.HandlerFunc, method, contentType string, body io.Reader) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, "/", body)
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	recorder := httptest.NewRecorder()
	handle(recorder, request)
	return recorder
}

// postReview posts review to handle as the kube-apiserver does and returns the
// response. The answer must be a new AdmissionReview that carries nothing but
// the response for the UID of the request.
func postReview(handle http.HandlerFunc, review *admissionv1.AdmissionReview) *admissionv1.AdmissionResponse {
	GinkgoHelper()

	recorder := serve(handle, http.MethodPost, "application/json", bytes.NewReader(encodeReview(review)))
	Expect(recorder.Code).To(Equal(http.StatusOK))
	Expect(recorder.Header().Get("Content-Type")).To(Equal("application/json"))

	var document map[string]json.RawMessage
	Expect(json.Unmarshal(recorder.Body.Bytes(), &document)).To(Succeed())
	Expect(slices.Sorted(maps.Keys(document))).To(Equal([]string{"apiVersion", "kind", "response"}))
	var answer admissionv1.AdmissionReview
	Expect(json.Unmarshal(recorder.Body.Bytes(), &answer)).To(Succeed())
	Expect(answer.APIVersion).To(Equal("admission.k8s.io/v1"))
	Expect(answer.Kind).To(Equal("AdmissionReview"))
	Expect(answer.Response.UID).To(Equal(review.Request.UID))
	return answer.Response
}

func encodeReview(review *admissionv1.AdmissionReview) []byte {
	GinkgoHelper()

	body, err := json.Marshal(review)
	Expect(err).NotTo(HaveOccurred())
	return body
}

// reviewBody returns the body with the request of admissionRequests for an
// endpoint after change.
func reviewBody(change func(*admissionv1.AdmissionReview)) func(endpoint string) io.Reader {
	return func(endpoint string) io.Reader {
		GinkgoHelper()

		review := admissionRequests()[endpoint]
		if change != nil {
			change(review)
		}
		return bytes.NewReader(encodeReview(review))
	}
}

// paddedBody returns the body with the request of admissionRequests for an
// endpoint, padded with whitespace to size bytes.
func paddedBody(size int) func(endpoint string) io.Reader {
	return func(endpoint string) io.Reader {
		GinkgoHelper()

		body := encodeReview(admissionRequests()[endpoint])
		Expect(len(body)).To(BeNumerically("<=", size))
		return bytes.NewReader(append(body, bytes.Repeat([]byte(" "), size-len(body))...))
	}
}

func rawBody(body string) func(endpoint string) io.Reader {
	return func(string) io.Reader { return strings.NewReader(body) }
}

// failingBody is a body whose read fails, as when the connection breaks.
func failingBody(string) io.Reader {
	return iotest.ErrReader(errors.New("connection reset"))
}

// invalidCreateEntries change the request of a valid CREATE so that it is
// invalid. The kube-apiserver never sends such a request to the webhook.
func invalidCreateEntries() []TableEntry {
	return []TableEntry{
		Entry("of another version of the kind", func(request *admissionv1.AdmissionRequest) { request.Kind.Version = "v2" }),
		Entry("of another resource", func(request *admissionv1.AdmissionRequest) { request.Resource.Resource = "endpoints" }),
		Entry("of a subresource", func(request *admissionv1.AdmissionRequest) { request.SubResource = "status" }),
		Entry("of an UPDATE", func(request *admissionv1.AdmissionRequest) {
			request.Operation, request.OldObject = admissionv1.Update, request.Object
		}),
		Entry("of a DELETE", func(request *admissionv1.AdmissionRequest) { request.Operation = admissionv1.Delete }),
		Entry("without namespace", func(request *admissionv1.AdmissionRequest) { request.Namespace = "" }),
		Entry("in kube-system", inNamespace("kube-system")),
		Entry("in k2s-webhook", inNamespace("k2s-webhook")),
		Entry("that claims kube-system for its object", func(request *admissionv1.AdmissionRequest) { request.Namespace = "kube-system" }),
		Entry("whose object is in another namespace", changeObject(func(object map[string]any) {
			metadataOf(object)["namespace"] = "team-b"
		})),
		Entry("whose object is in kube-system", changeObject(func(object map[string]any) {
			metadataOf(object)["namespace"] = "kube-system"
		})),
		Entry("without object", func(request *admissionv1.AdmissionRequest) { request.Object = runtime.RawExtension{} }),
		Entry("with an old object", func(request *admissionv1.AdmissionRequest) { request.OldObject = request.Object }),
		Entry("whose object is not a JSON object", func(request *admissionv1.AdmissionRequest) {
			request.Object = runtime.RawExtension{Raw: []byte(`"not an object"`)}
		}),
		Entry("whose object is of another kind", changeObject(func(object map[string]any) { object["kind"] = "ConfigMap" })),
		Entry("whose object is of another API group", changeObject(func(object map[string]any) { object["apiVersion"] = "example.com/v1" })),
		Entry("whose object has another name", changeObject(func(object map[string]any) { metadataOf(object)["name"] = "other" })),
		Entry("without name for a named object", func(request *admissionv1.AdmissionRequest) { request.Name = "" }),
		Entry("with a name for an object with generateName", changeObject(func(object map[string]any) {
			metadata := metadataOf(object)
			delete(metadata, "name")
			metadata["generateName"] = "web-"
		})),
		Entry("for an object with neither name nor generateName", func(request *admissionv1.AdmissionRequest) {
			request.Name = ""
			changeObject(func(object map[string]any) { delete(metadataOf(object), "name") })(request)
		}),
		Entry("whose object has a malformed spec", changeObject(func(object map[string]any) { object["spec"] = "malformed" })),
	}
}

// changeObject returns a change of a request that edits its object as JSON.
func changeObject(edit func(object map[string]any)) func(*admissionv1.AdmissionRequest) {
	return func(request *admissionv1.AdmissionRequest) {
		GinkgoHelper()

		var object map[string]any
		Expect(json.Unmarshal(request.Object.Raw, &object)).To(Succeed())
		edit(object)
		raw, err := json.Marshal(object)
		Expect(err).NotTo(HaveOccurred())
		request.Object = runtime.RawExtension{Raw: raw}
	}
}

func metadataOf(object map[string]any) map[string]any {
	GinkgoHelper()

	metadata, ok := object["metadata"].(map[string]any)
	Expect(ok).To(BeTrue(), "the object has no metadata")
	return metadata
}

// inNamespace returns a change of a request that moves it and its object to namespace.
func inNamespace(namespace string) func(*admissionv1.AdmissionRequest) {
	moveObject := changeObject(func(object map[string]any) { metadataOf(object)["namespace"] = namespace })
	return func(request *admissionv1.AdmissionRequest) {
		request.Namespace = namespace
		moveObject(request)
	}
}

func withOptions(options string) func(*admissionv1.AdmissionRequest) {
	return func(request *admissionv1.AdmissionRequest) {
		request.Options = runtime.RawExtension{Raw: []byte(options)}
	}
}

// inFlightIPs returns the addresses that allocator reserved for admitted Services.
func inFlightIPs(allocator *IPAllocator) []string {
	allocator.mu.Lock()
	defer allocator.mu.Unlock()
	return slices.Sorted(maps.Keys(allocator.inFlight))
}
