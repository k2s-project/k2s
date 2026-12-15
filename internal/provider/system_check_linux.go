// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/k2s-project/k2s/internal/healthcheck"
)

type linuxCheckFuncs struct {
	diskInfo healthcheck.DiskInfoFunc
	run      func(string, ...string) ([]byte, error)
	stat     func(string) (os.FileInfo, error)
	openKVM  func(string) error
	worker   func(string) (*windowsWorkerState, error)
}

// linuxAdminKubeconfigPath is used when the current user has no kubeconfig yet.
const linuxAdminKubeconfigPath = "/etc/kubernetes/admin.conf"

// linuxContainerStateDir holds the container runtime and kubelet state on Linux hosts.
const linuxContainerStateDir = "/var/lib"

const linuxCheckTimeout = 5 * time.Second

// Check runs the Linux host health checks. Nothing on the system is modified.
func (p *linuxSystemProvider) Check(cfg SystemCheckConfig) (healthcheck.Report, error) {
	return healthcheck.Run(linuxHealthChecks(cfg, p.installDir, p.configDir, linuxCheckFuncs{
		diskInfo: healthcheck.GetDiskInfo,
		run:      runLinuxCheckCommand,
		stat:     os.Stat,
		openKVM:  probeLinuxKVMDevice,
		worker:   readWindowsWorkerState,
	})), nil
}

func linuxHealthChecks(cfg SystemCheckConfig, installDir, configDir string, funcs linuxCheckFuncs) []healthcheck.Check {
	checks := []healthcheck.Check{
		healthcheck.NewDiskSpaceCheck([]string{installDir, configDir, linuxContainerStateDir}, funcs.diskInfo),
		healthcheck.NewCertificatesCheck(healthcheck.CertificatesCheckConfig{
			KubeconfigPath: resolveLinuxKubeconfigPath(cfg.KubeconfigPath),
			ClusterName:    cfg.ClusterName,
		}),
	}
	for _, service := range []string{linuxRuntimeService(configDir), "kubelet", "k2s-httpproxy", "k2s-dnsproxy"} {
		checks = append(checks, linuxServiceCheck(service, funcs.run))
	}

	mixedChecks := []healthcheck.Check{
		linuxKVMCheck(funcs.stat, funcs.openKVM),
		linuxLibvirtCheck(funcs.run),
		linuxNetworkCheck(funcs.run),
		linuxWorkerCheck(configDir, funcs.worker, funcs.run),
	}
	for _, check := range mixedChecks {
		if cfg.LinuxOnly {
			check = healthcheck.NewSkippedCheck(check, "not applicable (no managed worker node)")
		}
		checks = append(checks, check)
	}
	return checks
}

func linuxServiceCheck(name string, run func(string, ...string) ([]byte, error)) healthcheck.Check {
	displayName := name
	if name == "crio" {
		displayName = "CRI-O"
	}
	return healthcheck.Check{
		Name:        "linux-service-" + name,
		Description: displayName + " service",
		Run: func() healthcheck.Outcome {
			output, err := run("systemctl", "show", "--property=LoadState,ActiveState", name+".service")
			hint := fmt.Sprintf("Check 'systemctl status %s' and 'journalctl -u %s'", name, name)
			if err != nil {
				return linuxCheckError("could not query", output, err, hint)
			}
			fields := linuxCheckFields(output)
			if fields["LoadState"] != "loaded" || fields["ActiveState"] != "active" {
				if fields["LoadState"] == "loaded" && fields["ActiveState"] == "inactive" {
					hint = fmt.Sprintf("K2s may be stopped; check 'k2s status' or 'systemctl status %s', then run 'sudo k2s start' if needed", name)
				}
				return healthcheck.Outcome{Status: healthcheck.StatusFail, Message: fmt.Sprintf("load state %q, active state %q", fields["LoadState"], fields["ActiveState"]), Hint: hint}
			}
			return healthcheck.Outcome{Status: healthcheck.StatusPass, Message: "running"}
		},
	}
}

func linuxKVMCheck(stat func(string) (os.FileInfo, error), open func(string) error) healthcheck.Check {
	return healthcheck.Check{
		Name: "linux-kvm", Description: "KVM device",
		Run: func() healthcheck.Outcome {
			info, err := stat("/dev/kvm")
			hint := "Enable KVM and nested virtualization and check that /dev/kvm exists"
			if err != nil {
				return linuxCheckError("could not inspect /dev/kvm", nil, err, hint)
			}
			if info.Mode()&os.ModeDevice == 0 || info.Mode()&os.ModeCharDevice == 0 {
				return healthcheck.Outcome{Status: healthcheck.StatusFail, Message: "/dev/kvm is not a character device", Hint: hint}
			}
			if err := open("/dev/kvm"); err != nil {
				return linuxCheckError("could not open /dev/kvm", nil, err, hint)
			}
			return healthcheck.Outcome{Status: healthcheck.StatusPass, Message: "available"}
		},
	}
}

func probeLinuxKVMDevice(path string) error {
	device, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return device.Close()
}

