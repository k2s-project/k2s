// SPDX-FileCopyrightText:  © 2026 The K2s Authors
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
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/k2s-project/k2s/internal/logging"
	"github.com/k2s-project/k2s/internal/output"
)

const (
	dumpCommandTimeout     = 2 * time.Minute
	dumpClusterInfoTimeout = 10 * time.Minute
	dumpPodConcurrency     = 6
	dumpMaxCommandOutput   = 32 << 20
	dumpMaxLogBytes        = 20 << 20
	dumpMaxWindowsLogBytes = 4 << 20
	dumpMaxQemuLogBytes    = 1 << 20
	dumpMaxLogDirFiles     = 200
	dumpPodLogLimitBytes   = 10 << 20
	dumpJournalLines       = "5000"
	dumpMissingMarker      = "<<k2s-dump:missing>>"

	// dumpMaxClusterInfoFileBytes bounds how much of one kubectl cluster-info dump file is read
	// for redaction; dumpMaxClusterInfoTotalBytes bounds what all of them add to the archive.
	dumpMaxClusterInfoFileBytes  = 16 << 20
	dumpMaxClusterInfoTotalBytes = 256 << 20

	// dumpMaxClusterInfoCollectFileBytes and dumpMaxClusterInfoCollectTotalBytes bound what
	// kubectl cluster-info dump may write to disk while it runs. They are above the archive
	// limits, so the archive still keeps the newest log lines and drops pod logs first.
	dumpMaxClusterInfoCollectFileBytes  = 64 << 20
	dumpMaxClusterInfoCollectTotalBytes = 512 << 20
	dumpClusterInfoPollInterval         = 250 * time.Millisecond
)

// Dump collects cluster, host, worker, log and config diagnostics of a native Linux
// installation into a zip file below the K2s log directory and prints its path.
func (p *linuxSystemProvider) Dump(cfg SystemDumpConfig) error {
	_, err := newLinuxDumper(p.installDir, p.configDir, p.stdWriter).run(context.Background(), cfg)
	return err
}

// linuxDumper gathers the diagnostics. Failures of single steps are recorded in
// errors.txt and reported as a warning; the dump fails only if nothing was collected.
type linuxDumper struct {
	installDir string
	configDir  string
	stdWriter  output.StreamWriter
	runner     cmdRunner
	worker     *winWorkerClient

	adminKubeconfig string
	kubeletLogPath  string
	qemuLogDir      string
	dnsProxyConfig  string
	logRoot         string

	now      func() time.Time
	hostname func() (string, error)
	lookPath func(string) (string, error)
	isRoot   func() bool
	// accountHome returns the home directory of the user in the password database. OpenSSH
	// resolves ~/.ssh/known_hosts from it and ignores $HOME (misc.c tilde_expand).
	accountHome func() (string, error)

	// Seams for opening the dump folder as the sudo user.
	getenv      func(string) string
	lookupHome  func(uid string) (string, error)
	startOpener func(*exec.Cmd) (<-chan error, error)
	openTimeout time.Duration

	podConcurrency               int
	commandTimeout               time.Duration
	clusterInfoTimeout           time.Duration
	clusterInfoFileLimit         int64
	clusterInfoTotalLimit        int64
	clusterInfoCollectFileLimit  int64
	clusterInfoCollectTotalLimit int64
	clusterInfoPollInterval      time.Duration

	stageDir string

	mu        sync.Mutex
	failures  []string
	notes     []string
	collected int
}

