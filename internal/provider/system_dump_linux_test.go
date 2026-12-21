// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// dumpFakeRunner is a goroutine-safe cmdRunner; respond decides the output of each call.
type dumpFakeRunner struct {
	mu      sync.Mutex
	calls   []string
	respond func(ctx context.Context, name string, args []string) (string, error)
}

func (r *dumpFakeRunner) Run(ctx context.Context, name string, args []string, stdout, _ io.Writer) error {
	r.mu.Lock()
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	r.mu.Unlock()
	out, err := r.respond(ctx, name, args)
	_, _ = io.WriteString(stdout, out)
	return err
}

func (r *dumpFakeRunner) callsContaining(fragment string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var matched []string
	for _, c := range r.calls {
		if strings.Contains(c, fragment) {
			matched = append(matched, c)
		}
	}
	return matched
}

type dumpFakeWriter struct {
	mu     sync.Mutex
	stdout []string
	stderr []string
}

func (w *dumpFakeWriter) WriteStdOut(m string) {
	w.mu.Lock()
	w.stdout = append(w.stdout, m)
	w.mu.Unlock()
}

func (w *dumpFakeWriter) WriteStdErr(m string) {
	w.mu.Lock()
	w.stderr = append(w.stderr, m)
	w.mu.Unlock()
}

func (w *dumpFakeWriter) Flush() {}

// dumpExitError mimics *exec.ExitError of a failed ssh process.
type dumpExitError int

func (e dumpExitError) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

func (e dumpExitError) ExitCode() int { return int(e) }

const (
	dumpTestBootstrapToken = "abcdef.0123456789abcdef"
	dumpTestDumpName       = "k2s-dump-cp-20260102T030405123"
)

