// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	kJson "github.com/k2s-project/k2s/internal/json"
	"github.com/k2s-project/k2s/internal/output"
	"github.com/k2s-project/k2s/internal/providers/kubeconfig"
)

type linuxCertificateRenewal struct {
	kubernetesDir       string
	kubeletPKIDir       string
	configDir           string
	showOutput          bool
	stdWriter           output.StreamWriter
	isRoot              func() bool
	controlPlaneRunning func() (bool, error)
	run                 func(env []string, name string, args ...string) ([]byte, []byte, error)
	sleep               func(time.Duration)
	invokingUser        func() (*user.User, error)
	chown               func(path string, uid, gid int) error
	renewWebhook        func(force bool) error
}

type linuxCertificateExpirationInfo struct {
	Certificates []linuxCertificateExpiration `json:"certificates"`
}

type linuxCertificateExpiration struct {
	Name           string `json:"name"`
	ExpirationDate string `json:"expirationDate"`
	ResidualTime   int64  `json:"residualTime"`
	Missing        bool   `json:"missing"`
}

type linuxRuntimeSetup struct {
	ControlPlaneNodeHostname string `json:"ControlPlaneNodeHostname"`
}

const (
	linuxSystemNotRunningMessage = "The system is stopped. Run 'k2s start' to start the system."
	linuxCRIEndpoint             = "unix:///var/run/crio/crio.sock"
	linuxContainerdCRIEndpoint   = "unix:///run/containerd/containerd.sock"
	linuxAPIServerReadyTimeout   = 300 * time.Second
	linuxAPIServerReadyInterval  = 10 * time.Second
	linuxReloadPendingFile       = "reload-pending"
	linuxKubeadmConfigTemplate   = `apiVersion: kubeadm.k8s.io/v1beta4
kind: ClusterConfiguration
kubernetesVersion: %s
certificatesDir: %s
controlPlaneEndpoint: %s
`
)

var linuxControlPlaneStaticPods = []string{"etcd", "kube-apiserver", "kube-controller-manager", "kube-scheduler"}

func newLinuxCertificateRenewal(p *linuxSystemProvider, cfg SystemCertRenewConfig) *linuxCertificateRenewal {
	return &linuxCertificateRenewal{
		kubernetesDir:       "/etc/kubernetes",
		kubeletPKIDir:       "/var/lib/kubelet/pki",
		configDir:           p.configDir,
		showOutput:          cfg.ShowOutput,
		stdWriter:           p.stdWriter,
		isRoot:              func() bool { return os.Geteuid() == 0 },
		controlPlaneRunning: linuxControlPlaneRunning,
		run:                 runLinuxCertificateCommand,
		sleep:               time.Sleep,
		invokingUser:        linuxInvokingUser,
		chown:               os.Chown,
		renewWebhook:        p.renewWebhookCertificates,
	}
}

func (r *linuxCertificateRenewal) Run(force bool) error {
	if !r.isRoot() {
		return errors.New("renewing certificates on a Linux host requires root privileges; run the command with sudo")
	}

	running, err := r.controlPlaneRunning()
	if err != nil {
		return err
	}
	if !running {
		return &ProviderFailure{Severity: SeverityWarning, Code: "system-not-running", Message: linuxSystemNotRunningMessage}
	}

	certificatesValid, err := r.certificatesValid()
	if err != nil {
		return err
	}

	reloadPending, err := r.reloadPending()
	if err != nil {
		return err
	}

	switch {
	case !certificatesValid || force:
		if force {
			r.console("Triggering forced certificate renewal.")
		}
		if err := r.renewControlPlaneCertificates(); err != nil {
			return err
		}
	case reloadPending:
		r.console("Completing the interrupted reload of the renewed certificates.")
		if err := r.reloadControlPlane(); err != nil {
			return err
		}
	}

	// Refreshed on every run, since a retry after a failed refresh finds valid certificates.
	if err := r.refreshUserKubeconfig(); err != nil {
		return err
	}

	return r.renewWebhook(force)
}

