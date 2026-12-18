// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	dumpLibvirtName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	dumpSSHUser     = regexp.MustCompile(`^[a-z_][a-z0-9_-]*\$?$`)
)

// dumpCommand is one entry of a section file. Exactly one of note, remote or name is
// used. Remote and shell commands are constants or validated values only.
type dumpCommand struct {
	title      string
	note       string
	remote     func(ctx context.Context) (string, error)
	name       string
	args       []string
	timeout    time.Duration
	ignoreExit bool
	optional   bool
	// tolerate writes an error into the section without recording a failure, e.g.
	// for previous container logs that the kubelet already removed.
	tolerate bool
}

func dumpCmd(title, name string, args ...string) dumpCommand {
	return dumpCommand{title: title, name: name, args: args}
}

func dumpNote(title, note string) dumpCommand {
	return dumpCommand{title: title, note: note}
}

// runCommand runs a local command with a timeout and returns its combined, capped output.
func (d *linuxDumper) runCommand(ctx context.Context, c dumpCommand) (string, error) {
	timeout := c.timeout
	if timeout <= 0 {
		timeout = d.commandTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	buf := newCappedBuffer(dumpMaxCommandOutput)
	err := d.runner.Run(cctx, c.name, c.args, buf, buf)
	out := buf.String()
	if buf.truncated {
		out += fmt.Sprintf("\n[... output truncated after %d bytes ...]\n", dumpMaxCommandOutput)
	}
	if errors.Is(cctx.Err(), context.DeadlineExceeded) {
		return out, fmt.Errorf("timed out after %s", timeout)
	}
	if err != nil {
		var exitErr *exec.ExitError
		if c.ignoreExit && errors.As(err, &exitErr) {
			return out, nil
		}
		if msg := strings.TrimSpace(out); msg != "" && len(msg) < 512 {
			return out, fmt.Errorf("%w: %s", err, msg)
		}
		return out, err
	}
	return out, nil
}

// runStdout runs a local command and returns only its standard output, e.g. for JSON.
func (d *linuxDumper) runStdout(ctx context.Context, name string, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, d.commandTimeout)
	defer cancel()
	stdout := newCappedBuffer(4 * dumpMaxCommandOutput)
	stderr := newCappedBuffer(64 << 10)
	err := d.runner.Run(cctx, name, args, stdout, stderr)
	if errors.Is(cctx.Err(), context.DeadlineExceeded) {
		return "", fmt.Errorf("%s timed out after %s", name, d.commandTimeout)
	}
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", fmt.Errorf("%w: %s", err, msg)
		}
		return "", err
	}
	if stdout.truncated {
		return "", fmt.Errorf("%s output exceeds %d bytes", name, 4*dumpMaxCommandOutput)
	}
	return stdout.String(), nil
}