var _ = Describe("Linux system dump", Label("unit", "ci", "provider"), func() {
	var (
		fx     *dumpFixture
		runner *dumpFakeRunner
		writer *dumpFakeWriter
		d      *linuxDumper
	)

	BeforeEach(func() {
		fx = newDumpFixture(GinkgoT().TempDir())
		runner = &dumpFakeRunner{respond: fx.respond}
		writer = &dumpFakeWriter{}
		d = fx.dumper(runner, writer)
	})

	It("creates a zip with the Windows-compatible layout below a root folder and prints its path", func() {
		zipPath, err := d.run(context.Background(), SystemDumpConfig{Nodes: "worker1", OutputDir: fx.target})

		Expect(err).ToNot(HaveOccurred())
		Expect(zipPath).To(Equal(filepath.Join(fx.target, dumpTestDumpName+".zip")))
		files := readDumpZip(zipPath)
		for _, name := range []string{
			"errors.txt",
			"config/setup.json", "config/cluster.json", "config/windows-worker.json", "config/config.json",
			"cluster/pods-wide.txt", "cluster/nodes-wide.txt", "cluster/events.txt",
			"cluster/describe-cp.txt", "cluster/describe-winnode.txt", "cluster/describe-worker1.txt",
			"cluster/kube-system-app-1/describe.txt", "cluster/kube-system-app-1/logs.txt", "cluster/kube-system-app-1/logs-previous.txt",
			"cluster/cluster-info-dump/kube-system/pods.json",
			"node/cp-node.txt", "node/cp-resources.txt", "node/cp-processes.txt", "node/cp-systemd-units.txt",
			"node/winnode-node.txt", "node/winnode-processes.txt", "node/winnode-services.txt",
			"node/worker1-node.txt", "node/worker1-resources.txt", "node/worker1-processes.txt", "node/worker1-systemd-units.txt", "node/worker1-services.txt",
			"host/ip-addr.txt", "host/ip-route.txt", "host/processes.txt", "host/resources.txt", "host/virsh.txt",
			"host/systemd-crio.txt", "host/systemd-kubelet.txt", "host/systemd-k2s-httpproxy.txt", "host/systemd-k2s-dnsproxy.txt",
			"networking/iptables.txt", "networking/nftables.txt", "networking/sockets.txt",
			"logs/k2s.log", "logs/k2s.log.1", "logs/k2s/addon.log", "logs/kubelet/kubelet.log", "logs/libvirt/qemu/k2s-win-worker.log",
			"logs/winnode/k2s.log", "logs/worker1/kubelet.log",
		} {
			Expect(files).To(HaveKey(dumpTestDumpName+"/"+name), name)
		}
		Expect(files[dumpTestDumpName+"/errors.txt"]).To(Equal("No collection failures.\n"))
		Expect(files[dumpTestDumpName+"/host/ip-addr.txt"]).To(HavePrefix("### ip address show\n"))
		Expect(files[dumpTestDumpName+"/networking/nftables.txt"]).To(ContainSubstring("nft is not installed on this host"))
		Expect(writer.stdout).To(ContainElement("Dump created at " + zipPath))
		Expect(writer.stdout).To(ContainElement("Not opening the dump folder: no graphical display is set (DISPLAY or WAYLAND_DISPLAY)"))
	})

	It("writes the zip with 0600 permissions and removes the staging directory", func() {
		zipPath, err := d.run(context.Background(), SystemDumpConfig{SkipOpenDump: true, OutputDir: fx.target})

		Expect(err).ToNot(HaveOccurred())
		info, err := os.Stat(zipPath)
		Expect(err).ToNot(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)))
		entries, err := os.ReadDir(fx.target)
		Expect(err).ToNot(HaveOccurred())
		Expect(entries).To(HaveLen(1))
		Expect(writer.stdout).To(ContainElement("Skipping opening the dump folder"))
	})

	It("stores the zip in the K2s log directory by default without collecting its own staging data", func() {
		zipPath, err := d.run(context.Background(), SystemDumpConfig{})

		Expect(err).ToNot(HaveOccurred())
		Expect(zipPath).To(Equal(filepath.Join(fx.logRoot, dumpTestDumpName+".zip")))
		for name := range readDumpZip(zipPath) {
			Expect(name).ToNot(ContainSubstring(".k2s-dump-staging-"))
			Expect(name).ToNot(HaveSuffix(".zip"))
		}
		staging, err := filepath.Glob(filepath.Join(fx.logRoot, ".k2s-dump-staging-*"))
		Expect(err).ToNot(HaveOccurred())
		Expect(staging).To(BeEmpty())
	})

	It("redacts secrets and never collects keys, proxy credentials, archives or symbolic links", func() {
		zipPath, err := d.run(context.Background(), SystemDumpConfig{})

		Expect(err).ToNot(HaveOccurred())
		files := readDumpZip(zipPath)
		for name, content := range files {
			Expect(content).ToNot(ContainSubstring("hunter2"), name)
			Expect(content).ToNot(ContainSubstring("s3cr3t"), name)
			Expect(content).ToNot(ContainSubstring(dumpTestBootstrapToken), name)
			Expect(content).ToNot(ContainSubstring("BEGIN OPENSSH PRIVATE KEY"), name)
			Expect(name).ToNot(Or(ContainSubstring("id_ed25519"), ContainSubstring("proxy.conf"), ContainSubstring(".gz"), ContainSubstring("linked.log")))
		}
		Expect(files[dumpTestDumpName+"/config/setup.json"]).To(ContainSubstring(`"Password": "<redacted>"`))
		Expect(files[dumpTestDumpName+"/config/setup.json"]).To(ContainSubstring(`"ClusterName": "k2s-cluster"`))
		Expect(files[dumpTestDumpName+"/config/config.json"]).To(ContainSubstring("http://<redacted>@proxy:8080"))
	})

	It("collects current and previous logs for every started container", func() {
		zipPath, err := d.run(context.Background(), SystemDumpConfig{})

		Expect(err).ToNot(HaveOccurred())
		Expect(runner.callsContaining("logs app-1 -n kube-system -c init")).To(HaveLen(1))
		Expect(runner.callsContaining("logs app-1 -n kube-system -c main")).To(HaveLen(1))
		Expect(runner.callsContaining("logs app-1 -n kube-system -c sidecar")).To(BeEmpty())
		Expect(runner.callsContaining("logs --previous app-1 -n kube-system -c main")).To(HaveLen(1))
		Expect(runner.callsContaining("logs --previous app-1 -n kube-system -c init")).To(BeEmpty())
		files := readDumpZip(zipPath)
		logs := files[dumpTestDumpName+"/cluster/kube-system-app-1/logs.txt"]
		Expect(logs).To(ContainSubstring("log of main"))
		Expect(logs).To(ContainSubstring("Container has not started (ContainerCreating)."))
		Expect(files[dumpTestDumpName+"/cluster/kube-system-app-1/logs-previous.txt"]).To(ContainSubstring("previous log of main"))
		Expect(files[dumpTestDumpName+"/cluster/kube-system-app-2/logs-previous.txt"]).To(ContainSubstring("No container of the pod has restarted or terminated."))
	})

	It("collects additional Linux workers only when requested", func() {
		_, err := d.run(context.Background(), SystemDumpConfig{})

		Expect(err).ToNot(HaveOccurred())
		Expect(runner.callsContaining("k2s@10.0.0.5")).To(BeEmpty())
		Expect(runner.callsContaining("describe node worker1")).To(BeEmpty())
	})

	It("reports unknown and unsupported requested nodes without aborting", func() {
		zipPath, err := d.run(context.Background(), SystemDumpConfig{Nodes: " Ghost ,worker1,ghost,cp"})

		Expect(err).ToNot(HaveOccurred())
		errorsTxt := readDumpZip(zipPath)[dumpTestDumpName+"/errors.txt"]
		Expect(errorsTxt).To(ContainSubstring("node ghost: node is not part of the cluster"))
		Expect(strings.Count(errorsTxt, "node ghost")).To(Equal(1))
		Expect(writer.stderr).To(ContainElement(ContainSubstring("Node 'ghost' skipped: node is not part of the cluster")))
		Expect(runner.callsContaining("k2s@10.0.0.5")).ToNot(BeEmpty())
	})

	It("records an unreachable Linux worker and continues", func() {
		fx.linuxSSHErr = errors.New("connection timed out")

		zipPath, err := d.run(context.Background(), SystemDumpConfig{Nodes: "worker1"})

		Expect(err).ToNot(HaveOccurred())
		files := readDumpZip(zipPath)
		Expect(files[dumpTestDumpName+"/node/worker1-node.txt"]).To(ContainSubstring("Skipping Linux host diagnostics for 'worker1'"))
		Expect(files).ToNot(HaveKey(dumpTestDumpName + "/node/worker1-resources.txt"))
		Expect(files[dumpTestDumpName+"/errors.txt"]).To(ContainSubstring("Linux worker worker1"))
		Expect(runner.callsContaining("k2s@10.0.0.5")).To(HaveLen(1))
		Expect(writer.stderr).To(ContainElement(ContainSubstring("Linux worker 'worker1' skipped: SSH to the node failed")))
	})

	It("does not connect to a stopped Windows worker", func() {
		fx.domState = "shut off"

		zipPath, err := d.run(context.Background(), SystemDumpConfig{})

		Expect(err).ToNot(HaveOccurred())
		Expect(runner.callsContaining("remote@172.19.1.101")).To(BeEmpty())
		files := readDumpZip(zipPath)
		Expect(files[dumpTestDumpName+"/node/winnode-node.txt"]).To(ContainSubstring(`is "shut off"`))
		Expect(files[dumpTestDumpName+"/errors.txt"]).To(ContainSubstring("Windows worker winnode"))
		Expect(writer.stderr).To(ContainElement(ContainSubstring(`Windows worker 'winnode' skipped: VM "k2s-win-worker" is "shut off"`)))
		Expect(runner.callsContaining(" start ")).To(BeEmpty())
	})

	It("records an unreachable Windows worker and continues", func() {
		fx.windowsSSHErr = errors.New("no route to host")

		zipPath, err := d.run(context.Background(), SystemDumpConfig{})

		Expect(err).ToNot(HaveOccurred())
		Expect(runner.callsContaining("remote@172.19.1.101")).To(HaveLen(1))
		files := readDumpZip(zipPath)
		Expect(files[dumpTestDumpName+"/node/winnode-node.txt"]).To(ContainSubstring("SSH to the Windows worker failed"))
		Expect(files).ToNot(HaveKey(dumpTestDumpName + "/logs/winnode/k2s.log"))
		Expect(writer.stderr).To(ContainElement(SatisfyAll(
			ContainSubstring("Windows worker 'winnode' skipped: SSH to the Windows worker failed:"),
			ContainSubstring("no route to host"))))
	})

	It("skips the Windows worker in Linux-only setups", func() {
		fx.writeConfig("setup.json", `{"SetupType":"k2s","LinuxOnly":true}`)
		Expect(os.Remove(filepath.Join(fx.configDir, windowsWorkerStateFileName))).To(Succeed())

		zipPath, err := d.run(context.Background(), SystemDumpConfig{})

		Expect(err).ToNot(HaveOccurred())
		Expect(runner.callsContaining("domstate")).To(BeEmpty())
		Expect(runner.callsContaining("ssh")).To(BeEmpty())
		files := readDumpZip(zipPath)
		Expect(files[dumpTestDumpName+"/host/virsh.txt"]).To(ContainSubstring("Linux-only setup"))
		Expect(files[dumpTestDumpName+"/errors.txt"]).To(Equal("No collection failures.\n"))
	})

	It("skips cluster diagnostics but still creates the dump when the Kubernetes API is unavailable", func() {
		fx.apiDown = true

		zipPath, err := d.run(context.Background(), SystemDumpConfig{})

		Expect(err).ToNot(HaveOccurred())
		Expect(runner.callsContaining("describe pod")).To(BeEmpty())
		Expect(runner.callsContaining("cluster-info")).To(BeEmpty())
		files := readDumpZip(zipPath)
		Expect(files[dumpTestDumpName+"/cluster/pods-wide.txt"]).To(ContainSubstring("ERROR: "))
		Expect(files[dumpTestDumpName+"/errors.txt"]).To(ContainSubstring("kubectl get pods -A -o wide"))
		Expect(files).To(HaveKey(dumpTestDumpName + "/host/ip-addr.txt"))
		Expect(writer.stderr).To(ContainElement(ContainSubstring("Kubernetes API is not reachable")))
	})

	It("records commands that exceed their timeout", func() {
		d.commandTimeout = 50 * time.Millisecond
		fx.block = "address show"

		zipPath, err := d.run(context.Background(), SystemDumpConfig{})

		Expect(err).ToNot(HaveOccurred())
		files := readDumpZip(zipPath)
		Expect(files[dumpTestDumpName+"/host/ip-addr.txt"]).To(ContainSubstring("ERROR: timed out after 50ms"))
		Expect(files[dumpTestDumpName+"/errors.txt"]).To(ContainSubstring("ip address show (host/ip-addr.txt): timed out"))
	})

	It("fails without creating a zip when nothing could be collected", func() {
		failing := &dumpFakeRunner{respond: func(context.Context, string, []string) (string, error) {
			return "", errors.New("unavailable")
		}}
		empty := GinkgoT().TempDir()
		d = fx.dumper(failing, writer)
		d.configDir, d.installDir, d.logRoot = empty, empty, empty
		d.worker.configDir = empty
		d.kubeletLogPath = filepath.Join(empty, "missing.log")

		_, err := d.run(context.Background(), SystemDumpConfig{OutputDir: fx.target})

		Expect(err).To(MatchError(ContainSubstring("collected no diagnostics")))
		entries, readErr := os.ReadDir(fx.target)
		Expect(readErr).ToNot(HaveOccurred())
		Expect(entries).To(BeEmpty())
	})

	It("requires root privileges before it creates or collects anything", func() {
		d.isRoot = func() bool { return false }
		outputDir := filepath.Join(fx.target, "dump")

		for _, cfg := range []SystemDumpConfig{{}, {OutputDir: outputDir}} {
			zipPath, err := d.run(context.Background(), cfg)

			Expect(err).To(MatchError(ContainSubstring("requires root privileges")))
			Expect(zipPath).To(BeEmpty())
		}
		Expect(runner.calls).To(BeEmpty())
		Expect(writer.stdout).To(BeEmpty())
		Expect(writer.stderr).To(BeEmpty())
		Expect(outputDir).ToNot(BeAnExistingFile())
		for _, pattern := range []string{".k2s-dump-staging-*", "k2s-dump-*"} {
			matches, err := filepath.Glob(filepath.Join(fx.logRoot, pattern))
			Expect(err).ToNot(HaveOccurred())
			Expect(matches).To(BeEmpty())
		}
	})

	It("collects cluster-info, pods, events and pod logs across all namespaces", func() {
		zipPath, err := d.run(context.Background(), SystemDumpConfig{})

		Expect(err).ToNot(HaveOccurred())
		Expect(runner.callsContaining("kubectl cluster-info dump --all-namespaces --output-directory=")).To(HaveLen(1))
		Expect(runner.callsContaining("kubectl get pods -A -o wide")).To(HaveLen(1))
		Expect(runner.callsContaining("kubectl get pods -A -o json")).To(HaveLen(1))
		Expect(runner.callsContaining("kubectl get events -A -o wide")).To(HaveLen(1))
		Expect(runner.callsContaining("kubectl describe pod web-1 -n default")).To(HaveLen(1))
		Expect(runner.callsContaining("kubectl logs web-1 -n default -c nginx")).To(HaveLen(1))
		Expect(runner.callsContaining("kubectl logs --previous web-1 -n default -c nginx")).To(HaveLen(1))
		files := readDumpZip(zipPath)
		for _, name := range []string{
			"cluster/default-web-1/describe.txt", "cluster/default-web-1/logs.txt", "cluster/default-web-1/logs-previous.txt",
			"cluster/cluster-info-dump/nodes.json", "cluster/cluster-info-dump/kube-system/pods.json",
			"cluster/cluster-info-dump/default/pods.json", "cluster/cluster-info-dump/default/web-1/logs.txt",
		} {
			Expect(files).To(HaveKey(dumpTestDumpName+"/"+name), name)
		}
		Expect(files[dumpTestDumpName+"/cluster/default-web-1/logs-previous.txt"]).To(ContainSubstring("previous log of nginx"))
	})

	It("redacts secrets in cluster-info files, pod descriptions and logs by key and by variable name", func() {
		zipPath, err := d.run(context.Background(), SystemDumpConfig{})

		Expect(err).ToNot(HaveOccurred())
		files := readDumpZip(zipPath)
		for name, content := range files {
			for _, secret := range []string{"actual-password", "hunter3", "hunter4", "hunter5", "k-123", "deep-secret", "s3cr3t"} {
				Expect(content).ToNot(ContainSubstring(secret), name)
			}
			Expect(name).ToNot(HaveSuffix(".k2s-redact"))
		}
		pods := files[dumpTestDumpName+"/cluster/cluster-info-dump/default/pods.json"]
		Expect(json.Valid([]byte(pods))).To(BeTrue(), pods)
		Expect(pods).To(ContainSubstring(`"value": "db.local"`))
		Expect(pods).To(ContainSubstring(`"automountServiceAccountToken": false`))
		Expect(pods).To(ContainSubstring(`"secretKeyRef": {`))
		describe := files[dumpTestDumpName+"/cluster/default-web-1/describe.txt"]
		Expect(describe).To(ContainSubstring("DB_PASSWORD:  " + dumpRedacted))
		Expect(describe).To(ContainSubstring("DB_HOST:      db.local"))
		Expect(describe).To(ContainSubstring("SecretName:  web-creds"))
		Expect(files[dumpTestDumpName+"/cluster/cluster-info-dump/default/web-1/logs.txt"]).To(ContainSubstring("ready"))
	})

	It("bounds the cluster-info dump per file and in total and reports what was limited", func() {
		d.clusterInfoFileLimit = 200
		d.clusterInfoTotalLimit = 1500
		fx.clusterInfo = func(dir string) {
			writeDumpFixtureFile(filepath.Join(dir, "nodes.json"), `{"items": [{"metadata": {"name": "cp"}}]}`)
			writeDumpFixtureFile(filepath.Join(dir, "default", "pods.json"), `{"items": [`+strings.Repeat(`{"token": "s3cr3t"}, `, 250)+`{}]}`)
			for i := range 8 {
				writeDumpFixtureFile(filepath.Join(dir, "default", fmt.Sprintf("pod-%d", i), "logs.txt"),
					"FIRST LINE\n"+strings.Repeat("older line\n", 500)+"newest line password=hunter4\n")
			}
		}

		zipPath, err := d.run(context.Background(), SystemDumpConfig{})

		Expect(err).ToNot(HaveOccurred())
		files := readDumpZip(zipPath)
		prefix := dumpTestDumpName + "/cluster/cluster-info-dump/"
		Expect(files[prefix+"nodes.json"]).To(ContainSubstring(`"name": "cp"`))
		pods := files[prefix+"default/pods.json"]
		Expect(pods).To(HavePrefix("{"))
		Expect(pods).To(ContainSubstring("[... truncated by k2s system dump: only the first 200 of"))
		Expect(files[prefix+"default/pod-0/logs.txt"]).To(ContainSubstring("only the last 200 of"))
		Expect(files[prefix+"default/pod-0/logs.txt"]).To(ContainSubstring("newest line password=" + dumpRedacted))
		Expect(files[prefix+"default/pod-0/logs.txt"]).ToNot(ContainSubstring("FIRST LINE"))
		Expect(files).ToNot(HaveKey(prefix + "default/pod-7/logs.txt"))
		var total int
		for name, content := range files {
			if strings.HasPrefix(name, prefix) {
				total += len(content)
				Expect(len(content)).To(BeNumerically("<", 1024), name)
			}
		}
		Expect(total).To(BeNumerically("<=", 1500+1024))

		errorsTxt := files[dumpTestDumpName+"/errors.txt"]
		Expect(errorsTxt).To(HavePrefix("No collection failures.\n"))
		Expect(errorsTxt).To(ContainSubstring("The following diagnostics were truncated or limited:"))
		Expect(errorsTxt).To(ContainSubstring("cluster/cluster-info-dump/default/pods.json: truncated from"))
		Expect(errorsTxt).To(ContainSubstring("cluster/cluster-info-dump/default/pod-7/logs.txt: omitted ("))
		Expect(writer.stderr).To(ContainElement(MatchRegexp(`kubectl cluster-info dump output was limited: \d+ file\(s\) truncated, \d+ file\(s\) omitted`)))
	})

	It("limits each cluster-info file through prlimit while kubectl writes it", func() {
		_, err := d.run(context.Background(), SystemDumpConfig{})

		Expect(err).ToNot(HaveOccurred())
		Expect(runner.callsContaining("cluster-info dump")).To(ConsistOf(HavePrefix(fmt.Sprintf(
			"prlimit --fsize=%d -- kubectl cluster-info dump --all-namespaces --output-directory=", dumpMaxClusterInfoCollectFileBytes))))
	})

	It("stops kubectl cluster-info dump once its output on disk exceeds the total limit", func() {
		d.clusterInfoCollectTotalLimit = 4 << 20
		d.clusterInfoPollInterval = 5 * time.Millisecond
		var written atomic.Int64
		fx.clusterInfoStream = func(ctx context.Context, dir string) error {
			if err := writeDumpTestStreamFile(filepath.Join(dir, "nodes.json"), []byte(`{"items": []}`)); err != nil {
				return err
			}
			chunk := bytes.Repeat([]byte("log line\n"), 1<<17)
			for i := 0; written.Load() < 64<<20; i++ {
				if err := writeDumpTestStreamFile(filepath.Join(dir, "default", fmt.Sprintf("pod-%d", i), "logs.txt"), chunk); err != nil {
					return err
				}
				written.Add(int64(len(chunk)))
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(2 * time.Millisecond):
				}
			}
			return errors.New("cluster-info writer was not stopped")
		}

		zipPath, err := d.run(context.Background(), SystemDumpConfig{})

		Expect(err).ToNot(HaveOccurred())
		Expect(written.Load()).To(BeNumerically(">", 4<<20))
		Expect(written.Load()).To(BeNumerically("<", 64<<20))
		files := readDumpZip(zipPath)
		prefix := dumpTestDumpName + "/cluster/cluster-info-dump/"
		Expect(files).To(HaveKey(prefix + "nodes.json"))
		Expect(files).To(HaveKey(dumpTestDumpName + "/cluster/pods-wide.txt"))
		errorsTxt := files[dumpTestDumpName+"/errors.txt"]
		Expect(errorsTxt).To(ContainSubstring("kubectl cluster-info dump: stopped when its output reached"))
		Expect(errorsTxt).To(ContainSubstring(fmt.Sprintf("(limit %d bytes); namespaces that kubectl had not written yet are missing", 4<<20)))
		Expect(errorsTxt).ToNot(ContainSubstring("was not stopped"))
		Expect(writer.stderr).To(ContainElement(ContainSubstring(fmt.Sprintf("kubectl cluster-info dump was stopped because its output exceeded %d bytes", 4<<20))))
		staging, globErr := filepath.Glob(filepath.Join(fx.logRoot, ".k2s-dump-staging-*"))
		Expect(globErr).ToNot(HaveOccurred())
		Expect(staging).To(BeEmpty())
	})

	It("reports cluster-info files that reached the per-file limit while kubectl wrote them", func() {
		d.clusterInfoCollectFileLimit = 100
		fx.clusterInfo = func(dir string) {
			writeDumpFixtureFile(filepath.Join(dir, "nodes.json"), `{"items": []}`)
			writeDumpFixtureFile(filepath.Join(dir, "default", "pod-0", "logs.txt"), strings.Repeat("x", 100))
		}

		zipPath, err := d.run(context.Background(), SystemDumpConfig{})

		Expect(err).ToNot(HaveOccurred())
		Expect(runner.callsContaining("prlimit --fsize=100 -- kubectl cluster-info dump")).To(HaveLen(1))
		errorsTxt := readDumpZip(zipPath)[dumpTestDumpName+"/errors.txt"]
		Expect(errorsTxt).To(ContainSubstring("cluster/cluster-info-dump/default/pod-0/logs.txt: reached the 100 byte limit per file while kubectl wrote it"))
		Expect(errorsTxt).ToNot(ContainSubstring("nodes.json: reached"))
		Expect(writer.stderr).To(ContainElement(ContainSubstring("0 file(s) truncated, 0 file(s) omitted, 1 file(s) cut while kubectl wrote them")))
	})

	It("runs kubectl cluster-info dump without a per-file limit and records it when prlimit is missing", func() {
		d.lookPath = func(name string) (string, error) {
			if name == "prlimit" || name == "nft" {
				return "", exec.ErrNotFound
			}
			return "/usr/bin/" + name, nil
		}

		zipPath, err := d.run(context.Background(), SystemDumpConfig{})

		Expect(err).ToNot(HaveOccurred())
		Expect(runner.callsContaining("prlimit")).To(BeEmpty())
		Expect(runner.callsContaining("cluster-info dump")).To(ConsistOf(HavePrefix("kubectl cluster-info dump --all-namespaces --output-directory=")))
		files := readDumpZip(zipPath)
		Expect(files).To(HaveKey(dumpTestDumpName + "/cluster/cluster-info-dump/nodes.json"))
		Expect(files[dumpTestDumpName+"/errors.txt"]).To(ContainSubstring("kubectl cluster-info dump: prlimit (util-linux) was not found"))
	})

	It("reads known_hosts from the home directory of the account, not from $HOME", func() {
		invoking := filepath.Join(fx.root, "invoking-user")
		writeDumpFixtureFile(filepath.Join(invoking, ".ssh", "known_hosts"), "10.0.0.5 ssh-ed25519 BBBB\n")
		d.worker.getenvFn = func(key string) string {
			if key == "HOME" {
				return invoking
			}
			return ""
		}

		_, err := d.run(context.Background(), SystemDumpConfig{Nodes: "worker1"})

		Expect(err).ToNot(HaveOccurred())
		calls := runner.callsContaining("k2s@10.0.0.5")
		Expect(calls).ToNot(BeEmpty())
		for _, call := range calls {
			Expect(call).To(ContainSubstring("-o UserKnownHostsFile=" + filepath.Join(fx.home, ".ssh", "known_hosts")))
			Expect(call).ToNot(ContainSubstring(invoking))
		}
	})

	It("does not use a known_hosts file in $HOME when the account home has none", func() {
		Expect(os.Remove(filepath.Join(fx.home, ".ssh", "known_hosts"))).To(Succeed())
		invoking := filepath.Join(fx.root, "invoking-user")
		writeDumpFixtureFile(filepath.Join(invoking, ".ssh", "known_hosts"), "10.0.0.5 ssh-ed25519 BBBB\n")
		d.worker.getenvFn = func(key string) string {
			if key == "HOME" {
				return invoking
			}
			return ""
		}

		zipPath, err := d.run(context.Background(), SystemDumpConfig{Nodes: "worker1"})

		Expect(err).ToNot(HaveOccurred())
		Expect(runner.callsContaining("@10.0.0.5")).To(BeEmpty())
		Expect(readDumpZip(zipPath)[dumpTestDumpName+"/errors.txt"]).To(ContainSubstring("refusing unverified SSH connection"))
		Expect(writer.stderr).To(ContainElement(ContainSubstring("Linux worker 'worker1' skipped: SSH configuration is incomplete")))
	})

	It("falls back to $HOME for known_hosts when the account cannot be looked up", func() {
		d.accountHome = func() (string, error) { return "", errors.New("unknown userid") }

		_, err := d.run(context.Background(), SystemDumpConfig{Nodes: "worker1"})

		Expect(err).ToNot(HaveOccurred())
		calls := runner.callsContaining("k2s@10.0.0.5")
		Expect(calls).ToNot(BeEmpty())
		Expect(calls[0]).To(ContainSubstring("-o UserKnownHostsFile=" + filepath.Join(fx.home, ".ssh", "known_hosts")))
	})

	It("reports a node whose host key is not in known_hosts and never trusts the key", func() {
		knownHosts := filepath.Join(fx.home, ".ssh", "known_hosts")
		before, err := os.ReadFile(knownHosts)
		Expect(err).ToNot(HaveOccurred())
		fx.sshFail = map[string]error{"k2s@10.0.0.7": fmt.Errorf("%w: Host key verification failed.", dumpExitError(255))}

		zipPath, err := d.run(context.Background(), SystemDumpConfig{Nodes: "worker1,worker2"})

		Expect(err).ToNot(HaveOccurred())
		files := readDumpZip(zipPath)
		Expect(files).To(HaveKey(dumpTestDumpName + "/node/worker1-resources.txt"))
		Expect(files).ToNot(HaveKey(dumpTestDumpName + "/node/worker2-resources.txt"))
		Expect(files[dumpTestDumpName+"/errors.txt"]).To(ContainSubstring("Linux worker worker2: SSH to the node failed"))
		Expect(files[dumpTestDumpName+"/errors.txt"]).To(ContainSubstring("Host key verification failed"))
		Expect(writer.stderr).To(ContainElement(And(
			ContainSubstring("Linux worker 'worker2' skipped: SSH to the node failed"),
			ContainSubstring("Host key verification failed"))))
		for _, call := range runner.callsContaining("@10.0.0.") {
			Expect(call).To(ContainSubstring("-o StrictHostKeyChecking=yes"))
			Expect(call).ToNot(Or(ContainSubstring("StrictHostKeyChecking=no"), ContainSubstring("accept-new")))
		}
		Expect(runner.callsContaining("ssh-keyscan")).To(BeEmpty())
		Expect(runner.callsContaining("ssh-keygen")).To(BeEmpty())
		after, err := os.ReadFile(knownHosts)
		Expect(err).ToNot(HaveOccurred())
		Expect(after).To(Equal(before))
	})

	DescribeTable("classifies a failed read of the kubelet log on a Linux worker",
		func(readErr error, reason string) {
			fx.sshFail = map[string]error{dumpRemoteKubeletLog: readErr}

			zipPath, err := d.run(context.Background(), SystemDumpConfig{Nodes: "worker1"})

			Expect(err).ToNot(HaveOccurred())
			files := readDumpZip(zipPath)
			Expect(files).ToNot(HaveKey(dumpTestDumpName + "/logs/worker1/kubelet.log"))
			Expect(files).To(HaveKey(dumpTestDumpName + "/node/worker1-resources.txt"))
			errorsTxt := files[dumpTestDumpName+"/errors.txt"]
			if reason == "" {
				Expect(errorsTxt).To(Equal("No collection failures.\n"))
				Expect(writer.stderr).To(BeEmpty())
				return
			}
			Expect(errorsTxt).To(ContainSubstring("log worker1:" + dumpRemoteKubeletLog + ": "))
			Expect(errorsTxt).To(ContainSubstring(reason))
			Expect(writer.stderr).To(ContainElement(And(
				ContainSubstring("Node 'worker1': 1 diagnostic step(s) failed (see errors.txt in the dump)"),
				ContainSubstring(reason))))
		},
		Entry("missing file is skipped", dumpExitError(3), ""),
		Entry("symbolic link or special file", dumpExitError(4), "not a regular file"),
		Entry("read error", dumpExitError(5), "reading the file failed"),
		Entry("sudo needs a password", dumpExitError(1), "permission denied: passwordless sudo (sudo -n) is not available"),
		Entry("SSH connection failure", dumpExitError(255), "SSH connection failed"),
		Entry("sudo or sh missing", dumpExitError(127), "sudo or sh cannot be executed on the node"),
		Entry("unexpected exit code", dumpExitError(7), "unexpected remote command failure"),
		Entry("error without exit code", errors.New("broken pipe"), "broken pipe"),
	)

	It("warns about every selected node that cannot be collected and continues with the others", func() {
		zipPath, err := d.run(context.Background(), SystemDumpConfig{Nodes: "ghost,ext1,win2,worker1"})

		Expect(err).ToNot(HaveOccurred())
		Expect(writer.stderr).To(ContainElement(ContainSubstring("Node 'ghost' skipped: node is not part of the cluster")))
		Expect(writer.stderr).To(ContainElement(ContainSubstring("Node 'ext1' skipped: external Linux node: it is not registered in cluster.json")))
		Expect(writer.stderr).To(ContainElement(ContainSubstring("Node 'win2' skipped: unsupported: only the K2s-managed Windows worker VM")))
		Expect(runner.callsContaining("10.0.0.6")).To(BeEmpty())
		Expect(runner.callsContaining("10.0.0.8")).To(BeEmpty())
		for _, call := range runner.calls {
			Expect(call).ToNot(Or(HavePrefix("pwsh"), HavePrefix("powershell")))
		}
		files := readDumpZip(zipPath)
		errorsTxt := files[dumpTestDumpName+"/errors.txt"]
		Expect(errorsTxt).To(ContainSubstring("node ext1: external Linux node"))
		Expect(errorsTxt).To(ContainSubstring("node win2: unsupported"))
		Expect(files).To(HaveKey(dumpTestDumpName + "/cluster/describe-ext1.txt"))
		Expect(files).To(HaveKey(dumpTestDumpName + "/cluster/describe-win2.txt"))
		Expect(files).ToNot(HaveKey(dumpTestDumpName + "/node/ext1-node.txt"))
		Expect(files).To(HaveKey(dumpTestDumpName + "/node/worker1-resources.txt"))
		Expect(files).To(HaveKey(dumpTestDumpName + "/logs/worker1/kubelet.log"))
	})

	It("collects a self-joined managed Linux worker using k2s.io/ssh-user without a cluster.json entry", func() {
		zipPath, err := d.run(context.Background(), SystemDumpConfig{Nodes: "selfjoin1"})

		Expect(err).ToNot(HaveOccurred())
		files := readDumpZip(zipPath)
		Expect(files).To(HaveKey(dumpTestDumpName + "/node/selfjoin1-resources.txt"))
		Expect(files).To(HaveKey(dumpTestDumpName + "/logs/selfjoin1/kubelet.log"))
		Expect(runner.callsContaining("k2s@10.0.0.9")).ToNot(BeEmpty())
	})

	It("reports selected nodes when Kubernetes node discovery fails", func() {
		fx.apiDown = true

		zipPath, err := d.run(context.Background(), SystemDumpConfig{Nodes: "worker1"})

		Expect(err).ToNot(HaveOccurred())
		Expect(runner.callsContaining("@10.0.0.5")).To(BeEmpty())
		Expect(writer.stderr).To(ContainElement(ContainSubstring("Node 'worker1' skipped: cannot resolve the node because Kubernetes node discovery failed")))
		Expect(readDumpZip(zipPath)[dumpTestDumpName+"/errors.txt"]).To(ContainSubstring("node worker1: cannot resolve the node"))
	})

	It("continues with the next Linux worker when one is unreachable", func() {
		fx.sshFail = map[string]error{"k2s@10.0.0.5": dumpExitError(255)}

		zipPath, err := d.run(context.Background(), SystemDumpConfig{Nodes: "worker1,worker2"})

		Expect(err).ToNot(HaveOccurred())
		files := readDumpZip(zipPath)
		Expect(files).ToNot(HaveKey(dumpTestDumpName + "/node/worker1-resources.txt"))
		Expect(files).To(HaveKey(dumpTestDumpName + "/node/worker2-resources.txt"))
		Expect(files).To(HaveKey(dumpTestDumpName + "/logs/worker2/kubelet.log"))
		Expect(files[dumpTestDumpName+"/errors.txt"]).To(ContainSubstring("Linux worker worker1: SSH to the node failed"))
		Expect(writer.stderr).To(ContainElement(ContainSubstring("Linux worker 'worker1' skipped: SSH to the node failed")))
	})

	It("does not connect to a Linux worker without a known_hosts file", func() {
		Expect(os.Remove(filepath.Join(fx.home, ".ssh", "known_hosts"))).To(Succeed())

		zipPath, err := d.run(context.Background(), SystemDumpConfig{Nodes: "worker1"})

		Expect(err).ToNot(HaveOccurred())
		Expect(runner.callsContaining("@10.0.0.5")).To(BeEmpty())
		errorsTxt := readDumpZip(zipPath)[dumpTestDumpName+"/errors.txt"]
		Expect(errorsTxt).To(ContainSubstring("Linux worker worker1: SSH configuration is incomplete"))
		Expect(errorsTxt).To(ContainSubstring("refusing unverified SSH connection"))
		Expect(writer.stderr).To(ContainElement(ContainSubstring("Linux worker 'worker1' skipped: SSH configuration is incomplete")))
	})

	It("does not connect to the Windows worker without its known_hosts file", func() {
		Expect(os.Remove(filepath.Join(fx.configDir, filepath.FromSlash(windowsWorkerKnownHostsRel)))).To(Succeed())

		zipPath, err := d.run(context.Background(), SystemDumpConfig{})

		Expect(err).ToNot(HaveOccurred())
		Expect(runner.callsContaining("remote@172.19.1.101")).To(BeEmpty())
		Expect(readDumpZip(zipPath)[dumpTestDumpName+"/errors.txt"]).To(ContainSubstring("refusing unverified SSH connection"))
		Expect(writer.stderr).To(ContainElement(ContainSubstring("Windows worker 'winnode' skipped: SSH configuration is incomplete")))
	})

	It("does not guess an SSH user for a registered Linux worker", func() {
		fx.writeConfig("cluster.json", `{"nodes":[{"Name":"worker1","IpAddress":"10.0.0.5","OS":"linux","Role":"worker"}]}`)

		_, err := d.run(context.Background(), SystemDumpConfig{Nodes: "worker1"})

		Expect(err).ToNot(HaveOccurred())
		Expect(runner.callsContaining("@10.0.0.5")).To(BeEmpty())
		Expect(writer.stderr).To(ContainElement(ContainSubstring("Linux worker 'worker1' skipped: node has no valid SSH user in cluster.json")))
	})

	It("connects to Linux workers with strict host key checking against the existing known_hosts file", func() {
		_, err := d.run(context.Background(), SystemDumpConfig{Nodes: "worker1"})

		Expect(err).ToNot(HaveOccurred())
		calls := runner.callsContaining("k2s@10.0.0.5")
		Expect(calls).ToNot(BeEmpty())
		for _, call := range calls {
			Expect(call).To(HavePrefix("ssh "))
			Expect(call).To(ContainSubstring("-o StrictHostKeyChecking=yes"))
			Expect(call).To(ContainSubstring("-o UserKnownHostsFile=" + filepath.Join(fx.home, ".ssh", "known_hosts")))
			Expect(call).To(ContainSubstring("-o BatchMode=yes"))
			Expect(call).ToNot(ContainSubstring("StrictHostKeyChecking=no"))
		}
	})

	It("writes warnings to the K2s log even when a console writer is configured", func() {
		var logBuf bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
		DeferCleanup(func() { slog.SetDefault(previous) })

		d.warn("Node 'x' skipped: test reason")

		Expect(writer.stderr).To(Equal([]string{"Node 'x' skipped: test reason"}))
		Expect(logBuf.String()).To(ContainSubstring("level=WARN"))
		Expect(logBuf.String()).To(ContainSubstring("[Dump] Node 'x' skipped: test reason"))
	})

	It("stages the diagnostics in a 0700 directory below the target", func() {
		var once sync.Once
		var mode os.FileMode
		respond := runner.respond
		runner.respond = func(ctx context.Context, name string, args []string) (string, error) {
			once.Do(func() {
				dirs, err := filepath.Glob(filepath.Join(fx.logRoot, ".k2s-dump-staging-*"))
				Expect(err).ToNot(HaveOccurred())
				Expect(dirs).To(HaveLen(1))
				info, err := os.Stat(dirs[0])
				Expect(err).ToNot(HaveOccurred())
				mode = info.Mode().Perm()
			})
			return respond(ctx, name, args)
		}

		_, err := d.run(context.Background(), SystemDumpConfig{})

		Expect(err).ToNot(HaveOccurred())
		Expect(mode).To(Equal(os.FileMode(0o700)))
	})

	It("leaves an existing archive untouched and removes the staging directory when the zip cannot be created", func() {
		existing := filepath.Join(fx.target, dumpTestDumpName+".zip")
		writeDumpFixtureFile(existing, "previous dump")

		_, err := d.run(context.Background(), SystemDumpConfig{OutputDir: fx.target})

		Expect(err).To(MatchError(ContainSubstring("exists")))
		data, readErr := os.ReadFile(existing)
		Expect(readErr).ToNot(HaveOccurred())
		Expect(string(data)).To(Equal("previous dump"))
		entries, readErr := os.ReadDir(fx.target)
		Expect(readErr).ToNot(HaveOccurred())
		Expect(entries).To(HaveLen(1))
		Expect(writer.stdout).ToNot(ContainElement(ContainSubstring("Dump created at")))
	})
})

