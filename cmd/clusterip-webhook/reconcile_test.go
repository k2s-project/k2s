// SPDX-FileCopyrightText: © 2026 The K2s Authors
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/kubernetes/fake"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	k8stesting "k8s.io/client-go/testing"
)

var _ = Describe("Service reconciliation", func() {
	windowsNodes := map[string]string{nodeOSKey: "windows"}
	linuxNodes := map[string]string{nodeOSKey: "linux"}

	It("moves a defaulted Service of Windows workloads to the Windows subnet and preserves its fields", func() {
		f := newClusterFixture()
		original := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "web",
				Namespace:   "team-a",
				Labels:      map[string]string{"app.kubernetes.io/name": "web"},
				Annotations: map[string]string{"example.com/owner": "team-a"},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "example.com/v1", Kind: "App", Name: "web", UID: "owner", Controller: new(true),
				}},
			},
			Spec: corev1.ServiceSpec{
				Type:     corev1.ServiceTypeNodePort,
				Selector: map[string]string{"app": "web"},
				Ports: []corev1.ServicePort{{
					Name: "http", Protocol: corev1.ProtocolTCP, AppProtocol: new("http"),
					Port: 80, TargetPort: intstr.FromInt32(8080), NodePort: 30080,
				}},
				ExternalIPs:              []string{"192.0.2.10"},
				SessionAffinity:          corev1.ServiceAffinityClientIP,
				SessionAffinityConfig:    &corev1.SessionAffinityConfig{ClientIP: &corev1.ClientIPConfig{TimeoutSeconds: new(int32(600))}},
				ExternalTrafficPolicy:    corev1.ServiceExternalTrafficPolicyLocal,
				InternalTrafficPolicy:    new(corev1.ServiceInternalTrafficPolicyLocal),
				PublishNotReadyAddresses: true,
				IPFamilies:               []corev1.IPFamily{corev1.IPv4Protocol},
				IPFamilyPolicy:           new(corev1.IPFamilyPolicySingleStack),
				TrafficDistribution:      new(corev1.ServiceTrafficDistributionPreferClose),
			},
		}

		response := f.admit(original)
		Expect(patchPaths(response)).To(Equal([]string{"/spec/clusterIP", markerPatchPath}))
		admitted := applyPatch(original, response)
		Expect(admitted.Spec.ClusterIP).To(Equal("172.21.0.50"))
		// The kube-apiserver sets fields that the replacement must not repeat.
		admitted.Generation = 1
		admitted.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "kubectl", Operation: metav1.ManagedFieldsOperationUpdate}}
		admitted.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Test"}}
		persisted := f.persist(admitted)

		f.clock.Advance(20 * time.Second)
		f.addWindowsBackends("team-a", map[string]string{"app": "web"})
		Expect(f.handler.admitWorkload(workloadRequest("team-a", "web", map[string]string{"app": "web"}, windowsNodes))).To(BeTrue())
		f.clock.Advance(10 * time.Second)
		f.runPasses()

		Expect(f.deleted()).To(Equal([]deleteRecord{{
			namespace:     "team-a",
			name:          "web",
			preconditions: &metav1.Preconditions{UID: new(persisted.UID), ResourceVersion: new("1")},
		}}))
		created := f.created()
		Expect(created).To(HaveLen(1))
		Expect(created[0].fieldManager).To(Equal(webhookFieldManager))
		replacement := created[0].service
		Expect(replacement.ObjectMeta).To(Equal(original.ObjectMeta))
		Expect(replacement.Spec).To(Equal(original.Spec))
		Expect(replacement.Status).To(BeZero())

		// The admission of the replacement finds the Windows workload, so it
		// issues no marker and the Service is never recreated again.
		response = f.admit(replacement)
		Expect(patchPaths(response)).To(Equal([]string{"/spec/clusterIP"}))
		Expect(clusterIPOf(response)).To(Equal("172.21.1.50"))
		f.clientset.ClearActions()
		f.reconciler.trigger("team-a")
		f.runPasses()
		Expect(f.writes()).To(BeEmpty())
	})

	It("recreates the Service of the scenario that the following specs vary", func() {
		f := newClusterFixture()
		svc := f.windowsScenario()

		f.runPasses()

		Expect(f.deleted()).To(HaveLen(1))
		Expect(f.created()).To(HaveLen(1))
		Expect(f.created()[0].service.Name).To(Equal(svc.Name))
	})

	DescribeTable("never recreates a Service that is not provably defaulted for only Windows workloads",
		func(prepare func(f *clusterFixture, svc *corev1.Service)) {
			f := newClusterFixture()
			svc := f.windowsScenario()
			prepare(f, svc)
			before := f.services()
			f.clientset.ClearActions()

			f.reconciler.trigger("team-a")
			f.reconciler.trigger("team-b")
			f.runPasses()

			Expect(f.deleted()).To(BeEmpty())
			Expect(f.created()).To(BeEmpty())
			Expect(f.writes()).To(BeEmpty())
			Expect(f.services()).To(Equal(before))
		},
		Entry("with a finalizer", func(f *clusterFixture, svc *corev1.Service) {
			svc.Finalizers = []string{"example.com/protect"}
			f.updateService(svc)
		}),
		Entry("that is being deleted", func(f *clusterFixture, svc *corev1.Service) {
			svc.DeletionTimestamp = new(metav1.NewTime(f.clock.Now()))
			f.updateService(svc)
		}),
		Entry("of type LoadBalancer", func(f *clusterFixture, svc *corev1.Service) {
			svc.Spec.Type = corev1.ServiceTypeLoadBalancer
			f.updateService(svc)
		}),
		Entry("of type ExternalName", func(f *clusterFixture, svc *corev1.Service) {
			svc.Spec.Type = corev1.ServiceTypeExternalName
			svc.Spec.ExternalName = "web.example.com"
			f.updateService(svc)
		}),
		Entry("that is headless", func(f *clusterFixture, svc *corev1.Service) {
			svc.Spec.ClusterIP, svc.Spec.ClusterIPs = corev1.ClusterIPNone, []string{corev1.ClusterIPNone}
			f.resign(svc, svc.CreationTimestamp.Time)
			f.updateService(svc)
		}),
		Entry("without selector", func(f *clusterFixture, svc *corev1.Service) {
			svc.Spec.Selector = nil
			f.updateService(svc)
		}),
		Entry("without marker", func(f *clusterFixture, svc *corev1.Service) {
			delete(svc.Annotations, markerAnnotation)
			f.updateService(svc)
		}),
		Entry("with a forged signature", func(f *clusterFixture, svc *corev1.Service) {
			svc.Annotations[markerAnnotation] = forgeSignature(svc.Annotations[markerAnnotation])
			f.updateService(svc)
		}),
		Entry("with the marker of a Service of another name", func(f *clusterFixture, svc *corev1.Service) {
			copied := svc.DeepCopy()
			copied.Name = "web-copy"
			f.replaceService(svc, copied)
		}),
		Entry("with the marker of a Service in another namespace", func(f *clusterFixture, svc *corev1.Service) {
			copied := svc.DeepCopy()
			copied.Namespace = "team-b"
			f.replaceService(svc, copied)
			f.addWindowsBackends("team-b", map[string]string{"app": "web"})
		}),
		Entry("whose selector changed", func(f *clusterFixture, svc *corev1.Service) {
			svc.Spec.Selector = map[string]string{"app": "web", "tier": "frontend"}
			f.updateService(svc)
		}),
		Entry("whose clusterIP changed", func(f *clusterFixture, svc *corev1.Service) {
			svc.Spec.ClusterIP, svc.Spec.ClusterIPs = "172.21.0.99", []string{"172.21.0.99"}
			f.updateService(svc)
		}),
		Entry("that is dual-stack", func(f *clusterFixture, svc *corev1.Service) {
			svc.Spec.ClusterIPs = append(svc.Spec.ClusterIPs, "fd00::50")
			f.updateService(svc)
		}),
		Entry("whose clusterIPs do not match its clusterIP", func(f *clusterFixture, svc *corev1.Service) {
			svc.Spec.ClusterIPs = []string{"172.21.0.99"}
			f.updateService(svc)
		}),
		Entry("with a clusterIP of the Windows subnet", func(f *clusterFixture, svc *corev1.Service) {
			svc.Spec.ClusterIP, svc.Spec.ClusterIPs = "172.21.1.50", []string{"172.21.1.50"}
			f.resign(svc, svc.CreationTimestamp.Time)
			f.updateService(svc)
		}),
		Entry("that a Linux workload backs as well", func(f *clusterFixture, _ *corev1.Service) {
			f.add(newDeployment("team-a", "web-linux", map[string]string{"app": "web"}, linuxNodes, f.clock.Now()))
		}),
		Entry("that a workload without OS nodeSelector backs as well", func(f *clusterFixture, _ *corev1.Service) {
			f.add(newDeployment("team-a", "web-any", map[string]string{"app": "web"}, nil, f.clock.Now()))
		}),
		Entry("with a pod on a Linux node", func(f *clusterFixture, _ *corev1.Service) {
			f.add(newPod("team-a", "web-linux", map[string]string{"app": "web"}, "linux-1", nil))
		}),
		Entry("with a pending pod that may run on Linux", func(f *clusterFixture, _ *corev1.Service) {
			f.add(newPod("team-a", "web-any", map[string]string{"app": "web"}, "", nil))
		}),
		Entry("with a pod on an unknown node", func(f *clusterFixture, _ *corev1.Service) {
			f.add(newPod("team-a", "web-lost", map[string]string{"app": "web"}, "unknown", windowsNodes))
		}),
		Entry("whose Windows workload is gone", func(f *clusterFixture, svc *corev1.Service) {
			Expect(f.clientset.Tracker().Delete(deploymentsResource, svc.Namespace, "web")).To(Succeed())
		}),
		Entry("whose Windows workload is being deleted", func(f *clusterFixture, svc *corev1.Service) {
			f.updateDeployment(svc.Namespace, "web", func(d *appsv1.Deployment) {
				d.DeletionTimestamp = new(metav1.NewTime(f.clock.Now()))
			})
		}),
		Entry("whose Windows workload is much older", func(f *clusterFixture, svc *corev1.Service) {
			f.updateDeployment(svc.Namespace, "web", func(d *appsv1.Deployment) {
				d.CreationTimestamp = metav1.NewTime(svc.CreationTimestamp.Add(-10 * time.Minute))
			})
		}),
		Entry("that is older than the reconcile window", func(f *clusterFixture, _ *corev1.Service) {
			f.clock.Advance(defaultReconcileWindow)
		}),
		Entry("whose marker was issued long before its creation", func(f *clusterFixture, svc *corev1.Service) {
			f.resign(svc, svc.CreationTimestamp.Add(-2*time.Minute))
			f.updateService(svc)
		}),
		Entry("that was recreated with the marker of its predecessor", func(f *clusterFixture, svc *corev1.Service) {
			f.clock.Advance(2 * time.Minute)
			successor := svc.DeepCopy()
			successor.UID = "successor"
			successor.CreationTimestamp = metav1.NewTime(f.clock.Now())
			f.replaceService(svc, successor)
		}),
		Entry("that a client recreated in time with the marker of its predecessor and its clusterIP",
			func(f *clusterFixture, svc *corev1.Service) {
				f.recreateWithMarker(svc, managedFieldsEntry("helm", metav1.ManagedFieldsOperationUpdate,
					`{"f:spec":{"f:clusterIP":{},"f:selector":{}}}`))
			}),
		Entry("that a client recreated in time with the marker of its predecessor and its clusterIPs",
			func(f *clusterFixture, svc *corev1.Service) {
				f.recreateWithMarker(svc, managedFieldsEntry("example-operator", metav1.ManagedFieldsOperationUpdate,
					`{"f:spec":{"f:clusterIPs":{},"f:selector":{}}}`))
			}),
		Entry("that a client recreated in time with the marker of its predecessor, its clusterIP and clusterIPs",
			func(f *clusterFixture, svc *corev1.Service) {
				f.recreateWithMarker(svc, managedFieldsEntry("kubectl-replace", metav1.ManagedFieldsOperationUpdate,
					`{"f:metadata":{"f:annotations":{".":{},"f:`+markerAnnotation+`":{}}},`+
						`"f:spec":{"f:clusterIP":{},"f:clusterIPs":{},"f:selector":{}}}`))
			}),
		Entry("whose clusterIP a server-side apply requested", func(f *clusterFixture, svc *corev1.Service) {
			svc.ManagedFields = append(svc.ManagedFields, managedFieldsEntry("kubectl", metav1.ManagedFieldsOperationApply,
				`{"f:spec":{"f:clusterIP":{},"f:selector":{}}}`))
			f.updateService(svc)
		}),
		Entry("whose managed fields cannot be decoded", func(f *clusterFixture, svc *corev1.Service) {
			svc.ManagedFields = []metav1.ManagedFieldsEntry{
				managedFieldsEntry("kubectl", metav1.ManagedFieldsOperationUpdate, `{"f:spec":{"f:selector":{}}`),
			}
			f.updateService(svc)
		}),
		Entry("whose managed spec fields cannot be decoded", func(f *clusterFixture, svc *corev1.Service) {
			svc.ManagedFields = []metav1.ManagedFieldsEntry{
				managedFieldsEntry("kubectl", metav1.ManagedFieldsOperationUpdate, `{"f:spec":["f:clusterIP"]}`),
			}
			f.updateService(svc)
		}),
		Entry("with the marker of an untrusted key", func(f *clusterFixture, svc *corev1.Service) {
			untrusted, err := newMarkerSigner()
			Expect(err).NotTo(HaveOccurred())
			svc.Annotations[markerAnnotation], err = untrusted.sign(svc.Namespace, svc.Name, svc.Spec.ClusterIP, svc.Spec.Selector, svc.CreationTimestamp.Time)
			Expect(err).NotTo(HaveOccurred())
			f.updateService(svc)
		}),
	)

	DescribeTable("recreates a Service whose clusterIP no client requested",
		func(prepare func(f *clusterFixture, svc *corev1.Service)) {
			f := newClusterFixture()
			svc := f.windowsScenario()
			prepare(f, svc)

			f.runPasses()

			Expect(f.dryRuns()).To(HaveLen(1))
			Expect(f.deleted()).To(HaveLen(1))
			Expect(f.created()).To(HaveLen(1))
			Expect(f.created()[0].service.Name).To(Equal(svc.Name))
		},
		Entry("whose managed fields own only other fields", func(f *clusterFixture, svc *corev1.Service) {
			svc.ManagedFields = []metav1.ManagedFieldsEntry{
				{Manager: "kubectl", Operation: metav1.ManagedFieldsOperationUpdate},
				managedFieldsEntry("kubectl-client-side-apply", metav1.ManagedFieldsOperationUpdate,
					`{"f:metadata":{"f:annotations":{".":{},"f:`+markerAnnotation+`":{}}},"f:spec":{"f:internalTrafficPolicy":{},`+
						`"f:ipFamilies":{},"f:ipFamilyPolicy":{},"f:ports":{".":{},"k:{\"port\":80,\"protocol\":\"TCP\"}":{".":{},`+
						`"f:port":{},"f:protocol":{},"f:targetPort":{}}},"f:selector":{},"f:sessionAffinity":{},"f:type":{}}}`),
				managedFieldsEntry("example-controller", metav1.ManagedFieldsOperationApply,
					`{"f:metadata":{"f:labels":{"f:app.kubernetes.io/name":{}}}}`),
			}
			f.updateService(svc)
		}),
		Entry("that a client recreated in time with the marker of its predecessor but without its clusterIP",
			func(f *clusterFixture, svc *corev1.Service) {
				f.recreateWithMarker(svc, managedFieldsEntry("kubectl-create", metav1.ManagedFieldsOperationUpdate,
					`{"f:spec":{"f:ports":{},"f:selector":{}}}`))
			}),
	)

	It("leaves a Service whose clusterIP a client requested unchanged and logs its field manager", func() {
		f := newClusterFixture()
		svc := f.windowsScenario()
		f.recreateWithMarker(svc, managedFieldsEntry("kubectl-replace", metav1.ManagedFieldsOperationUpdate,
			`{"f:spec":{"f:clusterIP":{},"f:clusterIPs":{}}}`))
		before := f.services()
		logs := captureLogs()
		f.clientset.ClearActions()

		f.runPasses()

		Expect(f.dryRuns()).To(BeEmpty())
		Expect(f.deleted()).To(BeEmpty())
		Expect(f.created()).To(BeEmpty())
		Expect(f.writes()).To(BeEmpty())
		Expect(f.services()).To(Equal(before))
		records := logs.records("[Reconcile] Ignoring Service whose clusterIP was requested explicitly")
		Expect(records).NotTo(BeEmpty())
		for _, record := range records {
			Expect(record).To(HaveKeyWithValue(slog.LevelKey, "WARN"))
			Expect(record).To(HaveKeyWithValue("manager", "kubectl-replace"))
			Expect(record).To(HaveKeyWithValue("operation", string(metav1.ManagedFieldsOperationUpdate)))
			Expect(record).To(HaveKeyWithValue("namespace", svc.Namespace))
			Expect(record).To(HaveKeyWithValue("name", svc.Name))
		}
	})

	It("never reconciles kube-system, even for a forged kube-dns workload", func() {
		f := newClusterFixture()
		dnsPods := map[string]string{"k8s-app": "kube-dns"}
		dns := newService("kube-system", "kube-dns", dnsPods)
		dns.Spec.ClusterIP = "172.21.0.50"
		f.resign(dns, f.clock.Now())
		f.persist(dns)
		f.clock.Advance(20 * time.Second)
		f.add(newDeployment("kube-system", "coredns", dnsPods, windowsNodes, f.clock.Now()),
			newPod("kube-system", "coredns-1", dnsPods, "win-1", windowsNodes))
		f.clientset.ClearActions()

		Expect(f.handler.admitWorkload(workloadRequest("kube-system", "coredns", dnsPods, windowsNodes))).To(BeFalse())
		f.reconciler.trigger("kube-system")
		Expect(f.reconciler.queue.Len()).To(BeZero())
		f.reconciler.reconcileNamespace("kube-system")
		Expect(f.clientset.Actions()).To(BeEmpty())

		f.reconciler.sweep()
		Expect(f.reconciler.queue.Len()).To(BeZero())
		Expect(f.writes()).To(BeEmpty())
		Expect(f.services()).To(HaveKey("kube-system/kube-dns"))
	})

	It("ignores the nodeSelector of a forged request for a persisted Linux workload", func() {
		f := newClusterFixture()
		f.defaultedService("team-a", "web", map[string]string{"app": "web"})
		f.clock.Advance(20 * time.Second)
		f.add(newDeployment("team-a", "web", map[string]string{"app": "web"}, linuxNodes, f.clock.Now()),
			newPod("team-a", "web-1", map[string]string{"app": "web"}, "linux-1", linuxNodes))

		Expect(f.handler.admitWorkload(workloadRequest("team-a", "web", map[string]string{"app": "web"}, windowsNodes))).To(BeTrue())
		f.runPasses()

		Expect(f.deleted()).To(BeEmpty())
		Expect(f.created()).To(BeEmpty())
	})

	It("ignores a forged Windows workload that was never persisted", func() {
		f := newClusterFixture()
		f.defaultedService("team-a", "web", map[string]string{"app": "web"})
		f.clock.Advance(20 * time.Second)

		Expect(f.handler.admitWorkload(workloadRequest("team-a", "web", map[string]string{"app": "web"}, windowsNodes))).To(BeTrue())
		f.runPasses()

		Expect(f.deleted()).To(BeEmpty())
		Expect(f.created()).To(BeEmpty())
	})

	It("assigns clusterIPs from persisted state only, whatever forged or dry-run requests preceded", func() {
		f := newClusterFixture()
		for _, dryRun := range []bool{false, true} {
			forged := newReview(dryRun, newDeployment("team-a", "web", map[string]string{"app": "web"}, windowsNodes, time.Time{}))
			f.handler.admitWorkload(forged.Request)
			f.handler.mutateService(newReview(true, newService("team-a", "web", map[string]string{"app": "web"})).Request)
		}

		response := f.admit(newService("team-a", "web", map[string]string{"app": "web"}))
		Expect(clusterIPOf(response)).To(Equal("172.21.0.50"))
		Expect(patchPaths(response)).To(Equal([]string{"/spec/clusterIP", "/metadata/annotations"}))

		f.add(newDeployment("team-a", "api", map[string]string{"app": "api"}, windowsNodes, f.clock.Now()))
		f.handler.admitWorkload(workloadRequest("team-a", "api", map[string]string{"app": "api"}, linuxNodes))
		response = f.admit(newService("team-a", "api", map[string]string{"app": "api"}))
		Expect(clusterIPOf(response)).To(Equal("172.21.1.50"))
		Expect(patchPaths(response)).To(Equal([]string{"/spec/clusterIP"}))
	})

	DescribeTable("does not recreate a Service that changes before its delete",
		func(change func(f *clusterFixture, svc *corev1.Service)) {
			f := newClusterFixture()
			svc := f.windowsScenario()
			var once sync.Once
			f.clientset.PrependReactor("delete", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
				once.Do(func() { change(f, svc) })
				return false, nil, nil
			})

			f.runPasses()

			Expect(f.deleted()).To(BeEmpty())
			Expect(f.created()).To(BeEmpty())
		},
		Entry("by an update", func(f *clusterFixture, svc *corev1.Service) {
			svc.Labels = map[string]string{"changed": "true"}
			f.updateService(svc)
		}),
		Entry("by a delete", func(f *clusterFixture, svc *corev1.Service) {
			Expect(f.clientset.Tracker().Delete(servicesResource, svc.Namespace, svc.Name)).To(Succeed())
		}),
		Entry("by a recreate", func(f *clusterFixture, svc *corev1.Service) {
			successor := svc.DeepCopy()
			successor.UID = "successor"
			f.replaceService(svc, successor)
		}),
	)

	DescribeTable("restores a Service whose replacement cannot be created",
		func(errs []error, message, level string, restored bool) {
			f := newClusterFixture()
			svc := f.windowsScenario()
			logs := captureLogs()
			f.failCreates(errs...)

			f.runPasses()

			Expect(f.deleted()).To(HaveLen(1))
			Expect(f.createAttempts()).To(HaveLen(2))
			record := logs.record(message)
			expectOutcome(record, level, restored)
			Expect(record["error"]).To(ContainSubstring("denied"))
			if !restored {
				Expect(f.created()).To(BeEmpty())
				return
			}
			created := f.created()
			Expect(created).To(HaveLen(1))
			Expect(created[0].service.Spec.ClusterIP).To(Equal(svc.Spec.ClusterIP))
			Expect(created[0].service.Spec.ClusterIPs).To(Equal(svc.Spec.ClusterIPs))
			Expect(created[0].service.Annotations).NotTo(HaveKey(markerAnnotation))
			Expect(f.services()).To(HaveKey("team-a/web"))
		},
		Entry("with its original clusterIP", []error{forbidden()},
			"[Reconcile] Restored Service with its original clusterIP", "WARN", true),
		Entry("unless the Service was created meanwhile", []error{forbidden(), alreadyExists()},
			"[Reconcile] Service was created concurrently, skipping the restore", "WARN", false),
		Entry("and reports a Service that cannot be restored", []error{forbidden(), forbidden()},
			"[Reconcile] Failed to restore Service, it must be recreated manually", "ERROR", false),
	)

	It("retries to create the replacement after a transient error", func() {
		f := newClusterFixture()
		f.windowsScenario()
		f.failCreates(k8serrors.NewServiceUnavailable("unavailable"))
		started := time.Now()

		f.runPasses()

		Expect(time.Since(started)).To(BeNumerically(">=", defaultRecreateBudget.retryDelay))
		Expect(f.createAttempts()).To(HaveLen(2))
		Expect(f.created()).To(HaveLen(1))
		Expect(f.created()[0].service.Spec.ClusterIP).To(BeEmpty())
	})

	It("does not restore a Service whose replacement another client created", func() {
		f := newClusterFixture()
		f.windowsScenario()
		f.failCreates(alreadyExists())

		f.runPasses()

		Expect(f.deleted()).To(HaveLen(1))
		Expect(f.createAttempts()).To(HaveLen(1))
		Expect(f.created()).To(BeEmpty())
	})

	It("recreates a Service once despite repeated triggers", func() {
		f := newClusterFixture()
		f.reconciler.passDelays = []time.Duration{0, 10 * time.Millisecond}
		f.windowsScenario()
		f.reconciler.start()
		for range 5 {
			Expect(f.handler.admitWorkload(workloadRequest("team-a", "web", map[string]string{"app": "web"}, windowsNodes))).To(BeTrue())
		}

		Eventually(f.created).WithTimeout(5 * time.Second).Should(HaveLen(1))
		Consistently(f.created).WithTimeout(200 * time.Millisecond).Should(HaveLen(1))
		Expect(f.deleted()).To(HaveLen(1))
	})

	It("recreates a Service once when two replicas reconcile it at the same time", func() {
		f := newClusterFixture()
		f.windowsScenario()
		other := f.newInstance(true)

		var wg sync.WaitGroup
		for _, instance := range []*webhookInstance{f.webhookInstance, other} {
			wg.Go(func() {
				defer GinkgoRecover()
				instance.reconciler.reconcileNamespace("team-a")
			})
		}
		wg.Wait()

		Expect(f.deleted()).To(HaveLen(1))
		Expect(f.created()).To(HaveLen(1))
	})

	It("schedules a pass for every namespace with a pending recreate at start-up", func() {
		f := newClusterFixture()
		logs := captureLogs()
		f.defaultedService("team-c", "web", map[string]string{"app": "web"})
		f.clock.Advance(10 * time.Minute)
		f.defaultedService("team-a", "web", map[string]string{"app": "web"})
		f.defaultedService("team-a", "api", map[string]string{"app": "api"})
		f.defaultedService("team-e", "web", map[string]string{"app": "web"})
		forged := f.defaultedService("team-b", "web", map[string]string{"app": "web"})
		forged.Annotations[markerAnnotation] = forgeSignature(forged.Annotations[markerAnnotation])
		f.updateService(forged)
		dns := newService("kube-system", "kube-dns", map[string]string{"k8s-app": "kube-dns"})
		dns.Spec.ClusterIP = "172.21.0.60"
		f.resign(dns, f.clock.Now())
		f.persist(dns)
		unmarked := newService("team-d", "web", map[string]string{"app": "web"})
		unmarked.Spec.ClusterIP = "172.21.0.61"
		f.persist(unmarked)
		f.recreateWithMarker(f.defaultedService("team-f", "web", map[string]string{"app": "web"}),
			managedFieldsEntry("kubectl-replace", metav1.ManagedFieldsOperationUpdate, `{"f:spec":{"f:clusterIP":{},"f:clusterIPs":{}}}`))
		f.clientset.ClearActions()

		f.reconciler.sweep()

		Expect(f.drainQueue()).To(Equal([]reconcileKey{{namespace: "team-a"}, {namespace: "team-e"}}))
		Expect(f.writes()).To(BeEmpty())
		Expect(logs.record("[Reconcile] Ignoring Service whose clusterIP was requested explicitly")).To(
			HaveKeyWithValue("namespace", "team-f"))
		Expect(logs.String()).To(ContainSubstring("Startup sweep completed"))
	})

	It("lets a successor finish the recreate that a terminated replica did not process", func() {
		f := newClusterFixture()
		f.windowsScenario()
		f.reconciler.shutdown(0)

		successor := f.newInstance(true)
		successor.reconciler.sweep()
		successor.runPasses()

		Expect(f.deleted()).To(HaveLen(1))
		Expect(f.created()).To(HaveLen(1))
	})

	It("no longer trusts the markers of a replica whose key was pruned", func() {
		f := newClusterFixture()
		f.windowsScenario()
		var successor *webhookInstance
		for range maxPublishedKeys {
			successor = f.newInstance(true)
		}
		Expect(f.publishedKeyIDs()).NotTo(ContainElement(f.signer.id))

		successor.reconciler.trigger("team-a")
		successor.runPasses()

		Expect(f.deleted()).To(BeEmpty())
		Expect(f.created()).To(BeEmpty())
	})

	It("trusts the markers of another replica only once its key is published", func() {
		f := newClusterFixture()
		svc := f.windowsScenario()
		other := f.newInstance(false)
		marker, err := other.signer.sign(svc.Namespace, svc.Name, svc.Spec.ClusterIP, svc.Spec.Selector, svc.CreationTimestamp.Time)
		Expect(err).NotTo(HaveOccurred())
		svc.Annotations[markerAnnotation] = marker
		f.updateService(svc)
		stored := f.services()["team-a/web"]

		Expect(f.reconciler.eligible(stored, f.markers.verificationKeys(context.Background()))).To(BeFalse())
		Expect(other.markers.publish(context.Background())).To(Succeed())
		Expect(f.reconciler.eligible(stored, f.markers.verificationKeys(context.Background()))).To(BeTrue())
	})

	It("stops issuing markers when its key is no longer published", func() {
		f := newClusterFixture()
		f.newInstance(true)
		entries, err := parseMarkerKeySet(f.currentConfig().Annotations[markerKeysAnnotation])
		Expect(err).NotTo(HaveOccurred())
		entries = slices.DeleteFunc(entries, func(entry markerKeyEntry) bool { return entry.ID == f.signer.id })
		value, err := formatMarkerKeySet(entries)
		Expect(err).NotTo(HaveOccurred())
		f.setKeySet(value)

		f.markers.verificationKeys(context.Background())

		Expect(f.markers.canIssue()).To(BeFalse())
		response := f.admit(newService("team-a", "web", map[string]string{"app": "web"}))
		Expect(patchPaths(response)).To(Equal([]string{"/spec/clusterIP"}))
	})

	Describe("dry-run of a recreate", func() {
		const skipped = "[Reconcile] Leaving Service unchanged, a dry-run create of its replacement failed"
		gr := servicesResource.GroupResource()
		servicesURL := "https://kube-apiserver/api/v1/namespaces/team-a/services?dryRun=All&fieldManager=" + webhookFieldManager

		DescribeTable("never deletes a Service whose replacement the kube-apiserver does not admit",
			func(err error) {
				f := newClusterFixture()
				svc := f.windowsScenario()
				before := f.services()
				logs := captureLogs()
				f.failDryRuns(err)

				f.runPasses()

				Expect(f.dryRuns()).To(HaveLen(1))
				Expect(f.serviceWrites()).To(BeEmpty())
				Expect(f.deleted()).To(BeEmpty())
				Expect(f.created()).To(BeEmpty())
				Expect(f.services()).To(Equal(before))
				record := logs.record(skipped)
				Expect(record).To(HaveKeyWithValue(slog.LevelKey, "WARN"))
				Expect(record).To(HaveKeyWithValue("namespace", svc.Namespace))
				Expect(record).To(HaveKeyWithValue("name", svc.Name))
				Expect(record).To(HaveKeyWithValue("clusterIP", svc.Spec.ClusterIP))
				Expect(record).To(HaveKeyWithValue("error", err.Error()))
				Expect(logs.records("[Reconcile] Recreated Service")).To(BeEmpty())
			},
			Entry("for an owner reference that blocks the deletion of an owner whose finalizers the webhook may not update",
				ownerReferenceDenial()),
			Entry("for an owner reference that blocks the deletion of an owner of an unknown kind",
				k8serrors.NewForbidden(gr, "web", errors.New("cannot set blockOwnerDeletion in this case because cannot find "+
					`RESTMapping for APIVersion example.com/v1 Kind App: no matches for kind "App" in version "example.com/v1"`))),
			Entry("for another admission plugin", forbidden()),
			Entry("for the webhook, which has no free IP", webhookDenial("clusterip.k2s.io", metav1.Status{
				Message: "failed to allocate ClusterIP for windows service: no free IPs in windows subnet (range 172.21.1.50 - 172.21.1.254)",
			})),
			Entry("for a webhook that reports that the Service exists",
				webhookDenial("deny.example.com", alreadyExists().(k8serrors.APIStatus).Status())),
			Entry("for a webhook that reports an exhausted quota",
				webhookDenial("deny.example.com", quotaExceeded().(k8serrors.APIStatus).Status())),
			Entry("for a policy", policyDenial(metav1.StatusReasonInvalid, http.StatusUnprocessableEntity,
				"Services must not block the deletion of their owner")),
			Entry("for a policy that reports an exhausted quota", policyDenial(metav1.StatusReasonForbidden, http.StatusForbidden,
				"exceeded quota: team-quota, requested: services=1, used: services=1, limited: services=1")),
			Entry("for a ResourceQuota whose usage is unknown",
				k8serrors.NewForbidden(gr, "web", errors.New("status unknown for quota: team-quota, resources: services"))),
			Entry("for a resource that no ResourceQuota covers",
				k8serrors.NewForbidden(gr, "web", errors.New("insufficient quota to consume: services"))),
			Entry("for a ResourceQuota that cannot be evaluated",
				k8serrors.NewForbidden(gr, "web", errors.New("failed quota: team-quota: no evaluator for services"))),
			Entry("for an exhausted quota of another Service", k8serrors.NewForbidden(gr, "api",
				errors.New("exceeded quota: team-quota, requested: services=1, used: services=1, limited: services=1"))),
			Entry("for another Service that exists", k8serrors.NewAlreadyExists(gr, "api")),
			Entry("for a Service that is being deleted", beingDeleted()),
			Entry("as invalid", k8serrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Service").GroupKind(), "web",
				field.ErrorList{field.Invalid(field.NewPath("spec", "clusterIPs").Index(0), "172.21.1.50",
					"failed to allocate IP 172.21.1.50: provided IP is not in the valid range. The range of valid IPs is 172.21.0.0/24")})),
			Entry("as a bad request", k8serrors.NewBadRequest("the server rejected our request for an unknown reason")),
			Entry("for an internal error", k8serrors.NewInternalError(errors.New("etcdserver: request timed out"))),
			Entry("while the kube-apiserver is unavailable", k8serrors.NewServiceUnavailable("unavailable")),
			Entry("while the kube-apiserver throttles requests",
				k8serrors.NewTooManyRequests("the server has received too many requests and has asked us to try again later", 1)),
			Entry("as unauthorized", k8serrors.NewUnauthorized("Unauthorized")),
			Entry("by the authorization", k8serrors.NewForbidden(gr, "", errors.New(`User "system:serviceaccount:k2s-webhook:clusterip-webhook" `+
				`cannot create resource "services" in API group "" in the namespace "team-a"`))),
			Entry("after a timeout", &url.Error{Op: "Post", URL: servicesURL, Err: context.DeadlineExceeded}),
			Entry("after a connection reset", &url.Error{Op: "Post", URL: servicesURL,
				Err: errors.New("read tcp 172.21.0.5:41234->172.21.0.1:443: read: connection reset by peer")}),
		)

		DescribeTable("checks an owner reference that blocks the deletion of its owner before the delete",
			func(permitted bool) {
				f := newClusterFixture()
				svc := f.windowsScenario()
				svc.OwnerReferences = []metav1.OwnerReference{{
					APIVersion: "example.com/v1", Kind: "App", Name: "web", UID: "owner",
					Controller: new(true), BlockOwnerDeletion: new(true),
				}}
				f.updateService(svc)
				before := f.services()
				logs := captureLogs()
				// The OwnerReferencesPermissionEnforcement admission plugin denies a
				// create, dry-run or not, of a Service with an owner reference that
				// blocks the deletion of its owner, unless the webhook may update the
				// finalizers of the owner.
				f.clientset.PrependReactor("create", "services", func(action k8stesting.Action) (bool, runtime.Object, error) {
					sent := action.(k8stesting.CreateAction).GetObject().(*corev1.Service)
					blocking := slices.ContainsFunc(sent.OwnerReferences, func(ref metav1.OwnerReference) bool {
						return ref.BlockOwnerDeletion != nil && *ref.BlockOwnerDeletion
					})
					if blocking && !permitted {
						return true, nil, ownerReferenceDenial()
					}
					return false, nil, nil
				})

				f.runPasses()

				dryRuns := f.dryRuns()
				Expect(dryRuns).To(HaveLen(1))
				Expect(dryRuns[0].GetObject()).To(HaveField("OwnerReferences", Equal(svc.OwnerReferences)))
				if !permitted {
					Expect(f.serviceWrites()).To(BeEmpty())
					Expect(f.services()).To(Equal(before))
					Expect(logs.record(skipped)).To(HaveKeyWithValue("error", ownerReferenceDenial().Error()))
					return
				}
				Expect(f.serviceWrites()).To(Equal([]string{"delete", "create"}))
				created := f.created()
				Expect(created).To(HaveLen(1))
				Expect(created[0].service.OwnerReferences).To(Equal(svc.OwnerReferences))
				Expect(f.services()).To(HaveKeyWithValue("team-a/web", HaveField("OwnerReferences", Equal(svc.OwnerReferences))))
				Expect(logs.records(skipped)).To(BeEmpty())
			},
			Entry("and recreates the Service if the webhook may update the finalizers of the owner", true),
			Entry("and leaves the Service unchanged if the webhook may not", false),
		)

		DescribeTable("deletes a Service only after a dry-run of its replacement",
			func(prepare func(f *clusterFixture)) {
				f := newClusterFixture()
				svc := f.windowsScenario()
				logs := captureLogs()
				prepare(f)

				f.runPasses()

				var requests []string
				for _, action := range f.clientset.Actions() {
					verb := action.GetVerb()
					if action.GetResource().Resource != "services" || verb == "get" || verb == "list" || verb == "watch" {
						continue
					}
					if isDryRunCreate(action) {
						verb = "dry-run " + verb
					}
					requests = append(requests, verb)
				}
				Expect(requests).To(Equal([]string{"dry-run create", "delete", "create"}))
				dryRun := f.dryRuns()[0]
				Expect(dryRun.GetNamespace()).To(Equal(svc.Namespace))
				Expect(dryRun.GetCreateOptions()).To(Equal(
					metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}, FieldManager: webhookFieldManager}))
				created := f.created()
				Expect(created).To(HaveLen(1))
				Expect(dryRun.GetObject()).To(Equal(created[0].service))
				Expect(f.deleted()).To(Equal([]deleteRecord{{
					namespace:     svc.Namespace,
					name:          svc.Name,
					preconditions: &metav1.Preconditions{UID: new(svc.UID), ResourceVersion: new(svc.ResourceVersion)},
				}}))
				Expect(logs.records(skipped)).To(BeEmpty())
				Expect(logs.records("[Reconcile] Recreated Service")).To(HaveLen(1))
			},
			Entry("that the kube-apiserver admits", func(f *clusterFixture) {
				f.clientset.PrependReactor("create", "services", func(action k8stesting.Action) (bool, runtime.Object, error) {
					if isDryRunCreate(action) {
						return true, action.(k8stesting.CreateAction).GetObject(), nil
					}
					return false, nil, nil
				})
			}),
			Entry("that fails only because the Service exists", func(*clusterFixture) {}),
			Entry("that fails only because the Service uses up a ResourceQuota of the namespace", func(f *clusterFixture) {
				f.failDryRuns(quotaExceeded())
			}),
		)

		It("requests no node ports, which the Service holds, but keeps them for the replacement", func() {
			f := newClusterFixture()
			svc := f.windowsScenario()
			svc.Spec.Type = corev1.ServiceTypeNodePort
			svc.Spec.Ports = []corev1.ServicePort{
				{Name: "http", Protocol: corev1.ProtocolTCP, Port: 80, TargetPort: intstr.FromInt32(8080), NodePort: 30080},
				{Name: "https", Protocol: corev1.ProtocolTCP, Port: 443, TargetPort: intstr.FromInt32(8443), NodePort: 30443},
			}
			f.updateService(svc)

			f.runPasses()

			created := f.created()
			Expect(created).To(HaveLen(1))
			Expect(created[0].service.Spec.Ports).To(Equal(svc.Spec.Ports))
			Expect(f.services()).To(HaveKeyWithValue("team-a/web", HaveField("Spec.Ports", Equal(svc.Spec.Ports))))
			dryRuns := f.dryRuns()
			Expect(dryRuns).To(HaveLen(1))
			expected := created[0].service.DeepCopy()
			for i := range expected.Spec.Ports {
				expected.Spec.Ports[i].NodePort = 0
			}
			Expect(dryRuns[0].GetObject()).To(Equal(expected))
		})

		DescribeTable("does not recreate a Service that changes during the dry-run",
			func(change func(f *clusterFixture, svc *corev1.Service) error, reason string) {
				f := newClusterFixture()
				svc := f.windowsScenario()
				logs := captureLogs()
				var once sync.Once
				var changeErr error
				f.clientset.PrependReactor("create", "services", func(action k8stesting.Action) (bool, runtime.Object, error) {
					if isDryRunCreate(action) {
						once.Do(func() { changeErr = change(f, svc) })
					}
					return false, nil, nil
				})

				f.runPasses()

				Expect(changeErr).NotTo(HaveOccurred())
				Expect(f.dryRuns()).To(HaveLen(1))
				Expect(f.serviceWrites()).To(Equal([]string{"delete"}))
				Expect(f.deleted()).To(BeEmpty())
				Expect(f.created()).To(BeEmpty())
				Expect(logs.record("[Reconcile] Service changed or was deleted concurrently, skipping")).To(
					HaveKeyWithValue("reason", ContainSubstring(reason)))
			},
			Entry("by an update", func(f *clusterFixture, svc *corev1.Service) error {
				updated := svc.DeepCopy()
				updated.Labels = map[string]string{"changed": "true"}
				updated.ResourceVersion = nextResourceVersion(svc.ResourceVersion)
				return f.clientset.Tracker().Update(servicesResource, updated, updated.Namespace)
			}, "precondition"),
			Entry("by a delete", func(f *clusterFixture, svc *corev1.Service) error {
				return f.clientset.Tracker().Delete(servicesResource, svc.Namespace, svc.Name)
			}, "not found"),
			Entry("by a recreate", func(f *clusterFixture, svc *corev1.Service) error {
				if err := f.clientset.Tracker().Delete(servicesResource, svc.Namespace, svc.Name); err != nil {
					return err
				}
				successor := svc.DeepCopy()
				successor.UID = "successor"
				return f.clientset.Tracker().Add(successor)
			}, "precondition"),
		)

		It("does not delete a Service once it is stopped during the dry-run", func() {
			f := newClusterFixture()
			f.windowsScenario()
			before := f.services()
			logs := captureLogs()
			f.clientset.PrependReactor("create", "services", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if isDryRunCreate(action) {
					f.reconciler.stop()
				}
				return false, nil, nil
			})

			f.runPasses()

			Expect(f.dryRuns()).To(HaveLen(1))
			Expect(f.serviceWrites()).To(BeEmpty())
			Expect(f.services()).To(Equal(before))
			Expect(logs.records(skipped)).To(BeEmpty())
		})

		It("lets a shutdown cancel a dry-run that hangs", func() {
			f := newClusterFixture()
			f.windowsScenario()
			before := f.services()
			logs := captureLogs()
			sent := make(chan struct{})
			var once sync.Once
			clientset := &deadlineClientset{Clientset: f.clientset, hangDryRuns: true, beforeCreate: func(*corev1.Service) {
				once.Do(func() { close(sent) })
			}}
			f.reconciler.clientset = clientset
			f.reconciler.start()
			Eventually(sent).Should(BeClosed())
			started := time.Now()

			f.reconciler.shutdown(reconcilerShutdownTimeout)

			Expect(time.Since(started)).To(BeNumerically("<", time.Second))
			Expect(f.reconciler.done).To(BeClosed())
			creates := clientset.recorded()
			Expect(creates).To(HaveLen(1))
			Expect(creates[0].dryRun).To(BeTrue())
			Expect(creates[0].left).To(BeNumerically("~", preflightTimeout, time.Second))
			Expect(creates[0].err).To(MatchError(context.Canceled))
			Expect(f.serviceWrites()).To(BeEmpty())
			Expect(f.services()).To(Equal(before))
			Expect(logs.records(skipped)).To(BeEmpty())
		})
	})

	Describe("retries of a recreate", func() {
		// budget shortens the critical section of a recreate so that the specs
		// can use it up.
		budget := recreateBudget{
			timeout:         time.Second,
			rollbackReserve: 400 * time.Millisecond,
			retryDelay:      10 * time.Millisecond,
			maxRetryDelay:   40 * time.Millisecond,
		}

		It("replaces a Service once a temporarily exhausted quota permits it", func() {
			f := newClusterFixture()
			f.reconciler.budget = budget
			f.windowsScenario()
			logs := captureLogs()
			f.failCreates(quotaExceeded(), quotaExceeded())

			f.runPasses()

			attempts := f.createAttempts()
			Expect(attempts).To(HaveLen(3))
			Expect(attempts).To(HaveEach(HaveField("Spec.ClusterIP", BeEmpty())))
			created := f.created()
			Expect(created).To(HaveLen(1))
			Expect(created[0].service.Spec.ClusterIP).To(BeEmpty())
			Expect(f.services()).To(HaveKey("team-a/web"))
			retries := logs.records("[Reconcile] Retrying to create Service")
			Expect(retries).To(HaveLen(2))
			Expect(retries).To(HaveEach(And(HaveKeyWithValue("step", "replace"), HaveKeyWithValue("namespace", "team-a"),
				HaveKeyWithValue("name", "web"), HaveKeyWithValue("error", ContainSubstring("exceeded quota")))))
			Expect(retries[0]).To(HaveKeyWithValue("retryIn", float64(budget.retryDelay)))
			Expect(retries[1]).To(HaveKeyWithValue("retryIn", float64(2*budget.retryDelay)))
			Expect(logs.records("[Reconcile] Recreated Service")).To(HaveLen(1))
			Expect(logs.records("[Reconcile] Failed to recreate Service, restoring its original clusterIP")).To(BeEmpty())
		})

		DescribeTable("restores a Service once a temporarily exhausted quota permits it",
			func(replaceErr error, restoreFailures int, minElapsed time.Duration) {
				f := newClusterFixture()
				f.reconciler.budget = budget
				svc := f.windowsScenario()
				logs := captureLogs()
				restores := 0
				f.onCreate(func(sent *corev1.Service) error {
					if sent.Spec.ClusterIP == "" {
						return replaceErr
					}
					restores++
					if restores <= restoreFailures {
						return quotaExceeded()
					}
					return nil
				})
				started := time.Now()

				f.runPasses()

				Expect(time.Since(started)).To(And(BeNumerically(">=", minElapsed), BeNumerically("<", budget.timeout)))
				Expect(restores).To(Equal(restoreFailures + 1))
				created := f.created()
				Expect(created).To(HaveLen(1))
				Expect(created[0].service.Spec.ClusterIP).To(Equal(svc.Spec.ClusterIP))
				Expect(created[0].service.Spec.ClusterIPs).To(Equal(svc.Spec.ClusterIPs))
				Expect(f.services()["team-a/web"].Spec.ClusterIP).To(Equal(svc.Spec.ClusterIP))
				Expect(logs.records("[Reconcile] Retrying to create Service")).To(
					ContainElement(HaveKeyWithValue("step", "restore")))
				record := logs.record("[Reconcile] Restored Service with its original clusterIP")
				expectOutcome(record, "WARN", true)
				Expect(record).To(HaveKeyWithValue("error", replaceErr.Error()))
			},
			Entry("after a rejected replacement", forbidden(), 2, time.Duration(0)),
			Entry("after the replacement used up its time", quotaExceeded(), 1,
				budget.timeout-budget.rollbackReserve-budget.maxRetryDelay),
		)

		It("gives up on a Service that a persistently exhausted quota keeps from being created", func() {
			f := newClusterFixture()
			f.reconciler.budget = budget
			f.windowsScenario()
			logs := captureLogs()
			var replaces, restores []time.Time
			f.onCreate(func(sent *corev1.Service) error {
				if sent.Spec.ClusterIP == "" {
					replaces = append(replaces, time.Now())
				} else {
					restores = append(restores, time.Now())
				}
				return quotaExceeded()
			})
			started := time.Now()

			f.runPasses()

			Expect(time.Since(started)).To(And(
				BeNumerically(">=", budget.timeout-budget.maxRetryDelay), BeNumerically("<", budget.timeout+time.Second)))
			Expect(len(replaces)).To(BeNumerically(">=", 3))
			Expect(len(restores)).To(BeNumerically(">=", 3))
			Expect(restores[0]).To(BeTemporally(">=", replaces[len(replaces)-1]))
			Expect(restores[0].Sub(started)).To(
				BeNumerically(">=", budget.timeout-budget.rollbackReserve-budget.maxRetryDelay))
			Expect(f.services()).NotTo(HaveKey("team-a/web"))
			Expect(f.created()).To(BeEmpty())
			Expect(f.serviceWrites()).To(Equal(
				append([]string{"delete"}, slices.Repeat([]string{"create"}, len(replaces)+len(restores))...)))
			record := logs.record("[Reconcile] Failed to restore Service, it must be recreated manually")
			expectOutcome(record, "ERROR", false)
			Expect(record).To(HaveKeyWithValue("error", ContainSubstring("exceeded quota")))
			Expect(record).To(HaveKeyWithValue("restoreError", ContainSubstring("exceeded quota")))
			retries := logs.records("[Reconcile] Retrying to create Service")
			Expect(retries).To(HaveEach(HaveKeyWithValue("retryIn", BeNumerically("<=", float64(budget.maxRetryDelay)))))
			Expect(retries).To(ContainElement(HaveKeyWithValue("retryIn", float64(budget.maxRetryDelay))))
		})

		DescribeTable("never changes a Service that another client creates with the same name",
			func(steps []createStep, rest error, message, level string) {
				f := newClusterFixture()
				f.reconciler.budget = budget
				svc := f.windowsScenario()
				logs := captureLogs()
				attempts := 0
				var takeOverErr error
				f.onCreate(func(*corev1.Service) error {
					attempts++
					if attempts > len(steps) {
						return rest
					}
					step := steps[attempts-1]
					if step.takeOver {
						takeOverErr = f.clientset.Tracker().Create(servicesResource, othersService(), "team-a")
					}
					return step.err
				})

				f.runPasses()

				Expect(takeOverErr).NotTo(HaveOccurred())
				Expect(f.services()).To(HaveKeyWithValue("team-a/web", othersService()))
				Expect(f.serviceWrites()).To(Equal(append([]string{"delete"}, slices.Repeat([]string{"create"}, attempts)...)))
				deleted := f.deleted()
				Expect(deleted).To(HaveLen(1))
				Expect(*deleted[0].preconditions.UID).To(Equal(svc.UID))
				Expect(f.created()).To(BeEmpty())
				if rest == nil {
					Expect(attempts).To(Equal(len(steps)))
				} else {
					Expect(attempts).To(BeNumerically(">", len(steps)))
				}
				expectOutcome(logs.record(message), level, false)
			},
			Entry("before the replacement", []createStep{{takeOver: true}}, nil,
				"[Reconcile] Service was created concurrently, leaving it unchanged", "WARN"),
			Entry("while the replacement is retried", []createStep{{err: quotaExceeded()}, {takeOver: true}}, nil,
				"[Reconcile] Service was created concurrently, leaving it unchanged", "WARN"),
			Entry("before the restore", []createStep{{err: forbidden()}, {takeOver: true}}, nil,
				"[Reconcile] Service was created concurrently, skipping the restore", "WARN"),
			Entry("while the restore is retried", []createStep{{err: forbidden()}, {err: quotaExceeded()}, {takeOver: true}}, nil,
				"[Reconcile] Service was created concurrently, skipping the restore", "WARN"),
			Entry("and uses up the quota", []createStep{{takeOver: true, err: quotaExceeded()}}, quotaExceeded(),
				"[Reconcile] Failed to restore Service, it must be recreated manually", "ERROR"),
		)

		It("restores a Service whose replacement hangs until its deadline", func() {
			f := newClusterFixture()
			f.reconciler.budget = budget
			svc := f.windowsScenario()
			logs := captureLogs()
			clientset := &deadlineClientset{Clientset: f.clientset, hang: func(sent *corev1.Service) bool {
				return sent.Spec.ClusterIP == ""
			}}
			f.reconciler.clientset = clientset
			started := time.Now()

			f.runPasses()

			Expect(time.Since(started)).To(And(
				BeNumerically(">=", budget.timeout-budget.rollbackReserve), BeNumerically("<", budget.timeout)))
			creates := clientset.recorded()
			Expect(creates).To(HaveLen(2))
			Expect(creates[0].restore).To(BeFalse())
			Expect(creates[0].err).To(MatchError(context.DeadlineExceeded))
			Expect(creates[1].restore).To(BeTrue())
			Expect(creates[1].err).NotTo(HaveOccurred())
			Expect(creates[1].deadline.Sub(creates[0].deadline)).To(Equal(budget.rollbackReserve))
			Expect(f.services()["team-a/web"].Spec.ClusterIP).To(Equal(svc.Spec.ClusterIP))
			record := logs.record("[Reconcile] Restored Service with its original clusterIP")
			expectOutcome(record, "WARN", true)
			Expect(record).To(HaveKeyWithValue("error", ContainSubstring("context deadline exceeded")))
		})

		It("gives up on a Service whose restore hangs until the deadline as well", func() {
			f := newClusterFixture()
			f.reconciler.budget = budget
			f.windowsScenario()
			logs := captureLogs()
			clientset := &deadlineClientset{Clientset: f.clientset, hang: func(*corev1.Service) bool { return true }}
			f.reconciler.clientset = clientset
			started := time.Now()

			f.runPasses()

			Expect(time.Since(started)).To(And(
				BeNumerically(">=", budget.timeout), BeNumerically("<", budget.timeout+time.Second)))
			creates := clientset.recorded()
			Expect(creates).To(HaveLen(2))
			Expect(creates[0].restore).To(BeFalse())
			Expect(creates[1].restore).To(BeTrue())
			Expect(creates[0].err).To(MatchError(context.DeadlineExceeded))
			Expect(creates[1].err).To(MatchError(context.DeadlineExceeded))
			Expect(f.services()).NotTo(HaveKey("team-a/web"))
			record := logs.record("[Reconcile] Failed to restore Service, it must be recreated manually")
			expectOutcome(record, "ERROR", false)
			Expect(record).To(HaveKeyWithValue("restoreError", ContainSubstring("context deadline exceeded")))
		})

		It("keeps the reserve of the restore after a slow delete", func() {
			f := newClusterFixture()
			f.reconciler.budget = budget
			svc := f.windowsScenario()
			logs := captureLogs()
			clientset := &deadlineClientset{Clientset: f.clientset,
				deleteDelay: budget.timeout - budget.rollbackReserve + 100*time.Millisecond}
			f.reconciler.clientset = clientset

			f.runPasses()

			Expect(f.deleted()).To(HaveLen(1))
			creates := clientset.recorded()
			Expect(creates).To(HaveLen(1))
			Expect(creates[0].restore).To(BeTrue())
			Expect(creates[0].err).NotTo(HaveOccurred())
			Expect(f.services()["team-a/web"].Spec.ClusterIP).To(Equal(svc.Spec.ClusterIP))
			record := logs.record("[Reconcile] Restored Service with its original clusterIP")
			expectOutcome(record, "WARN", true)
			Expect(record).To(HaveKeyWithValue("error", ContainSubstring("context deadline exceeded")))
		})

		DescribeTable("gives up on a create at once when the time left does not permit a retry",
			func(errs []error, message, level string, restored bool) {
				f := newClusterFixture()
				f.reconciler.budget = budget
				f.reconciler.budget.retryDelay = budget.timeout
				f.reconciler.budget.maxRetryDelay = budget.timeout
				f.windowsScenario()
				logs := captureLogs()
				f.failCreates(errs...)
				started := time.Now()

				f.runPasses()

				Expect(time.Since(started)).To(BeNumerically("<", budget.timeout-budget.rollbackReserve))
				Expect(f.createAttempts()).To(HaveLen(2))
				Expect(logs.records("[Reconcile] Retrying to create Service")).To(BeEmpty())
				record := logs.record(message)
				expectOutcome(record, level, restored)
				Expect(record).To(HaveKeyWithValue("error", errs[0].Error()))
			},
			Entry("for the replacement", []error{quotaExceeded()},
				"[Reconcile] Restored Service with its original clusterIP", "WARN", true),
			Entry("for the restore", []error{forbidden(), quotaExceeded()},
				"[Reconcile] Failed to restore Service, it must be recreated manually", "ERROR", false),
		)

		DescribeTable("leaves every retry of a create the minimum time for its attempt",
			func(replaceErr, restoreErr error, restoreStep bool, message, level string, restored bool) {
				f := newClusterFixture()
				f.reconciler.budget = budget
				f.reconciler.budget.retryDelay = 100 * time.Millisecond
				f.reconciler.budget.maxRetryDelay = 100 * time.Millisecond
				f.reconciler.budget.minAttemptTime = 300 * time.Millisecond
				f.windowsScenario()
				logs := captureLogs()
				clientset := &deadlineClientset{Clientset: f.clientset}
				f.reconciler.clientset = clientset
				f.onCreate(func(sent *corev1.Service) error {
					if sent.Spec.ClusterIP == "" {
						return replaceErr
					}
					return restoreErr
				})

				f.runPasses()

				var attempts []deadlineCreate
				for _, create := range clientset.recorded() {
					if create.restore == restoreStep {
						attempts = append(attempts, create)
					}
				}
				Expect(len(attempts)).To(BeNumerically(">=", 2))
				for _, retry := range attempts[1:] {
					Expect(retry.left).To(BeNumerically(">=", f.reconciler.budget.minAttemptTime-100*time.Millisecond))
				}
				record := logs.record(message)
				expectOutcome(record, level, restored)
				Expect(record).To(HaveKeyWithValue("error", replaceErr.Error()))
				if restoreErr != nil {
					Expect(record).To(HaveKeyWithValue("restoreError", restoreErr.Error()))
				}
			},
			Entry("for the replacement", quotaExceeded(), nil, false,
				"[Reconcile] Restored Service with its original clusterIP", "WARN", true),
			Entry("for the restore", forbidden(), quotaExceeded(), true,
				"[Reconcile] Failed to restore Service, it must be recreated manually", "ERROR", false),
		)

		DescribeTable("retries a create only after an error that a retry may resolve",
			func(err error, retryable bool) {
				Expect(isRetryableCreateError(err)).To(Equal(retryable))
			},
			Entry("an exhausted quota", quotaExceeded(), true),
			Entry("a quota whose usage is not yet known", k8serrors.NewForbidden(servicesResource.GroupResource(), "web",
				errors.New("status unknown for quota: team-quota, resources: services")), true),
			Entry("a timed out quota evaluation", k8serrors.NewInternalError(errors.New("resource quota evaluation timed out")), true),
			Entry("an unavailable kube-apiserver", k8serrors.NewServiceUnavailable("unavailable"), true),
			Entry("throttling", k8serrors.NewTooManyRequests("throttled", 1), true),
			Entry("a broken connection", &url.Error{Op: "Post", URL: "https://kube-apiserver", Err: errors.New("connection reset by peer")}, true),
			Entry("a quota that a Service cannot consume", k8serrors.NewForbidden(servicesResource.GroupResource(), "web",
				errors.New("insufficient quota to consume: services")), false),
			Entry("a quota that failed to evaluate", k8serrors.NewForbidden(servicesResource.GroupResource(), "web",
				errors.New("failed quota: team-quota: unsupported resource")), false),
			Entry("a denied request", forbidden(), false),
			Entry("an existing Service", alreadyExists(), false),
			Entry("an allocated clusterIP", clusterIPAllocated("web", "172.21.0.10"), false),
			Entry("a bad request that mentions a quota", k8serrors.NewBadRequest("exceeded quota: team-quota"), false),
			Entry("an expired deadline", &url.Error{Op: "Post", URL: "https://kube-apiserver", Err: context.DeadlineExceeded}, false),
			Entry("a canceled request", context.Canceled, false),
		)

		It("keeps time for the restore within the default critical section", func() {
			f := newClusterFixture()

			Expect(f.reconciler.budget).To(Equal(defaultRecreateBudget))
			Expect(defaultRecreateBudget.timeout).To(Equal(recreateTimeout))
			Expect(recreateTimeout).To(Equal(20 * time.Second))
			Expect(reconcilerShutdownTimeout).To(BeNumerically(">", recreateTimeout))
			Expect(defaultRecreateBudget.rollbackReserve).To(
				BeNumerically("<", defaultRecreateBudget.timeout-defaultRecreateBudget.rollbackReserve))
			Expect(defaultRecreateBudget.retryDelay).To(BeNumerically("<", defaultRecreateBudget.maxRetryDelay))
			Expect(defaultRecreateBudget.maxRetryDelay).To(BeNumerically("<", defaultRecreateBudget.rollbackReserve))
			Expect(defaultRecreateBudget.minAttemptTime).To(BeNumerically(">", 0))
			Expect(defaultRecreateBudget.maxRetryDelay + defaultRecreateBudget.minAttemptTime).To(
				BeNumerically("<", defaultRecreateBudget.rollbackReserve))
		})

		It("does not retry a create that no deadline bounds", func() {
			f := newClusterFixture()
			f.failCreates(quotaExceeded())

			_, err := f.reconciler.createService(context.Background(), newService("team-a", "web", nil), "replace")

			Expect(err).To(MatchError(ContainSubstring("exceeded quota")))
			Expect(f.actions("create", "services")).To(Equal(1))
			Expect(f.services()).NotTo(HaveKey("team-a/web"))
		})

		It("does not retry a create if the deadline leaves less than the minimum time after the delay", func() {
			f := newClusterFixture()
			f.reconciler.budget.retryDelay = 500 * time.Millisecond
			f.reconciler.budget.maxRetryDelay = 500 * time.Millisecond
			f.reconciler.budget.minAttemptTime = 300 * time.Millisecond
			f.failCreates(quotaExceeded(), quotaExceeded())
			ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
			DeferCleanup(cancel)
			started := time.Now()

			_, err := f.reconciler.createService(ctx, newService("team-a", "web", nil), "replace")

			Expect(time.Since(started)).To(BeNumerically("<", f.reconciler.budget.retryDelay))
			Expect(err).To(MatchError(ContainSubstring("exceeded quota")))
			Expect(f.actions("create", "services")).To(Equal(1))
			Expect(f.services()).NotTo(HaveKey("team-a/web"))
		})

		It("returns the error of the last attempt when its context ends while it waits to retry", func() {
			f := newClusterFixture()
			f.reconciler.budget.retryDelay = time.Second
			f.failCreates(quotaExceeded())
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			DeferCleanup(cancel)
			time.AfterFunc(100*time.Millisecond, cancel)
			started := time.Now()

			_, err := f.reconciler.createService(ctx, newService("team-a", "web", nil), "replace")

			Expect(time.Since(started)).To(BeNumerically("<", f.reconciler.budget.retryDelay))
			Expect(err).To(MatchError(ContainSubstring("exceeded quota")))
			Expect(f.actions("create", "services")).To(Equal(1))
		})
	})

	Describe("reservation of the clusterIP of a recreated Service", func() {
		It("lasts from the delete until the replacement exists", func() {
			f := newClusterFixture()
			svc := f.windowsScenario()
			f.expireReservations()
			var reserved []string
			f.reconciler.clientset = &deadlineClientset{Clientset: f.clientset, afterDelete: func() {
				reserved = inFlightIPs(f.reconciler.allocator)
			}}

			f.runPasses()

			Expect(reserved).To(Equal([]string{svc.Spec.ClusterIP}))
			created := f.created()
			Expect(created).To(HaveLen(1))
			Expect(created[0].service.Spec.ClusterIP).To(BeEmpty())
			Expect(inFlightIPs(f.reconciler.allocator)).To(BeEmpty())
			Expect(clusterIPOf(f.admit(newService("team-b", "api", map[string]string{"app": "api"})))).To(
				Equal(svc.Spec.ClusterIP))
		})

		DescribeTable("keeps the address from other Services until the restore",
			func(admitAfterDelete bool) {
				f := newClusterFixture()
				svc := f.windowsScenario()
				f.expireReservations()
				logs := captureLogs()
				f.enforceUniqueClusterIPs()
				f.failCreates(forbidden())
				var other *corev1.Service
				var reservedUntilThen time.Time
				admitOther := func() {
					api := newService("team-b", "api", map[string]string{"app": "api"})
					other = f.persist(applyPatch(api, f.admit(api)))
					reservedUntilThen = reservedUntil(f.reconciler.allocator, svc.Spec.ClusterIP)
				}
				clientset := &deadlineClientset{Clientset: f.clientset}
				if admitAfterDelete {
					clientset.afterDelete = admitOther
				} else {
					clientset.beforeCreate = func(sent *corev1.Service) {
						if sent.Spec.ClusterIP != "" {
							admitOther()
						}
					}
				}
				f.reconciler.clientset = clientset

				f.runPasses()

				Expect(other).NotTo(BeNil())
				Expect(other.Spec.ClusterIP).To(Equal("172.21.0.51"))
				expectOutcome(logs.record("[Reconcile] Restored Service with its original clusterIP"), "WARN", true)
				services := f.services()
				Expect(services).To(HaveKeyWithValue("team-a/web", HaveField("Spec.ClusterIP", svc.Spec.ClusterIP)))
				Expect(services).To(HaveKeyWithValue("team-b/api", And(
					HaveField("UID", other.UID), HaveField("Spec.ClusterIP", other.Spec.ClusterIP))))
				deleted := f.deleted()
				Expect(deleted).To(HaveLen(1))
				Expect(deleted[0].preconditions.UID).To(HaveValue(Equal(svc.UID)))
				Expect(deleted[0].preconditions.ResourceVersion).To(HaveValue(Equal(svc.ResourceVersion)))
				creates := clientset.recorded()
				Expect(creates).To(HaveLen(2))
				Expect(creates[1].restore).To(BeTrue())
				Expect(reservedUntilThen).To(BeTemporally("==", creates[1].deadline))
				Expect(inFlightIPs(f.reconciler.allocator)).To(Equal([]string{other.Spec.ClusterIP}))
			},
			Entry("admitted right after the delete", true),
			Entry("admitted right before the restore", false),
		)

		DescribeTable("cannot keep the address from a Service that the webhook does not assign it to",
			func(admitted bool) {
				f := newClusterFixture()
				svc := f.windowsScenario()
				f.expireReservations()
				logs := captureLogs()
				f.enforceUniqueClusterIPs()
				f.failCreates(forbidden())
				var other *corev1.Service
				f.reconciler.clientset = &deadlineClientset{Clientset: f.clientset, afterDelete: func() {
					api := newService("team-b", "api", map[string]string{"app": "api"})
					api.Spec.ClusterIP = svc.Spec.ClusterIP
					if admitted {
						api = applyPatch(api, f.admit(api))
					}
					other = f.persist(api)
				}}

				f.runPasses()

				Expect(other).NotTo(BeNil())
				record := logs.record("[Reconcile] Failed to restore Service, it must be recreated manually")
				expectOutcome(record, "ERROR", false)
				Expect(record).To(HaveKeyWithValue("restoreError", ContainSubstring("provided IP is already allocated")))
				Expect(f.createAttempts()).To(HaveLen(2))
				services := f.services()
				Expect(services).NotTo(HaveKey("team-a/web"))
				Expect(services).To(HaveKeyWithValue("team-b/api", And(
					HaveField("UID", other.UID), HaveField("Spec.ClusterIP", svc.Spec.ClusterIP))))
				Expect(f.deleted()).To(HaveLen(1))
				Expect(inFlightIPs(f.reconciler.allocator)).To(BeEmpty())
			},
			Entry("a client requests it explicitly", true),
			Entry("the kube-apiserver assigns it while the webhook is bypassed", false),
		)

		DescribeTable("ends when the delete fails",
			func(failDelete func(f *clusterFixture, svc *corev1.Service)) {
				f := newClusterFixture()
				svc := f.windowsScenario()
				f.expireReservations()
				failDelete(f, svc)

				f.runPasses()

				Expect(f.actions("delete", "services")).To(Equal(1))
				Expect(f.deleted()).To(BeEmpty())
				Expect(f.created()).To(BeEmpty())
				Expect(f.services()).To(HaveKeyWithValue("team-a/web", HaveField("Spec.ClusterIP", svc.Spec.ClusterIP)))
				Expect(inFlightIPs(f.reconciler.allocator)).To(BeEmpty())
			},
			Entry("because the Service changed", func(f *clusterFixture, svc *corev1.Service) {
				changed := svc.DeepCopy()
				changed.Labels = map[string]string{"changed": "true"}
				var once sync.Once
				f.clientset.PrependReactor("delete", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
					once.Do(func() { f.updateService(changed) })
					return false, nil, nil
				})
			}),
			Entry("because the kube-apiserver fails", func(f *clusterFixture, _ *corev1.Service) {
				f.clientset.PrependReactor("delete", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, k8serrors.NewInternalError(errors.New("etcd unavailable"))
				})
			}),
		)

		Context("next to other holds of the address", func() {
			const ip = "172.21.0.50"
			var allocator *IPAllocator

			BeforeEach(func() {
				var err error
				allocator, err = NewIPAllocator(defaultLinuxSubnet, defaultWindowsSubnet, defaultReservedIPs)
				Expect(err).NotTo(HaveOccurred())
			})

			It("does not shorten a longer hold", func() {
				longer := time.Now().Add(time.Minute)
				allocator.inFlight[ip] = longer

				release := allocator.reserve(ip, time.Now().Add(recreateTimeout))
				Expect(reservedUntil(allocator, ip)).To(BeTemporally("==", longer))
				release()

				Expect(reservedUntil(allocator, ip)).To(BeTemporally("==", longer))
			})

			It("restores a shorter hold that it extended", func() {
				shorter := time.Now().Add(inFlightTTL)
				allocator.inFlight[ip] = shorter
				expiry := time.Now().Add(recreateTimeout)

				release := allocator.reserve(ip, expiry)
				Expect(reservedUntil(allocator, ip)).To(BeTemporally("==", expiry))
				release()

				Expect(reservedUntil(allocator, ip)).To(BeTemporally("==", shorter))
			})

			It("does not end a hold that began after it expired", func() {
				expiry := time.Now().Add(recreateTimeout)
				release := allocator.reserve(ip, expiry)
				release()
				Expect(inFlightIPs(allocator)).To(BeEmpty())

				release = allocator.reserve(ip, expiry)
				// The cleanup evicted the reservation and an admission assigned the address.
				later := expiry.Add(inFlightTTL)
				allocator.inFlight[ip] = later
				release()

				Expect(reservedUntil(allocator, ip)).To(BeTemporally("==", later))
			})
		})
	})

	Describe("shutdown", func() {
		It("returns at once if the worker never started", func() {
			f := newClusterFixture()
			started := time.Now()

			f.reconciler.shutdown(time.Minute)

			Expect(time.Since(started)).To(BeNumerically("<", time.Second))
		})

		It("ignores triggers after the shutdown", func() {
			f := newClusterFixture()
			f.reconciler.shutdown(0)

			f.reconciler.trigger("team-a")

			Expect(f.reconciler.queue.Len()).To(BeZero())
		})

		It("drops the passes that are still queued", func() {
			f := newClusterFixture()
			f.windowsScenario()
			f.clientset.ClearActions()

			f.reconciler.stop()
			f.reconciler.start()
			f.reconciler.shutdown(5 * time.Second)

			Expect(f.clientset.Actions()).To(BeEmpty())
			Expect(f.deleted()).To(BeEmpty())
		})

		It("does not delete a Service once it is stopped", func() {
			f := newClusterFixture()
			f.windowsScenario()
			stored := f.services()["team-a/web"]
			f.clientset.ClearActions()

			f.reconciler.stop()
			f.reconciler.recreate(stored)

			Expect(f.clientset.Actions()).To(BeEmpty())
		})

		It("lets a recreate finish that retries its create", func() {
			f := newClusterFixture()
			f.reconciler.budget.retryDelay = 100 * time.Millisecond
			f.reconciler.budget.maxRetryDelay = 100 * time.Millisecond
			f.windowsScenario()
			logs := captureLogs()
			retrying := make(chan struct{})
			failures := 2
			f.onCreate(func(*corev1.Service) error {
				if failures == 0 {
					return nil
				}
				if failures == 2 {
					close(retrying)
				}
				failures--
				return quotaExceeded()
			})
			f.reconciler.start()
			Eventually(retrying).Should(BeClosed())
			started := time.Now()

			f.reconciler.shutdown(reconcilerShutdownTimeout)

			Expect(time.Since(started)).To(BeNumerically("<", 5*time.Second))
			Expect(f.reconciler.done).To(BeClosed())
			Expect(f.createAttempts()).To(HaveLen(3))
			created := f.created()
			Expect(created).To(HaveLen(1))
			Expect(created[0].service.Spec.ClusterIP).To(BeEmpty())
			Expect(f.services()).To(HaveKey("team-a/web"))
			Expect(logs.records("[Reconcile] Retrying to create Service")).To(HaveLen(2))
			Expect(logs.records("[Reconcile] Recreated Service")).To(HaveLen(1))
			Expect(logs.String()).NotTo(ContainSubstring("Timed out waiting for the reconciler to stop"))
		})

		It("survives a panicking pass", func() {
			f := newClusterFixture()
			f.windowsScenario()
			logs := captureLogs()
			f.reconciler.markers = nil

			Expect(func() { f.reconciler.process(reconcileKey{namespace: "team-a"}) }).NotTo(Panic())

			Expect(logs.String()).To(ContainSubstring("Reconciliation pass panicked"))
			Expect(f.deleted()).To(BeEmpty())
		})
	})

	Describe("readiness gate", func() {
		It("processes no pass before the kube-apiserver reaches the admission server", func() {
			f := newClusterFixture()
			rec := f.closeGate()
			f.windowsScenario()
			f.clientset.ClearActions()

			rec.start()

			Consistently(f.clientset.Actions).WithTimeout(300 * time.Millisecond).Should(BeEmpty())
			Expect(rec.queue.Len()).To(Equal(1))

			rec.admissionReached()

			Eventually(f.created).WithTimeout(5 * time.Second).Should(HaveLen(1))
			Expect(f.deleted()).To(HaveLen(1))
		})

		It("probes with dry-run creates until the kube-apiserver reaches the admission server, then sweeps", func() {
			f := newClusterFixture()
			rec := f.closeGate()
			rec.probe = readinessProbe{interval: time.Millisecond, fastAttempts: 100, maxInterval: time.Millisecond, timeout: 5 * time.Second}
			f.windowsScenario()
			Expect(f.drainQueue()).To(HaveLen(1))
			f.clientset.ClearActions()
			logs := captureLogs()
			// The kube-apiserver is unavailable for 10 probes, then admits them
			// without the webhook until it reaches the admission server.
			f.failDryRuns(slices.Repeat([]error{k8serrors.NewServiceUnavailable("unavailable")}, 10)...)
			probes := 0
			rec.clientset = &deadlineClientset{Clientset: f.clientset, beforeCreate: func(sent *corev1.Service) {
				probes++
				if probes == 12 {
					Expect(postReview(f.handler.handleMutate, newReview(true, sent.DeepCopy())).Allowed).To(BeTrue())
				}
			}}

			rec.startupSweep()

			Expect(probes).To(Equal(12))
			for _, action := range f.clientset.Actions() {
				if create, ok := action.(k8stesting.CreateActionImpl); ok {
					Expect(create.GetNamespace()).To(Equal(readinessProbeNamespace))
					Expect(create.GetObject()).To(HaveField("Name", readinessProbeName))
					Expect(create.GetCreateOptions()).To(Equal(
						metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}, FieldManager: webhookFieldManager}))
				}
			}
			Expect(f.actions("create", "services")).To(Equal(12))
			Expect(f.created()).To(BeEmpty())
			Expect(f.services()).NotTo(HaveKey(readinessProbeNamespace + "/" + readinessProbeName))
			Expect(f.drainQueue()).To(Equal([]reconcileKey{{namespace: "team-a"}}))
			Expect(logs.record("[Readiness] Waiting for the kube-apiserver to reach the admission server before the startup sweep")).To(
				HaveKeyWithValue(slog.LevelKey, "INFO"))
			warning := logs.record("[Readiness] The kube-apiserver has not reached the admission server yet")
			Expect(warning).To(HaveKeyWithValue(slog.LevelKey, "WARN"))
			Expect(warning).To(HaveKeyWithValue("probes", BeNumerically("==", 10)))
			Expect(warning).To(HaveKeyWithValue("error", ContainSubstring("unavailable")))
			Expect(logs.record("[Readiness] The kube-apiserver reached the admission server, reconciliation may start")).To(
				HaveKeyWithValue(slog.LevelKey, "INFO"))
			Expect(logs.record("[Readiness] Admission server reached, starting the startup sweep")).To(
				HaveKeyWithValue("probes", BeNumerically("==", 12)))
			Expect(logs.record("[Reconcile] Startup sweep completed")).To(HaveKeyWithValue("namespaces", BeNumerically("==", 1)))
		})

		It("stops probing without a sweep on shutdown", func() {
			f := newClusterFixture()
			rec := f.closeGate()
			rec.probe = readinessProbe{interval: time.Hour, fastAttempts: 1, maxInterval: time.Hour, timeout: 5 * time.Second}
			f.windowsScenario()
			f.drainQueue()
			f.clientset.ClearActions()
			logs := captureLogs()
			probed := make(chan struct{})
			rec.clientset = &deadlineClientset{Clientset: f.clientset, beforeCreate: func(*corev1.Service) {
				close(probed)
			}}
			done := make(chan struct{})
			go func() {
				defer GinkgoRecover()
				defer close(done)
				rec.startupSweep()
			}()
			Eventually(probed).Should(BeClosed())

			rec.shutdown(time.Second)

			Eventually(done).Should(BeClosed())
			Expect(rec.reached()).To(BeFalse())
			Expect(f.actions("create", "services")).To(Equal(1))
			Expect(f.actions("list", "services")).To(BeZero())
			Expect(logs.String()).NotTo(ContainSubstring("Startup sweep completed"))
		})

		It("skips the startup sweep if the kube-apiserver does not reach the admission server within the reconcile window", func() {
			f := newClusterFixture()
			rec := f.closeGate()
			svc := f.windowsScenario()
			f.drainQueue()
			f.clientset.ClearActions()
			logs := captureLogs()
			rec.window = 100 * time.Millisecond
			rec.probe = readinessProbe{interval: 10 * time.Millisecond, fastAttempts: 1000, maxInterval: 10 * time.Millisecond, timeout: 5 * time.Second}
			started := time.Now()

			rec.startupSweep()

			Expect(time.Since(started)).To(BeNumerically(">=", rec.window))
			record := logs.record(
				"[Readiness] The kube-apiserver did not reach the admission server within the reconcile window, skipping the startup sweep")
			Expect(record).To(HaveKeyWithValue(slog.LevelKey, "WARN"))
			Expect(record).To(HaveKeyWithValue("probes", BeNumerically("==", f.actions("create", "services"))))
			Expect(rec.reached()).To(BeFalse())
			Expect(f.actions("list", "services")).To(BeZero())
			Expect(f.services()).To(HaveKeyWithValue("team-a/web", HaveField("Spec.ClusterIP", svc.Spec.ClusterIP)))
			Expect(logs.String()).NotTo(ContainSubstring("Startup sweep completed"))
		})

		It("opens once and ignores a handler without reconciler", func() {
			f := newClusterFixture()
			rec := f.closeGate()
			logs := captureLogs()

			for range 3 {
				rec.admissionReached()
			}
			var disabled *reconciler
			Expect(disabled.admissionReached).NotTo(Panic())

			Expect(rec.reachable).To(BeClosed())
			Expect(logs.records("[Readiness] The kube-apiserver reached the admission server, reconciliation may start")).To(HaveLen(1))
		})

		DescribeTable("backs off the probes after the first 30",
			func(attempt int, delay time.Duration) {
				Expect(defaultReadinessProbe.delay(attempt)).To(Equal(delay))
			},
			Entry("after the first probe", 1, time.Second),
			Entry("after the last fast probe", 30, time.Second),
			Entry("after the first slower probe", 31, 2*time.Second),
			Entry("doubling the delay", 34, 16*time.Second),
			Entry("up to 30s", 35, 30*time.Second),
			Entry("without growing further", 1_000_000, 30*time.Second),
		)
	})
})

