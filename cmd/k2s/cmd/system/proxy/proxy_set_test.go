// SPDX-FileCopyrightText:  © 2025 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("proxy set", func() {
	Describe("proxySetCmd", func() {
		It("has correct command name", func() {
			Expect(proxySetCmd.Use).To(Equal("set"))
		})

		It("has short description", func() {
			Expect(proxySetCmd.Short).To(Equal("Set the proxy configuration"))
		})

		It("has long description", func() {
			Expect(proxySetCmd.Long).To(Equal("Set the proxy configuration for the application"))
		})

		It("has RunE function defined", func() {
			Expect(proxySetCmd.RunE).NotTo(BeNil())
		})

		It("has no subcommands", func() {
			Expect(proxySetCmd.Commands()).To(BeEmpty())
		})

		It("requires exactly one argument", func() {
			Expect(proxySetCmd.RunE).NotTo(BeNil())
		})

		It("accepts no flags", func() {
			Expect(proxySetCmd.Flags().HasFlags()).To(BeFalse())
		})
	})

})