var _ = Describe("Linux system dump helpers", Label("unit", "ci", "provider"), func() {
	It("redacts credentials in free text", func() {
		text := redactDumpText(strings.Join([]string{
			"proxy https://user:hunter2@proxy.local:3128",
			"Authorization: Bearer eyJhbGciOiJSUzI1NiJ9",
			"kubeadm join 10.0.0.1:6443 --token " + dumpTestBootstrapToken + " --discovery-token-ca-cert-hash sha256:0011",
			`{"password":"hunter2","client-key-data":"s3cr3t"}`,
			"-----BEGIN RSA PRIVATE KEY-----\nMIIE\n-----END RSA PRIVATE KEY-----",
			"plain line",
		}, "\n"))

		Expect(text).ToNot(ContainSubstring("hunter2"))
		Expect(text).ToNot(ContainSubstring("eyJhbGciOiJSUzI1NiJ9"))
		Expect(text).ToNot(ContainSubstring(dumpTestBootstrapToken))
		Expect(text).ToNot(ContainSubstring("sha256:0011"))
		Expect(text).ToNot(ContainSubstring("s3cr3t"))
		Expect(text).ToNot(ContainSubstring("MIIE"))
		Expect(text).To(ContainSubstring("https://<redacted>@proxy.local:3128"))
		Expect(text).To(ContainSubstring("plain line"))
	})

	It("redacts sensitive keys in JSON and assignments in other config files", func() {
		json := string(redactDumpConfig("setup.json", []byte(`{"Name":"a","nested":{"apiToken":"s3cr3t","list":[{"secretKey":"x"}]},"Proxy":"http://u:hunter2@p:1"}`)))
		yaml := string(redactDumpConfig("dnsproxy.yaml", []byte("upstream: 1.1.1.1\nclient_secret: s3cr3t\n")))

		Expect(json).To(ContainSubstring(`"Name": "a"`))
		Expect(json).To(ContainSubstring(`"apiToken": "<redacted>"`))
		Expect(json).To(ContainSubstring(`"secretKey": "<redacted>"`))
		Expect(json).ToNot(ContainSubstring("hunter2"))
		Expect(yaml).To(ContainSubstring("upstream: 1.1.1.1"))
		Expect(yaml).ToNot(ContainSubstring("s3cr3t"))
	})

	It("reads only the end of large files and refuses symbolic links", func() {
		dir := GinkgoT().TempDir()
		path := filepath.Join(dir, "big.log")
		Expect(os.WriteFile(path, []byte("0123456789"), 0o600)).To(Succeed())
		Expect(os.Symlink(path, filepath.Join(dir, "link.log"))).To(Succeed())

		data, truncated, err := readDumpTail(path, 4)
		Expect(err).ToNot(HaveOccurred())
		Expect(truncated).To(BeTrue())
		Expect(string(data)).To(Equal("6789"))

		_, _, err = readDumpTail(filepath.Join(dir, "link.log"), 4)
		Expect(err).To(MatchError(ContainSubstring("symbolic link")))
	})

	It("zips regular files only and never overwrites an existing archive", func() {
		base := GinkgoT().TempDir()
		Expect(writeDumpFile(filepath.Join(base, "root", "a", "file.txt"), []byte("data"))).To(Succeed())
		Expect(os.Symlink("/etc/passwd", filepath.Join(base, "root", "a", "passwd"))).To(Succeed())
		zipPath := filepath.Join(GinkgoT().TempDir(), "out.zip")

		Expect(createDumpZip(base, "root", zipPath)).To(Succeed())
		files := readDumpZip(zipPath)
		Expect(files).To(HaveKeyWithValue("root/a/file.txt", "data"))
		Expect(files).ToNot(HaveKey("root/a/passwd"))
		Expect(createDumpZip(base, "root", zipPath)).To(MatchError(ContainSubstring("exists")))
	})

	It("caps captured output", func() {
		buf := newCappedBuffer(3)
		n, err := buf.Write([]byte("abcdef"))

		Expect(err).ToNot(HaveOccurred())
		Expect(n).To(Equal(6))
		Expect(buf.String()).To(Equal("abc"))
		Expect(buf.truncated).To(BeTrue())
	})

	It("tolerates exit codes only where requested", func() {
		d := &linuxDumper{commandTimeout: time.Second, runner: &dumpFakeRunner{respond: func(context.Context, string, []string) (string, error) {
			return "inactive", &exec.ExitError{}
		}}}

		_, err := d.runCommand(context.Background(), dumpCommand{name: "systemctl", ignoreExit: true})
		Expect(err).ToNot(HaveOccurred())
		_, err = d.runCommand(context.Background(), dumpCommand{name: "systemctl"})
		Expect(err).To(HaveOccurred())
	})

	It("redacts JSON by key, by environment variable name and inside embedded JSON", func() {
		var out bytes.Buffer
		w := bufio.NewWriter(&out)

		Expect(redactDumpJSONStream(strings.NewReader(dumpTestClusterInfoPodsJSON), w, scanDumpJSONSensitiveObjects(strings.NewReader(dumpTestClusterInfoPodsJSON)))).To(Succeed())
		Expect(w.Flush()).To(Succeed())
		streamed := out.String()
		decoded := string(redactDumpConfig("pods.json", []byte(dumpTestClusterInfoPodsJSON)))

		for _, text := range []string{streamed, decoded} {
			Expect(json.Valid([]byte(text))).To(BeTrue(), text)
			for _, secret := range []string{"actual-password", "hunter3", "k-123", "deep-secret"} {
				Expect(text).ToNot(ContainSubstring(secret))
			}
			Expect(text).To(ContainSubstring(`"value": "db.local"`))
			Expect(text).To(ContainSubstring(`"automountServiceAccountToken": false`))
			Expect(text).To(ContainSubstring(`"replicas": 3`))
			Expect(text).To(ContainSubstring(`"api_key": "<redacted>"`))
			Expect(text).To(ContainSubstring(`"clientSecret": "<redacted>"`))
			Expect(text).To(ContainSubstring(`"name": "web-creds"`))
			Expect(text).To(ContainSubstring(`ADMIN_PASSWORD`))
		}
	})

	It("redacts name/value pairs and environment variables with sensitive names in text", func() {
		text := redactDumpText(strings.Join([]string{
			`{"name":"DB_PASSWORD","value":"actual-password"}`,
			`{\"name\":\"API_TOKEN\",\"value\":\"escaped-secret\"}`,
			`{"name": "DB_HOST", "value": "db.local"}`,
			"    DB_PASSWORD:  pw-colon",
			"    API_KEY=pw-equals",
			"    AWS_SECRET_ACCESS_KEY: pw-aws",
			"    SecretName:  web-creds",
			"    Image:       nginx",
		}, "\n"))

		for _, secret := range []string{"actual-password", "escaped-secret", "pw-colon", "pw-equals", "pw-aws"} {
			Expect(text).ToNot(ContainSubstring(secret))
		}
		Expect(text).To(ContainSubstring(`"value": "db.local"`))
		Expect(text).To(ContainSubstring("SecretName:  web-creds"))
		Expect(text).To(ContainSubstring("Image:       nginx"))
	})

	It("redacts complete quoted values of flags and assignments, including escaped quotes", func() {
		text := redactDumpText(strings.Join([]string{
			`logger password="qa1 qa2 qa3" done`,
			`kubeadm join --password "qb1 qb2" --v=5`,
			`run token='qc1 qc2' next`,
			`{"msg":"password=\"qd1 qd2\" ok"}`,
			`{\"password\":\"qe1 qe2\",\"user\":\"admin\"}`,
			`login password="qf1 \"qf2\" qf3" end`,
			`msg password: "qg1 qg2`,
			`run password="" next`,
		}, "\n"))

		for _, secret := range []string{"qa", "qb", "qc", "qd", "qe", "qf", "qg"} {
			Expect(text).ToNot(ContainSubstring(secret))
		}
		Expect(text).To(ContainSubstring(`logger password="<redacted>" done`))
		Expect(text).To(ContainSubstring(`--password "<redacted>" --v=5`))
		Expect(text).To(ContainSubstring(`run token='<redacted>' next`))
		Expect(text).To(ContainSubstring(`password=\"<redacted>\" ok"}`))
		Expect(text).To(ContainSubstring(`\"password\":\"<redacted>\",\"user\":\"admin\"}`))
		Expect(text).To(ContainSubstring(`login password="<redacted>" end`))
		Expect(text).To(ContainSubstring(`msg password: "<redacted>`))
		Expect(text).To(ContainSubstring(`run password="" next`))
	})

	It("redacts private keys that the captured text cuts off", func() {
		Expect(redactDumpText("before\n-----BEGIN PRIVATE KEY-----\nMIIEcut")).To(Equal("before\n<redacted>"))
		Expect(redactDumpText("MIIEcut\n-----END EC PRIVATE KEY-----\nafter")).To(Equal("<redacted>\nafter"))
		Expect(redactDumpText("MIIEa\n-----END RSA PRIVATE KEY-----\nmiddle\n-----BEGIN OPENSSH PRIVATE KEY-----\nb3Blbn")).
			To(Equal("<redacted>\nmiddle\n<redacted>"))
		Expect(redactDumpText("-----BEGIN PGP PRIVATE KEY BLOCK-----\nlQOYBF\n-----END PGP PRIVATE KEY BLOCK-----\nkept")).
			To(Equal("<redacted>\nkept"))
		Expect(redactDumpText("-----BEGIN CERTIFICATE-----\nMIIC")).To(Equal("-----BEGIN CERTIFICATE-----\nMIIC"))
	})

	It("redacts multiline values through their continuation lines", func() {
		config := string(redactDumpConfig("dnsproxy.yaml", []byte(strings.Join([]string{
			"upstream: 1.1.1.1",
			"client_secret: |",
			"  block-line-1",
			"",
			"  block-line-2",
			"credentials:",
			"  user: admin",
			"  key: nested-value",
			"cache: true",
			"",
		}, "\n"))))
		describe := redactDumpText(strings.Join([]string{
			"    Environment:",
			"      DB_PASSWORD:  first-line",
			"                    second-line",
			"",
			"                    third-line",
			"      DB_HOST:      db.local",
			"    Mounts:",
			"  my-secret:",
			"    Type:  Secret",
		}, "\n"))

		Expect(config).To(Equal("upstream: 1.1.1.1\nclient_secret: <redacted>\ncredentials: <redacted>\ncache: true\n"))
		Expect(describe).To(Equal(strings.Join([]string{
			"    Environment:",
			"      DB_PASSWORD:  <redacted>",
			"      DB_HOST:      db.local",
			"    Mounts:",
			"  my-secret:",
			"    Type:  Secret",
		}, "\n")))
	})

	It("redacts the value of a sensitive flag in command and args arrays", func() {
		doc := `{"spec":{"containers":[{"name":"c",` +
			`"command":["kubeadm","join","--token","arg-value-1","--v=5"],` +
			`"args":["--password","arg-value-2","--certificate-key=arg value 3","--password-file","/etc/pw","--other","kept-value"]}]},` +
			`"metadata":{"annotations":{"last-applied":"{\"args\":[\"--password\",\"arg-value-4\"]}"}}}`
		streamed := redactDumpJSONForTest(doc)
		decoded := string(redactDumpConfig("pod.json", []byte(doc)))
		text := redactDumpText(`args: ["--password", "arg-value-5"]` + "\n    Args:\n      --token\n      arg-value-6\n")

		for _, out := range []string{streamed, decoded} {
			Expect(json.Valid([]byte(out))).To(BeTrue(), out)
			Expect(out).ToNot(ContainSubstring("arg-value"))
			Expect(out).ToNot(ContainSubstring("arg value"))
			Expect(out).To(ContainSubstring(`"--certificate-key=<redacted>"`))
			Expect(out).To(ContainSubstring(`"/etc/pw"`))
			Expect(out).To(ContainSubstring(`"kept-value"`))
			Expect(out).To(ContainSubstring(`"--v=5"`))
		}
		Expect(text).ToNot(ContainSubstring("arg-value"))
		Expect(text).To(ContainSubstring(`["--password", "<redacted>"]`))
		Expect(text).To(ContainSubstring("--token\n      <redacted>\n"))
	})

	It("redacts large files with bounded reads, keeping the JSON head and the log tail", func() {
		dir := GinkgoT().TempDir()
		var b strings.Builder
		b.WriteString(`{"items": [`)
		for i := 0; b.Len() < 4<<20; i++ {
			fmt.Fprintf(&b, `{"name": "DB_PASSWORD", "value": "leak-%d"}, `, i)
		}
		b.WriteString(`{}]}`)
		jsonPath := filepath.Join(dir, "pods.json")
		writeDumpFixtureFile(jsonPath, b.String())
		logPath := filepath.Join(dir, "logs.txt")
		writeDumpFixtureFile(logPath, "FIRST token=abc\n"+strings.Repeat("x", 4<<20)+"\nlast password=hunter6\n")

		written, truncated, err := redactDumpFileBounded(jsonPath, 1024)

		Expect(err).ToNot(HaveOccurred())
		Expect(truncated).To(BeTrue())
		Expect(written).To(BeNumerically("<", 4096))
		data, err := os.ReadFile(jsonPath)
		Expect(err).ToNot(HaveOccurred())
		Expect(int64(len(data))).To(Equal(written))
		Expect(string(data)).To(HavePrefix("{"))
		Expect(string(data)).To(ContainSubstring(`"value": "<redacted>"`))
		Expect(string(data)).ToNot(ContainSubstring("leak-"))
		Expect(string(data)).To(ContainSubstring("only the first 1024 of"))

		written, truncated, err = redactDumpFileBounded(logPath, 1024)

		Expect(err).ToNot(HaveOccurred())
		Expect(truncated).To(BeTrue())
		Expect(written).To(BeNumerically("<", 2048))
		data, err = os.ReadFile(logPath)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(data)).To(HavePrefix("[... truncated by k2s system dump: only the last 1024 of"))
		Expect(string(data)).To(ContainSubstring("last password=" + dumpRedacted))
		Expect(string(data)).ToNot(ContainSubstring("FIRST"))
		Expect(string(data)).ToNot(ContainSubstring("hunter6"))

		leftovers, err := filepath.Glob(filepath.Join(dir, "*.k2s-redact"))
		Expect(err).ToNot(HaveOccurred())
		Expect(leftovers).To(BeEmpty())
		info, err := os.Stat(logPath)
		Expect(err).ToNot(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)))
	})

	It("redacts invalid JSON files as text and refuses symbolic links", func() {
		dir := GinkgoT().TempDir()
		path := filepath.Join(dir, "broken.json")
		writeDumpFixtureFile(path, `{"token": "s3cr3t", oops password=hunter7`)
		Expect(os.Symlink(path, filepath.Join(dir, "link.json"))).To(Succeed())

		_, truncated, err := redactDumpFileBounded(path, 1024)

		Expect(err).ToNot(HaveOccurred())
		Expect(truncated).To(BeFalse())
		data, err := os.ReadFile(path)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(data)).ToNot(Or(ContainSubstring("s3cr3t"), ContainSubstring("hunter7")))
		_, _, err = redactDumpFileBounded(filepath.Join(dir, "link.json"), 1024)
		Expect(err).To(MatchError(ContainSubstring("symbolic link")))
	})

	It("distinguishes missing, linked and readable files in the remote tail script", func() {
		dir := GinkgoT().TempDir()
		file := filepath.Join(dir, "kubelet.log")
		writeDumpFixtureFile(file, "0123456789")
		Expect(os.Symlink(file, filepath.Join(dir, "link.log"))).To(Succeed())
		run := func(path string) (string, int) {
			// The node runs the script with sudo -n; the shell logic is the same without it.
			script := strings.TrimPrefix(dumpRemoteTailScript(path, 4), "sudo -n ")
			out, err := exec.Command("sh", "-c", script).Output()
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				return string(out), exitErr.ExitCode()
			}
			Expect(err).ToNot(HaveOccurred())
			return string(out), 0
		}

		out, code := run(file)
		Expect(code).To(Equal(0))
		Expect(out).To(Equal("6789"))
		_, code = run(filepath.Join(dir, "missing.log"))
		Expect(code).To(Equal(3))
		_, code = run(filepath.Join(dir, "link.log"))
		Expect(code).To(Equal(4))
		_, code = run(dir)
		Expect(code).To(Equal(4))
	})

	It("recognises the exit code of a real failed process", func() {
		missing, reason := classifyDumpRemoteFileError(fmt.Errorf("wrapped: %w", exec.Command("sh", "-c", "exit 3").Run()))
		Expect(missing).To(BeTrue())
		Expect(reason).ToNot(HaveOccurred())

		missing, reason = classifyDumpRemoteFileError(exec.Command("sh", "-c", "exit 255").Run())
		Expect(missing).To(BeFalse())
		Expect(reason).To(MatchError(ContainSubstring("SSH connection failed")))
	})

	DescribeTable("redacts the value of a name/value pair with a sensitive name in any member order",
		func(doc string, secrets, kept []string) {
			streamed := redactDumpJSONForTest(doc)
			decoded := string(redactDumpConfig("doc.json", []byte(doc)))

			for _, text := range []string{streamed, decoded} {
				Expect(json.Valid([]byte(text))).To(BeTrue(), text)
				for _, secret := range secrets {
					Expect(text).ToNot(ContainSubstring(secret))
				}
				for _, value := range kept {
					Expect(text).To(ContainSubstring(value))
				}
			}
		},
		Entry("name before value",
			`{"env":[{"name":"DB_PASSWORD","value":"pw-a1"},{"name":"DB_HOST","value":"db.local"}]}`,
			[]string{"pw-a1"}, []string{`"name": "DB_PASSWORD"`, `"value": "<redacted>"`, `"value": "db.local"`}),
		Entry("value before name",
			`{"env":[{"value":"pw-b1","name":"DB_PASSWORD"},{"value":"db.local","name":"DB_HOST"}]}`,
			[]string{"pw-b1"}, []string{`"name": "DB_PASSWORD"`, `"value": "<redacted>"`, `"value": "db.local"`}),
		Entry("nested objects and arrays, including a pair whose name follows a nested pair",
			`{"items":[{"spec":{"containers":[{"name":"c1","env":[{"value":"pw-c1","valueFrom":null,"name":"API_TOKEN"},`+
				`{"value":{"nested":["pw-c2"]},"name":"CLIENT_SECRET"}]}]}},`+
				`{"meta":{"value":"pw-c3","name":"GITHUB_TOKEN"},"value":"pw-c4","name":"DB_PASSWORD"}]}`,
			[]string{"pw-c1", "pw-c2", "pw-c3", "pw-c4"}, []string{`"name": "c1"`, `"valueFrom": null`, `"name": "GITHUB_TOKEN"`}),
		Entry("multiple sensitive environment variables",
			`[{"value":"pw-d1","name":"DB_PASSWORD"},{"name":"AWS_SECRET_ACCESS_KEY","value":"pw-d2"},`+
				`{"value":"pw-d3","name":"REGISTRY_CREDENTIALS"},{"value":"pw-d4","name":"tls_private_key"},{"value":"8080","name":"PORT"}]`,
			[]string{"pw-d1", "pw-d2", "pw-d3", "pw-d4"}, []string{`"value": "8080"`, `"name": "PORT"`}),
		Entry("sensitive property names",
			`{"password":"pw-e1","clientSecret":"pw-e2","apiKey":"pw-e3","credentials":{"user":"pw-e4"},"accessToken":"pw-e5",`+
				`"secretName":"web-creds","secretKeyRef":{"name":"web-creds","key":"password"},"automountServiceAccountToken":false}`,
			[]string{"pw-e1", "pw-e2", "pw-e3", "pw-e4", "pw-e5"},
			[]string{`"secretName": "web-creds"`, `"key": "password"`, `"automountServiceAccountToken": false`, `"clientSecret": "<redacted>"`}),
		Entry("non-sensitive values stay readable",
			`{"metadata":{"name":"web-1","labels":{"app":"web"}},"spec":{"containers":[{"name":"nginx","image":"nginx:1.27",`+
				`"env":[{"value":"8080","name":"PORT"},{"name":"LOG_LEVEL","value":"debug"}]}]}}`,
			nil, []string{`"name": "web-1"`, `"app": "web"`, `"image": "nginx:1.27"`, `"value": "8080"`, `"value": "debug"`, `"name": "LOG_LEVEL"`}),
	)

	It("does not keep a value whose name was cut off by the read limit", func() {
		dir := GinkgoT().TempDir()
		var b strings.Builder
		b.WriteString(`{"items": [`)
		for i := 0; b.Len() < 64<<10; i++ {
			fmt.Fprintf(&b, `{"value": "leak-%d", "name": "DB_PASSWORD"}, `, i)
		}
		b.WriteString(`{}]}`)
		path := filepath.Join(dir, "pods.json")

		// One object is 45 to 50 bytes long, so the limits cut every position within an object.
		for limit := int64(1024); limit < 1084; limit++ {
			writeDumpFixtureFile(path, b.String())

			_, truncated, err := redactDumpFileBounded(path, limit)

			Expect(err).ToNot(HaveOccurred())
			Expect(truncated).To(BeTrue())
			data, err := os.ReadFile(path)
			Expect(err).ToNot(HaveOccurred())
			Expect(string(data)).ToNot(ContainSubstring("leak-"), "limit %d", limit)
			Expect(string(data)).To(ContainSubstring(`"value": "<redacted>"`))
		}
	})

	It("falls back to text redaction for malformed JSON without exposing secrets", func() {
		dir := GinkgoT().TempDir()
		path := filepath.Join(dir, "broken.json")
		writeDumpFixtureFile(path, strings.Join([]string{
			`{"env": [{"value": "pw-f1", "name": "DB_PASSWORD"},`,
			`  {"name": "API_TOKEN", "value": "pw-f2"},`,
			`  {"value": "db.local", "name": "DB_HOST"}],`,
			`  "clientSecret": "pw-f3", "apiKey": "pw-f4",`,
			`  "annotation": "{\"value\":\"pw-f5\",\"name\":\"GITHUB_TOKEN\"}",`,
			`  "secretName": "web-creds"`,
			`  oops`,
		}, "\n"))

		_, truncated, err := redactDumpFileBounded(path, 1<<20)

		Expect(err).ToNot(HaveOccurred())
		Expect(truncated).To(BeFalse())
		data, err := os.ReadFile(path)
		Expect(err).ToNot(HaveOccurred())
		text := string(data)
		Expect(json.Valid(data)).To(BeFalse())
		for _, secret := range []string{"pw-f1", "pw-f2", "pw-f3", "pw-f4", "pw-f5"} {
			Expect(text).ToNot(ContainSubstring(secret))
		}
		Expect(text).To(ContainSubstring(`{"value": "db.local", "name": "DB_HOST"}`))
		Expect(text).To(ContainSubstring(`"name": "DB_PASSWORD"`))
		Expect(text).To(ContainSubstring(`"secretName": "web-creds"`))
	})

	It("redacts value-before-name pairs and quoted sensitive keys in log text", func() {
		text := redactDumpText(strings.Join([]string{
			`pod spec: {"env":[{"value":"pw-g1","name":"DB_PASSWORD"},{"value":"8080","name":"PORT"}]}`,
			`config {"clientSecret": "pw-g2", "region": "eu"}`,
			`{"secretName": "web-creds"}`,
		}, "\n"))

		Expect(text).ToNot(Or(ContainSubstring("pw-g1"), ContainSubstring("pw-g2")))
		Expect(text).To(ContainSubstring(`{"value":"8080","name":"PORT"}`))
		Expect(text).To(ContainSubstring(`"region": "eu"`))
		Expect(text).To(ContainSubstring(`"secretName": "web-creds"`))
	})

	It("lets the kernel refuse writes beyond the file size limit set with prlimit", func() {
		if _, err := exec.LookPath("prlimit"); err != nil {
			Skip("prlimit (util-linux) is not installed")
		}
		path := filepath.Join(GinkgoT().TempDir(), "out.txt")
		name, args := dumpFileSizeLimited(4096, "sh", "-c", `head -c 1048576 /dev/zero > "$1"`, "sh", path)

		Expect(exec.Command(name, args...).Run()).To(HaveOccurred())

		info, err := os.Stat(path)
		Expect(err).ToNot(HaveOccurred())
		Expect(info.Size()).To(BeNumerically("<=", 4096))
	})

	It("removes a partially written archive when zipping fails", func() {
		zipPath := filepath.Join(GinkgoT().TempDir(), "out.zip")

		Expect(createDumpZip(GinkgoT().TempDir(), "missing-root", zipPath)).ToNot(Succeed())

		_, err := os.Stat(zipPath)
		Expect(errors.Is(err, os.ErrNotExist)).To(BeTrue())
	})
})

