// SPDX-FileCopyrightText: © 2026 The K2s Authors
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/k2s-project/k2s/internal/providers/kubeconfig"
	"github.com/k2s-project/k2s/internal/version"
	"gopkg.in/yaml.v3"
)

// Addon backups created on Linux hosts use the same layout as the Windows
// Backup.ps1 scripts (backup.json plus the files it lists), so an archive can
// be restored on either host variant.
const (
	addonBackupManifestFileName = "backup.json"

	registryNamespace         = "registry"
	registryStatefulSet       = "registry"
	registryRepositoryArchive = "registry-repository.tar.gz"
	registryConfigBackupFile  = "registry-config.json"
	registryConfigMapName     = "registry-config"

	// Directories inside the registry data directory used to swap the
	// repository during restore.
	registryRestoreStagingDir  = ".repository-restore"
	registryRestorePreviousDir = ".repository-previous"

	registryRecoveryTimeout = 5 * time.Minute
)

var (
	// linuxRegistryDataDir is the host directory backing the registry
	// PersistentVolume (see enableRegistry).
	linuxRegistryDataDir        = "/registry"
	registryOperationLockPath   = "/run/k2s/k2s-registry-addon.lock"
	registryLocalKubeconfigPath = "/etc/kubernetes/admin.conf"
	registryOperationIsRoot     = func() bool { return os.Geteuid() == 0 }

	registryPodsTerminationTimeout = 180 * time.Second
	registryPodsPollInterval       = 2 * time.Second
	registryKubectlArgs            = func() ([]string, error) {
		path := os.Getenv("KUBECONFIG")
		if path == "" || filepath.Clean(path) != filepath.Clean(registryLocalKubeconfigPath) {
			return nil, errors.New("KUBECONFIG is not set to the local K2s admin kubeconfig")
		}
		cfg, err := kubeconfig.FromFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading local K2s admin kubeconfig failed: %w", err)
		}
		if cfg.CurrentContext == "" {
			return nil, errors.New("local K2s admin kubeconfig has no current context")
		}
		return []string{"--kubeconfig", path, "--context", cfg.CurrentContext}, nil
	}

	// kubectlConflictPattern matches an HTTP 409 from the API server, e.g.
	// "Error from server (Conflict): ... the object has been modified".
	kubectlConflictPattern = regexp.MustCompile(`\(Conflict\)|the object has been modified`)
)

// linuxAddonCommandOutput runs a command and returns its stdout. Stderr is kept
// out of the output so that warnings cannot corrupt exported manifests; it is
// part of the returned error instead.
var linuxAddonCommandOutput = func(name string, args ...string) ([]byte, error) {
	if name == "kubectl" {
		contextArgs, err := registryKubectlArgs()
		if err != nil {
			return nil, err
		}
		args = append(contextArgs, args...)
	}
	return linuxAddonCommandOutputWithContext(context.Background(), name, args...)
}

var linuxAddonCommandOutputWithContext = runLinuxAddonCommandOutputWithContext

func runLinuxAddonCommandOutputWithContext(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	configureLinuxAddonProcessGroup(ctx, cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		commandErr := fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
		if ctx.Err() != nil {
			return out, errors.Join(commandErr, ctx.Err())
		}
		return out, commandErr
	}
	return out, nil
}

func runLinuxAddonProcess(ctx context.Context, showOutput bool, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	configureLinuxAddonProcessGroup(ctx, cmd)
	if showOutput {
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
	}
	if err := cmd.Run(); err != nil && ctx.Err() != nil {
		return errors.Join(err, ctx.Err())
	} else {
		return err
	}
}

func configureLinuxAddonProcessGroup(ctx context.Context, cmd *exec.Cmd) {
	if ctx.Done() == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return nil
	}
}

// addonBackupManifest is the backup.json written next to the backup files.
type addonBackupManifest struct {
	K2sVersion     string   `json:"k2sVersion"`
	Addon          string   `json:"addon"`
	Implementation string   `json:"implementation,omitempty"`
	Files          []string `json:"files"`
	CreatedAt      string   `json:"createdAt"`
	OmitCertMgr    *bool    `json:"omitCertMgr,omitempty"`
}

// linuxAddonDataHandler backs up and restores the data of one addon implementation.
// backup writes its files into the backup directory and returns their names;
// restore runs after the addon has been enabled again. The optional validate
// runs before the addon is enabled and rejects backups that restore could not use.
type linuxAddonDataHandler struct {
	backup   func(backupDir string) ([]string, error)
	validate func(backupDir string, files []string) error
	restore  func(context.Context, string, []string) error
}

// linuxAddonDataHandlers lists the addons whose backup and restore are
// implemented natively on Linux hosts, keyed by their 'k2s addons' name.
var linuxAddonDataHandlers = map[string]linuxAddonDataHandler{
	"registry": {backup: backupRegistry, validate: validateRegistryBackup, restore: restoreRegistryValidated},
	"ingress nginx": {
		backup: func(backupDir string) ([]string, error) {
			return backupKubeResources(backupDir, "ingress-nginx", []kubeResourceBackup{
				{kind: "configmap", name: "ingress-nginx-controller", file: "ingress-nginx-controller-configmap.yaml"},
				{kind: "ingress", name: "nginx-cluster-local", file: "nginx-cluster-local-ingress.yaml", optional: true},
			})
		},
		validate: validateIngressNginxBackup,
		restore: func(ctx context.Context, backupDir string, files []string) error {
			return applyBackupFilesContext(ctx, backupDir, files)
		},
	},
	"ingress traefik": {
		backup: func(backupDir string) ([]string, error) {
			return backupKubeResources(backupDir, "ingress-traefik", []kubeResourceBackup{
				{kind: "ingress", name: "traefik-cluster-local", file: "traefik-cluster-local-ingress.yaml"},
			})
		},
		validate: validateIngressTraefikBackup,
		restore: func(ctx context.Context, backupDir string, files []string) error {
			return applyBackupFilesContext(ctx, backupDir, files)
		},
	},
}