func (d *linuxDumper) runRemote(ctx context.Context, c dumpCommand) (string, error) {
	timeout := c.timeout
	if timeout <= 0 {
		timeout = d.commandTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := c.remote(cctx)
	if errors.Is(cctx.Err(), context.DeadlineExceeded) {
		return out, fmt.Errorf("timed out after %s", timeout)
	}
	return out, err
}

// writeSection writes the redacted output of all commands into rel, each with a "### title"
// header like Write-OutputIntoDumpFile on Windows hosts. It reports whether any command succeeded.
func (d *linuxDumper) writeSection(ctx context.Context, rel string, cmds []dumpCommand) bool {
	var b strings.Builder
	ok := false
	for _, c := range cmds {
		b.WriteString("### " + c.title + "\n")
		var out string
		var err error
		switch {
		case c.note != "":
			b.WriteString(c.note + "\n\n")
			continue
		case c.remote != nil:
			out, err = d.runRemote(ctx, c)
		default:
			if c.optional {
				if _, lookErr := d.lookPath(c.name); lookErr != nil {
					b.WriteString(c.name + " is not installed on this host\n\n")
					continue
				}
			}
			out, err = d.runCommand(ctx, c)
		}
		if out = strings.TrimRight(out, "\r\n"); out != "" {
			b.WriteString(redactDumpText(out) + "\n")
		}
		if err != nil {
			b.WriteString("ERROR: " + redactDumpText(err.Error()) + "\n")
			if !c.tolerate {
				d.fail(fmt.Sprintf("%s (%s)", c.title, filepath.ToSlash(rel)), err)
			}
		} else {
			ok = true
		}
		b.WriteString("\n")
	}
	if err := writeDumpFile(filepath.Join(d.stageDir, rel), []byte(b.String())); err != nil {
		d.fail(filepath.ToSlash(rel), err)
		return false
	}
	if ok {
		d.markCollected()
	}
	return ok
}

// --- node details -----------------------------------------------------------------------

// linuxNodeSections returns the node/<name>-*.txt sections shared by the control plane and
// Linux workers; run executes a constant shell command on the node.
func linuxNodeSections(nodeName string, run func(title, shellCmd string, ignoreExit bool) dumpCommand) map[string][]dumpCommand {
	p := nodeName + "~$ "
	cmd := func(c string) dumpCommand { return run(p+c, c, false) }
	return map[string][]dumpCommand{
		"node": {cmd("uname -a"), cmd("cat /etc/os-release"), cmd("cat /proc/version")},
		"resources": {
			cmd("uptime"), cmd("cat /proc/loadavg"), cmd("lscpu"), cmd("nproc --all"), cmd("free -h"),
			run(p+"selected /proc/meminfo", "grep -E '^(MemTotal|MemFree|MemAvailable|Buffers|Cached|SwapTotal|SwapFree):' /proc/meminfo", false),
			cmd("df -hT"), cmd("lsblk -o NAME,SIZE,TYPE,FSTYPE,MOUNTPOINT"),
		},
		"processes":     {run(nodeName+" processes", "ps -eo pid,user,%cpu,%mem,rss,comm --sort=-%mem", false)},
		"systemd-units": {run(nodeName+" systemd services", "LC_ALL=C SYSTEMD_COLORS=0 systemctl list-units --type=service --all --no-pager --full --plain", false)},
	}
}

func (d *linuxDumper) writeNodeSections(ctx context.Context, nodeName string, sections map[string][]dumpCommand) {
	for _, kind := range []string{"node", "resources", "processes", "systemd-units", "services"} {
		if cmds, ok := sections[kind]; ok {
			d.writeSection(ctx, filepath.Join("node", sanitizeDumpName(nodeName)+"-"+kind+".txt"), cmds)
		}
	}
}

func (d *linuxDumper) collectControlPlaneNode(ctx context.Context, topo *dumpTopology) {
	slog.Info("[NodeDiag] Collecting control-plane node details", "node", topo.controlPlane)
	sections := linuxNodeSections(topo.controlPlane, func(title, shellCmd string, ignoreExit bool) dumpCommand {
		return dumpCommand{title: title, name: "sh", args: []string{"-c", shellCmd}, ignoreExit: ignoreExit}
	})
	d.writeNodeSections(ctx, topo.controlPlane, sections)
}

func (d *linuxDumper) collectLinuxWorker(ctx context.Context, node clusterNode) {
	nodeFile := filepath.Join("node", sanitizeDumpName(node.Name)+"-node.txt")
	start := d.failureCount()
	skip := func(err error) {
		d.nodeFailed("Linux worker", node.Name, err)
		d.writeSection(ctx, nodeFile, []dumpCommand{dumpNote(node.Name+" host diagnostics status",
			redactDumpText(fmt.Sprintf("[NodeDiag] Skipping Linux host diagnostics for '%s': %v", node.Name, err)))})
	}
	if net.ParseIP(strings.TrimSpace(node.IP)) == nil {
		skip(fmt.Errorf("node has no valid InternalIP (%q)", node.IP))
		return
	}
	if !dumpSSHUser.MatchString(strings.TrimSpace(node.SSHUser)) {
		skip(fmt.Errorf("node has no valid SSH user in cluster.json (%q)", node.SSHUser))
		return
	}

	slog.Info("[NodeDiag] Collecting Linux worker details via SSH", "node", node.Name, "ip", node.IP)
	client := d.nodeClient()
	if _, err := client.resolveLinuxNodeSSHConfig(node); err != nil {
		skip(fmt.Errorf("SSH configuration is incomplete: %w", err))
		return
	}
	remote := func(shellCmd string) func(context.Context) (string, error) {
		return func(ctx context.Context) (string, error) {
			return client.runLinuxNodeCmd(ctx, node, shellCmd, nil, false)
		}
	}
	if _, err := d.runRemote(ctx, dumpCommand{remote: remote("uname -n"), timeout: time.Minute}); err != nil {
		skip(fmt.Errorf("SSH to the node failed: %w", err))
		return
	}

	sections := linuxNodeSections(node.Name, func(title, shellCmd string, ignoreExit bool) dumpCommand {
		if ignoreExit {
			shellCmd += " || true"
		}
		return dumpCommand{title: title, remote: remote(shellCmd)}
	})
	runtimeService := linuxRuntimeService(d.configDir)
	sections["services"] = []dumpCommand{
		{title: node.Name + "~$ systemctl status " + runtimeService + " kubelet k2s-routes", remote: remote("LC_ALL=C SYSTEMD_COLORS=0 systemctl status " + runtimeService + " kubelet k2s-routes --no-pager --full || true")},
		{title: node.Name + "~$ journalctl -u " + runtimeService + " -u kubelet -u k2s-routes -n " + dumpJournalLines, remote: remote("sudo -n journalctl -u " + runtimeService + " -u kubelet -u k2s-routes --no-pager -o short-iso -n " + dumpJournalLines)},
	}
	d.writeNodeSections(ctx, node.Name, sections)

	source := node.Name + ":" + dumpRemoteKubeletLog
	out, err := d.runRemote(ctx, dumpCommand{remote: remote(dumpRemoteTailScript(dumpRemoteKubeletLog, dumpMaxLogBytes))})
	if err != nil {
		if missing, reason := classifyDumpRemoteFileError(err); missing {
			slog.Info("[Dump] Log file does not exist on the node, skipped", "source", source)
		} else {
			d.fail("log "+source, reason)
		}
	} else {
		d.storeRemoteLog(filepath.Join("logs", sanitizeDumpName(node.Name), "kubelet.log"), source, out, nil)
	}
	d.warnNodeFailures(node.Name, start)
}

const dumpRemoteKubeletLog = "/var/log/kubelet/kubelet.log"

// dumpRemoteTailScript returns a remote command that prints the end of a root-owned file.
// Its exit code tells why the file was not read: 3 = missing, 4 = symbolic link or not a
// regular file, 5 = read error. sudo itself exits with 1 when it needs a password, and ssh
// exits with 255 when the connection fails. path must be a constant without single quotes.
func dumpRemoteTailScript(path string, maxBytes int) string {
	return fmt.Sprintf(`sudo -n sh -c 'f=%s; if [ -L "$f" ]; then exit 4; fi; [ -e "$f" ] || exit 3; [ -f "$f" ] || exit 4; tail -c %d -- "$f" || exit 5'`, path, maxBytes)
}

// classifyDumpRemoteFileError interprets the exit code of dumpRemoteTailScript. Only a
// genuinely missing file is reported as missing; everything else is a collection failure.
func classifyDumpRemoteFileError(err error) (missing bool, reason error) {
	var exitErr interface{ ExitCode() int }
	if !errors.As(err, &exitErr) {
		return false, err
	}
	switch exitErr.ExitCode() {
	case 3:
		return true, nil
	case 4:
		return false, fmt.Errorf("not a regular file (symbolic link or special file), not collected: %w", err)
	case 5:
		return false, fmt.Errorf("reading the file failed: %w", err)
	case 1:
		return false, fmt.Errorf("permission denied: passwordless sudo (sudo -n) is not available for the SSH user: %w", err)
	case 255:
		return false, fmt.Errorf("SSH connection failed: %w", err)
	case 126, 127:
		return false, fmt.Errorf("sudo or sh cannot be executed on the node: %w", err)
	default:
		return false, fmt.Errorf("unexpected remote command failure: %w", err)
	}
}

func (d *linuxDumper) storeRemoteLog(rel, source, out string, err error) {
	switch {
	case err != nil:
		d.fail("log "+source, err)
	case strings.TrimSpace(out) == dumpMissingMarker:
		slog.Info("[Dump] Log file does not exist, skipped", "source", source)
	default:
		if wErr := writeDumpFile(filepath.Join(d.stageDir, rel), []byte(redactDumpText(out)+"\n")); wErr != nil {
			d.fail("log "+source, wErr)
			return
		}
		d.markCollected()
	}
}

func (d *linuxDumper) collectWindowsWorker(ctx context.Context, topo *dumpTopology) {
	if topo.linuxOnly {
		slog.Info("[NodeDiag] Linux-only setup, no Windows worker to collect")
		return
	}
	state := topo.windowsState
	if state == nil {
		return
	}
	node := topo.windowsNode
	nodeFile := filepath.Join("node", sanitizeDumpName(node)+"-node.txt")
	start := d.failureCount()
	skip := func(err error) {
		d.nodeFailed("Windows worker", node, err)
		d.writeSection(ctx, nodeFile, []dumpCommand{dumpNote(node+" host diagnostics status",
			redactDumpText(fmt.Sprintf("[NodeDiag] Skipping Windows worker diagnostics for '%s': %v", node, err)))})
	}
	if !dumpLibvirtName.MatchString(state.Name) {
		skip(fmt.Errorf("invalid VM name %q in %s", state.Name, windowsWorkerStateFileName))
		return
	}
	out, err := d.runCommand(ctx, dumpCmd("virsh domstate", "env", "LC_ALL=C", "virsh", "-c", "qemu:///system", "domstate", state.Name))
	if err != nil {
		skip(fmt.Errorf("cannot determine the state of VM %q: %w", state.Name, err))
		return
	}
	if vmState := strings.TrimSpace(out); vmState != "running" {
		skip(fmt.Errorf("VM %q is %q; SSH diagnostics skipped (the dump does not start VMs)", state.Name, vmState))
		return
	}

	slog.Info("[NodeDiag] Collecting Windows worker details via SSH", "node", node, "vm", state.Name)
	client := d.nodeClient()
	if err := client.resolveSSHConfig().validate(); err != nil {
		skip(fmt.Errorf("SSH configuration is incomplete: %w", err))
		return
	}
	ps := func(script string) func(context.Context) (string, error) {
		return func(ctx context.Context) (string, error) {
			return client.runWindowsPowerShell(ctx, script, false)
		}
	}
	if _, err := d.runRemote(ctx, dumpCommand{remote: ps("$env:COMPUTERNAME"), timeout: time.Minute}); err != nil {
		skip(fmt.Errorf("SSH to the Windows worker failed: %w", err))
		return
	}

	p := node + "~$ "
	d.writeNodeSections(ctx, node, map[string][]dumpCommand{
		"node": {
			{title: p + "[System.Environment]::OSVersion.ToString()", remote: ps("[System.Environment]::OSVersion.ToString()")},
			{title: p + "cmd /c ver", remote: ps("cmd /c ver")},
			{title: p + "systeminfo", remote: ps("systeminfo | Out-String -Width 512")},
		},
		"processes": {{title: node + " processes", remote: ps(
			"Get-Process | Select-Object Id, ProcessName, @{N='CPU(s)'; E={ [math]::Round($_.CPU, 2) }}, " +
				"@{N='Mem(MB)'; E={ [math]::Round($_.WorkingSet64 / 1MB, 1) }}, Path | Format-Table -AutoSize | Out-String -Width 512")}},
		"services": {{title: node + " K2s services", remote: ps(
			"Get-Service -Name containerd,kubelet,kubeproxy,flanneld,httpproxy,dnsproxy,windows_exporter -ErrorAction SilentlyContinue | " +
				"Format-Table Name, Status, StartType -AutoSize | Out-String -Width 256")}},
	})

	logRoot := d.windowsLogRoot()
	sources := []string{logRoot + `\k2s.log`}
	for _, svc := range []string{"kubelet", "kubeproxy", "flanneld", "containerd", "httpproxy", "dnsproxy"} {
		sources = append(sources, fmt.Sprintf(`%s\%s\%s_stdout.log`, logRoot, svc, svc), fmt.Sprintf(`%s\%s\%s_stderr.log`, logRoot, svc, svc))
	}
	for _, src := range sources {
		out, err := d.runRemote(ctx, dumpCommand{remote: ps(windowsTailScript(src, dumpMaxWindowsLogBytes))})
		base := src[strings.LastIndex(src, `\`)+1:]
		d.storeRemoteLog(filepath.Join("logs", sanitizeDumpName(node), sanitizeDumpName(base)), node+":"+src, out, err)
	}
	d.warnNodeFailures(node, start)
}

// windowsLogRoot returns the log directory of the Windows worker from cfg/config.json.
func (d *linuxDumper) windowsLogRoot() string {
	var cfg struct {
		ConfigDir struct {
			Logs string `json:"logs"`
		} `json:"configDir"`
	}
	if data, err := os.ReadFile(filepath.Join(d.installDir, "cfg", "config.json")); err == nil {
		if json.Unmarshal(data, &cfg) == nil && strings.TrimSpace(cfg.ConfigDir.Logs) != "" {
			return strings.TrimRight(strings.TrimSpace(cfg.ConfigDir.Logs), `\/`)
		}
	}
	return `C:\var\log`
}

// windowsTailScript reads the end of a file that services keep open for writing.
func windowsTailScript(path string, maxBytes int) string {
	return fmt.Sprintf(`$path = [Environment]::ExpandEnvironmentVariables(%s)
if (-not (Test-Path -LiteralPath $path -PathType Leaf)) { Write-Output '%s'; return }
$stream = [System.IO.File]::Open($path, [System.IO.FileMode]::Open, [System.IO.FileAccess]::Read, [System.IO.FileShare]::ReadWrite)
try {
    if ($stream.Length -gt %d) {
        [void]$stream.Seek(-%d, [System.IO.SeekOrigin]::End)
        Write-Output '[... truncated: only the last %d bytes are included ...]'
    }
    $reader = New-Object System.IO.StreamReader($stream)
    $reader.ReadToEnd()
} finally {
    $stream.Dispose()
}`, psSingleQuote(path), dumpMissingMarker, maxBytes, maxBytes, maxBytes)
}

// collectAdditionalNodes collects the nodes selected with --node/--nodes. Like on Windows
// hosts, only nodes that K2s manages can be reached: Linux workers added with 'k2s node add'
// (registered in cluster.json with their SSH user). Every node that cannot be collected is
// reported on the console and in errors.txt, and the remaining nodes are still collected.
func (d *linuxDumper) collectAdditionalNodes(ctx context.Context, topo *dumpTopology) {
	var registered map[string]setupNodeEntry
	for _, name := range topo.additional {
		if strings.EqualFold(name, topo.controlPlane) || (topo.windowsNode != "" && strings.EqualFold(name, topo.windowsNode)) {
			slog.Info("[NodeDiag] Node is collected by default", "node", name)
			continue
		}
		if topo.nodesErr != nil {
			d.nodeFailed("node", name, fmt.Errorf("cannot resolve the node because Kubernetes node discovery failed: %w", topo.nodesErr))
			continue
		}
		node, ok := topo.findNode(name)
		if !ok {
			d.nodeFailed("node", name, errors.New("node is not part of the cluster"))
			continue
		}
		switch node.OS {
		case "linux":
			if registered == nil {
				registered = readSetupNodes(d.configDir)
			}
			if _, ok := registered[strings.ToLower(strings.TrimSpace(node.Name))]; !ok {
				d.nodeFailed("node", name, errors.New("external Linux node: it is not registered in cluster.json (not added with 'k2s node add'), "+
					"so K2s has no SSH user for it and does not guess one; only 'kubectl describe node' is collected"))
				continue
			}
			d.collectLinuxWorker(ctx, node)
		case "windows":
			d.nodeFailed("node", name, errors.New("unsupported: only the K2s-managed Windows worker VM can be collected from a Linux host; "+
				"only 'kubectl describe node' is collected"))
		default:
			d.nodeFailed("node", name, fmt.Errorf("unsupported operating system %q; only 'kubectl describe node' is collected", node.OS))
		}
	}
}

// --- cluster diagnostics ----------------------------------------------------------------

type dumpContainerState struct {
	Running    *struct{} `json:"running"`
	Terminated *struct {
		Reason string `json:"reason"`
	} `json:"terminated"`
	Waiting *struct {
		Reason string `json:"reason"`
	} `json:"waiting"`
}

type dumpContainerStatus struct {
	Name         string             `json:"name"`
	RestartCount int                `json:"restartCount"`
	State        dumpContainerState `json:"state"`
	LastState    dumpContainerState `json:"lastState"`
}

type dumpPod struct {
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Spec struct {
		InitContainers      []struct{ Name string } `json:"initContainers"`
		Containers          []struct{ Name string } `json:"containers"`
		EphemeralContainers []struct{ Name string } `json:"ephemeralContainers"`
	} `json:"spec"`
	Status struct {
		InitContainerStatuses      []dumpContainerStatus `json:"initContainerStatuses"`
		ContainerStatuses          []dumpContainerStatus `json:"containerStatuses"`
		EphemeralContainerStatuses []dumpContainerStatus `json:"ephemeralContainerStatuses"`
	} `json:"status"`
}

func (d *linuxDumper) kubectlArgs(args ...string) []string {
	if isReadableFile(d.adminKubeconfig) {
		return append([]string{"--kubeconfig", d.adminKubeconfig}, args...)
	}
	return args
}

func (d *linuxDumper) collectCluster(ctx context.Context, topo *dumpTopology) {
	slog.Info("[ClusterDiag] Collecting pods")
	if !d.writeSection(ctx, filepath.Join("cluster", "pods-wide.txt"), []dumpCommand{
		dumpCmd("kubectl get pods -A -o wide", "kubectl", d.kubectlArgs("get", "pods", "-A", "-o", "wide")...),
	}) {
		d.warn("The Kubernetes API is not reachable; cluster diagnostics are skipped")
		return
	}
	d.writeSection(ctx, filepath.Join("cluster", "nodes-wide.txt"), []dumpCommand{
		dumpCmd("kubectl get nodes -o wide", "kubectl", d.kubectlArgs("get", "nodes", "-o", "wide")...),
	})
	d.writeSection(ctx, filepath.Join("cluster", "events.txt"), []dumpCommand{
		dumpCmd("kubectl get events -A -o wide", "kubectl", d.kubectlArgs("get", "events", "-A", "-o", "wide")...),
	})

	describe := []string{topo.controlPlane}
	if topo.windowsNode != "" {
		describe = append(describe, topo.windowsNode)
	}
	for _, name := range topo.additional {
		if _, ok := topo.findNode(name); ok {
			describe = append(describe, name)
		}
	}
	seen := map[string]bool{}
	for _, name := range describe {
		if seen[strings.ToLower(name)] {
			continue
		}
		seen[strings.ToLower(name)] = true
		d.writeSection(ctx, filepath.Join("cluster", "describe-"+sanitizeDumpName(name)+".txt"), []dumpCommand{
			dumpCmd("kubectl describe node "+name, "kubectl", d.kubectlArgs("describe", "node", name)...),
		})
	}

	d.collectPods(ctx)
	d.collectClusterInfoDump(ctx)
}

func (d *linuxDumper) collectPods(ctx context.Context) {
	raw, err := d.runStdout(ctx, "kubectl", d.kubectlArgs("get", "pods", "-A", "-o", "json")...)
	if err != nil {
		d.fail("kubectl get pods -A -o json", err)
		return
	}
	var list struct {
		Items []dumpPod `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		d.fail("kubectl get pods -A -o json", fmt.Errorf("parsing the pod list: %w", err))
		return
	}

	workers := d.podConcurrency
	if workers < 1 {
		workers = 1
	}
	pods := make(chan dumpPod)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for pod := range pods {
				d.collectPod(ctx, pod)
			}
		})
	}
	for _, pod := range list.Items {
		pods <- pod
	}
	close(pods)
	wg.Wait()
}