func (r *linuxCertificateRenewal) certificatesValid() (bool, error) {
	slog.Info("[Certificates] Checking certificate expiration on the control plane")
	stdout, stderr, err := r.run(nil, "kubeadm", "certs", "check-expiration", "-o", "json")
	if err != nil {
		return false, linuxCommandError("failed to check certificate expiration", err, stdout, stderr)
	}

	var info linuxCertificateExpirationInfo
	if err := json.Unmarshal(stdout, &info); err != nil {
		return false, fmt.Errorf("failed to parse the certificate expiration info: %w", err)
	}
	if len(info.Certificates) == 0 {
		return false, errors.New("kubeadm reported no certificates")
	}

	var expired []linuxCertificateExpiration
	var missing []string
	for _, certificate := range info.Certificates {
		slog.Info("[Certificates] Certificate expiration", "name", certificate.Name, "expiration-date", certificate.ExpirationDate,
			"residual-time-seconds", certificate.ResidualTime, "missing", certificate.Missing)
		switch {
		case certificate.Missing:
			missing = append(missing, certificate.Name)
		case certificate.ResidualTime <= 0:
			expired = append(expired, certificate)
		}
	}

	// 'kubeadm certs renew' skips missing certificates, and restarting the control plane without them would leave
	// it down.
	if len(missing) > 0 {
		return false, fmt.Errorf("the following certificates are missing: %s; 'kubeadm certs renew' cannot create missing certificates, so no certificate was renewed",
			strings.Join(missing, ", "))
	}

	if len(expired) > 0 {
		r.warning("The following certificates have expired:")
		for _, certificate := range expired {
			r.warning(fmt.Sprintf("Certificate Name: %s, Expiration Date: %s", certificate.Name, certificate.ExpirationDate))
		}
		return false, nil
	}

	r.console("All certificates are valid and not expired.")
	return true, nil
}

// renewControlPlaneCertificates marks the reload as pending first, so that a retry reloads the certificates that are
// renewed on disk even though they are then valid.
func (r *linuxCertificateRenewal) renewControlPlaneCertificates() error {
	if err := r.markReloadPending(); err != nil {
		return err
	}
	if err := r.renewKubeletCertificate(); err != nil {
		return err
	}

	stdout, stderr, err := r.run(nil, "kubeadm", "certs", "renew", "all")
	logLinuxCommandOutput("[Certificates] kubeadm", stdout, stderr)
	if err != nil {
		return linuxCommandError("failed to renew the control-plane certificates", err, stdout, stderr)
	}
	r.console("Certificates of control plane pods renewed...")

	return r.reloadControlPlane()
}

func (r *linuxCertificateRenewal) reloadControlPlane() error {
	if err := r.restartControlPlanePods(); err != nil {
		return err
	}
	if err := r.waitForAPIServer(); err != nil {
		return err
	}
	if err := os.Remove(r.reloadPendingPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("failed to remove the pending reload marker: %w", err)
	}
	return nil
}

func (r *linuxCertificateRenewal) markReloadPending() error {
	if err := os.MkdirAll(r.backupDir(), 0o700); err != nil {
		return fmt.Errorf("failed to create the certificate backup directory: %w", err)
	}
	if err := writeLinuxFileAtomically(r.reloadPendingPath(), nil, -1, -1, nil); err != nil {
		return fmt.Errorf("failed to mark the reload as pending: %w", err)
	}
	return nil
}

func (r *linuxCertificateRenewal) reloadPending() (bool, error) {
	_, err := os.Stat(r.reloadPendingPath())
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("failed to check for a pending reload: %w", err)
	}
}

func (r *linuxCertificateRenewal) reloadPendingPath() string {
	return filepath.Join(r.backupDir(), linuxReloadPendingFile)
}

func (r *linuxCertificateRenewal) backupDir() string {
	return filepath.Join(r.kubernetesDir, "backup")
}

func (r *linuxCertificateRenewal) renewKubeletCertificate() error {
	nodeName, err := r.controlPlaneNodeName()
	if err != nil {
		return err
	}

	kubeletKubeconfig, err := r.generateKubeletKubeconfig(nodeName)
	if err != nil {
		return err
	}

	backupDir := r.backupDir()

	kubeletConfig := filepath.Join(r.kubernetesDir, "kubelet.conf")
	if err := copyLinuxFile(kubeletConfig, filepath.Join(backupDir, "kubelet.conf.bak")); err != nil {
		return fmt.Errorf("failed to back up the kubelet kubeconfig: %w", err)
	}

	// The previous kubelet.conf references the client certificates, so it is replaced before they are removed.
	if err := writeLinuxFileAtomically(kubeletConfig, kubeletKubeconfig, -1, -1, r.chown); err != nil {
		return fmt.Errorf("failed to write the kubelet kubeconfig: %w", err)
	}

	if err := r.replaceKubeletClientCertificates(backupDir); err != nil {
		return err
	}

	r.console("Kubelet certificates renewed and kubelet configuration updated successfully.")
	return nil
}