func (p *linuxAddonProvider) Backup(cfg AddonBackupConfig) error {
	name := addonCmdName(cfg.AddonName, cfg.Implementation)
	handler, err := linuxAddonDataHandlerFor("addons backup", name)
	if err != nil {
		return err
	}
	if name == "registry" {
		unlock, err := lockRegistryAddonOperation()
		if err != nil {
			return err
		}
		defer unlock()
	}

	implementation := configImplementation(cfg.AddonName, cfg.Implementation)
	if !p.isAddonEnabledInConfig(cfg.AddonName, implementation) {
		return fmt.Errorf("addon '%s' is not enabled; enable it before running backup", name)
	}
	var omitCertMgr *bool
	if strings.EqualFold(cfg.AddonName, "ingress") {
		value, ok, err := p.addonOptionInConfig(cfg.AddonName, implementation, "OmitCertMgr")
		if err != nil {
			return err
		}
		if omit, valid := value.(bool); ok && valid {
			omitCertMgr = &omit
		}
	}

	slog.Info("[AddonBackup] Backing up addon", "name", name)
	files, err := handler.backup(cfg.BackupDir)
	if err != nil {
		return fmt.Errorf("backup of addon '%s' failed: %w", name, err)
	}
	if files == nil {
		files = []string{}
	}

	data, err := json.MarshalIndent(addonBackupManifest{
		K2sVersion:     version.GetVersion().Version,
		Addon:          cfg.AddonName,
		Implementation: implementation,
		Files:          files,
		CreatedAt:      time.Now().Format(time.RFC3339),
		OmitCertMgr:    omitCertMgr,
	}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(cfg.BackupDir, addonBackupManifestFileName), data, 0o600); err != nil {
		return fmt.Errorf("writing %s failed: %w", addonBackupManifestFileName, err)
	}

	slog.Info("[AddonBackup] Backup artifacts prepared", "name", name, "files", len(files))
	return nil
}

func (p *linuxAddonProvider) Restore(cfg AddonRestoreConfig) error {
	name := addonCmdName(cfg.AddonName, cfg.Implementation)
	handler, err := linuxAddonDataHandlerFor("addons restore", name)
	if err != nil {
		return err
	}
	ctx := context.Background()
	stop := func() {}
	if name == "registry" {
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		unlock, err := lockRegistryAddonOperationContext(ctx)
		if err != nil {
			return err
		}
		defer unlock()
	}
	defer stop()
	if err := validateLinuxAddonRestore(cfg); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Validate the backup before enabling anything, so a broken archive leaves the cluster untouched.
	files, err := readAddonBackupFiles(cfg.BackupDir)
	if err != nil {
		return err
	}

	enableConfig := AddonEnableConfig{
		Name:           cfg.AddonName,
		Implementation: configImplementation(cfg.AddonName, cfg.Implementation),
		Params:         cfg.Params,
		ShowOutput:     cfg.ShowOutput,
	}
	if name == "registry" && len(files) > 0 {
		err = p.enableRegistryForRestore(ctx, enableConfig)
	} else if name == "registry" {
		err = p.enableRegistryWithOptionsContext(ctx, enableConfig, false)
	} else {
		err = p.Enable(enableConfig)
	}
	if err != nil {
		if name == "registry" && len(files) > 0 {
			recoveryCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			recoveryErr := restoreRegistryReplicasContext(recoveryCtx, 1)
			cancel()
			err = errors.Join(err, recoveryErr)
		}
		return fmt.Errorf("enabling addon '%s' for restore failed: %w", name, err)
	}

	if len(files) == 0 {
		slog.Info("[AddonRestore] Backup contains no files; addon was only re-enabled", "name", name)
		return nil
	}

	slog.Info("[AddonRestore] Restoring addon data", "name", name)
	if err := handler.restore(ctx, cfg.BackupDir, files); err != nil {
		return fmt.Errorf("restore of addon '%s' failed: %w", name, err)
	}
	slog.Info("[AddonRestore] Restore completed", "name", name)
	return nil
}

func (p *linuxAddonProvider) ValidateRestore(cfg AddonRestoreConfig) error {
	return validateLinuxAddonRestore(cfg)
}

func (h linuxAddonDataHandler) validateBackup(backupDir string, files []string) error {
	if h.validate != nil {
		return h.validate(backupDir, files)
	}
	return nil
}

func validateLinuxAddonRestore(cfg AddonRestoreConfig) error {
	name := addonCmdName(cfg.AddonName, cfg.Implementation)
	handler, err := linuxAddonDataHandlerFor("addons restore", name)
	if err != nil {
		return err
	}
	selector := strings.TrimSpace(cfg.InfraNodeSelector)
	if selector != "" {
		return NotSupportedError("addons restore", fmt.Sprintf(
			"addon '%s' backup records infrastructure selector %q, which can only be restored on Windows-hosted clusters",
			name, selector))
	}
	manifest, err := readAddonBackupManifest(cfg.BackupDir)
	if err != nil {
		return err
	}
	if !strings.EqualFold(manifest.Addon, cfg.AddonName) ||
		!strings.EqualFold(configImplementation(manifest.Addon, manifest.Implementation),
			configImplementation(cfg.AddonName, cfg.Implementation)) {
		return fmt.Errorf("backup target '%s' does not match requested addon '%s'", addonCmdName(manifest.Addon, manifest.Implementation), name)
	}
	return handler.validateBackup(cfg.BackupDir, manifest.Files)
}

