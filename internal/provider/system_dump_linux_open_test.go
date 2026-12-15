// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Linux system dump folder opening", Label("unit", "ci", "provider"), func() {
	var (
		fx      *dumpFixture
		writer  *dumpFakeWriter
		d       *linuxDumper
		sudo    *dumpTestSudo
		zipPath string
	)

	BeforeEach(func() {
		fx = newDumpFixture(GinkgoT().TempDir())
		writer = &dumpFakeWriter{}
		d = fx.dumper(&dumpFakeRunner{respond: fx.respond}, writer)
		sudo = newDumpTestSudo()
		sudo.attach(d)
		zipPath = filepath.Join(fx.target, "k2s-dump-test.zip")
	})

	openedCommand := func() *exec.Cmd {
		d.openDumpFolder(zipPath)
		cmds := sudo.startedCommands()
		Expect(cmds).To(HaveLen(1), "stdout: %v, stderr: %v", writer.stdout, writer.stderr)
		Expect(writer.stderr).To(BeEmpty())
		Expect(writer.stdout).To(Equal([]string{"Opening the dump folder: " + fx.target}))
		return cmds[0]
	}

	Context("when started with sudo in a desktop session", func() {
		It("runs xdg-open as the sudo user without a shell, root's groups or root's environment, in a new session", func() {
			cmd := openedCommand()

			Expect(cmd.Path).To(Equal("/usr/bin/xdg-open"))
			Expect(cmd.Args).To(Equal([]string{"/usr/bin/xdg-open", fx.target}))
			Expect(cmd.Dir).To(Equal("/"))
			Expect(cmd.Stdin).To(BeNil())
			Expect(cmd.Stdout).To(BeNil())
			Expect(cmd.Stderr).To(BeNil())
			Expect(cmd.SysProcAttr).ToNot(BeNil())
			Expect(cmd.SysProcAttr.Setsid).To(BeTrue(), "xdg-open must be detached from the root terminal")
			Expect(cmd.SysProcAttr.Credential).To(Equal(&syscall.Credential{Uid: 1000, Gid: 1000}))
			Expect(cmd.SysProcAttr.Credential.Groups).To(BeEmpty(), "the supplementary groups of root must be cleared")
			Expect(cmd.SysProcAttr.Credential.NoSetGroups).To(BeFalse(), "the supplementary groups of root must be cleared")
			Expect(cmd.Env).To(ConsistOf(
				"PATH=/usr/local/bin:/usr/bin:/bin",
				"XDG_RUNTIME_DIR=/run/user/1000",
				"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus",
				"USER=alice", "LOGNAME=alice", "HOME=/home/alice",
				"DISPLAY=:0", "XAUTHORITY=/run/user/1000/.mutter-Xwaylandauth.TEST",
				"XDG_CURRENT_DESKTOP=GNOME", "LANG=en_US.UTF-8",
			))
			Expect(sudo.homeLookups()).To(Equal([]string{"1000"}))
		})

		It("opens the folder in a Wayland session without DISPLAY", func() {
			sudo.env["DISPLAY"] = ""
			sudo.env["WAYLAND_DISPLAY"] = "wayland-0"

			cmd := openedCommand()

			Expect(cmd.Env).To(ContainElement("WAYLAND_DISPLAY=wayland-0"))
			Expect(cmd.Env).ToNot(ContainElement(HavePrefix("DISPLAY=")))
		})

		It("omits HOME when the account of the sudo user cannot be looked up", func() {
			sudo.homeErr = errors.New("user: unknown userid 1000")

			cmd := openedCommand()

			Expect(cmd.Env).ToNot(ContainElement(HavePrefix("HOME=")))
			Expect(cmd.Env).To(ContainElement("USER=alice"))
		})
	})

	DescribeTable("does not open the folder and prints the reason",
		func(setup func(*dumpTestSudo), reason string, xdgOpenLookedUp bool) {
			setup(sudo)

			d.openDumpFolder(zipPath)

			Expect(sudo.startedCommands()).To(BeEmpty())
			Expect(writer.stdout).To(Equal([]string{"Not opening the dump folder: " + reason}))
			Expect(writer.stderr).To(BeEmpty())
			if xdgOpenLookedUp {
				Expect(sudo.lookups()).To(ContainElement("xdg-open"))
			} else {
				Expect(sudo.lookups()).ToNot(ContainElement("xdg-open"))
			}
		},
		Entry("on a headless host", func(s *dumpTestSudo) {
			s.env["DISPLAY"] = ""
		}, "no graphical display is set (DISPLAY or WAYLAND_DISPLAY)", false),
		Entry("when not started with sudo", func(s *dumpTestSudo) {
			delete(s.env, "SUDO_UID")
			delete(s.env, "SUDO_GID")
		}, "it is opened only for a non-root user who runs the command with sudo, never as root", false),
		Entry("when root ran sudo", func(s *dumpTestSudo) {
			s.env["SUDO_UID"] = "0"
		}, "it is opened only for a non-root user who runs the command with sudo, never as root", false),
		Entry("when the group of the sudo user is root", func(s *dumpTestSudo) {
			s.env["SUDO_GID"] = "0"
		}, "it is opened only for a non-root user who runs the command with sudo, never as root", false),
		Entry("when SUDO_UID is not a number", func(s *dumpTestSudo) {
			s.env["SUDO_UID"] = "alice"
		}, "it is opened only for a non-root user who runs the command with sudo, never as root", false),
		Entry("when xdg-utils is not installed", func(s *dumpTestSudo) {
			s.missing["xdg-open"] = true
		}, "xdg-open (package xdg-utils) is not installed", true),
	)

	Context("during k2s system dump", func() {
		It("does not read the environment, look up xdg-open or start anything with -S", func() {
			zip, err := d.run(context.Background(), SystemDumpConfig{SkipOpenDump: true, OutputDir: fx.target})

			Expect(err).ToNot(HaveOccurred())
			Expect(sudo.envReads()).To(BeEmpty())
			Expect(sudo.lookups()).ToNot(ContainElement("xdg-open"))
			Expect(sudo.homeLookups()).To(BeEmpty())
			Expect(sudo.startedCommands()).To(BeEmpty())
			Expect(writer.stdout).To(ContainElement("Dump created at " + zip))
			Expect(writer.stdout).To(ContainElement("Skipping opening the dump folder"))
			Expect(writer.stdout).ToNot(ContainElement(ContainSubstring("pening the dump folder:")))
		})

		It("opens the folder only after the zip is complete, 0600 and the staging directory is removed", func() {
			targetBefore := dumpTestOwnerAndMode(fx.target)
			sudo.onStart = func(*exec.Cmd) {
				zips, err := filepath.Glob(filepath.Join(fx.target, "*.zip"))
				Expect(err).ToNot(HaveOccurred())
				Expect(zips).To(HaveLen(1))
				info, err := os.Stat(zips[0])
				Expect(err).ToNot(HaveOccurred())
				Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)))
				Expect(readDumpZip(zips[0])).To(HaveKey(dumpTestDumpName + "/errors.txt"))
				entries, err := os.ReadDir(fx.target)
				Expect(err).ToNot(HaveOccurred())
				Expect(entries).To(HaveLen(1), "only the zip may be in the dump folder")
			}

			zip, err := d.run(context.Background(), SystemDumpConfig{OutputDir: fx.target})

			Expect(err).ToNot(HaveOccurred())
			Expect(sudo.startedCommands()).To(HaveLen(1))
			Expect(dumpTestOwnerAndMode(zip)).To(Equal(fmt.Sprintf("%d:%d %v", os.Getuid(), os.Getgid(), os.FileMode(0o600))))
			Expect(dumpTestOwnerAndMode(fx.target)).To(Equal(targetBefore))
			created := indexOfDumpLine(writer.stdout, "Dump created at "+zip)
			opening := indexOfDumpLine(writer.stdout, "Opening the dump folder: "+fx.target)
			Expect(created).To(BeNumerically(">=", 0))
			Expect(opening).To(BeNumerically(">", created))
			Expect(countDumpLinesContaining(writer.stdout, zip)).To(Equal(1), "the zip path is printed once")
			Expect(writer.stderr).To(BeEmpty())
		})

		It("keeps a partially successful dump when xdg-open fails and prints the zip path in the warning", func() {
			fx.linuxSSHErr = errors.New("connection refused")
			sudo.openerErr = dumpExitError(3)

			zip, err := d.run(context.Background(), SystemDumpConfig{Nodes: "worker1", OutputDir: fx.target})

			Expect(err).ToNot(HaveOccurred())
			Expect(dumpTestOwnerAndMode(zip)).To(HaveSuffix(os.FileMode(0o600).String()))
			Expect(writer.stdout).To(ContainElement("Dump created at " + zip))
			Expect(writer.stderr).To(ContainElement(ContainSubstring("diagnostic step(s) failed")))
			Expect(writer.stderr).To(ContainElement(
				"Warning: unable to open the dump folder (exit status 3); the dump was created successfully at " + zip))
		})

		It("keeps the dump successful when xdg-open cannot be started", func() {
			sudo.startErr = errors.New("fork/exec /usr/bin/xdg-open: operation not permitted")

			zip, err := d.run(context.Background(), SystemDumpConfig{OutputDir: fx.target})

			Expect(err).ToNot(HaveOccurred())
			Expect(zip).To(BeARegularFile())
			Expect(writer.stderr).To(ConsistOf(
				"Warning: unable to open the dump folder (fork/exec /usr/bin/xdg-open: operation not permitted); the dump was created successfully at " + zip))
		})
	})

	Context("with a real process", func() {
		var (
			done <-chan error
			pid  int
		)

		// startReal starts the given command instead of xdg-open, without changing the user.
		startReal := func(name string, args ...string) {
			d.startOpener = func(cmd *exec.Cmd) (<-chan error, error) {
				sudo.record(cmd)
				real := exec.Command(name, args...)
				ch, err := startDumpOpener(real)
				if err == nil {
					pid, done = real.Process.Pid, ch
					DeferCleanup(func() { _ = real.Process.Kill() })
				}
				return ch, err
			}
		}

		It("returns as soon as xdg-open exits successfully", func() {
			startReal("/bin/sh", "-c", "exit 0")
			d.openTimeout = time.Minute

			start := time.Now()
			d.openDumpFolder(zipPath)

			Expect(time.Since(start)).To(BeNumerically("<", 30*time.Second))
			Expect(writer.stdout).To(Equal([]string{"Opening the dump folder: " + fx.target}))
			Expect(writer.stderr).To(BeEmpty())
		})

		It("warns when xdg-open fails", func() {
			startReal("/bin/sh", "-c", "exit 4")

			d.openDumpFolder(zipPath)

			Expect(writer.stderr).To(ConsistOf(
				"Warning: unable to open the dump folder (exit status 4); the dump was created successfully at " + zipPath))
		})

		It("leaves an xdg-open that is still running after the timeout and reaps it when it exits", func() {
			startReal("/bin/sh", "-c", "exec sleep 1")
			d.openTimeout = 100 * time.Millisecond

			start := time.Now()
			d.openDumpFolder(zipPath)

			Expect(time.Since(start)).To(BeNumerically("<", 900*time.Millisecond))
			Expect(syscall.Kill(pid, 0)).To(Succeed(), "the opened file manager must not be killed")
			Expect(writer.stdout).To(Equal([]string{
				"Opening the dump folder: " + fx.target,
				"xdg-open is still running after 100ms; it is left running",
			}))
			Expect(writer.stderr).To(BeEmpty())
			Eventually(done).WithTimeout(10 * time.Second).Should(Receive(BeNil()))
			Expect(syscall.Kill(pid, 0)).To(MatchError(syscall.ESRCH), "the exited process must be reaped")
		})

		It("runs xdg-open as the sudo user without the groups of root and in a new session", func() {
			if os.Geteuid() != 0 {
				Skip("changing the user of a process requires root")
			}
			dir, err := os.MkdirTemp("", "k2s-dump-open-")
			Expect(err).ToNot(HaveOccurred())
			DeferCleanup(os.RemoveAll, dir)
			Expect(os.Chmod(dir, 0o777)).To(Succeed())
			result := filepath.Join(dir, "result")
			script := filepath.Join(dir, "xdg-open")
			Expect(os.WriteFile(script, []byte(fmt.Sprintf(`#!/bin/sh
{
  id -u; id -g
  grep '^Groups:' /proc/$$/status
  read -r pid comm state ppid pgrp sid rest < /proc/$$/stat
  echo "$pid $sid"
  printf '%%s\n' "$1"
  pwd
  env
} > %s
`, result)), 0o755)).To(Succeed())
			sudo.env["SUDO_USER"] = "nobody"
			sudo.env["SUDO_UID"] = "65534"
			sudo.env["SUDO_GID"] = "65534"
			sudo.paths["xdg-open"] = script
			d.lookupHome = func(string) (string, error) { return "/nonexistent", nil }
			d.startOpener = startDumpOpener

			d.openDumpFolder(filepath.Join(dir, "k2s-dump-test.zip"))

			Expect(writer.stdout).To(Equal([]string{"Opening the dump folder: " + dir}))
			Expect(writer.stderr).To(BeEmpty())
			data, err := os.ReadFile(result)
			Expect(err).ToNot(HaveOccurred())
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			Expect(len(lines)).To(BeNumerically(">", 6))
			Expect(lines[:2]).To(Equal([]string{"65534", "65534"}))
			Expect(lines[2]).To(HavePrefix("Groups:"))
			Expect(strings.TrimSpace(strings.TrimPrefix(lines[2], "Groups:"))).To(BeEmpty(), "no supplementary groups of root")
			ids := strings.Fields(lines[3])
			Expect(ids).To(HaveLen(2))
			Expect(ids[0]).To(Equal(ids[1]), "xdg-open must lead its own session")
			Expect(lines[4]).To(Equal(dir))
			Expect(lines[5]).To(Equal("/"))
			Expect(lines[6:]).To(ContainElements("USER=nobody", "HOME=/nonexistent", "XDG_RUNTIME_DIR=/run/user/65534", "DISPLAY=:0"))
			for _, line := range lines[6:] {
				Expect(line).ToNot(HavePrefix("SUDO_"))
				Expect(line).ToNot(HavePrefix("LD_PRELOAD="))
				Expect(line).ToNot(HavePrefix("http_proxy="))
			}
			info, err := os.Lstat(result)
			Expect(err).ToNot(HaveOccurred())
			Expect(info.Sys().(*syscall.Stat_t).Uid).To(Equal(uint32(65534)))
		})
	})
})