type dumpFixture struct {
	root, configDir, installDir, logRoot, target, home string

	domState      string
	apiDown       bool
	block         string
	linuxSSHErr   error
	windowsSSHErr error
	// sshFail fails Linux SSH calls whose "target command" contains the key.
	sshFail map[string]error
	// clusterInfo writes the files of kubectl cluster-info dump into dir.
	clusterInfo func(dir string)
	// clusterInfoStream replaces clusterInfo with a writer that runs until it returns or ctx ends.
	clusterInfoStream func(ctx context.Context, dir string) error
}

func newDumpFixture(root string) *dumpFixture {
	fx := &dumpFixture{
		root:       root,
		configDir:  filepath.Join(root, "config"),
		installDir: filepath.Join(root, "install"),
		logRoot:    filepath.Join(root, "log"),
		target:     filepath.Join(root, "target"),
		home:       filepath.Join(root, "home"),
		domState:   "running",
	}
	fx.writeConfig("setup.json", `{"SetupType":"k2s","LinuxOnly":false,"ClusterName":"k2s-cluster","Password":"hunter2"}`)
	fx.writeConfig("cluster.json", `{"nodes":[`+
		`{"Name":"worker1","IpAddress":"10.0.0.5","Username":"k2s","OS":"linux","Role":"worker"},`+
		`{"Name":"worker2","IpAddress":"10.0.0.7","Username":"k2s","OS":"linux","Role":"worker"}]}`)
	fx.writeConfig(windowsWorkerStateFileName, `{"name":"k2s-win-worker","network":"k2s-net","ip":"172.19.1.101"}`)
	fx.writeConfig("proxy.conf", "http://user:hunter2@proxy:8080")
	fx.writeConfig("ssh/id_ed25519", "-----BEGIN OPENSSH PRIVATE KEY-----\nx\n-----END OPENSSH PRIVATE KEY-----\n")
	fx.writeConfig(windowsWorkerKnownHostsRel, "172.19.1.101 ssh-ed25519 AAAA\n")
	writeDumpFixtureFile(filepath.Join(fx.home, ".ssh", "known_hosts"), "10.0.0.5 ssh-ed25519 AAAA\n")
	writeDumpFixtureFile(filepath.Join(fx.installDir, "cfg", "config.json"), `{"configDir":{"logs":"C:\\var\\log"},"proxy":"http://user:hunter2@proxy:8080"}`)
	writeDumpFixtureFile(filepath.Join(fx.logRoot, "k2s.log"), "install started --token "+dumpTestBootstrapToken+"\n")
	writeDumpFixtureFile(filepath.Join(fx.logRoot, "k2s.log.1"), "older log\n")
	writeDumpFixtureFile(filepath.Join(fx.logRoot, "k2s.log.2.gz"), "compressed")
	writeDumpFixtureFile(filepath.Join(fx.logRoot, "k2s", "addon.log"), "addon log password=hunter2\n")
	Expect(os.Symlink(filepath.Join(fx.configDir, "proxy.conf"), filepath.Join(fx.logRoot, "k2s", "linked.log"))).To(Succeed())
	writeDumpFixtureFile(filepath.Join(fx.logRoot, "kubelet", "kubelet.log"), "kubelet log\n")
	writeDumpFixtureFile(filepath.Join(fx.root, "qemu", "k2s-win-worker.log"), "qemu log\n")
	return fx
}