func newLinuxDumper(installDir, configDir string, stdWriter output.StreamWriter) *linuxDumper {
	worker := newWinWorkerClient(installDir, configDir, stdWriter)
	return &linuxDumper{
		installDir:                   installDir,
		configDir:                    worker.effectiveConfigDir(),
		stdWriter:                    stdWriter,
		runner:                       &execCmdRunner{},
		worker:                       worker,
		adminKubeconfig:              linuxAdminKubeconfig,
		kubeletLogPath:               "/var/log/kubelet/kubelet.log",
		qemuLogDir:                   "/var/log/libvirt/qemu",
		dnsProxyConfig:               "/etc/k2s/dnsproxy.yaml",
		now:                          time.Now,
		hostname:                     os.Hostname,
		lookPath:                     exec.LookPath,
		isRoot:                       func() bool { return os.Geteuid() == 0 },
		accountHome:                  dumpAccountHome,
		getenv:                       os.Getenv,
		lookupHome:                   lookupDumpUserHome,
		startOpener:                  startDumpOpener,
		openTimeout:                  dumpOpenTimeout,
		podConcurrency:               dumpPodConcurrency,
		commandTimeout:               dumpCommandTimeout,
		clusterInfoTimeout:           dumpClusterInfoTimeout,
		clusterInfoFileLimit:         dumpMaxClusterInfoFileBytes,
		clusterInfoTotalLimit:        dumpMaxClusterInfoTotalBytes,
		clusterInfoCollectFileLimit:  dumpMaxClusterInfoCollectFileBytes,
		clusterInfoCollectTotalLimit: dumpMaxClusterInfoCollectTotalBytes,
		clusterInfoPollInterval:      dumpClusterInfoPollInterval,
	}
}

// dumpAccountHome returns the password-database home directory of the real user, the
// directory OpenSSH uses for ~/.ssh/known_hosts.
func dumpAccountHome() (string, error) {
	u, err := user.LookupId(strconv.Itoa(os.Getuid()))
	if err != nil {
		return "", err
	}
	return u.HomeDir, nil
}

// run creates the dump and returns the path of the zip file.
func (d *linuxDumper) run(ctx context.Context, cfg SystemDumpConfig) (string, error) {
	if !d.isRoot() {
		return "", errors.New("k2s system dump on a Linux host requires root privileges; run it with sudo")
	}
	d.info("k2s system dump started")

	if d.logRoot == "" {
		d.logRoot = logging.RootLogDirForInstallation(d.configDir, "")
	}
	targetDir := strings.TrimSpace(cfg.OutputDir)
	if targetDir == "" {
		targetDir = d.logRoot
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return "", fmt.Errorf("cannot create dump target directory %s: %w", targetDir, err)
	}

	hostName, err := d.hostname()
	if err != nil {
		hostName = "linux-host"
	}
	now := d.now()
	dumpName := fmt.Sprintf("k2s-dump-%s-%s%03d", sanitizeDumpName(hostName), now.Format("20060102T150405"), now.Nanosecond()/int(time.Millisecond))

	stagingDir, err := os.MkdirTemp(targetDir, ".k2s-dump-staging-")
	if err != nil {
		return "", fmt.Errorf("cannot create dump staging directory in %s: %w", targetDir, err)
	}
	removeStaging := func() {
		if rmErr := os.RemoveAll(stagingDir); rmErr != nil {
			slog.Warn("[Dump] Could not remove staging directory", "path", stagingDir, "error", rmErr)
		}
	}
	defer removeStaging()
	d.stageDir = filepath.Join(stagingDir, dumpName)
	for _, sub := range []string{"cluster", "config", "host", "logs", "networking", "node"} {
		if err := os.MkdirAll(filepath.Join(d.stageDir, sub), 0o700); err != nil {
			return "", fmt.Errorf("cannot create dump staging directory: %w", err)
		}
	}

	topo := d.resolveTopology(ctx, cfg.Nodes)

	d.info("Gathering node details..")
	d.collectControlPlaneNode(ctx, topo)
	d.collectWindowsWorker(ctx, topo)
	d.collectAdditionalNodes(ctx, topo)

	d.info("Gathering cluster diagnostics..")
	d.collectCluster(ctx, topo)

	d.info("Gathering host diagnostics..")
	d.collectHost(ctx, topo)
	d.collectNetworking(ctx)

	d.info("Gathering logs..")
	d.collectLogs(topo)

	d.info("Gathering config files..")
	d.collectConfig()

	failures, notes, collected := d.snapshot()
	if err := d.writeErrorsFile(failures, notes); err != nil {
		return "", fmt.Errorf("cannot write the dump error manifest: %w", err)
	}
	if collected == 0 {
		return "", fmt.Errorf("k2s system dump collected no diagnostics: %s", strings.Join(failures, "; "))
	}

	d.info(fmt.Sprintf("Dumping to %s..", targetDir))
	zipPath := filepath.Join(targetDir, dumpName+".zip")
	if err := createDumpZip(stagingDir, dumpName, zipPath); err != nil {
		return "", err
	}
	removeStaging()

	d.info(fmt.Sprintf("Dump created at %s", zipPath))
	slog.Info("[Dump] k2s system dump finished", "path", zipPath, "failures", len(failures))
	if len(failures) > 0 {
		d.warn(fmt.Sprintf("%d diagnostic step(s) failed; see errors.txt in the dump", len(failures)))
	}
	if cfg.SkipOpenDump {
		d.info("Skipping opening the dump folder")
	} else {
		d.openDumpFolder(zipPath)
	}
	if d.stdWriter != nil {
		d.stdWriter.Flush()
	}
	return zipPath, nil
}