// dumpTestSudo simulates "sudo -E k2s system dump" started by user alice (uid 1000) in a GNOME
// session. The variables that only root's environment has must not reach xdg-open.
type dumpTestSudo struct {
	mu sync.Mutex

	env       map[string]string
	homeErr   error
	missing   map[string]bool
	paths     map[string]string
	startErr  error
	openerErr error
	onStart   func(*exec.Cmd)

	started  []*exec.Cmd
	lookedUp []string
	envRead  []string
	homes    []string
}

func newDumpTestSudo() *dumpTestSudo {
	return &dumpTestSudo{
		missing: map[string]bool{},
		paths:   map[string]string{},
		env: map[string]string{
			"DISPLAY":                  ":0",
			"XAUTHORITY":               "/run/user/1000/.mutter-Xwaylandauth.TEST",
			"XDG_CURRENT_DESKTOP":      "GNOME",
			"LANG":                     "en_US.UTF-8",
			"HOME":                     "/root",
			"USER":                     "root",
			"LOGNAME":                  "root",
			"PATH":                     "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin",
			"SUDO_USER":                "alice",
			"SUDO_UID":                 "1000",
			"SUDO_GID":                 "1000",
			"SUDO_COMMAND":             "/usr/local/bin/k2s system dump",
			"XDG_RUNTIME_DIR":          "/tmp/evil",
			"DBUS_SESSION_BUS_ADDRESS": "unix:path=/tmp/evil/bus",
			"LD_PRELOAD":               "/tmp/evil.so",
			"http_proxy":               "http://user:secret@proxy:3128",
		},
	}
}

