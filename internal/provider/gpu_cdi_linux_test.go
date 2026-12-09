// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"os"
	"os/exec"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("NVIDIA CDI configuration", func() {
	It("preserves user-owned specifications and regenerates K2s-owned specifications", func() {
		dir := GinkgoT().TempDir()
		bin := filepath.Join(dir, "bin")
		cdi := filepath.Join(dir, "cdi")
		state := filepath.Join(dir, "state")
		for _, path := range []string{bin, cdi, state} {
			Expect(os.MkdirAll(path, 0o755)).To(Succeed())
		}
		for name, content := range map[string]string{
			"sudo":                     "exec \"$@\"",
			"nvidia-container-runtime": "exit 0",
			"conmon":                   "exit 0",
			"nvidia-ctk":               "for arg in \"$@\"; do case \"$arg\" in --output=*) echo generated > \"${arg#--output=}\";; esac; done",
			"crio":                     "echo runtimes.nvidia",
			"systemctl":                "exit 0",
		} {
			Expect(os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+content+"\n"), 0o755)).To(Succeed())
		}
		script, err := filepath.Abs("../../cfg/nodeextension/debian13/scripts/configure-nvidia-crio.sh")
		Expect(err).NotTo(HaveOccurred())
		spec := filepath.Join(cdi, "nvidia.yaml")
		marker := filepath.Join(state, "cdi-spec")
		run := func() {
			cmd := exec.Command("bash", script)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "K2S_CDI_DIR="+cdi,
				"K2S_CRIO_CONF_DIR="+filepath.Join(dir, "crio"), "K2S_GPU_STATE_DIR="+state)
			output, err := cmd.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(output))
		}

		Expect(os.WriteFile(spec, []byte("custom\n"), 0o644)).To(Succeed())
		run()
		Expect(os.ReadFile(spec)).To(Equal([]byte("custom\n")))
		Expect(marker).NotTo(BeAnExistingFile())

		Expect(os.Remove(spec)).To(Succeed())
		run()
		Expect(os.ReadFile(spec)).To(Equal([]byte("generated\n")))
		Expect(marker).To(BeAnExistingFile())

		Expect(os.WriteFile(spec, []byte("stale\n"), 0o644)).To(Succeed())
		run()
		Expect(os.ReadFile(spec)).To(Equal([]byte("generated\n")))
	})
})