var (
	servicesResource              = corev1.SchemeGroupVersion.WithResource("services")
	deploymentsResource           = appsv1.SchemeGroupVersion.WithResource("deployments")
	webhookConfigurationsResource = admissionregistrationv1.SchemeGroupVersion.WithResource("mutatingwebhookconfigurations")

	// fixtureStart is the time of the clock of a new clusterFixture.
	fixtureStart = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
)

// testClock is the clock of the webhook instances of a clusterFixture.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// webhookInstance is one replica of the webhook, wired as main() does.
type webhookInstance struct {
	signer     *markerSigner
	markers    *markerKeys
	reconciler *reconciler
	handler    *WebhookHandler
}

// runPasses processes the scheduled passes as the worker does.
func (w *webhookInstance) runPasses() {
	GinkgoHelper()

	Expect(w.reconciler.started.Load()).To(BeFalse(), "the worker processes the passes")
	for w.reconciler.queue.Len() > 0 {
		key, shutdown := w.reconciler.queue.Get()
		if shutdown {
			return
		}
		w.reconciler.process(key)
		w.reconciler.queue.Done(key)
	}
}

// drainQueue removes the scheduled passes without processing them.
func (w *webhookInstance) drainQueue() []reconcileKey {
	var keys []reconcileKey
	for w.reconciler.queue.Len() > 0 {
		key, _ := w.reconciler.queue.Get()
		w.reconciler.queue.Done(key)
		keys = append(keys, key)
	}
	return keys
}

