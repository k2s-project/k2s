// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package install

import (
	"testing"

	"github.com/k2s-project/k2s/cmd/k2s/utils/tz"

	"github.com/k2s-project/k2s/cmd/k2s/cmd/common"
	ic "github.com/k2s-project/k2s/cmd/k2s/cmd/install/config"

	"github.com/k2s-project/k2s/internal/contracts/config"
	r "github.com/k2s-project/k2s/internal/test/reflection"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/mock"
)

type mockObject struct {
	mock.Mock
}

func (m *mockObject) Install(kind ic.Kind, cmd *cobra.Command, buildCmdFunc func(config *ic.InstallConfig) (cmd string, err error), cmdSession common.CmdSession) error {
	args := m.Called(kind, cmd, buildCmdFunc, cmdSession)

	return args.Error(0)
}

type mockTzConfigWorkspaceHandle struct {
	mock.Mock
}

func (m *mockTzConfigWorkspaceHandle) Release() error {
	args := m.Called()
	return args.Error(0)
}

func SetupTimezoneConfigMock() {
	mockTimezoneConfigWorkspaceHandle := &mockTzConfigWorkspaceHandle{}
	mockTimezoneConfigWorkspaceHandle.On(r.GetFunctionName(mockTimezoneConfigWorkspaceHandle.Release)).Return(nil)

	createTzHandleFunc = func(config *config.KubeConfig) (tz.ConfigWorkspaceHandle, error) {
		return mockTimezoneConfigWorkspaceHandle, nil
	}
}

func TestInstall(t *testing.T) {
	RegisterFailHandler(Fail)
	SetupTimezoneConfigMock()
	RunSpecs(t, "install Unit Tests", Label("unit", "ci"))
}

var _ = Describe("install", func() {
	Describe("install", func() {
		When("error while receiving Linux-only flag value occurred", func() {
			It("returns error", func() {
				cmd := &cobra.Command{}

				Expect(install(cmd, nil)).ToNot(Succeed())
			})
		})

		When("arguments are passed", func() {
			It("rejects them instead of running the installer", func() {
				Expect(InstallCmd.Args).ToNot(BeNil())
				Expect(InstallCmd.Args(InstallCmd, nil)).To(Succeed())
				Expect(InstallCmd.Args(InstallCmd, []string{"buildonly"})).ToNot(Succeed())
			})
		})
	})

	Describe("linux-runtime flag", func() {
		BeforeEach(func() {
			DeferCleanup(func() {
				flag := InstallCmd.Flags().Lookup(ic.LinuxRuntimeFlagName)
				Expect(flag.Value.Set("")).To(Succeed())
				flag.Changed = false
			})
		})

		It("selects crio when the flag is not given", func() {
			installConfig, err := ic.NewInstallConfigAccess().Load(kind, InstallCmd.Flags())

			Expect(err).ToNot(HaveOccurred())
			Expect(installConfig.LinuxRuntime).To(Equal("crio"))
		})

		It("selects containerd on request", func() {
			Expect(InstallCmd.Flags().Set(ic.LinuxRuntimeFlagName, "containerd")).To(Succeed())

			installConfig, err := ic.NewInstallConfigAccess().Load(kind, InstallCmd.Flags())

			Expect(err).ToNot(HaveOccurred())
			Expect(installConfig.LinuxRuntime).To(Equal("containerd"))
		})

		It("fails to load the install config for an unsupported runtime", func() {
			Expect(InstallCmd.Flags().Set(ic.LinuxRuntimeFlagName, "foo")).To(Succeed())

			installConfig, err := ic.NewInstallConfigAccess().Load(kind, InstallCmd.Flags())

			Expect(installConfig).To(BeNil())
			Expect(err).To(MatchError(ContainSubstring("invalid Linux container runtime 'foo'")))
		})
	})
})
