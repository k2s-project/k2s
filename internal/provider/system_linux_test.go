// SPDX-FileCopyrightText: © 2026 The K2s Authors
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/k2s-project/k2s/internal/linux/lifecycle"
	"github.com/k2s-project/k2s/internal/output"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type compactStubs struct {
	domState        string
	domStateErr     error
	serviceStates   map[string]string
	serviceStateErr error
	confirm         bool
	prompted        bool
	executed        bool
	operation       string
	input           lifecycle.Operation
	virshCalls      int
}

var _ = Describe("Linux system compact provider", Label("unit", "ci", "provider"), func() {
	It("rejects Linux-only setups", func() {
		s := &compactStubs{}
		stubCompact(GinkgoT(), s)

		err := newCompactProvider(GinkgoT(), true).Compact(SystemCompactConfig{LinuxOnly: true, Yes: true})

		Expect(errors.Is(err, ErrNotSupported)).To(BeTrue())
		Expect(s.executed).To(BeFalse())
	})

	It("rejects setups without a managed Windows worker", func() {
		s := &compactStubs{}
		stubCompact(GinkgoT(), s)

		err := newCompactProvider(GinkgoT(), false).Compact(SystemCompactConfig{Yes: true})

		Expect(errors.Is(err, ErrNotSupported)).To(BeTrue())
		Expect(s.executed).To(BeFalse())
	})

	It("rejects worker state without a name", func() {
		s := &compactStubs{}
		stubCompact(GinkgoT(), s)
		p := newCompactProvider(GinkgoT(), false)
		Expect(os.WriteFile(filepath.Join(p.configDir, linuxWindowsWorkerStateFile), []byte(`{"disk":"/tmp/disk.qcow2"}`), 0600)).To(Succeed())

		err := p.Compact(SystemCompactConfig{Yes: true})

		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, ErrNotSupported)).To(BeFalse())
		Expect(s.executed).To(BeFalse())
	})

	It("skips confirmation with --yes and passes no-restart to the lifecycle", func() {
		s := &compactStubs{domState: "running"}
		stubCompact(GinkgoT(), s)
		p := newCompactProvider(GinkgoT(), true)

		Expect(p.Compact(SystemCompactConfig{Yes: true, NoRestart: true})).To(Succeed())

		Expect(s.prompted).To(BeFalse())
		Expect(s.virshCalls).To(Equal(0))
		want := lifecycle.Operation{InstallDir: "/opt/k2s", ConfigDir: p.configDir, NoRestart: true, StopAuthorized: true}
		Expect(s.executed).To(BeTrue())
		Expect(s.operation).To(Equal("Compact"))
		Expect(s.input).To(Equal(want))
	})

	DescribeTable("prompts before stopping a running worker",
		func(confirm bool) {
			s := &compactStubs{domState: "running", confirm: confirm}
			stubCompact(GinkgoT(), s)

			Expect(newCompactProvider(GinkgoT(), true).Compact(SystemCompactConfig{})).To(Succeed())

			Expect(s.prompted).To(BeTrue())
			Expect(s.executed).To(Equal(confirm))
			if confirm {
				Expect(s.input.StopAuthorized).To(BeTrue())
			}
		},
		Entry("when confirmed", true),
		Entry("when declined", false),
	)

	It("does not prompt when the worker is shut off", func() {
		s := &compactStubs{domState: "shut off"}
		stubCompact(GinkgoT(), s)

		Expect(newCompactProvider(GinkgoT(), true).Compact(SystemCompactConfig{})).To(Succeed())

		Expect(s.prompted).To(BeFalse())
		Expect(s.executed).To(BeTrue())
		Expect(s.operation).To(Equal("Compact"))
		Expect(s.input.StopAuthorized).To(BeFalse())
	})

	It("propagates worker state query errors", func() {
		s := &compactStubs{domStateErr: errors.New("virsh unavailable")}
		stubCompact(GinkgoT(), s)

		err := newCompactProvider(GinkgoT(), true).Compact(SystemCompactConfig{})

		Expect(err).To(MatchError(ContainSubstring("cannot determine the Windows worker state")))
		Expect(s.executed).To(BeFalse())
		Expect(s.prompted).To(BeFalse())
	})

	It("prompts when the control plane is running", func() {
		s := &compactStubs{
			domState:      "shut off",
			serviceStates: map[string]string{"crio": "active"},
			confirm:       true,
		}
		stubCompact(GinkgoT(), s)

		Expect(newCompactProvider(GinkgoT(), true).Compact(SystemCompactConfig{})).To(Succeed())

		Expect(s.prompted).To(BeTrue())
		Expect(s.executed).To(BeTrue())
		Expect(s.input.StopAuthorized).To(BeTrue())
	})
})

func stubCompact(t GinkgoTInterface, s *compactStubs) {
	t.Helper()
	origRun, origConfirm, origExecute := linuxRunCombinedOutput, linuxConfirm, linuxExecuteLifecycle
	t.Cleanup(func() {
		linuxRunCombinedOutput, linuxConfirm, linuxExecuteLifecycle = origRun, origConfirm, origExecute
	})
	linuxRunCombinedOutput = func(name string, args ...string) ([]byte, error) {
		switch name {
		case "virsh":
			s.virshCalls++
			if len(args) != 2 || args[0] != "domstate" || args[1] != "k2s-win-worker" {
				t.Fatalf("unexpected command: %s %v", name, args)
			}
			return []byte(s.domState + "\n\n"), s.domStateErr
		case "systemctl":
			if len(args) != 4 || args[0] != "show" || args[1] != "--property=ActiveState" || args[2] != "--value" {
				t.Fatalf("unexpected command: %s %v", name, args)
			}
			state := s.serviceStates[args[3]]
			if state == "" {
				state = "inactive"
			}
			return []byte(state + "\n"), s.serviceStateErr
		default:
			t.Fatalf("unexpected command: %s %v", name, args)
		}
		return nil, nil
	}
	linuxConfirm = func(string) bool {
		s.prompted = true
		return s.confirm
	}
	linuxExecuteLifecycle = func(operation string, input lifecycle.Operation, _ output.StreamWriter, _ bool) error {
		s.executed = true
		s.operation = operation
		s.input = input
		return nil
	}
}

func newCompactProvider(t GinkgoTInterface, withWorker bool) *linuxSystemProvider {
	t.Helper()
	configDir := t.TempDir()
	if withWorker {
		state := `{"name":"k2s-win-worker","disk":"/var/lib/libvirt/images/k2s/k2s-win-worker.qcow2"}`
		if err := os.WriteFile(filepath.Join(configDir, linuxWindowsWorkerStateFile), []byte(state), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return &linuxSystemProvider{installDir: "/opt/k2s", configDir: configDir}
}
