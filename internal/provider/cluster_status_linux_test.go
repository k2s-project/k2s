// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/k2s-project/k2s/internal/definitions"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type runningStateFakes struct {
	unitStates  map[string]string
	domainState string
	services    string
	sshErr      error
	apiUp       bool
	sshCalls    int
}

var _ = Describe("loadLinuxRunningState", Label("unit"), func() {
	var fakes *runningStateFakes

	BeforeEach(func() {
		fakes = &runningStateFakes{
			unitStates:  map[string]string{},
			domainState: "running",
			services:    "flanneld=Running\r\nkubelet=Running\r\nkubeproxy=Running\r\n",
			apiUp:       true,
		}
	})

	It("is running when all host, VM and worker checks pass", func() {
		state := loadLinuxRunningState(fakes.probes(false))

		Expect(state.isRunning).To(BeTrue())
		Expect(state.issues).To(BeEmpty())
		Expect(state.apiServerReachable).To(BeTrue())
	})

	It("reports stopped host services", func() {
		fakes.unitStates["kubelet.service"] = "inactive"
		fakes.unitStates["k2s-dnsproxy.service"] = "failed"

		state := loadLinuxRunningState(fakes.probes(false))

		Expect(state.isRunning).To(BeFalse())
		Expect(state.issues).To(Equal([]string{"'kubelet' not running (service)", "'k2s-dnsproxy' not running (service)"}))
	})

	It("reports an unreachable API server but keeps checking the worker", func() {
		fakes.apiUp = false

		state := loadLinuxRunningState(fakes.probes(false))

		Expect(state.isRunning).To(BeFalse())
		Expect(state.apiServerReachable).To(BeFalse())
		Expect(state.issues).To(Equal([]string{"Kubernetes API server is not reachable"}))
		Expect(fakes.sshCalls).To(Equal(1))
	})

	It("reports a shut-off worker VM without querying its services", func() {
		fakes.domainState = "shut off"

		state := loadLinuxRunningState(fakes.probes(false))

		Expect(state.isRunning).To(BeFalse())
		Expect(state.issues).To(Equal([]string{"Windows worker 'k2s-win-worker' not running, state is 'shut off' (VM)"}))
		Expect(fakes.sshCalls).To(BeZero())
	})

	It("reports stopped and missing worker services", func() {
		fakes.services = "flanneld=Running\r\nkubelet=Stopped\r\n"

		state := loadLinuxRunningState(fakes.probes(false))

		Expect(state.isRunning).To(BeFalse())
		Expect(state.issues).To(Equal([]string{
			"'kubelet' not running on Windows worker 'k2s-win-worker' (service)",
			"'kubeproxy' not running on Windows worker 'k2s-win-worker' (service)",
		}))
	})

	It("treats an unreachable worker over SSH as not running", func() {
		fakes.sshErr = errors.New("connection timed out")

		state := loadLinuxRunningState(fakes.probes(false))

		Expect(state.isRunning).To(BeFalse())
		Expect(state.issues).To(ConsistOf(ContainSubstring("Windows worker 'k2s-win-worker' services could not be queried: connection timed out (SSH)")))
	})

	It("skips the worker checks on Linux-only setups", func() {
		fakes.domainState = "shut off"

		state := loadLinuxRunningState(fakes.probes(true))

		Expect(state.isRunning).To(BeTrue())
		Expect(fakes.sshCalls).To(BeZero())
	})

	It("checks the container runtime of the cluster", func() {
		probes := fakes.probes(true)
		probes.configDir = GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(probes.configDir, definitions.K2sRuntimeConfigFileName), []byte(`{"LinuxContainerRuntime":"containerd"}`), 0o644)).To(Succeed())
		fakes.unitStates["crio.service"] = "inactive"
		fakes.unitStates["containerd.service"] = "failed"

		state := loadLinuxRunningState(probes)

		Expect(state.isRunning).To(BeFalse())
		Expect(state.issues).To(Equal([]string{"'containerd' not running (service)"}))
	})
})

func (f *runningStateFakes) probes(linuxOnly bool) linuxRunningStateProbes {
	return linuxRunningStateProbes{
		configDir: "/config",
		linuxOnly: linuxOnly,
		run: func(name string, args ...string) ([]byte, error) {
			if name == "virsh" {
				Expect(args).To(Equal([]string{"--readonly", "-c", "qemu:///system", "domstate", "k2s-win-worker"}))
				return []byte(f.domainState + "\n"), nil
			}
			activeState, ok := f.unitStates[args[len(args)-1]]
			if !ok {
				activeState = "active"
			}
			return []byte("LoadState=loaded\nActiveState=" + activeState + "\n"), nil
		},
		apiServerReachable: func() bool { return f.apiUp },
		readWorker: func(dir string) (*windowsWorkerState, error) {
			Expect(dir).To(Equal("/config"))
			return &windowsWorkerState{Name: "k2s-win-worker"}, nil
		},
		workerPowerShell: func(_ context.Context, script string) (string, error) {
			f.sshCalls++
			Expect(script).To(ContainSubstring("Get-Service | Where-Object { $_.Name -in @('flanneld','kubelet','kubeproxy') }"))
			return f.services, f.sshErr
		},
	}
}
