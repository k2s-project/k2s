// SPDX-FileCopyrightText:  © 2024 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package users

import (
	"errors"
	"log/slog"
	"runtime"
	"testing"

	"github.com/k2s-project/k2s/cmd/k2s/cmd/common"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestUsersPkg(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "users cmd Unit Tests", Label("unit", "ci", "users"))
}

var _ = BeforeSuite(func() {
	slog.SetDefault(slog.New(logr.ToSlogHandler(GinkgoLogr)))
})

var _ = Describe("users pkg", func() {
	Describe("add cmd", func() {
		DescribeTable("rejects unsupported hosts before reading setup or user data",
			func(flag string) {
				if runtime.GOOS != "linux" {
					Skip("Linux host only")
				}
				cmd := newAddCommand()
				cmd.SetArgs([]string{flag, "non-existent"})

				err := cmd.Execute()

				failure, ok := errors.AsType[*common.CmdFailure](err)
				Expect(ok).To(BeTrue())
				Expect(failure.Severity).To(Equal(common.SeverityWarning))
				Expect(failure.Code).To(Equal("users-add-not-supported"))
				Expect(failure.Message).To(ContainSubstring("No changes were made"))
			},
			Entry("by name", "--username"),
			Entry("by ID", "--id"),
		)

		Describe("newUserNotFoundFailure", func() {
			It("returns cmd failure with warn level severity", func() {
				input := errors.New("oops")

				actual := newUserNotFoundFailure(input)

				Expect(actual.Severity).To(Equal(common.SeverityWarning))
				Expect(actual.Code).To(Equal("user-not-found"))
				Expect(actual.Message).To(Equal("oops"))
			})
		})
	})
})
