// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Linux registry addon", func() {
	Describe("waitForRegistryReachable", func() {
		It("waits until the registry answers", func() {
			probes := stubRegistryReachable(func(probe int) bool { return probe == 3 })

			Expect(waitForRegistryReachable(context.Background(), time.Minute, time.Millisecond)).To(BeTrue())

			Expect(*probes).To(Equal(3))
		})

		It("gives up when the registry does not answer in time", func() {
			probes := stubRegistryReachable(func(int) bool { return false })

			Expect(waitForRegistryReachable(context.Background(), 20*time.Millisecond, time.Millisecond)).To(BeFalse())

			Expect(*probes).To(BeNumerically(">", 1))
		})

		It("stops waiting when the operation is cancelled", func() {
			probes := stubRegistryReachable(func(int) bool { return false })
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			Expect(waitForRegistryReachable(ctx, time.Minute, time.Minute)).To(BeFalse())

			Expect(*probes).To(Equal(1))
		})
	})
})

// stubRegistryReachable replaces the reachability probe and returns the number of probes made.
func stubRegistryReachable(reachable func(probe int) bool) *int {
	probes := 0
	original := registryReachableHost
	registryReachableHost = func() (string, bool) {
		probes++
		return "k2s.registry.local", reachable(probes)
	}
	DeferCleanup(func() { registryReachableHost = original })
	return &probes
}
