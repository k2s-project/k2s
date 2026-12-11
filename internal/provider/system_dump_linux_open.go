// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"fmt"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// dumpOpenTimeout bounds how long the dump waits for xdg-open.
const dumpOpenTimeout = 10 * time.Second

// openDumpFolder opens the folder of the zip with xdg-open, as dump.ps1 does on Windows. It is
// best effort and never fails the dump. xdg-open never runs as root: it runs without a shell as
// the user who started "sudo k2s system dump", without the groups of root, and in a new session
// that is detached from the root terminal.
func (d *linuxDumper) openDumpFolder(zipPath string) {
	dir, err := filepath.Abs(filepath.Dir(zipPath))
	if err != nil {
		d.info(fmt.Sprintf("Not opening the dump folder: %v", err))
		return
	}
	if d.getenv("DISPLAY") == "" && d.getenv("WAYLAND_DISPLAY") == "" {
		d.info("Not opening the dump folder: no graphical display is set (DISPLAY or WAYLAND_DISPLAY)")
		return
	}
	uid, gid, ok := dumpSudoIDs(d.getenv("SUDO_UID"), d.getenv("SUDO_GID"))
	if !ok {
		d.info("Not opening the dump folder: it is opened only for a non-root user who runs the command with sudo, never as root")
		return
	}
	xdgOpen, err := d.lookPath("xdg-open")
	if err != nil {
		d.info("Not opening the dump folder: xdg-open (package xdg-utils) is not installed")
		return
	}

	cmd := exec.Command(xdgOpen, dir)
	cmd.Dir = "/"
	cmd.Env = d.dumpOpenerEnv(uid)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
		// Without Groups, the supplementary groups of root are cleared (setgroups with an empty list).
		Credential: &syscall.Credential{Uid: uid, Gid: gid},
	}

	d.info("Opening the dump folder: " + dir)
	done, err := d.startOpener(cmd)
	if err != nil {
		d.warnDumpOpenFailed(err, zipPath)
		return
	}
	timer := time.NewTimer(d.openTimeout)
	defer timer.Stop()
	select {
	case err := <-done:
		if err != nil {
			d.warnDumpOpenFailed(err, zipPath)
		}
	case <-timer.C:
		// Some xdg-open fallbacks run the file manager in the foreground; killing it would close the window.
		d.info(fmt.Sprintf("xdg-open is still running after %v; it is left running", d.openTimeout))
	}
}

func (d *linuxDumper) warnDumpOpenFailed(err error, zipPath string) {
	d.warn(fmt.Sprintf("Warning: unable to open the dump folder (%v); the dump was created successfully at %s", err, zipPath))
}

// dumpOpenerEnv returns the environment of xdg-open. sudo keeps DISPLAY, XAUTHORITY,
// XDG_CURRENT_DESKTOP and LANG, sets HOME, USER and LOGNAME for root, and drops
// WAYLAND_DISPLAY (unless -E), XDG_RUNTIME_DIR and DBUS_SESSION_BUS_ADDRESS. The runtime
// directory and the session bus are therefore derived from the user id.
func (d *linuxDumper) dumpOpenerEnv(uid uint32) []string {
	uidText := strconv.FormatUint(uint64(uid), 10)
	runtimeDir := "/run/user/" + uidText
	env := []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"XDG_RUNTIME_DIR=" + runtimeDir,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + runtimeDir + "/bus",
	}
	if name := d.getenv("SUDO_USER"); name != "" {
		env = append(env, "USER="+name, "LOGNAME="+name)
	}
	if home, err := d.lookupHome(uidText); err == nil && filepath.IsAbs(home) {
		env = append(env, "HOME="+home)
	}
	for _, key := range []string{"DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY", "XDG_CURRENT_DESKTOP", "LANG"} {
		if value := d.getenv(key); value != "" {
			env = append(env, key+"="+value)
		}
	}
	return env
}

// dumpSudoIDs parses SUDO_UID and SUDO_GID, which sudo sets for the user who ran it. Root is
// refused, so that xdg-open never runs as root.
func dumpSudoIDs(uidText, gidText string) (uint32, uint32, bool) {
	uid, uidErr := strconv.ParseUint(uidText, 10, 32)
	gid, gidErr := strconv.ParseUint(gidText, 10, 32)
	if uidErr != nil || gidErr != nil || uid == 0 || gid == 0 {
		return 0, 0, false
	}
	return uint32(uid), uint32(gid), true
}

// startDumpOpener starts cmd and reports its exit on the returned channel. The channel is
// buffered, so the process is reaped even if nobody waits for it anymore.
func startDumpOpener(cmd *exec.Cmd) (<-chan error, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	return done, nil
}

func lookupDumpUserHome(uid string) (string, error) {
	u, err := user.LookupId(uid)
	if err != nil {
		return "", err
	}
	return u.HomeDir, nil
}