func lockRegistryAddonOperation() (func(), error) {
	return lockRegistryAddonOperationContext(context.Background())
}

func lockRegistryAddonOperationContext(ctx context.Context) (func(), error) {
	if !registryOperationIsRoot() {
		return nil, errors.New("registry operations require root privileges")
	}
	lockDir := filepath.Dir(registryOperationLockPath)
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating registry operation lock directory failed: %w", err)
	}
	dirInfo, err := os.Lstat(lockDir)
	if err != nil {
		return nil, fmt.Errorf("inspecting registry operation lock directory failed: %w", err)
	}
	dirStat, ok := dirInfo.Sys().(*syscall.Stat_t)
	if !ok || !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 ||
		dirStat.Uid != uint32(os.Geteuid()) || dirInfo.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("registry operation lock directory must be owned by the current user and have mode 0700")
	}
	lock, err := os.OpenFile(registryOperationLockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening registry operation lock failed: %w", err)
	}
	info, err := lock.Stat()
	if err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("inspecting registry operation lock failed: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || stat.Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0o077 != 0 {
		_ = lock.Close()
		return nil, fmt.Errorf("registry operation lock must be a root-owned regular file with mode 0600")
	}
	for {
		err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			_ = lock.Close()
			return nil, fmt.Errorf("locking registry operations failed: %w", err)
		}
		select {
		case <-ctx.Done():
			_ = lock.Close()
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return func() {
		_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		_ = lock.Close()
	}, nil
}

func linuxAddonDataHandlerFor(operation, name string) (linuxAddonDataHandler, error) {
	handler, ok := linuxAddonDataHandlers[name]
	if !ok {
		supported := make([]string, 0, len(linuxAddonDataHandlers))
		for key := range linuxAddonDataHandlers {
			supported = append(supported, "'"+key+"'")
		}
		slices.Sort(supported)
		return linuxAddonDataHandler{}, NotSupportedError(operation,
			fmt.Sprintf("addon '%s' cannot be backed up or restored on Linux hosts yet; supported addons: %s",
				name, strings.Join(supported, ", ")))
	}
	return handler, nil
}

// configImplementation returns the implementation name as stored in the
// runtime config: empty for single-implementation addons.
func configImplementation(addonName, implementation string) string {
	if implementation == addonName {
		return ""
	}
	return implementation
}

// readAddonBackupFiles returns the file list of backup.json and makes sure
// every entry is a plain file name of a regular file in the backup directory.
func readAddonBackupFiles(backupDir string) ([]string, error) {
	manifest, err := readAddonBackupManifest(backupDir)
	if err != nil {
		return nil, err
	}
	return manifest.Files, nil
}

func readAddonBackupManifest(backupDir string) (addonBackupManifest, error) {
	data, err := os.ReadFile(filepath.Join(backupDir, addonBackupManifestFileName))
	if err != nil {
		return addonBackupManifest{}, fmt.Errorf("reading %s failed: %w", addonBackupManifestFileName, err)
	}
	var manifest addonBackupManifest
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}), &manifest); err != nil {
		return addonBackupManifest{}, fmt.Errorf("invalid %s: %w", addonBackupManifestFileName, err)
	}
	if strings.TrimSpace(manifest.Addon) == "" || manifest.Files == nil {
		return addonBackupManifest{}, fmt.Errorf("invalid %s: addon and files are required", addonBackupManifestFileName)
	}
	seen := make(map[string]struct{}, len(manifest.Files))
	for _, file := range manifest.Files {
		if file == "" || file != filepath.Base(file) || file == "." || file == ".." {
			return addonBackupManifest{}, fmt.Errorf("invalid %s: file entry '%s' is not a plain file name", addonBackupManifestFileName, file)
		}
		if _, ok := seen[file]; ok {
			return addonBackupManifest{}, fmt.Errorf("invalid %s: duplicate file entry '%s'", addonBackupManifestFileName, file)
		}
		seen[file] = struct{}{}
		info, err := os.Lstat(filepath.Join(backupDir, file))
		if err != nil {
			return addonBackupManifest{}, fmt.Errorf("backup file '%s' not found: %w", file, err)
		}
		if !info.Mode().IsRegular() {
			return addonBackupManifest{}, fmt.Errorf("invalid %s: file entry '%s' is not a regular file", addonBackupManifestFileName, file)
		}
	}
	return manifest, nil
}

// kubeResourceBackup describes a Kubernetes object exported as YAML.
type kubeResourceBackup struct {
	apiVersion string
	kind       string
	name       string
	namespace  string
	file       string
	optional   bool // a missing object is skipped instead of failing the backup
}

func backupKubeResources(backupDir, namespace string, resources []kubeResourceBackup) ([]string, error) {
	if _, err := linuxAddonCommandOutput("kubectl", "get", "namespace", namespace); err != nil {
		return nil, fmt.Errorf("checking namespace '%s' failed: %w", namespace, err)
	}

	files := []string{}
	for _, resource := range resources {
		out, err := linuxAddonCommandOutput("kubectl", "get", resource.kind, resource.name, "-n", namespace, "-o", "yaml")
		if err != nil {
			if resource.optional && isKubectlNotFound(err) {
				slog.Info("[AddonBackup] Optional resource not found; skipping", "kind", resource.kind, "name", resource.name, "namespace", namespace)
				continue
			}
			return nil, fmt.Errorf("exporting %s '%s' failed: %w", resource.kind, resource.name, err)
		}
		if err := os.WriteFile(filepath.Join(backupDir, resource.file), out, 0o600); err != nil {
			return nil, err
		}
		files = append(files, resource.file)
	}
	return files, nil
}

