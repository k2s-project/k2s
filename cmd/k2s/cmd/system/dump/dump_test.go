// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package dump

import (
	"context"
	"errors"
	"sync"

	"github.com/k2s-project/k2s/cmd/k2s/cmd/common"
	"github.com/k2s-project/k2s/internal/provider"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

type fakeSystemProvider struct {
	provider.SystemProvider

	calls []provider.SystemDumpConfig
	err   error
}

func (p *fakeSystemProvider) Dump(cfg provider.SystemDumpConfig) error {
	p.calls = append(p.calls, cfg)
	return p.err
}

var _ = Describe("system dump command", func() {
	var systemProvider *fakeSystemProvider

	BeforeEach(func() {
		systemProvider = &fakeSystemProvider{}
	})

	DescribeTable("passes the node selection to the system provider",
		func(args []string, expectedNodes string) {
			Expect(executeDump(systemProvider, args...)).To(Succeed())

			Expect(systemProvider.calls).To(HaveLen(1))
			Expect(systemProvider.calls[0].Nodes).To(Equal(expectedNodes))
		},
		Entry("no node flag selects no additional node", []string{}, ""),
		Entry("only --node selects that node", []string{"--node", "worker-1"}, "worker-1"),
		Entry("only --nodes selects all listed nodes", []string{"--nodes", "worker-1,worker-2"}, "worker-1,worker-2"),
		Entry("--nodes takes precedence over --node", []string{"--node", "worker-3", "--nodes", "worker-1,worker-2"}, "worker-1,worker-2"),
		Entry("--nodes takes precedence regardless of flag order", []string{"--nodes", "worker-1,worker-2", "--node", "worker-3"}, "worker-1,worker-2"),
		Entry("an empty --nodes value falls back to --node", []string{"--nodes=", "--node", "worker-3"}, "worker-3"),
		Entry("a blank --nodes value falls back to --node", []string{"--nodes", "   ", "--node", "worker-3"}, "worker-3"),
		Entry("an empty --nodes value without --node selects no additional node", []string{"--nodes="}, ""),
		Entry("surrounding whitespace is trimmed from --nodes", []string{"--nodes", "  worker-1,worker-2  "}, "worker-1,worker-2"),
		Entry("surrounding whitespace is trimmed from --node", []string{"--node", "  worker-1  "}, "worker-1"),
		Entry("unknown node names are passed on for the provider to report", []string{"--node", "worker-1", "--nodes", "ghost,worker-1"}, "ghost,worker-1"),
	)

	It("rejects --nodes without a value before calling the provider", func() {
		err := executeDump(systemProvider, "--node", "worker-1", "--nodes")

		Expect(err).To(MatchError(ContainSubstring("flag needs an argument: --nodes")))
		Expect(systemProvider.calls).To(BeEmpty())
	})

	It("passes -S and -o to the system provider", func() {
		Expect(executeDump(systemProvider, "-S", "-o")).To(Succeed())

		Expect(systemProvider.calls).To(ConsistOf(provider.SystemDumpConfig{SkipOpenDump: true, ShowOutput: true}))
	})

	It("does not reuse flag values from an earlier run", func() {
		Expect(executeDump(systemProvider, "--nodes", "worker-1,worker-2", "-S", "-o")).To(Succeed())
		Expect(executeDump(systemProvider)).To(Succeed())

		Expect(systemProvider.calls).To(HaveLen(2))
		Expect(systemProvider.calls[1]).To(Equal(provider.SystemDumpConfig{}))
	})

	It("returns the provider error", func() {
		systemProvider.err = errors.New("dump failed")

		err := executeDump(systemProvider, "--nodes", "worker-1")

		Expect(err).To(MatchError("dump failed"))
		Expect(systemProvider.calls).To(HaveLen(1))
	})
})

var (
	testRootOnce sync.Once
	testRootCmd  *cobra.Command
)

// executeDump runs the real DumpCmd below a root command that carries the
// persistent output flag like the k2s root command does, so cobra's flag
// parsing is part of the test.
func executeDump(systemProvider provider.SystemProvider, args ...string) error {
	testRootOnce.Do(func() {
		testRootCmd = &cobra.Command{Use: "k2s", SilenceUsage: true, SilenceErrors: true}
		testRootCmd.PersistentFlags().BoolP(common.OutputFlagName, common.OutputFlagShorthand, false, common.OutputFlagUsage)
		testRootCmd.AddCommand(DumpCmd)
		testRootCmd.SetOut(GinkgoWriter)
		testRootCmd.SetErr(GinkgoWriter)
	})

	resetFlags(testRootCmd.PersistentFlags())
	resetFlags(DumpCmd.Flags())

	cmdContext := common.NewCmdContext(nil, nil, &provider.Registry{System: systemProvider})
	ctx := context.WithValue(context.Background(), common.ContextKeyCmdContext, cmdContext)
	// cobra keeps a subcommand context from an earlier run, so set it explicitly.
	DumpCmd.SetContext(ctx)

	testRootCmd.SetArgs(append([]string{"dump"}, args...))
	return testRootCmd.ExecuteContext(ctx)
}

func resetFlags(flags *pflag.FlagSet) {
	flags.VisitAll(func(flag *pflag.Flag) {
		Expect(flag.Value.Set(flag.DefValue)).To(Succeed())
		flag.Changed = false
	})
}