// generateKubeletKubeconfig passes a configuration, because kubeadm otherwise looks up the Kubernetes version online
// and derives the API server address from the default route.
func (r *linuxCertificateRenewal) generateKubeletKubeconfig(nodeName string) ([]byte, error) {
	configPath, err := r.writeKubeadmConfig()
	if err != nil {
		return nil, err
	}
	defer os.Remove(configPath)

	stdout, stderr, err := r.run(nil, "kubeadm", "kubeconfig", "user", "--config", configPath, "--org", "system:nodes", "--client-name", "system:node:"+nodeName)
	if err != nil {
		return nil, linuxCommandError("failed to generate the kubelet kubeconfig", err, stdout, stderr)
	}
	return stdout, nil
}

func (r *linuxCertificateRenewal) writeKubeadmConfig() (string, error) {
	stdout, stderr, err := r.run(nil, "kubeadm", "version", "-o", "short")
	if err != nil {
		return "", linuxCommandError("failed to determine the kubeadm version", err, stdout, stderr)
	}
	version := strings.TrimSpace(string(stdout))
	if version == "" {
		return "", errors.New("failed to determine the kubeadm version: the output is empty")
	}

	endpoint, err := r.apiServerEndpoint()
	if err != nil {
		return "", err
	}

	file, err := os.CreateTemp("", "k2s-kubeadm-*.yaml")
	if err != nil {
		return "", fmt.Errorf("failed to create the kubeadm configuration: %w", err)
	}
	config := fmt.Sprintf(linuxKubeadmConfigTemplate, version, filepath.Join(r.kubernetesDir, "pki"), endpoint)
	if _, err := file.WriteString(config); err != nil {
		file.Close()
		os.Remove(file.Name())
		return "", fmt.Errorf("failed to write the kubeadm configuration: %w", err)
	}
	if err := file.Close(); err != nil {
		os.Remove(file.Name())
		return "", fmt.Errorf("failed to write the kubeadm configuration: %w", err)
	}
	return file.Name(), nil
}

func (r *linuxCertificateRenewal) apiServerEndpoint() (string, error) {
	config, err := kubeconfig.FromFile(r.adminKubeconfig())
	if err != nil {
		return "", err
	}
	if config == nil || len(config.Clusters) == 0 {
		return "", fmt.Errorf("the kubeconfig '%s' contains no cluster", r.adminKubeconfig())
	}
	server, err := url.Parse(config.Clusters[0].Details.Server)
	if err != nil || server.Hostname() == "" || server.Port() == "" {
		return "", fmt.Errorf("the kubeconfig '%s' contains no API server address with host and port", r.adminKubeconfig())
	}
	return server.Host, nil
}

// replaceKubeletClientCertificates keeps the previous backups until the current certificates are backed up. A dangling
// kubelet-client-current.pem symlink, left by an interrupted renewal, is removed without a backup.
func (r *linuxCertificateRenewal) replaceKubeletClientCertificates(backupDir string) error {
	certificates, err := filepath.Glob(filepath.Join(r.kubeletPKIDir, "kubelet-client*"))
	if err != nil {
		return err
	}

	backedUp := map[string]bool{}
	for _, path := range certificates {
		target := filepath.Join(backupDir, filepath.Base(path))
		err := copyLinuxFile(path, target)
		switch {
		case err == nil:
			backedUp[target] = true
		case errors.Is(err, fs.ErrNotExist):
			slog.Warn("[Certificates] Skipping the backup of a dangling kubelet client certificate link", "path", path)
		default:
			return fmt.Errorf("failed to back up the kubelet client certificate '%s': %w", path, err)
		}
	}

	if len(backedUp) > 0 {
		oldBackups, err := filepath.Glob(filepath.Join(backupDir, "kubelet-client*"))
		if err != nil {
			return err
		}
		for _, path := range oldBackups {
			if backedUp[path] {
				continue
			}
			if err := os.Remove(path); err != nil {
				return fmt.Errorf("failed to remove the previous kubelet certificate backup '%s': %w", path, err)
			}
		}
	}

	for _, path := range certificates {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("failed to remove the kubelet client certificate '%s': %w", path, err)
		}
	}
	return nil
}