func (d *linuxDumper) collectPod(ctx context.Context, pod dumpPod) {
	name, ns := pod.Metadata.Name, pod.Metadata.Namespace
	dir := filepath.Join("cluster", sanitizeDumpName(ns+"-"+name))
	slog.Debug("[ClusterDiag] Collecting pod diagnostics", "pod", name, "namespace", ns)

	d.writeSection(ctx, filepath.Join(dir, "describe.txt"), []dumpCommand{
		dumpCmd(fmt.Sprintf("kubectl describe pod %s -n %s", name, ns), "kubectl", d.kubectlArgs("describe", "pod", name, "-n", ns)...),
	})

	statuses := map[string]dumpContainerStatus{}
	for _, list := range [][]dumpContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses, pod.Status.EphemeralContainerStatuses} {
		for _, s := range list {
			statuses[s.Name] = s
		}
	}
	var containers []string
	for _, list := range [][]struct{ Name string }{pod.Spec.InitContainers, pod.Spec.Containers, pod.Spec.EphemeralContainers} {
		for _, c := range list {
			containers = append(containers, c.Name)
		}
	}

	limit := fmt.Sprintf("--limit-bytes=%d", dumpPodLogLimitBytes)
	var current, previous []dumpCommand
	for _, c := range containers {
		title := fmt.Sprintf("kubectl logs %s -n %s -c %s", name, ns, c)
		status, known := statuses[c]
		started := known && (status.State.Running != nil || status.State.Terminated != nil || status.RestartCount > 0)
		if started {
			current = append(current, dumpCmd(title, "kubectl", d.kubectlArgs("logs", name, "-n", ns, "-c", c, limit)...))
		} else {
			reason := "no status reported"
			if known && status.State.Waiting != nil && status.State.Waiting.Reason != "" {
				reason = status.State.Waiting.Reason
			}
			current = append(current, dumpNote(title, fmt.Sprintf("Container has not started (%s).", reason)))
		}
		if known && (status.LastState.Terminated != nil || status.RestartCount > 0) {
			cmd := dumpCmd(fmt.Sprintf("kubectl logs --previous %s -n %s -c %s", name, ns, c), "kubectl",
				d.kubectlArgs("logs", "--previous", name, "-n", ns, "-c", c, limit)...)
			cmd.tolerate = true
			previous = append(previous, cmd)
		}
	}
	if len(current) == 0 {
		current = []dumpCommand{dumpNote(fmt.Sprintf("kubectl logs %s -n %s", name, ns), "The pod has no containers.")}
	}
	if len(previous) == 0 {
		previous = []dumpCommand{dumpNote(fmt.Sprintf("kubectl logs --previous %s -n %s", name, ns), "No container of the pod has restarted or terminated.")}
	}
	d.writeSection(ctx, filepath.Join(dir, "logs.txt"), current)
	d.writeSection(ctx, filepath.Join(dir, "logs-previous.txt"), previous)
}