// applyBackupFiles applies exported manifests. Exports carry a resourceVersion,
// so an object that changed since the backup is replaced instead.
func applyBackupFiles(backupDir string, files []string) error {
	return applyBackupFilesContext(context.Background(), backupDir, files)
}

func applyBackupFilesContext(ctx context.Context, backupDir string, files []string) error {
	for _, file := range files {
		path := filepath.Join(backupDir, file)
		_, err := linuxAddonCommandOutputWithContext(ctx, "kubectl", "apply", "-f", path)
		if err == nil {
			continue
		}
		if !kubectlConflictPattern.MatchString(err.Error()) {
			return fmt.Errorf("applying '%s' failed: %w", file, err)
		}
		slog.Info("[AddonRestore] Conflict while applying backup file; replacing object", "file", file)
		if _, err := linuxAddonCommandOutputWithContext(ctx, "kubectl", "replace", "--force", "-f", path); err != nil {
			return fmt.Errorf("applying '%s' failed with a conflict and replacing it failed too: %w", file, err)
		}
	}
	return nil
}

func backupRegistry(backupDir string) (files []string, resultErr error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	repositoryDir := filepath.Join(linuxRegistryDataDir, "repository")
	if info, err := os.Stat(repositoryDir); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("registry repository directory '%s' not found", repositoryDir)
	}

	replicas, err := quiesceRegistryForBackup(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if err := restoreRegistryReplicasContext(cleanupCtx, replicas); err != nil {
			resultErr = errors.Join(resultErr,
				fmt.Errorf("restoring registry replica count to %d failed: %w", replicas, err))
		}
	}()

	// Same archive layout as the Windows backup ('repository/...' relative to the data directory).
	archivePath := filepath.Join(backupDir, registryRepositoryArchive)
	if _, err := linuxAddonCommandOutputWithContext(ctx, "sudo", "tar", "-czf", archivePath, "-C", linuxRegistryDataDir, "repository"); err != nil {
		return nil, fmt.Errorf("archiving '%s' failed: %w", repositoryDir, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	files = []string{registryRepositoryArchive}

	args, err := registryKubectlArgs()
	if err != nil {
		return nil, err
	}
	out, err := linuxAddonCommandOutputWithContext(ctx, "kubectl", append(args,
		"get", "configmap", registryConfigMapName, "-n", registryNamespace, "-o", "json")...)
	if err != nil {
		if !isKubectlNotFound(err) {
			return nil, fmt.Errorf("exporting configmap '%s' failed: %w", registryConfigMapName, err)
		}
		slog.Info("[AddonBackup] ConfigMap 'registry-config' not found; backup contains the registry data only")
		return files, nil
	}

	configMap, err := minimalConfigMap(out, registryConfigMapName, registryNamespace)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(backupDir, registryConfigBackupFile), configMap, 0o600); err != nil {
		return nil, err
	}
	return append(files, registryConfigBackupFile), nil
}

func quiesceRegistryForBackup(ctx context.Context) (int, error) {
	args, err := registryKubectlArgs()
	if err != nil {
		return 0, err
	}
	out, err := linuxAddonCommandOutputWithContext(ctx, "kubectl", append(args, "get", "statefulset", registryStatefulSet,
		"-n", registryNamespace, "-o", "jsonpath={.spec.replicas}")...)
	if err != nil {
		return 0, fmt.Errorf("reading StatefulSet '%s' replica count failed: %w", registryStatefulSet, err)
	}
	replicas, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || replicas < 0 {
		return 0, fmt.Errorf("reading StatefulSet '%s' replica count returned invalid value %q", registryStatefulSet, strings.TrimSpace(string(out)))
	}

	slog.Info("[AddonBackup] Scaling registry StatefulSet to 0")
	if _, err := linuxAddonCommandOutputWithContext(ctx, "kubectl", append(args, "scale", "statefulset", registryStatefulSet,
		"-n", registryNamespace, "--replicas=0")...); err != nil {
		scaleErr := fmt.Errorf("scaling down StatefulSet '%s' failed: %w", registryStatefulSet, err)
		if restoreErr := restoreRegistryReplicasWithTimeout(replicas); restoreErr != nil {
			return 0, errors.Join(scaleErr,
				fmt.Errorf("restoring registry replica count to %d failed: %w", replicas, restoreErr))
		}
		return 0, scaleErr
	}
	if !waitForNoRegistryPodsContext(ctx) {
		waitErr := fmt.Errorf("registry pods did not terminate within %s; backup was not created", registryPodsTerminationTimeout)
		if restoreErr := restoreRegistryReplicasWithTimeout(replicas); restoreErr != nil {
			return 0, errors.Join(waitErr,
				fmt.Errorf("restoring registry replica count to %d failed: %w", replicas, restoreErr))
		}
		return 0, waitErr
	}
	return replicas, nil
}

func restoreRegistryReplicasWithTimeout(replicas int) error {
	ctx, cancel := context.WithTimeout(context.Background(), registryRecoveryTimeout)
	defer cancel()
	return restoreRegistryReplicasContext(ctx, replicas)
}

func restoreRegistryReplicasContext(ctx context.Context, replicas int) error {
	args, err := registryKubectlArgs()
	if err != nil {
		return err
	}
	if _, err := linuxAddonCommandOutputWithContext(ctx, "kubectl", append(args, "scale", "statefulset", registryStatefulSet,
		"-n", registryNamespace, fmt.Sprintf("--replicas=%d", replicas))...); err != nil {
		return fmt.Errorf("scaling StatefulSet '%s' to %d failed: %w", registryStatefulSet, replicas, err)
	}
	if replicas == 0 {
		return nil
	}
	if _, err := linuxAddonCommandOutputWithContext(ctx, "kubectl", append(args, "rollout", "status", "statefulset", registryStatefulSet,
		"-n", registryNamespace, "--timeout=300s")...); err != nil {
		return fmt.Errorf("StatefulSet '%s' did not become ready in time: %w", registryStatefulSet, err)
	}
	return nil
}

