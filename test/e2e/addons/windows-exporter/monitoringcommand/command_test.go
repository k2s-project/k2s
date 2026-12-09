// SPDX-FileCopyrightText: © 2026 The K2s Authors
//
// SPDX-License-Identifier: Apache-2.0

package monitoringcommand

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("monitoring command timeout", func() {
	It("keeps a timed-out command active until it exits", func() {
		exited := make(chan struct{})
		command := New(exited)
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()

		Expect(command.Wait(ctx)).To(MatchError(context.DeadlineExceeded))
		Expect(command.Running()).To(BeTrue())

		close(exited)
		Expect(command.Running()).To(BeFalse())
		Expect(command.Wait(context.Background())).To(Succeed())
	})
})
