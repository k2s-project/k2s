// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package upgrade

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/k2s-project/k2s/cmd/k2s/cmd/common"
	systemupgrade "github.com/k2s-project/k2s/cmd/k2s/cmd/system/upgrade"
	"github.com/k2s-project/k2s/cmd/k2s/utils/logging"
	contracts "github.com/k2s-project/k2s/internal/contracts/config"
	coreconfig "github.com/k2s-project/k2s/internal/core/config"
	bl "github.com/k2s-project/k2s/internal/logging"
	"github.com/k2s-project/k2s/internal/provider"
	"github.com/k2s-project/k2s/internal/providers/kubeconfig"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestUpgrade(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "node upgrade Unit Tests", Label("unit", "ci"))
}

const nodePackageName = "debian13-node-v1.8.0.zip"

type testNodeProvider struct {
	provider.NodeProvider
	calls []provider.NodeUpgradeConfig
	err   error
}

func (p *testNodeProvider) Upgrade(cfg provider.NodeUpgradeConfig) error {
	p.calls = append(p.calls, cfg)
	return p.err
}

var _ = Describe("node upgrade", func() {
	var nodePackageDir string

	BeforeEach(func() {
		nodePackageDir = GinkgoT().TempDir()
		for _, name := range []string{nodePackageName, "debian13-node.txt"} {
			Expect(os.WriteFile(filepath.Join(nodePackageDir, name), []byte("zip"), 0o600)).To(Succeed())
		}
	})

	DescribeTable("requires --node and --path",
		func(args []string) {
			cmd := NewCmd()
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			cmd.SetArgs(args)

			Expect(cmd.Execute()).To(MatchError(ContainSubstring("required flag(s)")))
		},
		Entry("without flags", []string{}),
		Entry("without --path", []string{"--node", "k2s-nodepkg-debian13"}),
		Entry("without --node", []string{"--path", nodePackageName}),
	)

	DescribeTable("rejects invalid input before the command context is loaded",
		func(nodeName string, packageName string, expectedErr string, extraArgs ...string) {
			cmd := NewCmd()
			cmd.Flags().Bool(common.OutputFlagName, false, "")
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			cmd.SetArgs(append([]string{"--node", nodeName, "--path", filepath.Join(nodePackageDir, packageName)}, extraArgs...))

			Expect(cmd.Execute()).To(MatchError(ContainSubstring(expectedErr)))
		},
		Entry("missing node package", "k2s-nodepkg-debian13", "missing.zip", "does not exist"),
		Entry("node package that is not a zip file", "k2s-nodepkg-debian13", "debian13-node.txt", "must be a .zip file"),
		Entry("invalid node name", "k2s-nodepkg-debian13;hostname", nodePackageName, "invalid node name"),
		Entry("unexpected argument", "k2s-nodepkg-debian13", nodePackageName, "unknown command", "unexpected"),
	)

	When("K2s is installed", func() {
		BeforeEach(func() {
			if runtime.GOOS == "linux" {
				Skip("on Linux, the K8s context check reads the kubeconfig of the local K2s cluster from /etc/kubernetes/admin.conf")
			}
		})

		It("upgrades the node with the validated config", func() {
			nodeProvider := &testNodeProvider{}
			nodePackage := filepath.Join(nodePackageDir, nodePackageName)

			err := execute(NewCmd(), newCmdContext(nodeProvider), "--node", "K2S-NODEPKG-DEBIAN13", "--path", nodePackage, "--output")

			Expect(err).ToNot(HaveOccurred())
			Expect(nodeProvider.calls).To(Equal([]provider.NodeUpgradeConfig{{NodeName: "k2s-nodepkg-debian13", NodePackagePath: nodePackage, ShowOutput: true}}))
		})

		It("returns the provider failure", func() {
			providerErr := errors.New("node upgrade failed during drain")
			nodeProvider := &testNodeProvider{err: providerErr}

			err := execute(NewCmd(), newCmdContext(nodeProvider), "--node", "k2s-nodepkg-debian13", "--path", filepath.Join(nodePackageDir, nodePackageName))

			Expect(err).To(MatchError(providerErr))
			Expect(nodeProvider.calls).To(HaveLen(1))
		})

		DescribeTable("makes the same provider call and returns the same error as 'k2s system upgrade --node'",
			func(packageName string, providerErr error, expectedCalls int, flags ...string) {
				args := append([]string{"--path", filepath.Join(nodePackageDir, packageName)}, flags...)

				nodeUpgradeProvider := &testNodeProvider{err: providerErr}
				nodeUpgradeErr := execute(NewCmd(), newCmdContext(nodeUpgradeProvider), args...)

				DeferCleanup(resetFlags, systemupgrade.UpgradeCmd)
				systemUpgradeProvider := &testNodeProvider{err: providerErr}
				systemUpgradeErr := execute(systemupgrade.UpgradeCmd, newCmdContext(systemUpgradeProvider), args...)

				Expect(nodeUpgradeProvider.calls).To(HaveLen(expectedCalls), "'k2s node upgrade' error: %v", nodeUpgradeErr)
				Expect(systemUpgradeProvider.calls).To(Equal(nodeUpgradeProvider.calls))
				Expect(fmt.Sprint(systemUpgradeErr)).To(Equal(fmt.Sprint(nodeUpgradeErr)))
			},
			Entry("upgrade", nodePackageName, nil, 1, "--node", "k2s-nodepkg-debian13"),
			Entry("upgrade with short flags and output", nodePackageName, nil, 1, "-n", "K2S-NODEPKG-DEBIAN13", "-o"),
			Entry("provider failure", nodePackageName, errors.New("node upgrade failed during drain"), 1, "--node", "k2s-nodepkg-debian13"),
			Entry("missing node package", "missing.zip", nil, 0, "--node", "k2s-nodepkg-debian13"),
			Entry("invalid node name", nodePackageName, nil, 0, "--node", "k2s_nodepkg_debian13"),
		)
	})
})