func (d *linuxDumper) collectClusterInfoDump(ctx context.Context) {
	slog.Info("[ClusterDiag] Running kubectl cluster-info dump")
	outDir := filepath.Join(d.stageDir, "cluster", "cluster-info-dump")
	cmd, fileLimited := d.clusterInfoDumpCommand(outDir)
	if !fileLimited {
		d.note("kubectl cluster-info dump", "prlimit (util-linux) was not found, so single files were not size-limited while kubectl wrote them; only their total was monitored")
	}
	runCtx, stop := context.WithCancel(ctx)
	wait := d.watchClusterInfoGrowth(runCtx, outDir, stop)
	_, err := d.runCommand(runCtx, cmd)
	stop()
	if exceeded, size := wait(); exceeded && err != nil {
		d.fail("kubectl cluster-info dump", fmt.Errorf("stopped when its output reached %d bytes on disk (limit %d bytes); namespaces that kubectl had not written yet are missing", size, d.clusterInfoCollectTotalLimit))
		d.warn(fmt.Sprintf("kubectl cluster-info dump was stopped because its output exceeded %d bytes; the dump contains only the part written until then (see errors.txt in the dump)", d.clusterInfoCollectTotalLimit))
	} else if err != nil {
		d.fail("kubectl cluster-info dump", err)
	}

	files, walkErr := listDumpClusterInfoFiles(outDir)
	if walkErr != nil {
		d.fail("kubectl cluster-info dump redaction", walkErr)
		_ = os.RemoveAll(outDir)
		return
	}

	var total int64
	kept, truncated, omitted, cut := 0, 0, 0, 0
	for _, f := range files {
		rel := filepath.ToSlash(strings.TrimPrefix(f.path, d.stageDir+string(filepath.Separator)))
		if fileLimited && f.size >= d.clusterInfoCollectFileLimit {
			cut++
			d.note(rel, fmt.Sprintf("reached the %d byte limit per file while kubectl wrote it; the rest of the file was not written", d.clusterInfoCollectFileLimit))
		}
		expected := min(f.size, d.clusterInfoFileLimit)
		if total+expected > d.clusterInfoTotalLimit {
			omitted++
			d.note(rel, fmt.Sprintf("omitted (%d bytes): the cluster-info dump exceeds the %d byte limit of the archive", f.size, d.clusterInfoTotalLimit))
			if rmErr := os.Remove(f.path); rmErr != nil {
				d.fail("kubectl cluster-info dump redaction", rmErr)
				_ = os.RemoveAll(outDir)
				return
			}
			continue
		}
		written, cut, err := redactDumpFileBounded(f.path, d.clusterInfoFileLimit)
		if err != nil {
			// Never keep a file that could not be redacted.
			d.fail("kubectl cluster-info dump redaction", err)
			_ = os.RemoveAll(outDir)
			return
		}
		total += written
		kept++
		if cut {
			truncated++
			d.note(rel, fmt.Sprintf("truncated from %d bytes to the %d byte limit per file", f.size, d.clusterInfoFileLimit))
		}
	}
	if truncated > 0 || omitted > 0 || cut > 0 {
		d.warn(fmt.Sprintf("kubectl cluster-info dump output was limited: %d file(s) truncated, %d file(s) omitted, %d file(s) cut while kubectl wrote them (see errors.txt in the dump)", truncated, omitted, cut))
	}
	if kept > 0 {
		d.markCollected()
	}
}