// minimalConfigMap keeps only the identity and data of a ConfigMap, dropping
// resourceVersion and managedFields so that restoring it does not conflict.
func minimalConfigMap(configMapJSON []byte, name, namespace string) ([]byte, error) {
	var source struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(configMapJSON, &source); err != nil {
		return nil, fmt.Errorf("parsing configmap '%s' failed: %w", name, err)
	}
	return json.MarshalIndent(map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]string{"name": name, "namespace": namespace},
		"data":       source.Data,
	}, "", "  ")
}

// validateRegistryBackup makes sure the repository archive is listed and
// restorable, so that a broken backup is rejected before the cluster or the
// live registry data is touched.
func validateRegistryBackup(backupDir string, files []string) error {
	if !slices.Contains(files, registryRepositoryArchive) {
		return fmt.Errorf("backup does not contain required archive '%s'", registryRepositoryArchive)
	}
	allowed := map[string]kubeResourceBackup{
		registryConfigBackupFile: {apiVersion: "v1", kind: "ConfigMap", name: registryConfigMapName, namespace: registryNamespace},
		"registry-config.yaml":   {apiVersion: "v1", kind: "ConfigMap", name: registryConfigMapName, namespace: registryNamespace},
	}
	for _, file := range files {
		if file == registryRepositoryArchive {
			continue
		}
		resource, ok := allowed[file]
		if !ok {
			return fmt.Errorf("invalid registry backup: file '%s' is not allowed", file)
		}
		if err := validateKubeBackupResource(filepath.Join(backupDir, file), resource); err != nil {
			return err
		}
	}
	return validateRepositoryArchive(filepath.Join(backupDir, registryRepositoryArchive))
}

func registryKubectlOutput(ctx context.Context, args ...string) ([]byte, error) {
	kubectlArgs, err := registryKubectlArgs()
	if err != nil {
		return nil, err
	}
	return linuxAddonCommandOutputWithContext(ctx, "kubectl", append(kubectlArgs, args...)...)
}

func validateIngressNginxBackup(backupDir string, files []string) error {
	if !slices.Contains(files, "ingress-nginx-controller-configmap.yaml") {
		return errors.New("backup does not contain required file 'ingress-nginx-controller-configmap.yaml'")
	}
	return validateKubeBackupFiles(backupDir, files, map[string]kubeResourceBackup{
		"ingress-nginx-controller-configmap.yaml": {apiVersion: "v1", kind: "ConfigMap", name: "ingress-nginx-controller", namespace: "ingress-nginx"},
		"nginx-cluster-local-ingress.yaml":        {apiVersion: "networking.k8s.io/v1", kind: "Ingress", name: "nginx-cluster-local", namespace: "ingress-nginx"},
	})
}

func validateIngressTraefikBackup(backupDir string, files []string) error {
	if !slices.Contains(files, "traefik-cluster-local-ingress.yaml") {
		return errors.New("backup does not contain required file 'traefik-cluster-local-ingress.yaml'")
	}
	return validateKubeBackupFiles(backupDir, files, map[string]kubeResourceBackup{
		"traefik-cluster-local-ingress.yaml": {apiVersion: "networking.k8s.io/v1", kind: "Ingress", name: "traefik-cluster-local", namespace: "ingress-traefik"},
	})
}

func validateKubeBackupFiles(backupDir string, files []string, allowed map[string]kubeResourceBackup) error {
	for _, file := range files {
		resource, ok := allowed[file]
		if !ok {
			return fmt.Errorf("invalid addon backup: file '%s' is not allowed", file)
		}
		if err := validateKubeBackupResource(filepath.Join(backupDir, file), resource); err != nil {
			return err
		}
	}
	return nil
}

func validateKubeBackupResource(path string, expected kubeResourceBackup) error {
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("opening backup resource '%s' failed: %w", filepath.Base(path), err)
	}
	defer file.Close()

	var resource struct {
		APIVersion string `yaml:"apiVersion"`
		Kind       string `yaml:"kind"`
		Metadata   struct {
			Name      string `yaml:"name"`
			Namespace string `yaml:"namespace"`
		} `yaml:"metadata"`
	}
	decoder := yaml.NewDecoder(file)
	if err := decoder.Decode(&resource); err != nil {
		return fmt.Errorf("invalid backup resource '%s': %w", filepath.Base(path), err)
	}
	if strings.TrimSpace(resource.APIVersion) == "" {
		return fmt.Errorf("invalid backup resource '%s': apiVersion is required", filepath.Base(path))
	}
	if resource.APIVersion != expected.apiVersion {
		return fmt.Errorf("invalid backup resource '%s': expected apiVersion %s", filepath.Base(path), expected.apiVersion)
	}
	if resource.Kind != expected.kind || resource.Metadata.Name != expected.name ||
		resource.Metadata.Namespace != expected.namespace {
		return fmt.Errorf("invalid backup resource '%s': expected %s %s in namespace %s",
			filepath.Base(path), expected.kind, expected.name, expected.namespace)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return fmt.Errorf("invalid backup resource '%s': expected exactly one Kubernetes object", filepath.Base(path))
	}
	return nil
}

