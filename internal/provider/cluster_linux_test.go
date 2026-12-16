//go:build linux

// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package provider

import (
	"encoding/json"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("nodeRole", Label("unit"), func() {
	DescribeTable("derives the role from the node labels",
		func(labels map[string]string, want string) {
			Expect(nodeRole(labels)).To(Equal(want))
		},
		Entry("control plane", map[string]string{"node-role.kubernetes.io/control-plane": "", "kubernetes.io/role": "worker"}, "control-plane"),
		Entry("worker labeled by K2s", map[string]string{"kubernetes.io/role": "worker"}, "worker"),
		Entry("other node-role label", map[string]string{"node-role.kubernetes.io/infra": ""}, "infra"),
		Entry("no role", map[string]string{"kubernetes.io/os": "linux"}, ""),
	)
})

var _ = Describe("toPodStatus", Label("unit"), func() {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	DescribeTable("derives the Pod status from phase and container states",
		func(podJson string, wantStatus string, wantReady string, wantRestarts string, wantRunning bool) {
			var pod k8sPodItem
			Expect(json.Unmarshal([]byte(podJson), &pod)).To(Succeed())

			result := toPodStatus(pod, now)

			Expect(result.Status).To(Equal(wantStatus))
			Expect(result.Ready).To(Equal(wantReady))
			Expect(result.Restarts).To(Equal(wantRestarts))
			Expect(result.IsRunning).To(Equal(wantRunning))
			Expect(result.Age).To(Equal("1h"))
		},
		Entry("all containers running and ready",
			`{"metadata":{"creationTimestamp":"2026-01-01T11:00:00Z"},"spec":{"containers":[{"name":"a"},{"name":"b"}]},
			"status":{"phase":"Running","conditions":[{"type":"PodScheduled","status":"True"},{"type":"Ready","status":"True"}],"containerStatuses":[
				{"ready":true,"restartCount":1,"state":{"running":{}}},
				{"ready":true,"restartCount":2,"state":{"running":{}}}]}}`,
			"Running", "2/2", "3", true),
		Entry("all containers ready but Pod Ready condition false",
			`{"metadata":{"creationTimestamp":"2026-01-01T11:00:00Z"},"spec":{"containers":[{"name":"a"}]},
			"status":{"phase":"Running","conditions":[{"type":"Ready","status":"False"}],"containerStatuses":[
				{"ready":true,"restartCount":0,"state":{"running":{}}}]}}`,
			"Running", "1/1", "0", false),
		Entry("all containers ready but Pod Ready condition missing",
			`{"metadata":{"creationTimestamp":"2026-01-01T11:00:00Z"},"spec":{"containers":[{"name":"a"}]},
			"status":{"phase":"Running","containerStatuses":[
				{"ready":true,"restartCount":0,"state":{"running":{}}}]}}`,
			"Running", "1/1", "0", false),
		Entry("container running but not ready",
			`{"metadata":{"creationTimestamp":"2026-01-01T11:00:00Z"},"spec":{"containers":[{"name":"a"}]},
			"status":{"phase":"Running","containerStatuses":[{"ready":false,"restartCount":22,"state":{"running":{}}}]}}`,
			"Running", "0/1", "22", false),
		Entry("one of two containers ready",
			`{"metadata":{"creationTimestamp":"2026-01-01T11:00:00Z"},"spec":{"containers":[{"name":"a"},{"name":"b"}]},
			"status":{"phase":"Running","containerStatuses":[
				{"ready":true,"restartCount":0,"state":{"running":{}}},
				{"ready":false,"restartCount":0,"state":{"running":{}}}]}}`,
			"Running", "1/2", "0", false),
		Entry("container waiting with a reason",
			`{"metadata":{"creationTimestamp":"2026-01-01T11:00:00Z"},"spec":{"containers":[{"name":"a"}]},
			"status":{"phase":"Running","containerStatuses":[{"ready":false,"restartCount":5,"state":{"waiting":{"reason":"CrashLoopBackOff"}}}]}}`,
			"CrashLoopBackOff", "0/1", "5", false),
		Entry("container terminated with a reason",
			`{"metadata":{"creationTimestamp":"2026-01-01T11:00:00Z"},"spec":{"containers":[{"name":"a"}]},
			"status":{"phase":"Running","containerStatuses":[{"ready":false,"restartCount":0,"state":{"terminated":{"reason":"Error"}}}]}}`,
			"Error", "0/1", "0", false),
		Entry("no container started yet",
			`{"metadata":{"creationTimestamp":"2026-01-01T11:00:00Z"},"spec":{"containers":[{"name":"a"}]},"status":{"phase":"Pending"}}`,
			"Pending", "0/1", "0", false),
	)
})