// admit admits the CREATE of svc.
func (w *webhookInstance) admit(svc *corev1.Service) *admissionv1.AdmissionResponse {
	GinkgoHelper()

	return w.handler.mutateService(newReview(false, svc.DeepCopy()).Request)
}

// expireReservations ends the reservations of the admitted Services, as the
// cleanup does inFlightTTL after their admission.
func (w *webhookInstance) expireReservations() {
	allocator := w.reconciler.allocator
	allocator.mu.Lock()
	defer allocator.mu.Unlock()
	clear(allocator.inFlight)
}

type deleteRecord struct {
	namespace     string
	name          string
	preconditions *metav1.Preconditions
}

type createRecord struct {
	service      *corev1.Service
	fieldManager string
}

type updateRecord struct {
	config       *admissionregistrationv1.MutatingWebhookConfiguration
	fieldManager string
}

// createStep is the behavior of the kube-apiserver for one create of a Service.
type createStep struct {
	// takeOver lets another client create its Service with the same name first.
	takeOver bool
	// err fails the create; without it, the create proceeds.
	err error
}

// clusterFixture is a fake cluster that behaves like the kube-apiserver where
// the webhook depends on it: it enforces delete preconditions and resource
// versions and sets the identity of created objects. The embedded instance is
// the first webhook replica; its marker key is published.
type clusterFixture struct {
	*webhookInstance
	clock     *testClock
	clientset *fake.Clientset

	mu      sync.Mutex
	deletes []deleteRecord
	creates []createRecord
	updates []updateRecord
	uids    int
}