func (fx *dumpFixture) dumper(runner cmdRunner, writer *dumpFakeWriter) *linuxDumper {
	d := newLinuxDumper(fx.installDir, fx.configDir, writer)
	d.runner = runner
	d.worker.runner = runner
	d.worker.installDir = ""
	d.worker.hostnameFn = func() (string, error) { return "cp", nil }
	d.worker.getenvFn = func(key string) string {
		if key == "HOME" {
			return fx.home
		}
		return ""
	}
	d.accountHome = func() (string, error) { return fx.home, nil }
	d.adminKubeconfig = ""
	d.kubeletLogPath = filepath.Join(fx.logRoot, "kubelet", "kubelet.log")
	d.qemuLogDir = filepath.Join(fx.root, "qemu")
	d.dnsProxyConfig = filepath.Join(fx.root, "missing-dnsproxy.yaml")
	d.logRoot = fx.logRoot
	d.now = func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 123_000_000, time.UTC) }
	d.hostname = func() (string, error) { return "cp", nil }
	d.lookPath = func(name string) (string, error) {
		if name == "nft" {
			return "", exec.ErrNotFound
		}
		return "/usr/bin/" + name, nil
	}
	d.isRoot = func() bool { return true }
	// No display or sudo variables: the dump folder is never opened unless a spec sets up a desktop.
	d.getenv = func(string) string { return "" }
	d.lookupHome = func(uid string) (string, error) {
		Fail("the home of the sudo user must not be looked up without a graphical display")
		return "", nil
	}
	d.startOpener = func(cmd *exec.Cmd) (<-chan error, error) {
		Fail("xdg-open must not be started without a graphical display: " + cmd.String())
		return nil, nil
	}
	d.podConcurrency = 3
	Expect(os.MkdirAll(fx.target, 0o755)).To(Succeed())
	return d
}