// dumpTopology is the cluster layout that exists at dump time. The dump never changes it.
type dumpTopology struct {
	nodes          []clusterNode
	nodesErr       error
	controlPlane   string
	linuxOnly      bool
	windowsState   *windowsWorkerState
	windowsNode    string
	windowsRunning bool
	additional     []string
}

func (d *linuxDumper) resolveTopology(ctx context.Context, requested string) *dumpTopology {
	topo := &dumpTopology{linuxOnly: isLinuxOnlySetup(d.configDir)}

	nodeCtx, cancel := context.WithTimeout(ctx, d.commandTimeout)
	topo.nodes, topo.nodesErr = d.nodeClient().discoverClusterNodes(nodeCtx)
	cancel()
	if topo.nodesErr != nil {
		slog.Warn("[Dump] Kubernetes node discovery failed", "error", topo.nodesErr)
	}
	for _, n := range topo.nodes {
		if n.IsLocal {
			topo.controlPlane = n.Name
			break
		}
	}
	if topo.controlPlane == "" {
		if h, err := d.hostname(); err == nil && strings.TrimSpace(h) != "" {
			topo.controlPlane = strings.ToLower(strings.TrimSpace(h))
		} else {
			topo.controlPlane = "linux-host"
		}
	}

	if !topo.linuxOnly {
		if state, err := readWindowsWorkerState(d.configDir); err != nil {
			d.fail("Windows worker", fmt.Errorf("the setup has a Windows worker, but its state cannot be read: %w", err))
			d.warn(redactDumpText(fmt.Sprintf("Windows worker skipped: its state cannot be read: %v", err)))
		} else {
			topo.windowsState = state
			topo.windowsNode = d.windowsNodeName(topo.nodes, state)
		}
	}

	seen := map[string]bool{}
	for _, name := range strings.Split(requested, ",") {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		topo.additional = append(topo.additional, name)
	}
	return topo
}

// nodeClient returns the worker client used for node discovery and SSH. The admin
// kubeconfig of the local cluster is used instead of an ambient KUBECONFIG. HOME is the
// password-database home directory: k2s node add records host keys in $HOME/.ssh/known_hosts,
// but its ssh calls verify them against the file in that directory, so a successful
// node add guarantees the key is there. With sudo -E, $HOME would be the invoking user's.
func (d *linuxDumper) nodeClient() *winWorkerClient {
	client := *d.worker
	client.runner = d.runner
	getenv := d.worker.getenvFn
	if getenv == nil {
		getenv = os.Getenv
	}
	home := ""
	if d.accountHome != nil {
		h, err := d.accountHome()
		if err != nil {
			slog.Warn("[Dump] Cannot look up the home directory of the current user; using $HOME for SSH known_hosts", "error", err)
		}
		home = strings.TrimSpace(h)
	}
	client.getenvFn = func(key string) string {
		switch key {
		case "KUBECONFIG":
			return ""
		case "HOME":
			if home != "" {
				return home
			}
		}
		return getenv(key)
	}
	return &client
}

func (d *linuxDumper) windowsNodeName(nodes []clusterNode, state *windowsWorkerState) string {
	first := ""
	for _, n := range nodes {
		if n.OS != "windows" {
			continue
		}
		if state.IP != "" && n.IP == strings.TrimSpace(state.IP) {
			return n.Name
		}
		if first == "" {
			first = n.Name
		}
	}
	if first != "" {
		return first
	}
	if state.Name != "" {
		return strings.ToLower(state.Name)
	}
	return "windows-worker"
}