func (s *dumpTestSudo) attach(d *linuxDumper) {
	d.getenv = func(key string) string {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.envRead = append(s.envRead, key)
		return s.env[key]
	}
	d.lookupHome = func(uid string) (string, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.homes = append(s.homes, uid)
		if s.homeErr != nil {
			return "", s.homeErr
		}
		return "/home/alice", nil
	}
	base := d.lookPath
	d.lookPath = func(name string) (string, error) {
		s.mu.Lock()
		s.lookedUp = append(s.lookedUp, name)
		missing := s.missing[name]
		path, ok := s.paths[name]
		s.mu.Unlock()
		if missing {
			return "", exec.ErrNotFound
		}
		if ok {
			return path, nil
		}
		return base(name)
	}
	d.startOpener = func(cmd *exec.Cmd) (<-chan error, error) {
		s.record(cmd)
		if s.onStart != nil {
			s.onStart(cmd)
		}
		if s.startErr != nil {
			return nil, s.startErr
		}
		done := make(chan error, 1)
		done <- s.openerErr
		return done, nil
	}
	d.openTimeout = 5 * time.Second
}

func (s *dumpTestSudo) record(cmd *exec.Cmd) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started = append(s.started, cmd)
}

func (s *dumpTestSudo) startedCommands() []*exec.Cmd {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*exec.Cmd(nil), s.started...)
}

func (s *dumpTestSudo) lookups() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.lookedUp...)
}

func (s *dumpTestSudo) envReads() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.envRead...)
}

func (s *dumpTestSudo) homeLookups() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.homes...)
}

func dumpTestOwnerAndMode(path string) string {
	info, err := os.Stat(path)
	Expect(err).ToNot(HaveOccurred())
	st := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d %v", st.Uid, st.Gid, info.Mode().Perm())
}

func indexOfDumpLine(lines []string, line string) int {
	for i, l := range lines {
		if l == line {
			return i
		}
	}
	return -1
}

func countDumpLinesContaining(lines []string, fragment string) int {
	n := 0
	for _, l := range lines {
		if strings.Contains(l, fragment) {
			n++
		}
	}
	return n
}
