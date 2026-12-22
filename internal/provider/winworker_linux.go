// SPDX-FileCopyrightText: © 2026 The K2s Authors
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"bytes"
	"context"
	"crypto/rand"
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
	"time"
	"unicode/utf16"

	"github.com/k2s-project/k2s/internal/core/clusterconfig"
	"github.com/k2s-project/k2s/internal/core/config"
	"github.com/k2s-project/k2s/internal/definitions"
	"github.com/k2s-project/k2s/internal/host"
	"github.com/k2s-project/k2s/internal/output"
)

const (
	windowsWorkerStateFileName = "windows-worker.json"
	windowsWorkerKnownHostsRel = "ssh/windows-worker.known_hosts"
	defaultWindowsWorkerIP     = "172.19.1.101"
	defaultWindowsWorkerUser   = "remote"
	rootK2sSSHKeyPath          = "/root/.ssh/k2s/id_ed25519"
)

// cmdRunner abstracts external command execution (ssh, scp, kubectl) for unit testing.
type cmdRunner interface {
	Run(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error
}

// stdinCmdRunner is an optional extension of cmdRunner for commands that consume stdin.
type stdinCmdRunner interface {
	RunWithStdin(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) error
}

type execCmdRunner struct{}

func (r *execCmdRunner) Run(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

func (r *execCmdRunner) RunWithStdin(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

// windowsWorkerState matches /var/lib/k2s/windows-worker.json.
type windowsWorkerState struct {
	Name    string `json:"name"`
	Network string `json:"network"`
	IP      string `json:"ip"`
	MAC     string `json:"mac"`
	Disk    string `json:"disk"`
	Proxy   string `json:"proxy"`
}

// sshConfig holds resolved SSH/SCP connection parameters for the Windows worker VM.
type sshConfig struct {
	User           string
	IP             string
	KeyPath        string
	KnownHostsPath string
}

// clusterNode represents a Kubernetes node in the cluster.
type clusterNode struct {
	Name           string
	OS             string
	IsControlPlane bool
	IsLocal        bool
	IsManaged      bool
	IP             string
	SSHUser        string
}

// nodeTarget describes which nodes an image operation should target.
type nodeTarget struct {
	IncludeLinux    bool
	IncludeWindows  bool
	LinuxNodeName   string
	WindowsNodeName string
	LinuxNodes      []clusterNode
	WindowsNodes    []clusterNode
}

// winWorkerClient handles SSH/SCP communication, PowerShell execution, and node topology
// resolution for the KVM Windows worker VM on a Linux host.
type winWorkerClient struct {
	installDir   string
	configDir    string
	stdWriter    output.StreamWriter
	runner       cmdRunner
	stdoutWriter io.Writer
	stderrWriter io.Writer
	hostnameFn   func() (string, error)
	getenvFn     func(string) string
}

func newWinWorkerClient(installDir, configDir string, stdWriter output.StreamWriter) *winWorkerClient {
	return &winWorkerClient{
		installDir:   installDir,
		configDir:    configDir,
		stdWriter:    stdWriter,
		runner:       &execCmdRunner{},
		stdoutWriter: os.Stdout,
		stderrWriter: os.Stderr,
		hostnameFn:   os.Hostname,
		getenvFn:     os.Getenv,
	}
}

func (c *winWorkerClient) effectiveConfigDir() string {
	if c.configDir != "" {
		return c.configDir
	}
	return host.K2sConfigDir()
}

func (c *winWorkerClient) effectiveRunner() cmdRunner {
	if c.runner != nil {
		return c.runner
	}
	return &execCmdRunner{}
}

func (c *winWorkerClient) stdout() io.Writer {
	if c.stdoutWriter != nil {
		return c.stdoutWriter
	}
	return os.Stdout
}

func (c *winWorkerClient) stderr() io.Writer {
	if c.stderrWriter != nil {
		return c.stderrWriter
	}
	return os.Stderr
}

func (c *winWorkerClient) hostname() (string, error) {
	if c.hostnameFn != nil {
		return c.hostnameFn()
	}
	return os.Hostname()
}

func (c *winWorkerClient) getenv(key string) string {
	if c.getenvFn != nil {
		return c.getenvFn(key)
	}
	return os.Getenv(key)
}

func (c *winWorkerClient) isLinuxOnly() bool {
	return isLinuxOnlySetup(c.effectiveConfigDir())
}

// readWindowsWorkerState reads and parses <configDir>/windows-worker.json.
func readWindowsWorkerState(configDir string) (*windowsWorkerState, error) {
	if configDir == "" {
		configDir = host.K2sConfigDir()
	}
	statePath := filepath.Join(configDir, windowsWorkerStateFileName)
	data, err := os.ReadFile(statePath)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", statePath, err)
	}
	var state windowsWorkerState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", statePath, err)
	}
	return &state, nil
}

// isLinuxOnlySetup checks <configDir>/setup.json for LinuxOnly. If setup.json is missing,
// unreadable, or omits LinuxOnly, it falls back to checking whether windows-worker.json exists.
func isLinuxOnlySetup(configDir string) bool {
	if configDir == "" {
		configDir = host.K2sConfigDir()
	}
	if configDir != "" {
		setupPath := filepath.Join(configDir, definitions.K2sRuntimeConfigFileName)
		if data, err := os.ReadFile(setupPath); err == nil {
			var raw map[string]any
			if err := json.Unmarshal(data, &raw); err == nil {
				if val, ok := raw["LinuxOnly"]; ok {
					if b, ok := val.(bool); ok {
						return b
					}
				}
			}
		}

		workerPath := filepath.Join(configDir, windowsWorkerStateFileName)
		if info, err := os.Stat(workerPath); err == nil && !info.IsDir() {
			return false
		}
	}
	return true
}

func isReadableFile(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

func (c *winWorkerClient) resolveSSHKeyPath() string {
	if c.installDir != "" {
		if k2sCfg, err := config.ReadK2sConfig(c.installDir); err == nil {
			keyPath := k2sCfg.Host().SshConfig().CurrentPrivateKeyPath()
			if isReadableFile(keyPath) {
				return keyPath
			}
		}
	}
	if isReadableFile(rootK2sSSHKeyPath) {
		return rootK2sSSHKeyPath
	}
	if home := c.getenv("HOME"); home != "" {
		candidate := filepath.Join(home, ".ssh", "k2s", "id_ed25519")
		if isReadableFile(candidate) {
			return candidate
		}
	}
	return ""
}

func (c *winWorkerClient) resolveSSHConfig() sshConfig {
	cfg := sshConfig{
		User:    defaultWindowsWorkerUser,
		IP:      defaultWindowsWorkerIP,
		KeyPath: c.resolveSSHKeyPath(),
	}

	configDir := c.effectiveConfigDir()
	if state, err := readWindowsWorkerState(configDir); err == nil && strings.TrimSpace(state.IP) != "" {
		cfg.IP = strings.TrimSpace(state.IP)
	}

	if configDir != "" {
		cfg.KnownHostsPath = filepath.Join(configDir, filepath.FromSlash(windowsWorkerKnownHostsRel))
	}

	return cfg
}

func (s sshConfig) validate() error {
	if s.KnownHostsPath == "" || !isReadableFile(s.KnownHostsPath) {
		return fmt.Errorf("Windows worker SSH known-hosts file %q is missing or unreadable; refusing unverified SSH connection", s.KnownHostsPath)
	}
	return nil
}

func (s sshConfig) commonArgs() []string {
	var args []string
	if s.KeyPath != "" {
		args = append(args, "-i", s.KeyPath)
	}
	args = append(args,
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=4",
		"-o", "StrictHostKeyChecking=yes",
		"-o", "UserKnownHostsFile="+s.KnownHostsPath,
	)
	return args
}

func (s sshConfig) target() string {
	return fmt.Sprintf("%s@%s", s.User, s.IP)
}

func (s sshConfig) sshArgs(remoteCmd string) []string {
	args := s.commonArgs()
	args = append(args, s.target(), remoteCmd)
	return args
}

func toSCPWindowsPath(winPath string) string {
	return strings.ReplaceAll(winPath, "\\", "/")
}

func (s sshConfig) scpToArgs(localPath, remoteWinPath string) []string {
	args := s.commonArgs()
	args = append(args, localPath, fmt.Sprintf("%s:%s", s.target(), toSCPWindowsPath(remoteWinPath)))
	return args
}

func (s sshConfig) scpFromArgs(remoteWinPath, localPath string) []string {
	args := s.commonArgs()
	args = append(args, fmt.Sprintf("%s:%s", s.target(), toSCPWindowsPath(remoteWinPath)), localPath)
	return args
}

// encodePowerShellUTF16LE encodes a PowerShell script as UTF-16LE base64 for -EncodedCommand.
func encodePowerShellUTF16LE(script string) string {
	encoded := utf16.Encode([]rune(script))
	buf := make([]byte, len(encoded)*2)
	for i, u := range encoded {
		binary.LittleEndian.PutUint16(buf[i*2:], u)
	}
	return base64.StdEncoding.EncodeToString(buf)
}

// psSingleQuote safely wraps a string in PowerShell single quotes.
func psSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// winTempDir generates a unique temporary directory path on the Windows worker VM.
func winTempDir(prefix string) string {
	cleanPrefix := strings.TrimSpace(prefix)
	if cleanPrefix == "" {
		cleanPrefix = "k2s"
	}
	var b [8]byte
	var suffix string
	if _, err := rand.Read(b[:]); err == nil {
		suffix = fmt.Sprintf("%x", b[:])
	} else {
		suffix = fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return fmt.Sprintf(`C:\ProgramData\K2s\tmp\%s-%s`, cleanPrefix, suffix)
}

func (c *winWorkerClient) runCmd(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	runner := c.effectiveRunner()
	if stdin != nil {
		if sr, ok := runner.(stdinCmdRunner); ok {
			return sr.RunWithStdin(ctx, name, args, stdin, stdout, stderr)
		}
	}
	return runner.Run(ctx, name, args, stdout, stderr)
}

// runWindowsPowerShellWithStdin executes a PowerShell script on the Windows worker VM via SSH
// using UTF-16LE -EncodedCommand, optionally piping stdin to the SSH process.
func (c *winWorkerClient) runWindowsPowerShellWithStdin(ctx context.Context, script string, stdin io.Reader, showOutput bool) (string, error) {
	cfg := c.resolveSSHConfig()
	if err := cfg.validate(); err != nil {
		return "", err
	}

	wrapped := "$ErrorActionPreference = 'Stop'\n$ProgressPreference = 'SilentlyContinue'\n" + script
	b64 := encodePowerShellUTF16LE(wrapped)
	remoteCmd := "powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -EncodedCommand " + b64
	args := cfg.sshArgs(remoteCmd)

	var stdoutBuf, stderrBuf bytes.Buffer
	var stdoutW io.Writer = &stdoutBuf
	var stderrW io.Writer = &stderrBuf
	if showOutput {
		stdoutW = io.MultiWriter(&stdoutBuf, c.stdout())
		stderrW = io.MultiWriter(&stderrBuf, c.stderr())
	}

	err := c.runCmd(ctx, "ssh", args, stdin, stdoutW, stderrW)
	out := strings.TrimSpace(strings.ReplaceAll(stdoutBuf.String(), "\r", ""))
	if err != nil {
		errOut := strings.TrimSpace(strings.ReplaceAll(stderrBuf.String(), "\r", ""))
		if errOut != "" {
			return out, fmt.Errorf("Windows PowerShell command failed: %w: %s", err, errOut)
		}
		if out != "" {
			return out, fmt.Errorf("Windows PowerShell command failed: %w: %s", err, out)
		}
		return out, fmt.Errorf("Windows PowerShell command failed: %w", err)
	}
	return out, nil
}

// runWindowsPowerShell executes a PowerShell script on the Windows worker VM via SSH
// using UTF-16LE -EncodedCommand.
func (c *winWorkerClient) runWindowsPowerShell(ctx context.Context, script string, showOutput bool) (string, error) {
	return c.runWindowsPowerShellWithStdin(ctx, script, nil, showOutput)
}

// scpToWindows copies a local file on the Linux host to a path on the Windows worker VM.
func (c *winWorkerClient) scpToWindows(ctx context.Context, localPath, remoteWinPath string) error {
	cfg := c.resolveSSHConfig()
	if err := cfg.validate(); err != nil {
		return err
	}
	args := cfg.scpToArgs(localPath, remoteWinPath)

	var stdoutBuf, stderrBuf bytes.Buffer
	err := c.effectiveRunner().Run(ctx, "scp", args, &stdoutBuf, &stderrBuf)
	if err != nil {
		errOut := strings.TrimSpace(strings.ReplaceAll(stderrBuf.String(), "\r", ""))
		if errOut != "" {
			return fmt.Errorf("scp to Windows failed: %w: %s", err, errOut)
		}
		return fmt.Errorf("scp to Windows failed: %w", err)
	}
	return nil
}

// scpFromWindows copies a file from the Windows worker VM to a local path on the Linux host.
func (c *winWorkerClient) scpFromWindows(ctx context.Context, remoteWinPath, localPath string) error {
	cfg := c.resolveSSHConfig()
	if err := cfg.validate(); err != nil {
		return err
	}
	args := cfg.scpFromArgs(remoteWinPath, localPath)

	var stdoutBuf, stderrBuf bytes.Buffer
	err := c.effectiveRunner().Run(ctx, "scp", args, &stdoutBuf, &stderrBuf)
	if err != nil {
		errOut := strings.TrimSpace(strings.ReplaceAll(stderrBuf.String(), "\r", ""))
		if errOut != "" {
			return fmt.Errorf("scp from Windows failed: %w: %s", err, errOut)
		}
		return fmt.Errorf("scp from Windows failed: %w", err)
	}
	return nil
}

// resolveLinuxNodeSSHConfig resolves SSH connection parameters for an external Linux worker node,
// failing closed if IP, SSH user, or $HOME/.ssh/known_hosts is missing or unreadable.
func (c *winWorkerClient) resolveLinuxNodeSSHConfig(node clusterNode) (sshConfig, error) {
	ip := strings.TrimSpace(node.IP)
	if ip == "" {
		return sshConfig{}, fmt.Errorf("Linux worker node %q has no known IP address for SSH", node.Name)
	}
	user := strings.TrimSpace(node.SSHUser)
	if user == "" {
		return sshConfig{}, fmt.Errorf("Linux worker node %q has no configured SSH user in cluster.json", node.Name)
	}
	home := strings.TrimSpace(c.getenv("HOME"))
	if home == "" {
		return sshConfig{}, fmt.Errorf("Linux worker node %q SSH known-hosts file cannot be located (HOME is unset); refusing unverified SSH connection", node.Name)
	}
	khPath := filepath.Join(home, ".ssh", "known_hosts")
	if !isReadableFile(khPath) {
		return sshConfig{}, fmt.Errorf("Linux worker node %q SSH known-hosts file %q is missing or unreadable; refusing unverified SSH connection", node.Name, khPath)
	}
	return sshConfig{
		User:           user,
		IP:             ip,
		KeyPath:        c.resolveSSHKeyPath(),
		KnownHostsPath: khPath,
	}, nil
}

// runLinuxNodeCmd executes a command on an external Linux worker node via SSH.
func (c *winWorkerClient) runLinuxNodeCmd(ctx context.Context, node clusterNode, remoteCmd string, stdin io.Reader, showOutput bool) (string, error) {
	cfg, err := c.resolveLinuxNodeSSHConfig(node)
	if err != nil {
		return "", err
	}
	args := cfg.sshArgs(remoteCmd)

	var stdoutBuf, stderrBuf bytes.Buffer
	var stdoutW io.Writer = &stdoutBuf
	var stderrW io.Writer = &stderrBuf
	if showOutput {
		stdoutW = io.MultiWriter(&stdoutBuf, c.stdout())
		stderrW = io.MultiWriter(&stderrBuf, c.stderr())
	}

	err = c.runCmd(ctx, "ssh", args, stdin, stdoutW, stderrW)
	out := strings.TrimSpace(stdoutBuf.String())
	if err != nil {
		errOut := strings.TrimSpace(stderrBuf.String())
		if errOut != "" {
			return out, fmt.Errorf("Linux worker %q SSH command failed: %w: %s", node.Name, err, errOut)
		}
		if out != "" {
			return out, fmt.Errorf("Linux worker %q SSH command failed: %w: %s", node.Name, err, out)
		}
		return out, fmt.Errorf("Linux worker %q SSH command failed: %w", node.Name, err)
	}
	return out, nil
}

// scpToLinuxNode copies a local file on the control-plane host to an external Linux worker node.
func (c *winWorkerClient) scpToLinuxNode(ctx context.Context, node clusterNode, localPath, remotePath string) error {
	cfg, err := c.resolveLinuxNodeSSHConfig(node)
	if err != nil {
		return err
	}
	args := append(cfg.commonArgs(), localPath, fmt.Sprintf("%s:%s", cfg.target(), remotePath))

	var stdoutBuf, stderrBuf bytes.Buffer
	err = c.effectiveRunner().Run(ctx, "scp", args, &stdoutBuf, &stderrBuf)
	if err != nil {
		errOut := strings.TrimSpace(stderrBuf.String())
		if errOut != "" {
			return fmt.Errorf("scp to Linux worker %q failed: %w: %s", node.Name, err, errOut)
		}
		return fmt.Errorf("scp to Linux worker %q failed: %w", node.Name, err)
	}
	return nil
}

// scpFromLinuxNode copies a file from an external Linux worker node to a local path.
func (c *winWorkerClient) scpFromLinuxNode(ctx context.Context, node clusterNode, remotePath, localPath string) error {
	cfg, err := c.resolveLinuxNodeSSHConfig(node)
	if err != nil {
		return err
	}
	args := append(cfg.commonArgs(), fmt.Sprintf("%s:%s", cfg.target(), remotePath), localPath)

	var stdoutBuf, stderrBuf bytes.Buffer
	err = c.effectiveRunner().Run(ctx, "scp", args, &stdoutBuf, &stderrBuf)
	if err != nil {
		errOut := strings.TrimSpace(stderrBuf.String())
		if errOut != "" {
			return fmt.Errorf("scp from Linux worker %q failed: %w: %s", node.Name, err, errOut)
		}
		return fmt.Errorf("scp from Linux worker %q failed: %w", node.Name, err)
	}
	return nil
}

type setupNodeEntry struct {
	Name      string `json:"Name"`
	Uid       string `json:"Uid"`
	IpAddress string `json:"IpAddress"`
	Username  string `json:"Username"`
	OS        string `json:"OS"`
	Role      string `json:"Role"`
}

func readSetupNodes(configDir string) map[string]setupNodeEntry {
	result := make(map[string]setupNodeEntry)
	if configDir == "" {
		configDir = host.K2sConfigDir()
	}
	if configDir == "" {
		return result
	}
	clusterPath := clusterconfig.ConfigPath(configDir)
	data, err := os.ReadFile(clusterPath)
	if err != nil {
		return result
	}
	var parsed struct {
		Nodes []setupNodeEntry `json:"nodes"`
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	if err := json.Unmarshal(data, &parsed); err != nil {
		return result
	}
	for _, n := range parsed.Nodes {
		if key := strings.ToLower(strings.TrimSpace(n.Name)); key != "" {
			result[key] = n
		}
	}
	return result
}

type kubectlNodeList struct {
	Items []struct {
		Metadata struct {
			Name        string            `json:"name"`
			UID         string            `json:"uid"`
			Labels      map[string]string `json:"labels"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Status struct {
			Addresses []struct {
				Type    string `json:"type"`
				Address string `json:"address"`
			} `json:"addresses"`
			NodeInfo struct {
				OperatingSystem string `json:"operatingSystem"`
			} `json:"nodeInfo"`
		} `json:"status"`
	} `json:"items"`
}

func (c *winWorkerClient) kubectlNodesArgs() []string {
	args := []string{"get", "nodes", "-o", "json"}
	if c.getenv("KUBECONFIG") == "" {
		for _, candidate := range []string{"/etc/kubernetes/admin.conf", "/etc/kubernetes/super-admin.conf"} {
			if isReadableFile(candidate) {
				args = append([]string{"--kubeconfig", candidate}, args...)
				break
			}
		}
	}
	return args
}

func (c *winWorkerClient) discoverClusterNodes(ctx context.Context) ([]clusterNode, error) {
	var stdoutBuf, stderrBuf bytes.Buffer
	err := c.effectiveRunner().Run(ctx, "kubectl", c.kubectlNodesArgs(), &stdoutBuf, &stderrBuf)
	if err != nil {
		errOut := strings.TrimSpace(stderrBuf.String())
		if errOut != "" {
			return nil, fmt.Errorf("kubectl get nodes failed: %w: %s", err, errOut)
		}
		return nil, fmt.Errorf("kubectl get nodes failed: %w", err)
	}

	var list kubectlNodeList
	if err := json.Unmarshal(stdoutBuf.Bytes(), &list); err != nil {
		return nil, fmt.Errorf("parsing kubectl nodes output: %w", err)
	}

	localHostname := ""
	if h, hErr := c.hostname(); hErr == nil {
		localHostname = strings.TrimSpace(h)
	}
	setupNodes := readSetupNodes(c.effectiveConfigDir())

	nodes := make([]clusterNode, 0, len(list.Items))
	hasLocalLinux := false
	for _, item := range list.Items {
		nodeOS := strings.ToLower(strings.TrimSpace(item.Status.NodeInfo.OperatingSystem))
		if nodeOS == "" {
			nodeOS = strings.ToLower(strings.TrimSpace(item.Metadata.Labels["kubernetes.io/os"]))
		}
		_, isCP := item.Metadata.Labels["node-role.kubernetes.io/control-plane"]
		if !isCP {
			_, isCP = item.Metadata.Labels["node-role.kubernetes.io/master"]
		}

		ip := ""
		for _, addr := range item.Status.Addresses {
			if addr.Type == "InternalIP" && strings.TrimSpace(addr.Address) != "" {
				ip = strings.TrimSpace(addr.Address)
				break
			}
		}

		isLocal := false
		if nodeOS == "linux" {
			if localHostname != "" {
				isLocal = strings.EqualFold(item.Metadata.Name, localHostname)
			} else {
				isLocal = isCP
			}
		}
		if isLocal {
			hasLocalLinux = true
		}

		isManaged := item.Metadata.Labels[clusterconfig.LabelManaged] == clusterconfig.LabelManagedValue
		sshUser := ""
		if isManaged {
			if rawUser := strings.TrimSpace(item.Metadata.Annotations[clusterconfig.AnnotationSSHUser]); clusterconfig.IsValidSSHUsername(rawUser) {
				sshUser = rawUser
			}
		}
		// Cached credentials are only trusted for the same Node object (matching or not yet recorded UID).
		// Annotations of managed nodes are authoritative, so a removed annotation is not backfilled.
		if sn, ok := setupNodes[strings.ToLower(strings.TrimSpace(item.Metadata.Name))]; ok &&
			(sn.Uid == "" || strings.TrimSpace(item.Metadata.UID) == "" || sn.Uid == strings.TrimSpace(item.Metadata.UID)) {
			if sshUser == "" && !isManaged {
				sshUser = strings.TrimSpace(sn.Username)
			}
			if ip == "" {
				ip = strings.TrimSpace(sn.IpAddress)
			}
		}

		nodes = append(nodes, clusterNode{
			Name:           item.Metadata.Name,
			OS:             nodeOS,
			IsControlPlane: isCP,
			IsLocal:        isLocal,
			IsManaged:      isManaged,
			IP:             ip,
			SSHUser:        sshUser,
		})
	}

	if !hasLocalLinux {
		for i := range nodes {
			if nodes[i].OS == "linux" && nodes[i].IsControlPlane {
				nodes[i].IsLocal = true
				break
			}
		}
	}

	return nodes, nil
}

// discoverNodes resolves the Linux control-plane node name and (when not LinuxOnly)
// the Windows worker node name from Kubernetes, with local/SSH fallbacks.
func (c *winWorkerClient) discoverNodes(ctx context.Context) (linuxNodeName string, windowsNodeName string, err error) {
	nodes, kErr := c.discoverClusterNodes(ctx)
	if kErr != nil {
		slog.Debug("[WinWorker] kubectl node discovery failed, using fallbacks", "error", kErr)
	} else {
		for _, n := range nodes {
			switch n.OS {
			case "linux":
				if linuxNodeName == "" || n.IsControlPlane || n.IsLocal {
					linuxNodeName = n.Name
				}
			case "windows":
				if windowsNodeName == "" {
					windowsNodeName = n.Name
				}
			}
		}
	}

	if linuxNodeName == "" {
		if h, hErr := c.hostname(); hErr == nil && strings.TrimSpace(h) != "" {
			linuxNodeName = strings.ToLower(strings.TrimSpace(h))
		} else {
			linuxNodeName = "linux"
		}
	}

	if !c.isLinuxOnly() && windowsNodeName == "" {
		if out, sshErr := c.runWindowsPowerShell(ctx, "$env:COMPUTERNAME.ToLower()", false); sshErr == nil && out != "" {
			windowsNodeName = strings.ToLower(strings.TrimSpace(out))
		} else {
			if sshErr != nil {
				slog.Debug("[WinWorker] Windows node name SSH fallback failed", "error", sshErr)
			}
			windowsNodeName = "windows"
		}
	}

	return linuxNodeName, windowsNodeName, nil
}

// resolveNodeTarget resolves --node/--nodes and --windows flags into concrete node targets,
// retaining all discovered Linux (control-plane + external workers) and Windows nodes.
func (c *winWorkerClient) resolveNodeTarget(ctx context.Context, requestedNodes []string, windowsFlag bool, defaultAll bool) (*nodeTarget, error) {
	linuxOnly := c.isLinuxOnly()

	var allLinux []clusterNode
	var allWindows []clusterNode

	discovered, kErr := c.discoverClusterNodes(ctx)
	if kErr != nil {
		slog.Debug("[WinWorker] kubectl node discovery failed, using fallbacks", "error", kErr)
	} else {
		for _, n := range discovered {
			switch n.OS {
			case "linux":
				allLinux = append(allLinux, n)
			case "windows":
				if !linuxOnly {
					allWindows = append(allWindows, n)
				}
			}
		}
	}

	if len(allLinux) == 0 {
		linuxName := "linux"
		if h, hErr := c.hostname(); hErr == nil && strings.TrimSpace(h) != "" {
			linuxName = strings.ToLower(strings.TrimSpace(h))
		}
		allLinux = []clusterNode{{
			Name:           linuxName,
			OS:             "linux",
			IsControlPlane: true,
			IsLocal:        true,
		}}
	}

	if !linuxOnly && len(allWindows) == 0 {
		winName := "windows"
		if out, sshErr := c.runWindowsPowerShell(ctx, "$env:COMPUTERNAME.ToLower()", false); sshErr == nil && out != "" {
			winName = strings.ToLower(strings.TrimSpace(out))
		} else if sshErr != nil {
			slog.Debug("[WinWorker] Windows node name SSH fallback failed", "error", sshErr)
		}
		allWindows = []clusterNode{{
			Name: winName,
			OS:   "windows",
		}}
	}

	localLinux := allLinux[0]
	for _, n := range allLinux {
		if n.IsLocal {
			localLinux = n
			break
		}
		if n.IsControlPlane {
			localLinux = n
		}
	}

	winName := ""
	if len(allWindows) > 0 {
		winName = allWindows[0].Name
	}

	target := &nodeTarget{
		LinuxNodeName:   localLinux.Name,
		WindowsNodeName: winName,
	}

	var nonEmptyRequested []string
	for _, raw := range requestedNodes {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			nonEmptyRequested = append(nonEmptyRequested, trimmed)
		}
	}

	if len(nonEmptyRequested) > 0 {
		seenLinux := make(map[string]bool)
		seenWindows := make(map[string]bool)
		addLinux := func(n clusterNode) {
			key := strings.ToLower(n.Name)
			if !seenLinux[key] {
				seenLinux[key] = true
				target.LinuxNodes = append(target.LinuxNodes, n)
			}
		}
		addWindows := func(n clusterNode) {
			key := strings.ToLower(n.Name)
			if !seenWindows[key] {
				seenWindows[key] = true
				target.WindowsNodes = append(target.WindowsNodes, n)
			}
		}

		for _, req := range nonEmptyRequested {
			lower := strings.ToLower(req)
			matched := false

			for _, n := range allLinux {
				if strings.EqualFold(n.Name, req) {
					addLinux(n)
					matched = true
					break
				}
			}
			if !matched {
				for _, n := range allWindows {
					if strings.EqualFold(n.Name, req) {
						addWindows(n)
						matched = true
						break
					}
				}
			}
			if !matched {
				if lower == "linux" || lower == "kubemaster" {
					addLinux(localLinux)
					matched = true
				} else if lower == "windows" || lower == "k2s-win-worker" {
					if linuxOnly {
						return nil, fmt.Errorf("Windows node %q is not available in a Linux-only installation", req)
					}
					if len(allWindows) > 0 {
						addWindows(allWindows[0])
						matched = true
					}
				}
			}

			if !matched {
				avail := make([]string, 0, len(allLinux)+len(allWindows))
				for _, n := range allLinux {
					avail = append(avail, n.Name)
				}
				for _, n := range allWindows {
					avail = append(avail, n.Name)
				}
				if len(avail) == 1 {
					return nil, fmt.Errorf("unknown node %q; available node: %s", req, avail[0])
				}
				return nil, fmt.Errorf("unknown node %q; available nodes: %s", req, strings.Join(avail, ", "))
			}
		}

		target.IncludeLinux = len(target.LinuxNodes) > 0
		target.IncludeWindows = len(target.WindowsNodes) > 0
		if len(target.LinuxNodes) > 0 {
			target.LinuxNodeName = target.LinuxNodes[0].Name
			for _, n := range target.LinuxNodes {
				if n.IsLocal {
					target.LinuxNodeName = n.Name
					break
				}
			}
		}
		if len(target.WindowsNodes) > 0 {
			target.WindowsNodeName = target.WindowsNodes[0].Name
		}

		if windowsFlag {
			if linuxOnly {
				return nil, errors.New("--windows is not supported on a Linux-only installation")
			}
			if target.IncludeLinux && !target.IncludeWindows {
				return nil, fmt.Errorf("cannot combine --windows with Linux-only node selection (%s)", strings.Join(nonEmptyRequested, ", "))
			}
			target.IncludeLinux = false
			target.LinuxNodes = nil
			target.IncludeWindows = true
		}

		return target, nil
	}

	if windowsFlag {
		if linuxOnly {
			return nil, errors.New("--windows is not supported on a Linux-only installation")
		}
		target.IncludeLinux = false
		target.IncludeWindows = true
		target.WindowsNodes = append([]clusterNode(nil), allWindows...)
		return target, nil
	}

	if defaultAll {
		target.LinuxNodes = append([]clusterNode(nil), allLinux...)
		target.IncludeLinux = len(target.LinuxNodes) > 0
		if !linuxOnly {
			target.WindowsNodes = append([]clusterNode(nil), allWindows...)
			target.IncludeWindows = len(target.WindowsNodes) > 0
		}
	} else {
		target.LinuxNodes = []clusterNode{localLinux}
		target.IncludeLinux = true
	}
	return target, nil
}