func (fx *dumpFixture) writeConfig(rel, content string) {
	writeDumpFixtureFile(filepath.Join(fx.configDir, filepath.FromSlash(rel)), content)
}

func (fx *dumpFixture) respond(ctx context.Context, name string, args []string) (string, error) {
	joined := strings.Join(args, " ")
	if fx.block != "" && strings.Contains(joined, fx.block) {
		<-ctx.Done()
		return "", ctx.Err()
	}
	switch name {
	case "prlimit":
		for i, arg := range args {
			if arg == "--" && i+1 < len(args) {
				return fx.respond(ctx, args[i+1], args[i+2:])
			}
		}
	case "kubectl":
		return fx.respondKubectl(ctx, joined)
	case "env":
		if strings.Contains(joined, "domstate") {
			return fx.domState + "\n", nil
		}
	case "systemctl":
		if strings.Contains(joined, "LoadState") {
			if strings.HasSuffix(joined, "k2s-proxy-network") || strings.HasSuffix(joined, "libvirtd") {
				return "not-found\n", nil
			}
			return "loaded\n", nil
		}
	case "ssh":
		target := args[len(args)-2]
		remoteCmd := args[len(args)-1]
		if target == "remote@172.19.1.101" {
			if fx.windowsSSHErr != nil {
				return "", fx.windowsSSHErr
			}
			return respondDumpPowerShell(remoteCmd), nil
		}
		if fx.linuxSSHErr != nil {
			return "", fx.linuxSSHErr
		}
		for fragment, err := range fx.sshFail {
			if strings.Contains(target+" "+remoteCmd, fragment) {
				return "", err
			}
		}
		return "remote " + remoteCmd + " token=s3cr3t", nil
	}
	return name + " output for " + joined + " password=hunter2\n", nil
}