// clusterInfoDumpCommand returns kubectl cluster-info dump. If prlimit is available, kubectl
// runs with RLIMIT_FSIZE, so the kernel refuses writes that would grow a file beyond the
// collection limit (kubectl gets EFBIG; Go programs ignore SIGXFSZ). It reports whether
// the per-file limit applies.
func (d *linuxDumper) clusterInfoDumpCommand(outDir string) (dumpCommand, bool) {
	cmd := dumpCommand{
		name:    "kubectl",
		args:    d.kubectlArgs("cluster-info", "dump", "--all-namespaces", "--output-directory="+outDir),
		timeout: d.clusterInfoTimeout,
	}
	if _, err := d.lookPath("prlimit"); err != nil {
		return cmd, false
	}
	cmd.name, cmd.args = dumpFileSizeLimited(d.clusterInfoCollectFileLimit, cmd.name, cmd.args...)
	return cmd, true
}

// dumpFileSizeLimited wraps a command in prlimit, which sets RLIMIT_FSIZE in bytes and then
// executes the command in its own process.
func dumpFileSizeLimited(limit int64, name string, args ...string) (string, []string) {
	return "prlimit", append([]string{fmt.Sprintf("--fsize=%d", limit), "--", name}, args...)
}

// watchClusterInfoGrowth checks the size of dir every poll interval while kubectl runs and
// calls stop once the files exceed the collection limit in total. Disk use is therefore
// bounded by that limit plus what kubectl writes within one interval, at most the per-file
// limit for each file. The returned function waits for the watcher and reports whether it
// stopped the command and the size it measured.
func (d *linuxDumper) watchClusterInfoGrowth(ctx context.Context, dir string, stop context.CancelFunc) func() (bool, int64) {
	done := make(chan struct{})
	var exceeded bool
	var size int64
	go func() {
		defer close(done)
		ticker := time.NewTicker(d.clusterInfoPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if s := dumpDirSize(dir); s > d.clusterInfoCollectTotalLimit {
					exceeded, size = true, s
					stop()
					return
				}
			}
		}
	}()
	return func() (bool, int64) {
		<-done
		return exceeded, size
	}
}