// validateRepositoryArchive reads the whole archive and rejects it when it is
// corrupt, has no 'repository' directory, or holds entries outside of
// 'repository/', entries other than regular files, directories and hard links,
// setuid or setgid files, '..' path components or symbolic links, which could redirect the privileged
// extraction. Hard links are allowed (the registry deduplicates blobs) as long
// as their target stays inside 'repository/'.
func validateRepositoryArchive(archivePath string) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("opening '%s' failed: %w", registryRepositoryArchive, err)
	}
	defer file.Close()

	gz, err := gzip.NewReader(file)
	if err != nil {
		return fmt.Errorf("invalid archive '%s': %w", registryRepositoryArchive, err)
	}
	defer gz.Close()

	reader := tar.NewReader(gz)
	foundRepository := false
	entries := map[string]byte{}
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("invalid archive '%s': %w", registryRepositoryArchive, err)
		}
		switch header.Typeflag {
		case tar.TypeReg, tar.TypeDir, tar.TypeLink:
		case tar.TypeSymlink:
			return fmt.Errorf("invalid archive '%s': symbolic link entry '%s' is not allowed", registryRepositoryArchive, header.Name)
		default:
			return fmt.Errorf("invalid archive '%s': entry '%s' is not a regular file, directory or hard link", registryRepositoryArchive, header.Name)
		}
		if header.Mode&0o6000 != 0 {
			return fmt.Errorf("invalid archive '%s': entry '%s' has setuid or setgid permissions", registryRepositoryArchive, header.Name)
		}
		if hasParentDirComponent(header.Name) || (header.Typeflag == tar.TypeLink && hasParentDirComponent(header.Linkname)) {
			return fmt.Errorf("invalid archive '%s': entry '%s' contains a '..' path component", registryRepositoryArchive, header.Name)
		}
		if !isInsideRepository(header.Name) {
			return fmt.Errorf("invalid archive '%s': entry '%s' is outside of 'repository'", registryRepositoryArchive, header.Name)
		}
		name := filepath.Clean(header.Name)
		if name == "repository" && header.Typeflag != tar.TypeDir {
			return fmt.Errorf("invalid archive '%s': 'repository' must be a directory", registryRepositoryArchive)
		}
		if header.Typeflag == tar.TypeLink {
			if !isInsideRepository(header.Linkname) {
				return fmt.Errorf("invalid archive '%s': hard link '%s' targets '%s' outside of 'repository'", registryRepositoryArchive, header.Name, header.Linkname)
			}
			if entries[filepath.Clean(header.Linkname)] != tar.TypeReg {
				return fmt.Errorf("invalid archive '%s': hard link '%s' targets missing entry '%s'", registryRepositoryArchive, header.Name, header.Linkname)
			}
			entries[name] = tar.TypeReg
		} else {
			entries[name] = header.Typeflag
		}
		foundRepository = true
	}
	if !foundRepository {
		return fmt.Errorf("invalid archive '%s': no 'repository' content found", registryRepositoryArchive)
	}
	// The tar end markers can precede the end of the gzip stream, so read it to
	// the end to have the gzip checksum verified before anything is deleted.
	if _, err := io.Copy(io.Discard, gz); err != nil {
		return fmt.Errorf("invalid archive '%s': %w", registryRepositoryArchive, err)
	}
	return nil
}

// hasParentDirComponent reports whether a tar path has a raw '..' component,
// which GNU tar refuses to extract even if the cleaned path stays inside
// 'repository/'.
func hasParentDirComponent(name string) bool {
	return slices.Contains(strings.Split(name, "/"), "..")
}

func isInsideRepository(name string) bool {
	entry := filepath.Clean(name)
	return entry == "repository" || strings.HasPrefix(entry, "repository"+string(filepath.Separator))
}

func restoreRegistry(backupDir string, files []string) error {
	if err := validateRegistryBackup(backupDir, files); err != nil {
		return err
	}
	return restoreRegistryValidated(context.Background(), backupDir, files)
}

func restoreRegistryValidated(ctx context.Context, backupDir string, files []string) error {
	if err := ctx.Err(); err != nil {
		return resumeRegistryAfterFailure(err, true)
	}
	archivePath := filepath.Join(backupDir, registryRepositoryArchive)
	repositoryDir := filepath.Join(linuxRegistryDataDir, "repository")

	slog.Info("[AddonRestore] Scaling registry StatefulSet to 0")
	if _, err := registryKubectlOutput(ctx, "scale", "statefulset", registryStatefulSet, "-n", registryNamespace, "--replicas=0"); err != nil {
		return resumeRegistryAfterFailure(fmt.Errorf("scaling down StatefulSet '%s' failed: %w", registryStatefulSet, err), true)
	}
	if !waitForNoRegistryPodsContext(ctx) {
		return resumeRegistryAfterFailure(fmt.Errorf("registry pods did not terminate within %s; registry data was left unchanged", registryPodsTerminationTimeout), true)
	}

	slog.Info("[AddonRestore] Restoring registry repository", "dir", repositoryDir)
	recovered, err := replaceRegistryRepositoryContext(ctx, archivePath, repositoryDir)
	if err != nil {
		return resumeRegistryAfterFailure(err, recovered)
	}

	// Older Windows backups may carry the ConfigMap as YAML.
	for _, configFile := range []string{registryConfigBackupFile, "registry-config.yaml"} {
		if !slices.Contains(files, configFile) {
			continue
		}
		slog.Info("[AddonRestore] Restoring ConfigMap 'registry-config'", "file", configFile)
		if _, err := registryKubectlOutput(ctx, "apply", "--server-side", "--force-conflicts",
			"--field-manager=k2s-addon-restore", "-f", filepath.Join(backupDir, configFile)); err != nil {
			return resumeRegistryAfterFailure(fmt.Errorf("restoring ConfigMap 'registry-config' failed: %w", err), true)
		}
		break
	}

	if err := restoreRegistryReplicasContext(ctx, 1); err != nil {
		return resumeRegistryAfterFailure(fmt.Errorf("restoring registry replicas failed: %w", err), true)
	}
	return nil
}

