// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"errors"
	"os"
	"strings"

	"github.com/k2s-project/k2s/internal/healthcheck"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Linux system checks", func() {
	It("reports systemd service health and query errors", func() {
		for _, test := range []struct {
			output string
			err    error
			status healthcheck.Status
		}{
			{"LoadState=loaded\nActiveState=active\n", nil, healthcheck.StatusPass},
			{"LoadState=loaded\nActiveState=failed\n", nil, healthcheck.StatusFail},
			{"LoadState=not-found\nActiveState=inactive\n", nil, healthcheck.StatusFail},
			{"", errors.New("systemd unavailable"), healthcheck.StatusFail},
			{"Access denied", errors.New("exit status 1"), healthcheck.StatusSkip},
			{"unexpected output", nil, healthcheck.StatusFail},
		} {
			check := linuxServiceCheck("crio", func(name string, args ...string) ([]byte, error) {
				Expect(name).To(Equal("systemctl"))
				Expect(args).To(ContainElement("crio.service"))
				return []byte(test.output), test.err
			})
			result := check.Run()
			Expect(check.Description).To(Equal("CRI-O service"))
			Expect(result.Status).To(Equal(test.status), test.output)
			if test.status == healthcheck.StatusPass {
				Expect(result.Message).To(Equal("running"))
			}
			if test.status == healthcheck.StatusFail {
				Expect(result.Hint).NotTo(BeEmpty())
			}
			if test.err != nil {
				Expect(result.Hint).NotTo(ContainSubstring("K2s may be stopped"))
			}
		}
	})

	It("suggests starting K2s for inactive services but not missing or failed services", func() {
		for _, test := range []struct {
			output      string
			mightBeStop bool
		}{
			{"LoadState=loaded\nActiveState=inactive\n", true},
			{"LoadState=loaded\nActiveState=failed\n", false},
			{"LoadState=not-found\nActiveState=inactive\n", false},
		} {
			check := linuxServiceCheck("crio", func(string, ...string) ([]byte, error) {
				return []byte(test.output), nil
			})
			result := check.Run()
			Expect(result.Status).To(Equal(healthcheck.StatusFail))
			Expect(result.Hint).To(ContainSubstring("systemctl status crio"))
			if test.mightBeStop {
				Expect(result.Hint).To(ContainSubstring("K2s may be stopped"))
				Expect(result.Hint).To(ContainSubstring("sudo k2s start"))
			} else {
				Expect(result.Hint).NotTo(ContainSubstring("K2s may be stopped"))
			}
			Expect(result.Hint).NotTo(ContainSubstring("systemctl start"))
		}
	})

	It("distinguishes missing and inaccessible KVM devices", func() {
		device := func(string) (os.FileInfo, error) { return os.Stat("/dev/null") }
		open := func(string) error { return nil }
		Expect(linuxKVMCheck(device, open).Run().Status).To(Equal(healthcheck.StatusPass))
		Expect(linuxKVMCheck(func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }, open).Run().Status).To(Equal(healthcheck.StatusFail))
		Expect(linuxKVMCheck(func(string) (os.FileInfo, error) { return nil, os.ErrPermission }, open).Run().Status).To(Equal(healthcheck.StatusSkip))
		Expect(linuxKVMCheck(device, func(string) error { return os.ErrPermission }).Run().Status).To(Equal(healthcheck.StatusSkip))
		Expect(linuxKVMCheck(device, func(string) error { return errors.New("device unavailable") }).Run().Status).To(Equal(healthcheck.StatusFail))
		Expect(linuxKVMCheck(func(string) (os.FileInfo, error) { return os.Stat(GinkgoT().TempDir()) }, open).Run().Status).To(Equal(healthcheck.StatusFail))
	})

	It("queries system libvirt and reports errors without confusing permissions with failure", func() {
		for _, test := range []struct {
			output string
			err    error
			status healthcheck.Status
		}{
			{"qemu:///system\n", nil, healthcheck.StatusPass},
			{"connection refused", errors.New("exit status 1"), healthcheck.StatusFail},
			{"authentication unavailable: no polkit agent available", errors.New("exit status 1"), healthcheck.StatusSkip},
		} {
			check := linuxLibvirtCheck(func(name string, args ...string) ([]byte, error) {
				Expect(name).To(Equal("virsh"))
				Expect(args).To(Equal([]string{"--readonly", "-c", "qemu:///system", "uri"}))
				return []byte(test.output), test.err
			})
			Expect(check.Run().Status).To(Equal(test.status))
		}
	})

	It("checks the libvirt network state", func() {
		for _, test := range []struct {
			output string
			err    error
			status healthcheck.Status
		}{
			{"Name: k2s-switch\nActive: yes\n", nil, healthcheck.StatusPass},
			{"Name: k2s-switch\nActive: no\n", nil, healthcheck.StatusFail},
			{"network not found", errors.New("exit status 1"), healthcheck.StatusFail},
			{"permission denied", errors.New("exit status 1"), healthcheck.StatusSkip},
			{"unexpected output", nil, healthcheck.StatusFail},
		} {
			check := linuxNetworkCheck(func(_ string, args ...string) ([]byte, error) {
				Expect(args).To(Equal([]string{"--readonly", "-c", "qemu:///system", "net-info", "k2s-switch"}))
				return []byte(test.output), test.err
			})
			Expect(check.Run().Status).To(Equal(test.status))
		}
	})

	It("uses the configured VM name and reports stopped or inaccessible workers", func() {
		worker := func(dir string) (*windowsWorkerState, error) {
			Expect(dir).To(Equal("/config"))
			return &windowsWorkerState{Name: "custom-worker"}, nil
		}
		for _, test := range []struct {
			output string
			err    error
			status healthcheck.Status
		}{
			{"running\n", nil, healthcheck.StatusPass},
			{"shut off\n", nil, healthcheck.StatusFail},
			{"domain not found", errors.New("exit status 1"), healthcheck.StatusFail},
			{"permission denied", errors.New("exit status 1"), healthcheck.StatusSkip},
		} {
			check := linuxWorkerCheck("/config", worker, func(_ string, args ...string) ([]byte, error) {
				Expect(args).To(Equal([]string{"--readonly", "-c", "qemu:///system", "domstate", "custom-worker"}))
				return []byte(test.output), test.err
			})
			Expect(check.Run().Status).To(Equal(test.status))
		}
	})

	It("explains that a shut-off worker may be due to a stopped K2s cluster", func() {
		for _, test := range []struct {
			output      string
			mightBeStop bool
		}{
			{"shut off\n", true},
			{"paused\n", false},
		} {
			check := linuxWorkerCheck("/config", func(string) (*windowsWorkerState, error) {
				return &windowsWorkerState{Name: "worker"}, nil
			}, func(string, ...string) ([]byte, error) {
				return []byte(test.output), nil
			})

			result := check.Run()
			Expect(result.Status).To(Equal(healthcheck.StatusFail))
			if test.mightBeStop {
				Expect(result.Hint).To(ContainSubstring("K2s or the worker may be stopped"))
				Expect(result.Hint).To(ContainSubstring("sudo k2s start"))
			} else {
				Expect(result.Hint).NotTo(ContainSubstring("K2s or the worker may be stopped"))
			}
		}
	})

	It("reports missing, malformed and inaccessible worker state", func() {
		for _, test := range []struct {
			state  *windowsWorkerState
			err    error
			status healthcheck.Status
		}{
			{nil, os.ErrNotExist, healthcheck.StatusFail},
			{nil, os.ErrPermission, healthcheck.StatusSkip},
			{nil, errors.New("invalid JSON"), healthcheck.StatusFail},
			{&windowsWorkerState{Name: "  "}, nil, healthcheck.StatusFail},
		} {
			check := linuxWorkerCheck("/config", func(string) (*windowsWorkerState, error) {
				return test.state, test.err
			}, func(string, ...string) ([]byte, error) {
				Fail("must not query libvirt without a worker name")
				return nil, nil
			})
			Expect(check.Run().Status).To(Equal(test.status))
		}
	})

	It("skips mixed-OS checks without probing on Linux-only setups", func() {
		checks := linuxHealthChecks(SystemCheckConfig{LinuxOnly: true}, "/install", "/config", linuxCheckFuncs{})
		report := healthcheck.Run(checks[6:])
		Expect(report.Results).To(HaveLen(4))
		for i, title := range []string{"KVM device", "System libvirt connection", "K2s libvirt network", "Managed Windows worker VM"} {
			Expect(report.Results[i].Status).To(Equal(healthcheck.StatusSkip))
			Expect(report.Results[i].Description).To(Equal(title))
			Expect(report.Results[i].Message).To(Equal("not applicable (no managed worker node)"))
		}
	})

	It("runs all mixed-OS probes through the configured dependencies", func() {
		var commands []string
		checks := linuxHealthChecks(SystemCheckConfig{}, "/install", "/config", linuxCheckFuncs{
			run: func(name string, args ...string) ([]byte, error) {
				commands = append(commands, name+" "+strings.Join(args, " "))
				switch args[len(args)-1] {
				case "uri":
					return []byte("qemu:///system"), nil
				case "k2s-switch":
					return []byte("Active: yes\n"), nil
				case "worker":
					return []byte("running\n"), nil
				default:
					return []byte("LoadState=loaded\nActiveState=active\n"), nil
				}
			},
			stat:    func(string) (os.FileInfo, error) { return os.Stat("/dev/null") },
			openKVM: func(string) error { return nil },
			worker:  func(string) (*windowsWorkerState, error) { return &windowsWorkerState{Name: "worker"}, nil },
		})
		for _, check := range checks[2:] {
			Expect(check.Run().Status).To(Equal(healthcheck.StatusPass), check.Name)
		}
		Expect(commands).To(HaveLen(7))
	})
})