func newClusterFixture() *clusterFixture {
	GinkgoHelper()

	f := &clusterFixture{clock: &testClock{now: fixtureStart}}
	f.clientset = fake.NewSimpleClientset(webhookConfiguration(), newNode("win-1", "windows"), newNode("linux-1", "linux"))
	f.registerReactors()
	f.webhookInstance = f.newInstance(true)
	f.clientset.ClearActions()
	f.mu.Lock()
	f.updates = nil
	f.mu.Unlock()
	return f
}

// newInstance starts another replica of the webhook in the cluster.
func (f *clusterFixture) newInstance(publish bool) *webhookInstance {
	GinkgoHelper()

	allocator, err := NewIPAllocator(defaultLinuxSubnet, defaultWindowsSubnet, defaultReservedIPs)
	Expect(err).NotTo(HaveOccurred())
	signer, err := newMarkerSigner()
	Expect(err).NotTo(HaveOccurred())
	markers := newMarkerKeys(signer, f.clientset, defaultWebhookName)
	markers.now = f.clock.Now
	if publish {
		Expect(markers.publish(context.Background())).To(Succeed())
	}
	// The worker is not started and every trigger schedules one immediate pass.
	// The kube-apiserver reached the admission server, so passes may run.
	rec := newReconciler(f.clientset, allocator, markers, defaultReconcileWindow)
	rec.now = f.clock.Now
	rec.passDelays = []time.Duration{0}
	rec.admissionReached()
	DeferCleanup(rec.shutdown, 5*time.Second)

	return &webhookInstance{
		signer:     signer,
		markers:    markers,
		reconciler: rec,
		handler:    &WebhookHandler{clientset: f.clientset, allocator: allocator, markers: markers, reconciler: rec},
	}
}