// dumpDirSize returns the total size of the regular files below dir; unreadable entries
// are skipped because the directory changes while it is measured.
func dumpDirSize(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.Type().IsRegular() {
			if info, infoErr := entry.Info(); infoErr == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

type dumpClusterInfoFile struct {
	path     string
	size     int64
	priority int
}

// listDumpClusterInfoFiles returns the regular files below dir, removing symbolic links and
// special files. Files are ordered so that the size limit drops pod logs before the cluster
// state: nodes.json first, then other JSON documents, then logs and other files.
func listDumpClusterInfoFiles(dir string) ([]dumpClusterInfoFile, error) {
	var files []dumpClusterInfoFile
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return os.Remove(path)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		priority := 2
		switch {
		case filepath.Dir(path) == dir && entry.Name() == "nodes.json":
			priority = 0
		case strings.EqualFold(filepath.Ext(path), ".json"):
			priority = 1
		}
		files = append(files, dumpClusterInfoFile{path: path, size: info.Size(), priority: priority})
		return nil
	})
	sort.SliceStable(files, func(i, j int) bool {
		if files[i].priority != files[j].priority {
			return files[i].priority < files[j].priority
		}
		return files[i].path < files[j].path
	})
	return files, err
}

// --- host diagnostics -------------------------------------------------------------------