func (t *dumpTopology) findNode(name string) (clusterNode, bool) {
	for _, n := range t.nodes {
		if strings.EqualFold(n.Name, name) {
			return n, true
		}
	}
	return clusterNode{}, false
}

func (d *linuxDumper) info(msg string) {
	slog.Info("[Dump] " + msg)
	if d.stdWriter != nil {
		d.stdWriter.WriteStdOut(msg)
		return
	}
	fmt.Println(msg)
}

// warn prints a warning to the console and always writes it to the K2s log.
func (d *linuxDumper) warn(msg string) {
	slog.Warn("[Dump] " + msg)
	if d.stdWriter != nil {
		d.stdWriter.WriteStdErr(msg)
		return
	}
	fmt.Fprintln(os.Stderr, msg)
}

// fail records a failed collection step for errors.txt.
func (d *linuxDumper) fail(step string, err error) {
	msg := redactDumpText(fmt.Sprintf("%s: %v", step, err))
	slog.Warn("[Dump] Diagnostic step failed", "step", step, "error", redactDumpText(err.Error()))
	d.mu.Lock()
	d.failures = append(d.failures, msg)
	d.mu.Unlock()
}

// note records a limitation of the collected data (e.g. truncation) for errors.txt.
func (d *linuxDumper) note(step, msg string) {
	text := redactDumpText(fmt.Sprintf("%s: %s", step, msg))
	slog.Info("[Dump] Diagnostic data limited", "step", step, "detail", text)
	d.mu.Lock()
	d.notes = append(d.notes, text)
	d.mu.Unlock()
}

// nodeFailed records that a node could not be collected and warns on the console. kind is
// e.g. "node", "Linux worker" or "Windows worker".
func (d *linuxDumper) nodeFailed(kind, node string, err error) {
	d.fail(kind+" "+node, err)
	title := strings.ToUpper(kind[:1]) + kind[1:]
	d.warn(redactDumpText(fmt.Sprintf("%s '%s' skipped: %v", title, node, err)))
}

// failureCount returns the number of failures recorded so far.
func (d *linuxDumper) failureCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.failures)
}

// warnNodeFailures warns on the console about failures recorded for a node after index start.
// Nodes are collected one after another, so these failures belong to that node.
func (d *linuxDumper) warnNodeFailures(node string, start int) {
	d.mu.Lock()
	failed := append([]string(nil), d.failures[min(start, len(d.failures)):]...)
	d.mu.Unlock()
	if len(failed) == 0 {
		return
	}
	const maxListed, maxLen = 5, 200
	var b strings.Builder
	fmt.Fprintf(&b, "Node '%s': %d diagnostic step(s) failed (see errors.txt in the dump)", node, len(failed))
	for i, f := range failed {
		if i == maxListed {
			fmt.Fprintf(&b, "\n  ... and %d more", len(failed)-maxListed)
			break
		}
		if len(f) > maxLen {
			f = f[:maxLen] + "..."
		}
		b.WriteString("\n  - " + f)
	}
	d.warn(b.String())
}

func (d *linuxDumper) markCollected() {
	d.mu.Lock()
	d.collected++
	d.mu.Unlock()
}

func (d *linuxDumper) snapshot() ([]string, []string, int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	failures := append([]string(nil), d.failures...)
	sort.Strings(failures)
	notes := append([]string(nil), d.notes...)
	sort.Strings(notes)
	return failures, notes, d.collected
}

func (d *linuxDumper) writeErrorsFile(failures, notes []string) error {
	content := "No collection failures.\n"
	if len(failures) > 0 {
		content = "The following diagnostic steps failed:\n\n- " + strings.Join(failures, "\n- ") + "\n"
	}
	if len(notes) > 0 {
		content += "\nThe following diagnostics were truncated or limited:\n\n- " + strings.Join(notes, "\n- ") + "\n"
	}
	return writeDumpFile(filepath.Join(d.stageDir, "errors.txt"), []byte(content))
}