func linuxLibvirtCheck(run func(string, ...string) ([]byte, error)) healthcheck.Check {
	return healthcheck.Check{
		Name: "linux-libvirt", Description: "System libvirt connection",
		Run: func() healthcheck.Outcome {
			output, err := run("virsh", "--readonly", "-c", "qemu:///system", "uri")
			if err != nil {
				return linuxCheckError("could not connect to system libvirt", output, err, "Check libvirtd or the virtqemud and virtnetworkd services or sockets")
			}
			return healthcheck.Outcome{Status: healthcheck.StatusPass, Message: "available"}
		},
	}
}

func linuxNetworkCheck(run func(string, ...string) ([]byte, error)) healthcheck.Check {
	return healthcheck.Check{
		Name: "linux-worker-network", Description: "K2s libvirt network",
		Run: func() healthcheck.Outcome {
			output, err := run("virsh", "--readonly", "-c", "qemu:///system", "net-info", "k2s-switch")
			hint := "Check 'virsh -c qemu:///system net-info k2s-switch' and start K2s"
			if err != nil {
				return linuxCheckError("could not query libvirt network k2s-switch", output, err, hint)
			}
			if linuxCheckFields(output)["Active"] != "yes" {
				return healthcheck.Outcome{Status: healthcheck.StatusFail, Message: fmt.Sprintf("libvirt network k2s-switch is not active: %s", strings.TrimSpace(string(output))), Hint: hint}
			}
			return healthcheck.Outcome{Status: healthcheck.StatusPass, Message: "k2s-switch is active"}
		},
	}
}

func linuxWorkerCheck(configDir string, worker func(string) (*windowsWorkerState, error), run func(string, ...string) ([]byte, error)) healthcheck.Check {
	return healthcheck.Check{
		Name: "linux-windows-worker", Description: "Managed Windows worker VM",
		Run: func() healthcheck.Outcome {
			state, err := worker(configDir)
			hint := "Check the managed Windows worker configuration and libvirt domain, then start K2s"
			if err != nil {
				return linuxCheckError("could not read Windows worker state", nil, err, hint)
			}
			if state == nil || strings.TrimSpace(state.Name) == "" {
				return healthcheck.Outcome{Status: healthcheck.StatusFail, Message: "Windows worker state does not name a VM", Hint: hint}
			}
			output, err := run("virsh", "--readonly", "-c", "qemu:///system", "domstate", state.Name)
			if err != nil {
				return linuxCheckError("could not query Windows worker "+state.Name, output, err, hint)
			}
			domainState := strings.TrimSpace(string(output))
			if domainState != "running" {
				if domainState == "shut off" {
					hint = "K2s or the worker may be stopped; check 'k2s status' and the worker VM, then run 'sudo k2s start' if needed"
				}
				return healthcheck.Outcome{Status: healthcheck.StatusFail, Message: fmt.Sprintf("Windows worker %s is %q", state.Name, domainState), Hint: hint}
			}
			return healthcheck.Outcome{Status: healthcheck.StatusPass, Message: "running (" + state.Name + ")"}
		},
	}
}

func runLinuxCheckCommand(name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), linuxCheckTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "SYSTEMD_PAGER=cat")
	output, err := cmd.CombinedOutput()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return output, fmt.Errorf("%s timed out after %s: %w", name, linuxCheckTimeout, ctx.Err())
	}
	return output, err
}

func linuxCheckFields(output []byte) map[string]string {
	fields := make(map[string]string)
	for _, line := range strings.Split(string(output), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			key, value, ok = strings.Cut(line, ":")
		}
		if ok {
			fields[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
	}
	return fields
}

func linuxCheckError(message string, output []byte, err error, hint string) healthcheck.Outcome {
	detail := strings.TrimSpace(string(output))
	if detail != "" {
		detail = err.Error() + ": " + detail
	} else {
		detail = err.Error()
	}
	message += ": " + detail
	lower := strings.ToLower(detail)
	if errors.Is(err, os.ErrPermission) || strings.Contains(lower, "permission denied") ||
		strings.Contains(lower, "access denied") || strings.Contains(lower, "not authorized") ||
		strings.Contains(lower, "authentication unavailable") || strings.Contains(lower, "authentication failed") {
		return healthcheck.Outcome{Status: healthcheck.StatusSkip, Message: message + "; insufficient permission to evaluate"}
	}
	return healthcheck.Outcome{Status: healthcheck.StatusFail, Message: message, Hint: hint}
}

// resolveLinuxKubeconfigPath falls back to the kubeadm admin kubeconfig when the user's kubeconfig
// does not exist, matching the context resolution of the other commands on Linux hosts.
func resolveLinuxKubeconfigPath(kubeconfigPath string) string {
	if _, err := os.Stat(kubeconfigPath); errors.Is(err, os.ErrNotExist) {
		if _, adminErr := os.Stat(linuxAdminKubeconfigPath); adminErr == nil {
			slog.Debug("Falling back to admin kubeconfig", "path", linuxAdminKubeconfigPath)
			return linuxAdminKubeconfigPath
		}
	}
	return kubeconfigPath
}