// Services that are not installed are skipped, so both container runtimes are listed.
var dumpHostServices = []string{"crio", "containerd", "buildkit", "kubelet", "k2s-httpproxy", "k2s-dnsproxy", "k2s-proxy-network", "libvirtd", "virtqemud", "virtnetworkd"}

func (d *linuxDumper) collectHost(ctx context.Context, topo *dumpTopology) {
	host := func(name string) string { return filepath.Join("host", name) }
	d.writeSection(ctx, host("ip-addr.txt"), []dumpCommand{
		dumpCmd("ip address show", "ip", "address", "show"),
		dumpCmd("ip -s link show", "ip", "-s", "link", "show"),
	})
	d.writeSection(ctx, host("ip-route.txt"), []dumpCommand{
		dumpCmd("ip route show", "ip", "route", "show"),
		dumpCmd("ip -6 route show", "ip", "-6", "route", "show"),
		dumpCmd("ip rule show", "ip", "rule", "show"),
	})
	d.writeSection(ctx, host("processes.txt"), []dumpCommand{
		dumpCmd("Host processes", "ps", "-eww", "-o", "pid,ppid,user,%cpu,%mem,rss,etime,args", "--sort=-%cpu"),
	})
	d.writeSection(ctx, host("resources.txt"), []dumpCommand{
		dumpCmd("uptime", "uptime"),
		dumpCmd("free -h", "free", "-h"),
		dumpCmd("df -hT", "df", "-hT"),
		dumpCmd("df -i", "df", "-i"),
		dumpCmd("lsblk", "lsblk", "-o", "NAME,SIZE,TYPE,FSTYPE,MOUNTPOINT"),
	})
	packages := dumpCmd("dpkg-query -W kubelet kubeadm kubectl cri-o buildah libvirt-daemon-system", "dpkg-query", "-W",
		"-f=${Package} ${Version} ${db:Status-Abbrev}\n", "kubelet", "kubeadm", "kubectl", "cri-o", "buildah", "libvirt-daemon-system")
	packages.ignoreExit, packages.optional = true, true
	d.writeSection(ctx, host("packages.txt"), []dumpCommand{packages})

	for _, svc := range dumpHostServices {
		d.collectService(ctx, svc)
	}
	d.collectVirsh(ctx, topo)
}

func (d *linuxDumper) collectService(ctx context.Context, svc string) {
	state, err := d.runCommand(ctx, dumpCmd("systemctl show", "systemctl", "show", "-p", "LoadState", "--value", svc))
	if err == nil && strings.TrimSpace(state) == "not-found" {
		slog.Info("[HostDiag] Service is not installed, skipped", "service", svc)
		return
	}
	status := dumpCmd("systemctl status "+svc, "env", "LC_ALL=C", "SYSTEMD_COLORS=0", "systemctl", "status", "--no-pager", "--full", svc)
	status.ignoreExit = true
	d.writeSection(ctx, filepath.Join("host", "systemd-"+svc+".txt"), []dumpCommand{
		status,
		dumpCmd("systemctl cat "+svc, "systemctl", "cat", "--no-pager", svc),
		dumpCmd("journalctl -u "+svc+" -n "+dumpJournalLines, "journalctl", "-u", svc, "--no-pager", "-o", "short-iso", "-n", dumpJournalLines),
	})
}

func (d *linuxDumper) collectVirsh(ctx context.Context, topo *dumpTopology) {
	virsh := func(args ...string) dumpCommand {
		c := dumpCmd("virsh "+strings.Join(args, " "), "virsh", append([]string{"-c", "qemu:///system"}, args...)...)
		c.optional = true
		return c
	}
	var cmds []dumpCommand
	if topo.linuxOnly {
		cmds = append(cmds, dumpNote("Setup", "Linux-only setup: K2s manages no virtual machines."))
	}
	cmds = append(cmds, virsh("list", "--all"), virsh("net-list", "--all"))
	if s := topo.windowsState; s != nil && dumpLibvirtName.MatchString(s.Name) {
		cmds = append(cmds, virsh("dominfo", s.Name), virsh("domstate", s.Name, "--reason"), virsh("domifaddr", s.Name, "--source", "lease"))
		if dumpLibvirtName.MatchString(s.Network) {
			cmds = append(cmds, virsh("net-info", s.Network), virsh("net-dhcp-leases", s.Network))
		}
	}
	d.writeSection(ctx, filepath.Join("host", "virsh.txt"), cmds)
}

