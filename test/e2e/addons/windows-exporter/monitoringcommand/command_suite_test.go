// SPDX-FileCopyrightText: © 2026 The K2s Authors
//
// SPDX-License-Identifier: Apache-2.0

package monitoringcommand

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestMonitoringCommand(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Monitoring command timeout unit tests", Label("unit", "ci"))
}