// newCmdContext prepares an installed K2s setup and returns a command context with the given node provider.
func newCmdContext(nodeProvider provider.NodeProvider) *common.CmdContext {
	dir := GinkgoT().TempDir()
	Expect(coreconfig.WriteRuntimeConfig(dir, "k2s", false, "test", "test-cluster", "kubemaster", false)).To(Succeed())
	kubeConfigPath := filepath.Join(dir, kubeconfig.DefaultFileName)
	data := `apiVersion: v1
kind: Config
current-context: test-context
contexts:
- name: test-context
  context:
    cluster: test-cluster
    user: test-user
`
	Expect(os.WriteFile(kubeConfigPath, []byte(data), 0o600)).To(Succeed())

	// The upgrade switches to a dedicated CLI log file and back; keep both log files in the test directory.
	GinkgoT().Setenv(bl.LogRootEnvVar, filepath.Join(dir, "logs"))
	bl.ResetRootLogDirCache()
	defaultLogger := slog.Default()
	logger := logging.NewSlogger()
	DeferCleanup(func() {
		logger.Close()
		slog.SetDefault(defaultLogger)
		bl.ResetRootLogDirCache()
	})

	host := contracts.NewHostConfig(contracts.NewKubeConfig(dir, "", kubeConfigPath), nil, dir, dir, dir)
	return common.NewCmdContext(contracts.NewK2sConfig(host, nil), logger, &provider.Registry{Node: nodeProvider})
}

func execute(cmd *cobra.Command, cmdContext *common.CmdContext, args ...string) error {
	if cmd.Flags().Lookup(common.OutputFlagName) == nil {
		cmd.Flags().BoolP(common.OutputFlagName, common.OutputFlagShorthand, false, common.OutputFlagUsage)
	}
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetContext(context.WithValue(context.Background(), common.ContextKeyCmdContext, cmdContext))
	cmd.SetArgs(args)
	return cmd.Execute()
}

// resetFlags restores the defaults of a command that is shared between tests.
func resetFlags(cmd *cobra.Command) {
	cmd.Flags().VisitAll(func(flag *pflag.Flag) {
		_ = flag.Value.Set(flag.DefValue)
		flag.Changed = false
	})
}