func (fx *dumpFixture) respondKubectl(ctx context.Context, joined string) (string, error) {
	if fx.apiDown {
		return "The connection to the server was refused", errors.New("exit status 1")
	}
	switch {
	case strings.HasSuffix(joined, "get nodes -o json"):
		return dumpTestNodesJSON, nil
	case joined == "get pods -A -o json":
		return dumpTestPodsJSON, nil
	case strings.HasPrefix(joined, "cluster-info dump --all-namespaces --output-directory="):
		dir := strings.TrimPrefix(joined, "cluster-info dump --all-namespaces --output-directory=")
		switch {
		case fx.clusterInfoStream != nil:
			if err := fx.clusterInfoStream(ctx, dir); err != nil {
				return "", err
			}
		case fx.clusterInfo != nil:
			fx.clusterInfo(dir)
		default:
			writeDumpTestClusterInfo(dir)
		}
		return "Cluster info dumped to " + dir, nil
	case strings.HasPrefix(joined, "describe pod web-1 "):
		return "Name: web-1\nEnvironment:\n      DB_PASSWORD:  actual-password\n      DB_HOST:      db.local\n" +
			"Volumes:\n  creds:\n    Type:        Secret (a volume populated by a Secret)\n    SecretName:  web-creds\n", nil
	case strings.HasPrefix(joined, "logs --previous"):
		return "previous log of " + joined[strings.LastIndex(joined, "-c ")+3:strings.Index(joined, " --limit")], nil
	case strings.HasPrefix(joined, "logs "):
		return "log of " + joined[strings.LastIndex(joined, "-c ")+3:strings.Index(joined, " --limit")], nil
	}
	return "kubectl " + joined, nil
}