func resumeRegistryAfterFailure(failure error, repositoryRecovered bool) error {
	if !repositoryRecovered {
		return errors.Join(failure, errors.New("registry replicas were left at zero because the repository could not be recovered; manually recover the repository before scaling the registry up"))
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), registryRecoveryTimeout)
	defer cancel()
	if err := restoreRegistryReplicasContext(cleanupCtx, 1); err != nil {
		slog.Warn("[AddonRestore] Scaling registry StatefulSet back up failed", "error", err)
		return errors.Join(failure, fmt.Errorf("registry recovery failed and replicas may remain at zero; manual recovery may be required: %w", err))
	}
	return failure
}

// replaceRegistryRepository extracts the archive next to the live repository
// and swaps the two directories, so a failed extraction (for example when the
// disk is full) leaves the existing repository untouched.
func replaceRegistryRepository(archivePath, repositoryDir string) error {
	_, err := replaceRegistryRepositoryContext(context.Background(), archivePath, repositoryDir)
	return err
}

func replaceRegistryRepositoryContext(ctx context.Context, archivePath, repositoryDir string) (bool, error) {
	if isMountPoint(repositoryDir) {
		return replaceMountedRegistryRepositoryContext(ctx, archivePath, repositoryDir)
	}
	stagingDir := filepath.Join(linuxRegistryDataDir, registryRestoreStagingDir)
	previousDir := filepath.Join(linuxRegistryDataDir, registryRestorePreviousDir)
	cleanup := func() error {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), registryRecoveryTimeout)
		defer cancel()
		if _, err := linuxAddonCommandOutputWithContext(cleanupCtx, "sudo", "rm", "-rf", stagingDir); err != nil {
			slog.Warn("[AddonRestore] Removing temporary restore directories failed", "error", err)
			return err
		}
		return nil
	}

	// A leftover previous repository can be the only copy of the original images
	// after an interrupted or failed swap, so never delete it automatically.
	if _, err := linuxAddonCommandOutputWithContext(ctx, "sudo", "test", "-e", previousDir); err == nil {
		return false, fmt.Errorf("a previous repository from an earlier restore exists in '%s'; recover it as '%s' or remove it before restoring again", previousDir, repositoryDir)
	}
	if err := cleanup(); err != nil {
		return repositoryDirectoryAvailable(repositoryDir), fmt.Errorf("removing stale restore directory failed: %w", err)
	}
	if _, err := linuxAddonCommandOutputWithContext(ctx, "sudo", "mkdir", "-p", stagingDir); err != nil {
		return repositoryDirectoryAvailable(repositoryDir), fmt.Errorf("creating '%s' failed: %w", stagingDir, err)
	}
	if _, err := linuxAddonCommandOutputWithContext(ctx, "sudo", "tar", "-xzf", archivePath, "-C", stagingDir); err != nil {
		cleanupErr := cleanup()
		return repositoryDirectoryAvailable(repositoryDir), errors.Join(fmt.Errorf("extracting '%s' failed: %w", registryRepositoryArchive, err), cleanupErr)
	}
	if _, err := linuxAddonCommandOutputWithContext(ctx, "sudo", "mkdir", "-p", repositoryDir); err != nil {
		cleanupErr := cleanup()
		return repositoryDirectoryAvailable(repositoryDir), errors.Join(fmt.Errorf("creating '%s' failed: %w", repositoryDir, err), cleanupErr)
	}
	if _, err := linuxAddonCommandOutputWithContext(ctx, "sudo", "mv", repositoryDir, previousDir); err != nil {
		cleanupErr := cleanup()
		return repositoryDirectoryAvailable(repositoryDir), errors.Join(fmt.Errorf("moving '%s' aside failed: %w", repositoryDir, err), cleanupErr)
	}
	if _, err := linuxAddonCommandOutputWithContext(ctx, "sudo", "mv", filepath.Join(stagingDir, "repository"), repositoryDir); err != nil {
		rollbackCtx, cancelRollback := context.WithTimeout(context.Background(), registryRecoveryTimeout)
		_, rollbackErr := linuxAddonCommandOutputWithContext(rollbackCtx, "sudo", "mv", "-T", previousDir, repositoryDir)
		cancelRollback()
		if rollbackErr != nil {
			return false, fmt.Errorf("replacing '%s' failed: %w (rolling back failed, previous data is in '%s': %v)", repositoryDir, err, previousDir, rollbackErr)
		}
		cleanupErr := cleanup()
		return true, errors.Join(fmt.Errorf("replacing '%s' failed: %w", repositoryDir, err), cleanupErr)
	}
	cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), registryRecoveryTimeout)
	_, cleanupErr := linuxAddonCommandOutputWithContext(cleanupCtx, "sudo", "rm", "-rf", stagingDir, previousDir)
	cancelCleanup()
	return true, cleanupErr
}

func replaceMountedRegistryRepository(archivePath, repositoryDir string) error {
	_, err := replaceMountedRegistryRepositoryContext(context.Background(), archivePath, repositoryDir)
	return err
}