func (r *linuxCertificateRenewal) controlPlaneNodeName() (string, error) {
	setup, err := kJson.FromFile[linuxRuntimeSetup](filepath.Join(r.configDir, "setup.json"))
	if err != nil {
		return "", fmt.Errorf("failed to read the control-plane hostname: %w", err)
	}
	if setup == nil || strings.TrimSpace(setup.ControlPlaneNodeHostname) == "" {
		return "", fmt.Errorf("the setup in '%s' does not name the control-plane node", r.configDir)
	}
	return strings.ToLower(strings.TrimSpace(setup.ControlPlaneNodeHostname)), nil
}

// restartControlPlanePods removes the static pods while the kubelet is stopped, so that the kubelet recreates them
// from their manifests with the renewed certificates when it starts again. Waiting for a running kubelet to stop them
// is not reliable after a failed start. The kubelet is started again on every path, since only it recreates the pods.
func (r *linuxCertificateRenewal) restartControlPlanePods() (err error) {
	r.console("Restarting control plane pods...")
	if stdout, stderr, stopErr := r.run(nil, "systemctl", "stop", "kubelet"); stopErr != nil {
		return linuxCommandError("failed to stop kubelet", stopErr, stdout, stderr)
	}
	defer func() {
		if stdout, stderr, startErr := r.run(nil, "systemctl", "start", "kubelet"); startErr != nil {
			err = errors.Join(err, linuxCommandError("failed to start kubelet", startErr, stdout, stderr))
		}
	}()

	for _, pod := range linuxControlPlaneStaticPods {
		if err := r.removeStaticPod(pod); err != nil {
			return err
		}
	}
	return nil
}

func (r *linuxCertificateRenewal) removeStaticPod(component string) error {
	stdout, stderr, err := r.crictl("pods", "--quiet", "--namespace", "kube-system", "--label", "component="+component)
	if err != nil {
		return linuxCommandError("failed to query the control-plane pod '"+component+"'", err, stdout, stderr)
	}
	for _, podID := range strings.Fields(string(stdout)) {
		if stdout, stderr, err := r.crictl("stopp", podID); err != nil {
			return linuxCommandError("failed to stop the control-plane pod '"+component+"'", err, stdout, stderr)
		}
		if stdout, stderr, err := r.crictl("rmp", podID); err != nil {
			return linuxCommandError("failed to remove the control-plane pod '"+component+"'", err, stdout, stderr)
		}
	}
	return nil
}

func (r *linuxCertificateRenewal) waitForAPIServer() error {
	slog.Info("[Certificates] Checking if kube-apiserver is ready and available")
	for elapsed := time.Duration(0); elapsed < linuxAPIServerReadyTimeout; elapsed += linuxAPIServerReadyInterval {
		stdout, _, err := r.kubectl(nil, "get", "--raw=/readyz", "--request-timeout=5s")
		if err == nil && strings.TrimSpace(string(stdout)) == "ok" {
			r.console("kube-apiserver is ready and available.")
			return nil
		}
		slog.Info("[Certificates] kube-apiserver is not ready yet", "retry-in", linuxAPIServerReadyInterval)
		r.sleep(linuxAPIServerReadyInterval)
	}
	return fmt.Errorf("kube-apiserver is not healthy after certificate renewal in time (%s)", linuxAPIServerReadyTimeout)
}