// closeGate replaces the reconciler of the first replica with one that the
// kube-apiserver has not reached yet, as main() starts it.
func (f *clusterFixture) closeGate() *reconciler {
	GinkgoHelper()

	rec := newReconciler(f.clientset, f.reconciler.allocator, f.markers, defaultReconcileWindow)
	rec.now = f.clock.Now
	rec.passDelays = []time.Duration{0}
	DeferCleanup(rec.shutdown, 5*time.Second)
	f.reconciler.shutdown(0)
	f.reconciler = rec
	f.handler.reconciler = rec
	return rec
}

// registerReactors adds the behavior of the kube-apiserver that the tracker of
// the fake clientset lacks. Reactors run while the clientset is locked, so they
// only use the tracker.
func (f *clusterFixture) registerReactors() {
	f.clientset.PrependReactor("update", "mutatingwebhookconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
		update := action.(k8stesting.UpdateActionImpl)
		config := update.GetObject().(*admissionregistrationv1.MutatingWebhookConfiguration).DeepCopy()
		current, err := f.clientset.Tracker().Get(webhookConfigurationsResource, "", config.Name)
		if err != nil {
			return true, nil, err
		}
		if config.ResourceVersion != current.(*admissionregistrationv1.MutatingWebhookConfiguration).ResourceVersion {
			return true, nil, k8serrors.NewConflict(webhookConfigurationsResource.GroupResource(), config.Name,
				errors.New("the object has been modified"))
		}
		config.ResourceVersion = nextResourceVersion(config.ResourceVersion)
		if err := f.clientset.Tracker().Update(webhookConfigurationsResource, config, ""); err != nil {
			return true, nil, err
		}
		f.mu.Lock()
		f.updates = append(f.updates, updateRecord{config: config.DeepCopy(), fieldManager: update.GetUpdateOptions().FieldManager})
		f.mu.Unlock()
		return true, config.DeepCopy(), nil
	})

	f.clientset.PrependReactor("delete", "services", func(action k8stesting.Action) (bool, runtime.Object, error) {
		deletion := action.(k8stesting.DeleteActionImpl)
		current, err := f.clientset.Tracker().Get(servicesResource, deletion.GetNamespace(), deletion.GetName())
		if err != nil {
			return true, nil, err
		}
		svc := current.(*corev1.Service)
		preconditions := deletion.GetDeleteOptions().Preconditions
		if preconditions != nil &&
			(preconditions.UID != nil && *preconditions.UID != svc.UID ||
				preconditions.ResourceVersion != nil && *preconditions.ResourceVersion != svc.ResourceVersion) {
			return true, nil, k8serrors.NewConflict(servicesResource.GroupResource(), deletion.GetName(),
				errors.New("the precondition of the delete failed"))
		}
		if err := f.clientset.Tracker().Delete(servicesResource, deletion.GetNamespace(), deletion.GetName()); err != nil {
			return true, nil, err
		}
		f.mu.Lock()
		f.deletes = append(f.deletes, deleteRecord{
			namespace: deletion.GetNamespace(), name: deletion.GetName(), preconditions: preconditions.DeepCopy(),
		})
		f.mu.Unlock()
		return true, nil, nil
	})

	f.clientset.PrependReactor("create", "services", func(action k8stesting.Action) (bool, runtime.Object, error) {
		create := action.(k8stesting.CreateActionImpl)
		sent := create.GetObject().(*corev1.Service).DeepCopy()
		// A dry-run create is admitted but never persisted. As in the
		// kube-apiserver, it fails before the admission if it requests a node
		// port that a stored Service holds, and its last check fails if the
		// Service exists.
		if isDryRunCreate(action) {
			if err := f.nodePortAllocated(sent); err != nil {
				return true, nil, err
			}
			if _, err := f.clientset.Tracker().Get(servicesResource, create.GetNamespace(), sent.Name); err == nil {
				return true, nil, k8serrors.NewAlreadyExists(servicesResource.GroupResource(), sent.Name)
			}
			return true, sent, nil
		}
		svc := sent.DeepCopy()
		svc.UID = f.nextUID()
		svc.ResourceVersion = "1"
		svc.CreationTimestamp = metav1.NewTime(f.clock.Now())
		if err := f.clientset.Tracker().Create(servicesResource, svc, create.GetNamespace()); err != nil {
			return true, nil, err
		}
		f.mu.Lock()
		f.creates = append(f.creates, createRecord{service: sent, fieldManager: create.GetCreateOptions().FieldManager})
		f.mu.Unlock()
		return true, svc.DeepCopy(), nil
	})
}