func replaceMountedRegistryRepositoryContext(ctx context.Context, archivePath, repositoryDir string) (bool, error) {
	stagingDir := filepath.Join(repositoryDir, registryRestoreStagingDir)
	previousDir := filepath.Join(repositoryDir, registryRestorePreviousDir)
	cleanup := func(paths ...string) error {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), registryRecoveryTimeout)
		defer cancel()
		_, err := linuxAddonCommandOutputWithContext(cleanupCtx, "sudo", append([]string{"rm", "-rf"}, paths...)...)
		return err
	}
	if _, err := linuxAddonCommandOutputWithContext(ctx, "sudo", "test", "-e", previousDir); err == nil {
		return false, fmt.Errorf("a previous repository from an earlier restore exists in '%s'; recover it before restoring again", previousDir)
	}
	if err := cleanup(stagingDir); err != nil {
		return repositoryDirectoryAvailable(repositoryDir), fmt.Errorf("removing stale restore directory failed: %w", err)
	}
	if _, err := linuxAddonCommandOutputWithContext(ctx, "sudo", "mkdir", "-p", stagingDir); err != nil {
		return repositoryDirectoryAvailable(repositoryDir), fmt.Errorf("creating '%s' failed: %w", stagingDir, err)
	}
	if _, err := linuxAddonCommandOutputWithContext(ctx, "sudo", "tar", "-xzf", archivePath, "-C", stagingDir); err != nil {
		cleanupErr := cleanup(stagingDir)
		return repositoryDirectoryAvailable(repositoryDir), errors.Join(fmt.Errorf("extracting '%s' failed: %w", registryRepositoryArchive, err), cleanupErr)
	}
	if _, err := linuxAddonCommandOutputWithContext(ctx, "sudo", "mkdir", "-p", previousDir); err != nil {
		cleanupErr := cleanup(stagingDir)
		return repositoryDirectoryAvailable(repositoryDir), errors.Join(fmt.Errorf("creating '%s' failed: %w", previousDir, err), cleanupErr)
	}
	stageName := filepath.Base(stagingDir)
	previousName := filepath.Base(previousDir)
	if _, err := linuxAddonCommandOutputWithContext(ctx, "sudo", "find", repositoryDir, "-mindepth", "1", "-maxdepth", "1",
		"!", "-name", stageName, "!", "-name", previousName, "-exec", "mv", "-t", previousDir, "--", "{}", "+"); err != nil {
		rollbackCtx, cancelRollback := context.WithTimeout(context.Background(), registryRecoveryTimeout)
		_, rollbackErr := linuxAddonCommandOutputWithContext(rollbackCtx, "sudo", "find", previousDir, "-mindepth", "1", "-maxdepth", "1",
			"-exec", "mv", "-t", repositoryDir, "--", "{}", "+")
		cancelRollback()
		if rollbackErr != nil {
			return false, fmt.Errorf("moving the existing mounted repository aside failed: %w (rolling back failed; previous data remains in '%s': %v)", err, previousDir, rollbackErr)
		}
		cleanupErr := cleanup(stagingDir, previousDir)
		return true, errors.Join(fmt.Errorf("moving the existing mounted repository aside failed: %w", err), cleanupErr)
	}
	newRepository := filepath.Join(stagingDir, "repository")
	if _, err := linuxAddonCommandOutputWithContext(ctx, "sudo", "find", newRepository, "-mindepth", "1", "-maxdepth", "1",
		"-exec", "mv", "-t", repositoryDir, "--", "{}", "+"); err != nil {
		cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), registryRecoveryTimeout)
		_, removeErr := linuxAddonCommandOutputWithContext(cleanupCtx, "sudo", "find", repositoryDir, "-mindepth", "1", "-maxdepth", "1",
			"!", "-name", stageName, "!", "-name", previousName, "-exec", "rm", "-rf", "--", "{}", "+")
		cancelCleanup()
		if removeErr != nil {
			return false, errors.Join(fmt.Errorf("replacing mounted repository failed: %w (could not remove partial replacement)", err), removeErr)
		}
		rollbackCtx, cancelRollback := context.WithTimeout(context.Background(), registryRecoveryTimeout)
		_, rollbackErr := linuxAddonCommandOutputWithContext(rollbackCtx, "sudo", "find", previousDir, "-mindepth", "1", "-maxdepth", "1",
			"-exec", "mv", "-t", repositoryDir, "--", "{}", "+")
		cancelRollback()
		if rollbackErr != nil {
			return false, errors.Join(fmt.Errorf("replacing mounted repository failed: %w (rolling back failed; previous data remains in '%s': %v)", err, previousDir, rollbackErr), removeErr)
		}
		cleanupErr := cleanup(stagingDir, previousDir)
		return removeErr == nil && cleanupErr == nil, errors.Join(fmt.Errorf("replacing mounted repository failed: %w", err), removeErr, cleanupErr)
	}
	if err := cleanup(stagingDir, previousDir); err != nil {
		return true, fmt.Errorf("removing temporary mounted restore directories failed: %w", err)
	}
	return true, nil
}

func repositoryDirectoryAvailable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func isMountPoint(path string) bool {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		mountPath := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\134`, `\`).Replace(fields[4])
		if filepath.Clean(mountPath) == filepath.Clean(path) {
			return true
		}
	}
	return false
}

func waitForNoRegistryPods() bool {
	return waitForNoRegistryPodsContext(context.Background())
}

func waitForNoRegistryPodsContext(ctx context.Context) bool {
	deadline := time.Now().Add(registryPodsTerminationTimeout)
	for {
		if ctx.Err() != nil {
			return false
		}
		// Bound every request by the remaining time, so an unresponsive API server cannot outlast the deadline.
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false
		}
		requestTimeout := fmt.Sprintf("--request-timeout=%ds", int((remaining+time.Second-1)/time.Second))
		args, argsErr := registryKubectlArgs()
		if argsErr != nil {
			return false
		}
		out, err := linuxAddonCommandOutputWithContext(ctx, "kubectl", append(args, "get", "pods", "-n", registryNamespace, "-l", "app=registry", "-o", "name", requestTimeout)...)
		if err == nil && strings.TrimSpace(string(out)) == "" {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		timer := time.NewTimer(min(registryPodsPollInterval, time.Until(deadline)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

// isKubectlNotFound reports whether kubectl failed because the object does not
// exist ("Error from server (NotFound): ...").
func isKubectlNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "(NotFound)")
}