func (r *linuxCertificateRenewal) refreshUserKubeconfig() error {
	r.console("Refreshing kubeconfig on host...")
	account, err := r.invokingUser()
	if err != nil {
		return fmt.Errorf("failed to determine the user whose kubeconfig is refreshed: %w", err)
	}
	uid, gid, err := linuxUserIDs(account)
	if err != nil {
		return err
	}

	kubeDir := filepath.Join(account.HomeDir, ".kube")
	if err := os.MkdirAll(kubeDir, 0o700); err != nil {
		return fmt.Errorf("failed to create '%s': %w", kubeDir, err)
	}
	if err := r.chown(kubeDir, uid, gid); err != nil {
		return fmt.Errorf("failed to set the owner of '%s': %w", kubeDir, err)
	}

	userConfig := filepath.Join(kubeDir, "config")
	inputs := []string{r.adminKubeconfig()}
	original, err := os.ReadFile(userConfig)
	switch {
	case err == nil:
		inputs = append(inputs, userConfig)
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("failed to read '%s': %w", userConfig, err)
	}

	merged, stderr, err := r.run([]string{"KUBECONFIG=" + strings.Join(inputs, string(os.PathListSeparator))}, "kubectl", "config", "view", "--raw")
	if err != nil {
		return linuxCommandError("failed to merge the kubeconfig", err, merged, stderr)
	}
	if len(bytes.TrimSpace(merged)) == 0 {
		return errors.New("failed to merge the kubeconfig: the result is empty")
	}
	if bytes.Equal(merged, original) {
		slog.Info("[Certificates] The kubeconfig is up to date", "path", userConfig)
		return nil
	}

	if original != nil {
		if err := writeLinuxFileAtomically(filepath.Join(kubeDir, "config_backup"), original, uid, gid, r.chown); err != nil {
			return fmt.Errorf("failed to back up '%s': %w", userConfig, err)
		}
	}
	if err := writeLinuxFileAtomically(userConfig, merged, uid, gid, r.chown); err != nil {
		return fmt.Errorf("failed to write '%s': %w", userConfig, err)
	}
	return nil
}

func (r *linuxCertificateRenewal) adminKubeconfig() string {
	return filepath.Join(r.kubernetesDir, "admin.conf")
}

func (r *linuxCertificateRenewal) crictl(args ...string) ([]byte, []byte, error) {
	return r.run(nil, "crictl", append([]string{"--runtime-endpoint", linuxRuntimeCRIEndpoint(r.configDir)}, args...)...)
}

func (r *linuxCertificateRenewal) kubectl(env []string, args ...string) ([]byte, []byte, error) {
	return r.run(env, "kubectl", append([]string{"--kubeconfig", r.adminKubeconfig()}, args...)...)
}

func (r *linuxCertificateRenewal) console(message string) {
	slog.Info("[Certificates] " + message)
	if !r.showOutput && r.stdWriter != nil {
		r.stdWriter.WriteStdOut(message)
	}
}

func (r *linuxCertificateRenewal) warning(message string) {
	slog.Warn("[Certificates] " + message)
	if !r.showOutput && r.stdWriter != nil {
		r.stdWriter.WriteStdErr("[Warning] " + message)
	}
}

func runLinuxCertificateCommand(env []string, name string, args ...string) ([]byte, []byte, error) {
	cmd := exec.Command(name, args...)
	cmd.Env = append(append(os.Environ(), "LC_ALL=C"), env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func linuxInvokingUser() (*user.User, error) {
	if name := strings.TrimSpace(os.Getenv("SUDO_USER")); name != "" {
		return user.Lookup(name)
	}
	return user.Current()
}

func linuxUserIDs(account *user.User) (int, int, error) {
	uid, err := strconv.Atoi(account.Uid)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid UID '%s' of user '%s': %w", account.Uid, account.Username, err)
	}
	gid, err := strconv.Atoi(account.Gid)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid GID '%s' of user '%s': %w", account.Gid, account.Username, err)
	}
	return uid, gid, nil
}

func copyLinuxFile(source, target string) error {
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	return writeLinuxFileAtomically(target, data, -1, -1, nil)
}

func writeLinuxFileAtomically(path string, data []byte, uid, gid int, chown func(string, int, int) error) error {
	file, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-")
	if err != nil {
		return err
	}
	tempPath := file.Name()
	defer os.Remove(tempPath)

	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Chmod(0o600); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if uid >= 0 && chown != nil {
		if err := chown(tempPath, uid, gid); err != nil {
			return err
		}
	}
	return os.Rename(tempPath, path)
}

func logLinuxCommandOutput(prefix string, stdout, stderr []byte) {
	for _, line := range strings.Split(strings.TrimSpace(string(stdout)+"\n"+string(stderr)), "\n") {
		if strings.TrimSpace(line) != "" {
			slog.Info(prefix + ": " + strings.TrimSpace(line))
		}
	}
}

func linuxCommandError(action string, err error, stdout, stderr []byte) error {
	details := strings.TrimSpace(strings.TrimSpace(string(stdout)) + "\n" + strings.TrimSpace(string(stderr)))
	if details == "" {
		return fmt.Errorf("%s: %w", action, err)
	}
	return fmt.Errorf("%s: %w\n%s", action, err, details)
}