// failCreates makes the next creates of Services that are no dry-run fail with
// errs, in order.
func (f *clusterFixture) failCreates(errs ...error) {
	f.failNext(false, errs)
}

// failDryRuns makes the next dry-run creates of Services fail with errs, in
// order.
func (f *clusterFixture) failDryRuns(errs ...error) {
	f.failNext(true, errs)
}

// failNext makes the next creates of Services fail with errs, in order, that
// are a dry-run if dryRun is set and no dry-run otherwise.
func (f *clusterFixture) failNext(dryRun bool, errs []error) {
	f.clientset.PrependReactor("create", "services", func(action k8stesting.Action) (bool, runtime.Object, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if isDryRunCreate(action) != dryRun || len(errs) == 0 {
			return false, nil, nil
		}
		err := errs[0]
		errs = errs[1:]
		return true, nil, err
	})
}

// isDryRunCreate reports whether action is a dry-run create, which the
// kube-apiserver admits but never persists.
func isDryRunCreate(action k8stesting.Action) bool {
	create, ok := action.(k8stesting.CreateActionImpl)
	return ok && slices.Contains(create.GetCreateOptions().DryRun, metav1.DryRunAll)
}

// onCreate lets decide fail every create of a Service that is no dry-run: the
// create fails with the error that decide returns for the sent Service, or
// proceeds if it is nil. decide runs while the clientset is locked, so it may
// only use the tracker.
func (f *clusterFixture) onCreate(decide func(*corev1.Service) error) {
	f.clientset.PrependReactor("create", "services", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if isDryRunCreate(action) {
			return false, nil, nil
		}
		if err := decide(action.(k8stesting.CreateAction).GetObject().(*corev1.Service)); err != nil {
			return true, nil, err
		}
		return false, nil, nil
	})
}

