// SPDX-FileCopyrightText: (C) 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestPodSelection(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Deployment Pod Selection Unit Tests", Label("unit", "ci"))
}

var _ = Describe("deployment pod selection", func() {
	var deployment *appsv1.Deployment
	var replicaSets []appsv1.ReplicaSet

	BeforeEach(func() {
		deployment = &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
			Name: "albums-win1", Namespace: "k2s", UID: "deployment",
		}}
		replicaSets = []appsv1.ReplicaSet{
			{ObjectMeta: metav1.ObjectMeta{UID: "old", OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(deployment, appsv1.SchemeGroupVersion.WithKind("Deployment")),
			}}},
			{ObjectMeta: metav1.ObjectMeta{UID: "replacement", OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(deployment, appsv1.SchemeGroupVersion.WithKind("Deployment")),
			}}},
		}
	})

	It("selects the ready replacement instead of a terminating pod", func() {
		old := selectionPod("old", "old")
		now := metav1.Now()
		old.DeletionTimestamp = &now
		replacement := selectionPod("replacement", "replacement")

		pod, err := readyPodOfDeployment(deployment, replicaSets, []corev1.Pod{old, replacement})
		Expect(err).NotTo(HaveOccurred())
		Expect(pod.Name).To(Equal("replacement"))
	})

	It("rejects pods without confirmed readiness, running state or an IP", func() {
		unready := selectionPod("unready", "old")
		unready.Status.Conditions[0].Status = corev1.ConditionFalse
		noCondition := selectionPod("no-condition", "old")
		noCondition.Status.Conditions = nil
		pending := selectionPod("pending", "old")
		pending.Status.Phase = corev1.PodPending
		noIP := selectionPod("no-ip", "old")
		noIP.Status.PodIP = ""

		pod, err := readyPodOfDeployment(deployment, replicaSets, []corev1.Pod{unready, noCondition, pending, noIP})
		Expect(pod).To(BeNil())
		Expect(err).To(MatchError(ContainSubstring("no ready, non-terminating Pod with an IP")))
	})

	It("does not select a similarly named pod from another deployment", func() {
		unrelated := selectionPod("albums-win1-unrelated", "unrelated")
		replicaSets = append(replicaSets, appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
			UID: "unrelated", OwnerReferences: []metav1.OwnerReference{{
				Kind: "Deployment", UID: "other-deployment", Controller: boolPtr(true),
			}},
		}})
		ready := selectionPod("owned", "replacement")

		pod, err := readyPodOfDeployment(deployment, replicaSets, []corev1.Pod{unrelated, ready})
		Expect(err).NotTo(HaveOccurred())
		Expect(pod.Name).To(Equal("owned"))
	})

	It("reports the deployment and namespace when no pods are available", func() {
		pod, err := readyPodOfDeployment(deployment, replicaSets, nil)
		Expect(pod).To(BeNil())
		Expect(err).To(MatchError(ContainSubstring("Deployment 'albums-win1' in namespace 'k2s'")))
	})
})

func selectionPod(name string, replicaSetUID types.UID) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "k2s",
			OwnerReferences: []metav1.OwnerReference{{
				Kind: "ReplicaSet", UID: replicaSetUID, Controller: boolPtr(true),
			}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning, PodIP: "172.20.1.5",
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
}

func boolPtr(value bool) *bool {
	return &value
}