func respondDumpPowerShell(remoteCmd string) string {
	script := decodeDumpPowerShell(remoteCmd[strings.LastIndex(remoteCmd, " ")+1:])
	switch {
	case strings.Contains(script, "$env:COMPUTERNAME"):
		return "WINNODE"
	case strings.Contains(script, "ReadToEnd"):
		if strings.Contains(script, `\k2s.log'`) {
			return "windows k2s log password=hunter2"
		}
		return dumpMissingMarker
	}
	return "windows output"
}

func decodeDumpPowerShell(b64 string) string {
	raw, err := base64.StdEncoding.DecodeString(b64)
	Expect(err).ToNot(HaveOccurred())
	units := make([]uint16, len(raw)/2)
	for i := range units {
		units[i] = binary.LittleEndian.Uint16(raw[i*2:])
	}
	return string(utf16.Decode(units))
}

func writeDumpFixtureFile(path, content string) {
	Expect(os.MkdirAll(filepath.Dir(path), 0o700)).To(Succeed())
	Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
}

// writeDumpTestStreamFile writes a file without assertions, for writers running outside the
// spec goroutine.
func writeDumpTestStreamFile(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, content, 0o600)
}

// redactDumpJSONForTest runs both passes of the streaming JSON redaction over doc.
func redactDumpJSONForTest(doc string) string {
	var out bytes.Buffer
	w := bufio.NewWriter(&out)
	Expect(redactDumpJSONStream(strings.NewReader(doc), w, scanDumpJSONSensitiveObjects(strings.NewReader(doc)))).To(Succeed())
	Expect(w.Flush()).To(Succeed())
	return out.String()
}

func writeDumpTestClusterInfo(dir string) {
	writeDumpFixtureFile(filepath.Join(dir, "nodes.json"), `{"kind": "NodeList", "items": [{"metadata": {"name": "cp"}}]}`)
	writeDumpFixtureFile(filepath.Join(dir, "kube-system", "pods.json"), `{"token": "s3cr3t"}`)
	writeDumpFixtureFile(filepath.Join(dir, "default", "pods.json"), dumpTestClusterInfoPodsJSON)
	writeDumpFixtureFile(filepath.Join(dir, "default", "web-1", "logs.txt"), "connecting with password=hunter4\nDB_PASSWORD=hunter5\nready\n")
}

func readDumpZip(path string) map[string]string {
	r, err := zip.OpenReader(path)
	Expect(err).ToNot(HaveOccurred())
	defer r.Close()
	files := map[string]string{}
	for _, f := range r.File {
		if strings.HasSuffix(f.Name, "/") {
			continue
		}
		rc, err := f.Open()
		Expect(err).ToNot(HaveOccurred())
		data, err := io.ReadAll(rc)
		Expect(err).ToNot(HaveOccurred())
		Expect(rc.Close()).To(Succeed())
		files[f.Name] = string(data)
	}
	return files
}

var dumpTestNodesJSON = fmt.Sprintf(`{"items":[%s,%s,%s,%s,%s,%s,%s]}`,
	`{"metadata":{"name":"cp","labels":{"node-role.kubernetes.io/control-plane":""}},"status":{"addresses":[{"type":"InternalIP","address":"172.19.1.100"}],"nodeInfo":{"operatingSystem":"linux"}}}`,
	`{"metadata":{"name":"winnode","labels":{}},"status":{"addresses":[{"type":"InternalIP","address":"172.19.1.101"}],"nodeInfo":{"operatingSystem":"windows"}}}`,
	`{"metadata":{"name":"worker1","labels":{}},"status":{"addresses":[{"type":"InternalIP","address":"10.0.0.5"}],"nodeInfo":{"operatingSystem":"linux"}}}`,
	`{"metadata":{"name":"worker2","labels":{}},"status":{"addresses":[{"type":"InternalIP","address":"10.0.0.7"}],"nodeInfo":{"operatingSystem":"linux"}}}`,
	`{"metadata":{"name":"ext1","labels":{}},"status":{"addresses":[{"type":"InternalIP","address":"10.0.0.6"}],"nodeInfo":{"operatingSystem":"linux"}}}`,
	`{"metadata":{"name":"win2","labels":{}},"status":{"addresses":[{"type":"InternalIP","address":"10.0.0.8"}],"nodeInfo":{"operatingSystem":"windows"}}}`,
	`{"metadata":{"name":"selfjoin1","labels":{"k2s.io/managed":"true"},"annotations":{"k2s.io/ssh-user":"k2s"}},"status":{"addresses":[{"type":"InternalIP","address":"10.0.0.9"}],"nodeInfo":{"operatingSystem":"linux"}}}`)

const dumpTestPodsJSON = `{"items":[
 {"metadata":{"name":"app-1","namespace":"kube-system"},
  "spec":{"initContainers":[{"name":"init"}],"containers":[{"name":"main"},{"name":"sidecar"}]},
  "status":{
   "initContainerStatuses":[{"name":"init","restartCount":0,"state":{"terminated":{"reason":"Completed"}}}],
   "containerStatuses":[
    {"name":"main","restartCount":2,"state":{"running":{}},"lastState":{"terminated":{"reason":"Error"}}},
    {"name":"sidecar","restartCount":0,"state":{"waiting":{"reason":"ContainerCreating"}}}]}},
 {"metadata":{"name":"app-2","namespace":"kube-system"},
  "spec":{"containers":[{"name":"main"}]},
  "status":{"containerStatuses":[{"name":"main","restartCount":0,"state":{"running":{}}}]}},
 {"metadata":{"name":"web-1","namespace":"default"},
  "spec":{"containers":[{"name":"nginx"}]},
  "status":{"containerStatuses":[{"name":"nginx","restartCount":1,"state":{"running":{}},"lastState":{"terminated":{"reason":"OOMKilled"}}}]}}
]}`

// dumpTestClusterInfoPodsJSON is a pod list as written by kubectl cluster-info dump, with
// secrets in an environment variable, a ConfigMap-like data map and an embedded annotation.
const dumpTestClusterInfoPodsJSON = `{
    "kind": "PodList",
    "items": [
        {
            "metadata": {
                "name": "web-1",
                "namespace": "default",
                "annotations": {
                    "kubectl.kubernetes.io/last-applied-configuration": "{\"spec\":{\"containers\":[{\"env\":[{\"name\":\"ADMIN_PASSWORD\",\"value\":\"hunter3\"}]}]}}\n"
                }
            },
            "spec": {
                "automountServiceAccountToken": false,
                "containers": [
                    {
                        "name": "nginx",
                        "env": [
                            {"name": "DB_HOST", "value": "db.local"},
                            {"name": "DB_PASSWORD", "value": "actual-password"},
                            {"name": "API_TOKEN", "valueFrom": {"secretKeyRef": {"name": "web-creds", "key": "token"}}}
                        ]
                    }
                ]
            },
            "data": {"api_key": "k-123", "replicas": 3, "clientSecret": {"nested": "deep-secret"}}
        }
    ]
}`