// enforceUniqueClusterIPs makes a create of a Service fail, as the
// kube-apiserver does, if a stored Service has the clusterIP that it requests.
func (f *clusterFixture) enforceUniqueClusterIPs() {
	f.onCreate(func(sent *corev1.Service) error {
		if sent.Spec.ClusterIP == "" {
			return nil
		}
		list, err := f.clientset.Tracker().List(servicesResource, corev1.SchemeGroupVersion.WithKind("Service"), "")
		if err != nil {
			return err
		}
		for _, stored := range list.(*corev1.ServiceList).Items {
			if stored.Spec.ClusterIP == sent.Spec.ClusterIP {
				return clusterIPAllocated(sent.Name, sent.Spec.ClusterIP)
			}
		}
		return nil
	})
}

// nodePortAllocated returns the error of the kube-apiserver for a dry-run
// create of sent that requests a node port that a stored Service holds: unlike
// a clusterIP, a dry-run checks that a requested node port is free. It runs
// while the clientset is locked, so it only uses the tracker.
func (f *clusterFixture) nodePortAllocated(sent *corev1.Service) error {
	list, err := f.clientset.Tracker().List(servicesResource, corev1.SchemeGroupVersion.WithKind("Service"), "")
	if err != nil {
		return err
	}
	for i, port := range sent.Spec.Ports {
		if port.NodePort == 0 {
			continue
		}
		for _, stored := range list.(*corev1.ServiceList).Items {
			if slices.ContainsFunc(stored.Spec.Ports, func(held corev1.ServicePort) bool { return held.NodePort == port.NodePort }) {
				return k8serrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Service").GroupKind(), sent.Name,
					field.ErrorList{field.Invalid(field.NewPath("spec", "ports").Index(i).Child("nodePort"), port.NodePort,
						"provided port is already allocated")})
			}
		}
	}
	return nil
}

func (f *clusterFixture) nextUID() types.UID {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uids++
	return types.UID(fmt.Sprintf("uid-%d", f.uids))
}

// persist stores svc as the kube-apiserver does after its admission.
func (f *clusterFixture) persist(svc *corev1.Service) *corev1.Service {
	GinkgoHelper()

	stored := svc.DeepCopy()
	stored.UID = f.nextUID()
	stored.ResourceVersion = "1"
	stored.CreationTimestamp = metav1.NewTime(f.clock.Now())
	if stored.Spec.ClusterIP != "" {
		stored.Spec.ClusterIPs = []string{stored.Spec.ClusterIP}
	}
	Expect(f.clientset.Tracker().Add(stored)).To(Succeed())
	return stored.DeepCopy()
}

func (f *clusterFixture) add(objects ...runtime.Object) {
	GinkgoHelper()

	for _, object := range objects {
		Expect(f.clientset.Tracker().Add(object)).To(Succeed())
	}
}

// defaultedService admits and persists a Service that no backend exists for,
// so that the webhook defaults it to the Linux subnet and issues a marker.
func (f *clusterFixture) defaultedService(namespace, name string, selector map[string]string) *corev1.Service {
	GinkgoHelper()

	svc := newService(namespace, name, selector)
	stored := f.persist(applyPatch(svc, f.admit(svc)))
	Expect(stored.Annotations).To(HaveKey(markerAnnotation))
	Expect(f.reconciler.allocator.IsInLinuxSubnet(stored.Spec.ClusterIP)).To(BeTrue())
	return stored
}

// windowsScenario creates the Service web in team-a while no backend exists,
// then a Windows Deployment and its pods, as kubectl apply of a manifest does.
// It returns the Service, whose recreate the workload admission scheduled.
func (f *clusterFixture) windowsScenario() *corev1.Service {
	GinkgoHelper()

	svc := f.defaultedService("team-a", "web", map[string]string{"app": "web"})
	f.clock.Advance(20 * time.Second)
	podLabels := map[string]string{"app": "web", "tier": "frontend"}
	f.addWindowsBackends("team-a", podLabels)
	Expect(f.handler.admitWorkload(workloadRequest("team-a", "web", podLabels, map[string]string{nodeOSKey: "windows"}))).To(BeTrue())
	f.clock.Advance(10 * time.Second)
	return svc
}

// addWindowsBackends persists a Windows Deployment web that was created now,
// a pending pod of it and a pod of it that runs on the Windows node.
func (f *clusterFixture) addWindowsBackends(namespace string, podLabels map[string]string) {
	GinkgoHelper()

	windows := map[string]string{nodeOSKey: "windows"}
	f.add(
		newDeployment(namespace, "web", podLabels, windows, f.clock.Now()),
		newPod(namespace, "web-pending", podLabels, "", windows),
		newPod(namespace, "web-running", podLabels, "win-1", windows),
	)
}

// updateService stores svc as an update of another client does.
func (f *clusterFixture) updateService(svc *corev1.Service) {
	GinkgoHelper()

	updated := svc.DeepCopy()
	updated.ResourceVersion = nextResourceVersion(svc.ResourceVersion)
	Expect(f.clientset.Tracker().Update(servicesResource, updated, updated.Namespace)).To(Succeed())
}

// replaceService replaces old with replacement as a delete and a create of
// another client do.
func (f *clusterFixture) replaceService(old, replacement *corev1.Service) {
	GinkgoHelper()

	Expect(f.clientset.Tracker().Delete(servicesResource, old.Namespace, old.Name)).To(Succeed())
	Expect(f.clientset.Tracker().Add(replacement.DeepCopy())).To(Succeed())
}

// recreateWithMarker replaces svc with a successor that another client creates
// now from an export of svc, e.g. with kubectl replace --force: the successor
// has a new UID and creation time, but the name, clusterIP, selector and marker
// of svc, which still verifies for it. entries are the managed fields that the
// kube-apiserver records for the create.
func (f *clusterFixture) recreateWithMarker(svc *corev1.Service, entries ...metav1.ManagedFieldsEntry) *corev1.Service {
	GinkgoHelper()

	Expect(within(svc.CreationTimestamp.Time, f.clock.Now(), markerIssueBinding)).To(BeTrue(),
		"the marker of the successor must have been issued at its creation")
	successor := svc.DeepCopy()
	successor.UID = f.nextUID()
	successor.CreationTimestamp = metav1.NewTime(f.clock.Now())
	successor.ManagedFields = entries
	f.replaceService(svc, successor)
	return successor
}

func (f *clusterFixture) updateDeployment(namespace, name string, change func(*appsv1.Deployment)) {
	GinkgoHelper()

	object, err := f.clientset.Tracker().Get(deploymentsResource, namespace, name)
	Expect(err).NotTo(HaveOccurred())
	deployment := object.(*appsv1.Deployment).DeepCopy()
	change(deployment)
	Expect(f.clientset.Tracker().Update(deploymentsResource, deployment, namespace)).To(Succeed())
}

// resign replaces the marker of svc with one that the first replica issued for
// the current identity, clusterIP and selector of svc at issuedAt.
func (f *clusterFixture) resign(svc *corev1.Service, issuedAt time.Time) {
	GinkgoHelper()

	marker, err := f.signer.sign(svc.Namespace, svc.Name, svc.Spec.ClusterIP, svc.Spec.Selector, issuedAt)
	Expect(err).NotTo(HaveOccurred())
	if svc.Annotations == nil {
		svc.Annotations = map[string]string{}
	}
	svc.Annotations[markerAnnotation] = marker
}

// services returns the stored Services by namespace and name.
func (f *clusterFixture) services() map[string]*corev1.Service {
	GinkgoHelper()

	list, err := f.clientset.Tracker().List(servicesResource, corev1.SchemeGroupVersion.WithKind("Service"), "")
	Expect(err).NotTo(HaveOccurred())
	services := map[string]*corev1.Service{}
	for _, svc := range list.(*corev1.ServiceList).Items {
		services[svc.Namespace+"/"+svc.Name] = svc.DeepCopy()
	}
	return services
}

func (f *clusterFixture) deleted() []deleteRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.deletes)
}

func (f *clusterFixture) created() []createRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.creates)
}

func (f *clusterFixture) configUpdates() []updateRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.updates)
}

// writes returns the requests that changed the cluster, including failed ones.
func (f *clusterFixture) writes() []string {
	var writes []string
	for _, action := range f.clientset.Actions() {
		if verb := action.GetVerb(); verb != "get" && verb != "list" && verb != "watch" {
			writes = append(writes, verb+" "+action.GetResource().Resource)
		}
	}
	return writes
}

// actions counts the requests with verb on resource, including failed ones.
func (f *clusterFixture) actions(verb, resource string) int {
	count := 0
	for _, action := range f.clientset.Actions() {
		if action.GetVerb() == verb && action.GetResource().Resource == resource {
			count++
		}
	}
	return count
}

// createAttempts returns the Services that creates sent, including failed ones
// but no dry-runs.
func (f *clusterFixture) createAttempts() []*corev1.Service {
	var attempts []*corev1.Service
	for _, action := range f.clientset.Actions() {
		if create, ok := action.(k8stesting.CreateAction); ok && action.GetResource().Resource == "services" &&
			!isDryRunCreate(action) {
			attempts = append(attempts, create.GetObject().(*corev1.Service).DeepCopy())
		}
	}
	return attempts
}

// dryRuns returns the dry-run creates of Services, including failed ones.
func (f *clusterFixture) dryRuns() []k8stesting.CreateActionImpl {
	var dryRuns []k8stesting.CreateActionImpl
	for _, action := range f.clientset.Actions() {
		if isDryRunCreate(action) && action.GetResource().Resource == "services" {
			dryRuns = append(dryRuns, action.(k8stesting.CreateActionImpl))
		}
	}
	return dryRuns
}

// serviceWrites returns the verbs of the requests that changed Services,
// including failed ones. Dry-runs change nothing.
func (f *clusterFixture) serviceWrites() []string {
	var verbs []string
	for _, action := range f.clientset.Actions() {
		verb := action.GetVerb()
		if action.GetResource().Resource == "services" && verb != "get" && verb != "list" && verb != "watch" &&
			!isDryRunCreate(action) {
			verbs = append(verbs, verb)
		}
	}
	return verbs
}

func (f *clusterFixture) currentConfig() *admissionregistrationv1.MutatingWebhookConfiguration {
	GinkgoHelper()

	object, err := f.clientset.Tracker().Get(webhookConfigurationsResource, "", defaultWebhookName)
	Expect(err).NotTo(HaveOccurred())
	return object.(*admissionregistrationv1.MutatingWebhookConfiguration).DeepCopy()
}

func (f *clusterFixture) publishedKeyIDs() []string {
	GinkgoHelper()

	entries, err := parseMarkerKeySet(f.currentConfig().Annotations[markerKeysAnnotation])
	Expect(err).NotTo(HaveOccurred())
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		ids = append(ids, entry.ID)
	}
	return ids
}

// setKeySet stores value as the published key set, as an administrator could.
func (f *clusterFixture) setKeySet(value string) {
	GinkgoHelper()

	config := f.currentConfig()
	if config.Annotations == nil {
		config.Annotations = map[string]string{}
	}
	config.Annotations[markerKeysAnnotation] = value
	config.ResourceVersion = nextResourceVersion(config.ResourceVersion)
	Expect(f.clientset.Tracker().Update(webhookConfigurationsResource, config, "")).To(Succeed())
}