func (d *linuxDumper) collectNetworking(ctx context.Context) {
	optional := func(c dumpCommand) dumpCommand { c.optional = true; return c }
	nw := func(name string) string { return filepath.Join("networking", name) }
	d.writeSection(ctx, nw("iptables.txt"), []dumpCommand{
		optional(dumpCmd("iptables-save", "iptables-save")),
		optional(dumpCmd("ip6tables-save", "ip6tables-save")),
	})
	d.writeSection(ctx, nw("nftables.txt"), []dumpCommand{optional(dumpCmd("nft list ruleset", "nft", "list", "ruleset"))})
	d.writeSection(ctx, nw("sockets.txt"), []dumpCommand{dumpCmd("ss -tulpen", "ss", "-tulpen")})
	d.writeSection(ctx, nw("neighbors.txt"), []dumpCommand{dumpCmd("ip neigh show", "ip", "neigh", "show")})
	d.writeSection(ctx, nw("dns.txt"), []dumpCommand{
		dumpCmd("cat /etc/resolv.conf", "cat", "/etc/resolv.conf"),
		dumpCmd("cat /etc/hosts", "cat", "/etc/hosts"),
	})
}

// --- logs and config --------------------------------------------------------------------

// copyTail copies the redacted end of a local text file into the dump. A missing file is
// a failure only if required.
func (d *linuxDumper) copyTail(src, rel string, maxBytes int64, required bool) {
	data, truncated, err := readDumpTail(src, maxBytes)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && !required {
			slog.Info("[Dump] File does not exist, skipped", "path", src)
			return
		}
		d.fail(src, err)
		return
	}
	text := redactDumpText(string(data))
	if truncated {
		text = fmt.Sprintf("[... truncated: only the last %d bytes of %s are included ...]\n", maxBytes, src) + text
	}
	if err := writeDumpFile(filepath.Join(d.stageDir, rel), []byte(text)); err != nil {
		d.fail(src, err)
		return
	}
	d.markCollected()
}

func isCompressedDumpSource(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".gz", ".xz", ".zip", ".bz2", ".zst":
		return true
	}
	return false
}

func (d *linuxDumper) collectLogs(topo *dumpTopology) {
	matches, _ := filepath.Glob(filepath.Join(d.logRoot, "k2s.log*"))
	found := false
	for _, src := range matches {
		if isCompressedDumpSource(src) {
			continue
		}
		found = true
		d.copyTail(src, filepath.Join("logs", filepath.Base(src)), dumpMaxLogBytes, true)
	}
	if !found {
		d.fail("K2s log", fmt.Errorf("no k2s.log found in %s", d.logRoot))
	}

	d.collectLogDir(filepath.Join(d.logRoot, "k2s"), filepath.Join("logs", "k2s"))
	d.copyTail(d.kubeletLogPath, filepath.Join("logs", "kubelet", "kubelet.log"), dumpMaxLogBytes, false)
	if s := topo.windowsState; s != nil && dumpLibvirtName.MatchString(s.Name) {
		d.copyTail(filepath.Join(d.qemuLogDir, s.Name+".log"), filepath.Join("logs", "libvirt", "qemu", s.Name+".log"), dumpMaxQemuLogBytes, false)
	}
}

// collectLogDir copies regular files below dir; symbolic links and archives are skipped.
func (d *linuxDumper) collectLogDir(dir, rel string) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return
	}
	count := 0
	walkErr := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			d.fail(path, err)
			return nil
		}
		if entry.IsDir() && strings.HasPrefix(entry.Name(), ".k2s-dump-staging-") {
			return fs.SkipDir
		}
		if !entry.Type().IsRegular() || isCompressedDumpSource(path) {
			return nil
		}
		if count >= dumpMaxLogDirFiles {
			return fs.SkipAll
		}
		count++
		sub, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		d.copyTail(path, filepath.Join(rel, sub), dumpMaxLogBytes, true)
		return nil
	})
	if walkErr != nil {
		d.fail(dir, walkErr)
	}
	if count >= dumpMaxLogDirFiles {
		d.fail(dir, fmt.Errorf("more than %d files; the remaining files are not collected", dumpMaxLogDirFiles))
	}
}

// collectConfig copies an allowlist of configuration files with secrets redacted. Key
// material, kubeconfigs, proxy credentials and package caches are never collected.
func (d *linuxDumper) collectConfig() {
	d.copyConfig(filepath.Join(d.configDir, "setup.json"), "setup.json", true)
	d.copyConfig(filepath.Join(d.configDir, "cluster.json"), "cluster.json", false)
	d.copyConfig(filepath.Join(d.configDir, windowsWorkerStateFileName), windowsWorkerStateFileName, false)
	d.copyConfig(filepath.Join(d.installDir, "cfg", "config.json"), "config.json", false)
	d.copyConfig(d.dnsProxyConfig, "dnsproxy.yaml", false)

	screenshots, _ := filepath.Glob(filepath.Join(d.configDir, "*-console.png"))
	for _, src := range screenshots {
		data, truncated, err := readDumpTail(src, dumpMaxLogBytes)
		if err != nil || truncated {
			if err == nil {
				err = fmt.Errorf("larger than %d bytes", dumpMaxLogBytes)
			}
			d.fail(src, err)
			continue
		}
		if err := writeDumpFile(filepath.Join(d.stageDir, "config", filepath.Base(src)), data); err != nil {
			d.fail(src, err)
			continue
		}
		d.markCollected()
	}
}

func (d *linuxDumper) copyConfig(src, name string, required bool) {
	data, truncated, err := readDumpTail(src, dumpMaxLogBytes)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && !required {
			slog.Info("[Dump] Config file does not exist, skipped", "path", src)
			return
		}
		d.fail("config "+name, err)
		return
	}
	if truncated {
		d.fail("config "+name, fmt.Errorf("larger than %d bytes, not collected", dumpMaxLogBytes))
		return
	}
	if err := writeDumpFile(filepath.Join(d.stageDir, "config", name), redactDumpConfig(name, data)); err != nil {
		d.fail("config "+name, err)
		return
	}
	d.markCollected()
}