// webhookConfiguration mirrors lib/manifests/clusterip-webhook/webhook-config.yaml
// after the init container injected the caBundle.
func webhookConfiguration() *admissionregistrationv1.MutatingWebhookConfiguration {
	webhook := func(name, path string, sideEffects admissionregistrationv1.SideEffectClass, group string, resources ...string) admissionregistrationv1.MutatingWebhook {
		return admissionregistrationv1.MutatingWebhook{
			Name:                    name,
			AdmissionReviewVersions: []string{"v1"},
			SideEffects:             &sideEffects,
			FailurePolicy:           new(admissionregistrationv1.Ignore),
			ReinvocationPolicy:      new(admissionregistrationv1.IfNeededReinvocationPolicy),
			TimeoutSeconds:          new(int32(10)),
			Rules: []admissionregistrationv1.RuleWithOperations{{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule: admissionregistrationv1.Rule{
					APIGroups: []string{group}, APIVersions: []string{"v1"}, Resources: resources,
					Scope: new(admissionregistrationv1.NamespacedScope),
				},
			}},
			NamespaceSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key: "kubernetes.io/metadata.name", Operator: metav1.LabelSelectorOpNotIn, Values: slices.Clone(excludedNamespaces),
			}}},
			ClientConfig: admissionregistrationv1.WebhookClientConfig{
				Service: &admissionregistrationv1.ServiceReference{
					Namespace: "k2s-webhook", Name: "clusterip-webhook", Path: new(path), Port: new(int32(443)),
				},
				CABundle: []byte("serving CA"),
			},
		}
	}

	return &admissionregistrationv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name:            defaultWebhookName,
			ResourceVersion: "1",
			Labels:          map[string]string{"app.kubernetes.io/name": "clusterip-webhook"},
			Annotations:     map[string]string{"example.com/owner": "k2s"},
		},
		Webhooks: []admissionregistrationv1.MutatingWebhook{
			webhook("clusterip.k2s.io", "/mutate", admissionregistrationv1.SideEffectClassNone, "", "services"),
			webhook("workload.clusterip.k2s.io", "/mutate-workload", admissionregistrationv1.SideEffectClassNoneOnDryRun,
				"apps", "deployments", "statefulsets", "daemonsets"),
		},
	}
}

// nextResourceVersion returns the successor of a numeric resourceVersion. It
// runs inside reactors, so it must not assert.
func nextResourceVersion(resourceVersion string) string {
	version, _ := strconv.Atoi(resourceVersion)
	return strconv.Itoa(version + 1)
}

func newService(namespace, name string, selector map[string]string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.ServiceSpec{
			Selector: selector,
			Ports:    []corev1.ServicePort{{Port: 80, Protocol: corev1.ProtocolTCP}},
		},
	}
}

// managedFieldsEntry returns the entry of manager in the managed fields of a
// Service that owns fields, a FieldsV1 tree as the kube-apiserver records it.
func managedFieldsEntry(manager string, operation metav1.ManagedFieldsOperationType, fields string) metav1.ManagedFieldsEntry {
	return metav1.ManagedFieldsEntry{
		Manager:    manager,
		Operation:  operation,
		APIVersion: "v1",
		FieldsType: "FieldsV1",
		FieldsV1:   &metav1.FieldsV1{Raw: []byte(fields)},
	}
}

func newDeployment(namespace, name string, podLabels, nodeSelector map[string]string, created time.Time) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, CreationTimestamp: metav1.NewTime(created)},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: podLabels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: podLabels},
				Spec:       corev1.PodSpec{NodeSelector: nodeSelector},
			},
		},
	}
}

func newPod(namespace, name string, podLabels map[string]string, nodeName string, nodeSelector map[string]string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: podLabels},
		Spec:       corev1.PodSpec{NodeName: nodeName, NodeSelector: nodeSelector},
	}
}

func newNode(name, os string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{nodeOSKey: os}}}
}

// workloadRequest is the admission request of a Deployment CREATE.
func workloadRequest(namespace, name string, podLabels, nodeSelector map[string]string) *admissionv1.AdmissionRequest {
	GinkgoHelper()

	return newReview(false, newDeployment(namespace, name, podLabels, nodeSelector, time.Time{})).Request
}

// clusterIPOf returns the address that an answer to a Service request assigns.
func clusterIPOf(response *admissionv1.AdmissionResponse) string {
	GinkgoHelper()

	return assignedClusterIP(&admissionv1.AdmissionReview{Response: response})
}

// applyPatch applies the JSON patch of an answer to svc as the kube-apiserver does.
func applyPatch(svc *corev1.Service, response *admissionv1.AdmissionResponse) *corev1.Service {
	GinkgoHelper()

	Expect(response.Allowed).To(BeTrue())
	raw, err := json.Marshal(svc)
	Expect(err).NotTo(HaveOccurred())
	var document map[string]any
	Expect(json.Unmarshal(raw, &document)).To(Succeed())
	for _, operation := range patchOperations(response) {
		tokens := strings.Split(strings.TrimPrefix(operation.Path, "/"), "/")
		for i, token := range tokens {
			tokens[i] = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
		}
		parent := document
		for _, token := range tokens[:len(tokens)-1] {
			child, ok := parent[token].(map[string]any)
			Expect(ok).To(BeTrue(), "the parent of %q does not exist", operation.Path)
			parent = child
		}
		last := tokens[len(tokens)-1]
		switch operation.Op {
		case "add":
			parent[last] = operation.Value
		case "remove":
			Expect(parent).To(HaveKey(last))
			delete(parent, last)
		default:
			Fail("unexpected patch operation " + operation.Op)
		}
	}

	raw, err = json.Marshal(document)
	Expect(err).NotTo(HaveOccurred())
	patched := &corev1.Service{}
	Expect(json.Unmarshal(raw, patched)).To(Succeed())
	return patched
}

// forgeSignature replaces the signature of marker with random bytes.
func forgeSignature(marker string) string {
	GinkgoHelper()

	parts := strings.Split(marker, ".")
	Expect(parts).To(HaveLen(4))
	signature := make([]byte, 64)
	_, err := rand.Read(signature)
	Expect(err).NotTo(HaveOccurred())
	parts[3] = base64.RawURLEncoding.EncodeToString(signature)
	return strings.Join(parts, ".")
}

func forbidden() error {
	return k8serrors.NewForbidden(servicesResource.GroupResource(), "web", errors.New("denied"))
}

func alreadyExists() error {
	return k8serrors.NewAlreadyExists(servicesResource.GroupResource(), "web")
}

// quotaExceeded is the error of the ResourceQuota admission for a Service web
// that a namespace has no room for.
func quotaExceeded() error {
	return k8serrors.NewForbidden(servicesResource.GroupResource(), "web",
		errors.New("exceeded quota: team-quota, requested: services=1, used: services=1, limited: services=1"))
}

// ownerReferenceDenial is the error of the OwnerReferencesPermissionEnforcement
// admission plugin for a Service web with an owner reference that blocks the
// deletion of an owner whose finalizers the webhook may not update.
func ownerReferenceDenial() error {
	return k8serrors.NewForbidden(servicesResource.GroupResource(), "web", errors.New(
		"cannot set blockOwnerDeletion if an ownerReference refers to a resource you can't set finalizers on: , <nil>"))
}

// beingDeleted is the error of the kube-apiserver for a create of a Service web
// while a Service web exists that is being deleted.
func beingDeleted() error {
	err := k8serrors.NewAlreadyExists(servicesResource.GroupResource(), "web")
	err.ErrStatus.Message = "object is being deleted: " + err.ErrStatus.Message
	return err
}

// webhookDenial is the error of the kube-apiserver for a request that the
// admission webhook name denied with result.
func webhookDenial(name string, result metav1.Status) error {
	result.Code = max(result.Code, http.StatusBadRequest)
	result.Status = metav1.StatusFailure
	result.Message = fmt.Sprintf("admission webhook %q denied the request: %s", name, result.Message)
	return &k8serrors.StatusError{ErrStatus: result}
}

// policyDenial is the error of the kube-apiserver for a Service web that a
// ValidatingAdmissionPolicy denied with reason, its code and message.
func policyDenial(reason metav1.StatusReason, code int32, message string) error {
	message = "ValidatingAdmissionPolicy 'deny' with binding 'deny' denied request: " + message
	err := k8serrors.NewForbidden(servicesResource.GroupResource(), "web", errors.New(message))
	err.ErrStatus.Reason = reason
	err.ErrStatus.Code = code
	err.ErrStatus.Details.Causes = append(err.ErrStatus.Details.Causes, metav1.StatusCause{Message: message})
	return err
}

// clusterIPAllocated is the error of the kube-apiserver for a Service name that
// requests the clusterIP ip of another Service.
func clusterIPAllocated(name, ip string) error {
	return k8serrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Service").GroupKind(), name,
		field.ErrorList{field.Invalid(field.NewPath("spec", "clusterIPs").Index(0), ip,
			"failed to allocate IP "+ip+": provided IP is already allocated")})
}

// othersService is a Service web in team-a that another client creates.
func othersService() *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "web",
			Namespace:       "team-a",
			UID:             "other-client",
			ResourceVersion: "7",
			Labels:          map[string]string{"owner": "other-client"},
		},
		Spec: corev1.ServiceSpec{
			Selector:   map[string]string{"app": "other"},
			Ports:      []corev1.ServicePort{{Port: 8080, Protocol: corev1.ProtocolTCP}},
			ClusterIP:  "172.21.0.99",
			ClusterIPs: []string{"172.21.0.99"},
		},
	}
}

// syncBuffer is a buffer that log handlers may write to concurrently.
type syncBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

// records returns the logged records with message, decoded from JSON.
func (b *syncBuffer) records(message string) []map[string]any {
	GinkgoHelper()

	var records []map[string]any
	for line := range strings.Lines(b.String()) {
		var record map[string]any
		Expect(json.Unmarshal([]byte(line), &record)).To(Succeed(), line)
		if record[slog.MessageKey] == message {
			records = append(records, record)
		}
	}
	return records
}

// record returns the only logged record with message.
func (b *syncBuffer) record(message string) map[string]any {
	GinkgoHelper()

	records := b.records(message)
	Expect(records).To(HaveLen(1), "records with message %q", message)
	return records[0]
}

// captureLogs records the logs of the webhook as JSON for the rest of the spec.
func captureLogs() *syncBuffer {
	buffer := &syncBuffer{}
	previous := slog.Default()
	previousWriter, previousFlags := log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewJSONHandler(buffer, &slog.HandlerOptions{Level: slog.LevelDebug})))
	DeferCleanup(func() {
		slog.SetDefault(previous)
		log.SetOutput(previousWriter)
		log.SetFlags(previousFlags)
	})
	return buffer
}

// expectOutcome expects record to report at level the outcome of a recreate of
// the Service web in team-a that did not replace it.
func expectOutcome(record map[string]any, level string, restored bool) {
	GinkgoHelper()

	Expect(record).To(HaveKeyWithValue(slog.LevelKey, level))
	Expect(record).To(HaveKeyWithValue("namespace", "team-a"))
	Expect(record).To(HaveKeyWithValue("name", "web"))
	Expect(record).To(HaveKey("clusterIP"))
	Expect(record).To(HaveKey("error"))
	Expect(record).To(HaveKeyWithValue("restored", restored))
}

// reservedUntil returns the end of the hold of allocator on ip, or the zero time.
func reservedUntil(allocator *IPAllocator, ip string) time.Time {
	allocator.mu.Lock()
	defer allocator.mu.Unlock()
	return allocator.inFlight[ip]
}

// deadlineClientset honors the deadlines of Service requests, which the fake
// clientset ignores: a create that hang selects waits for its deadline, as one
// to an unresponsive kube-apiserver does, and a delete waits deleteDelay first.
// Dry-run creates pass through unless hangDryRuns makes all of them wait. It
// records the dry-run, the deadline, the time left until it when the create
// was sent and the result of every create that may wait. afterDelete runs after
// every successful delete and beforeCreate before every create; both run
// outside the lock of the fake clientset, so they may admit Services.
type deadlineClientset struct {
	*fake.Clientset
	hang         func(*corev1.Service) bool
	hangDryRuns  bool
	deleteDelay  time.Duration
	afterDelete  func()
	beforeCreate func(*corev1.Service)

	mu      sync.Mutex
	creates []deadlineCreate
}

type deadlineCreate struct {
	dryRun   bool
	restore  bool
	deadline time.Time
	left     time.Duration
	err      error
}

func (c *deadlineClientset) CoreV1() typedcorev1.CoreV1Interface {
	return &deadlineCoreV1{CoreV1Interface: c.Clientset.CoreV1(), clientset: c}
}

func (c *deadlineClientset) recorded() []deadlineCreate {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.creates)
}

type deadlineCoreV1 struct {
	typedcorev1.CoreV1Interface
	clientset *deadlineClientset
}

func (c *deadlineCoreV1) Services(namespace string) typedcorev1.ServiceInterface {
	return &deadlineServices{ServiceInterface: c.CoreV1Interface.Services(namespace), clientset: c.clientset}
}

type deadlineServices struct {
	typedcorev1.ServiceInterface
	clientset *deadlineClientset
}

func (s *deadlineServices) Create(ctx context.Context, svc *corev1.Service, opts metav1.CreateOptions) (*corev1.Service, error) {
	if s.clientset.beforeCreate != nil {
		s.clientset.beforeCreate(svc)
	}
	dryRun := slices.Contains(opts.DryRun, metav1.DryRunAll)
	if dryRun && !s.clientset.hangDryRuns {
		return s.ServiceInterface.Create(ctx, svc, opts)
	}
	deadline, _ := ctx.Deadline()
	left := time.Until(deadline)
	var created *corev1.Service
	var err error
	if dryRun || s.clientset.hang != nil && s.clientset.hang(svc) {
		<-ctx.Done()
		err = &url.Error{Op: "Post", URL: "https://kube-apiserver/api/v1/namespaces/" + svc.Namespace + "/services", Err: ctx.Err()}
	} else {
		created, err = s.ServiceInterface.Create(ctx, svc, opts)
	}
	s.clientset.mu.Lock()
	s.clientset.creates = append(s.clientset.creates,
		deadlineCreate{dryRun: dryRun, restore: svc.Spec.ClusterIP != "", deadline: deadline, left: left, err: err})
	s.clientset.mu.Unlock()
	return created, err
}

func (s *deadlineServices) Delete(ctx context.Context, name string, opts metav1.DeleteOptions) error {
	timer := time.NewTimer(s.clientset.deleteDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return &url.Error{Op: "Delete", URL: "https://kube-apiserver/api/v1/services/" + name, Err: ctx.Err()}
	case <-timer.C:
	}
	if err := s.ServiceInterface.Delete(ctx, name, opts); err != nil {
		return err
	}
	if s.clientset.afterDelete != nil {
		s.clientset.afterDelete()
	}
	return nil
}
