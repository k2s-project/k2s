// SPDX-FileCopyrightText: © 2026 The K2s Authors
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/k2s-project/k2s/internal/version"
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
)

var (
	// linuxRegistryDataDir is the host directory backing the registry
	// PersistentVolume (see enableRegistry).
	linuxRegistryDataDir = "/registry"

	registryPodsTerminationTimeout = 180 * time.Second
	registryPodsPollInterval       = 2 * time.Second

	// kubectlConflictPattern matches an HTTP 409 from the API server, e.g.
	// "Error from server (Conflict): ... the object has been modified".
	kubectlConflictPattern = regexp.MustCompile(`\(Conflict\)|the object has been modified`)
)

// linuxAddonCommandOutput runs a command and returns its stdout. Stderr is kept
// out of the output so that warnings cannot corrupt exported manifests; it is
// part of the returned error instead.
var linuxAddonCommandOutput = func(name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// addonBackupManifest is the backup.json written next to the backup files.
type addonBackupManifest struct {
	K2sVersion     string   `json:"k2sVersion"`
	Addon          string   `json:"addon"`
	Implementation string   `json:"implementation,omitempty"`
	Files          []string `json:"files"`
	CreatedAt      string   `json:"createdAt"`
}

// linuxAddonDataHandler backs up and restores the data of one addon implementation.
// backup writes its files into the backup directory and returns their names;
// restore runs after the addon has been enabled again. The optional validate
// runs before the addon is enabled and rejects backups that restore could not use.
type linuxAddonDataHandler struct {
	backup   func(backupDir string) ([]string, error)
	validate func(backupDir string, files []string) error
	restore  func(backupDir string, files []string) error
}

// linuxAddonDataHandlers lists the addons whose backup and restore are
// implemented natively on Linux hosts, keyed by their 'k2s addons' name.
var linuxAddonDataHandlers = map[string]linuxAddonDataHandler{
	"registry": {backup: backupRegistry, validate: validateRegistryBackup, restore: restoreRegistry},
	"ingress nginx": {
		backup: func(backupDir string) ([]string, error) {
			return backupKubeResources(backupDir, "ingress-nginx", []kubeResourceBackup{
				{kind: "configmap", name: "ingress-nginx-controller", file: "ingress-nginx-controller-configmap.yaml"},
				{kind: "ingress", name: "nginx-cluster-local", file: "nginx-cluster-local-ingress.yaml", optional: true},
			})
		},
		restore: applyBackupFiles,
	},
	"ingress traefik": {
		backup: func(backupDir string) ([]string, error) {
			return backupKubeResources(backupDir, "ingress-traefik", []kubeResourceBackup{
				{kind: "ingress", name: "traefik-cluster-local", file: "traefik-cluster-local-ingress.yaml"},
			})
		},
		restore: applyBackupFiles,
	},
}

func (p *linuxAddonProvider) Backup(cfg AddonBackupConfig) error {
	name := addonCmdName(cfg.AddonName, cfg.Implementation)
	handler, err := linuxAddonDataHandlerFor("addons backup", name)
	if err != nil {
		return err
	}

	implementation := configImplementation(cfg.AddonName, cfg.Implementation)
	if !p.isAddonEnabledInConfig(cfg.AddonName, implementation) {
		return fmt.Errorf("addon '%s' is not enabled; enable it before running backup", name)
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
	if err := rejectInfraNodeSelector(nil, map[string]string{"InfraNodeSelector": cfg.InfraNodeSelector}); err != nil {
		return err
	}

	// Validate the backup before enabling anything, so a broken archive leaves the cluster untouched.
	files, err := readAddonBackupFiles(cfg.BackupDir)
	if err != nil {
		return err
	}
	if handler.validate != nil && len(files) > 0 {
		if err := handler.validate(cfg.BackupDir, files); err != nil {
			return err
		}
	}

	if err := p.Enable(AddonEnableConfig{
		Name:           cfg.AddonName,
		Implementation: configImplementation(cfg.AddonName, cfg.Implementation),
		ShowOutput:     cfg.ShowOutput,
	}); err != nil {
		return fmt.Errorf("enabling addon '%s' for restore failed: %w", name, err)
	}

	if len(files) == 0 {
		slog.Info("[AddonRestore] Backup contains no files; addon was only re-enabled", "name", name)
		return nil
	}

	slog.Info("[AddonRestore] Restoring addon data", "name", name)
	if err := handler.restore(cfg.BackupDir, files); err != nil {
		return fmt.Errorf("restore of addon '%s' failed: %w", name, err)
	}
	slog.Info("[AddonRestore] Restore completed", "name", name)
	return nil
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
	data, err := os.ReadFile(filepath.Join(backupDir, addonBackupManifestFileName))
	if err != nil {
		return nil, fmt.Errorf("reading %s failed: %w", addonBackupManifestFileName, err)
	}
	var manifest struct {
		Files []string `json:"files"`
	}
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}), &manifest); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", addonBackupManifestFileName, err)
	}
	for _, file := range manifest.Files {
		if file == "" || file != filepath.Base(file) || file == "." || file == ".." {
			return nil, fmt.Errorf("invalid %s: file entry '%s' is not a plain file name", addonBackupManifestFileName, file)
		}
		info, err := os.Lstat(filepath.Join(backupDir, file))
		if err != nil {
			return nil, fmt.Errorf("backup file '%s' not found: %w", file, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("invalid %s: file entry '%s' is not a regular file", addonBackupManifestFileName, file)
		}
	}
	return manifest.Files, nil
}

// kubeResourceBackup describes a Kubernetes object exported as YAML.
type kubeResourceBackup struct {
	kind     string
	name     string
	file     string
	optional bool // a missing object is skipped instead of failing the backup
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
	for _, file := range files {
		path := filepath.Join(backupDir, file)
		_, err := linuxAddonCommandOutput("kubectl", "apply", "-f", path)
		if err == nil {
			continue
		}
		if !kubectlConflictPattern.MatchString(err.Error()) {
			return fmt.Errorf("applying '%s' failed: %w", file, err)
		}
		slog.Info("[AddonRestore] Conflict while applying backup file; replacing object", "file", file)
		if _, err := linuxAddonCommandOutput("kubectl", "replace", "--force", "-f", path); err != nil {
			return fmt.Errorf("applying '%s' failed with a conflict and replacing it failed too: %w", file, err)
		}
	}
	return nil
}

func backupRegistry(backupDir string) (files []string, resultErr error) {
	repositoryDir := filepath.Join(linuxRegistryDataDir, "repository")
	if info, err := os.Stat(repositoryDir); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("registry repository directory '%s' not found", repositoryDir)
	}

	replicas, err := quiesceRegistryForBackup()
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := restoreRegistryReplicas(replicas); err != nil {
			resultErr = errors.Join(resultErr,
				fmt.Errorf("restoring registry replica count to %d failed: %w", replicas, err))
		}
	}()

	// Same archive layout as the Windows backup ('repository/...' relative to the data directory).
	archivePath := filepath.Join(backupDir, registryRepositoryArchive)
	if _, err := linuxAddonCommandOutput("sudo", "tar", "-czf", archivePath, "-C", linuxRegistryDataDir, "repository"); err != nil {
		return nil, fmt.Errorf("archiving '%s' failed: %w", repositoryDir, err)
	}
	files = []string{registryRepositoryArchive}

	out, err := linuxAddonCommandOutput("kubectl", "get", "configmap", registryConfigMapName, "-n", registryNamespace, "-o", "json")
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

func quiesceRegistryForBackup() (int, error) {
	out, err := linuxAddonCommandOutput("kubectl", "get", "statefulset", registryStatefulSet,
		"-n", registryNamespace, "-o", "jsonpath={.spec.replicas}")
	if err != nil {
		return 0, fmt.Errorf("reading StatefulSet '%s' replica count failed: %w", registryStatefulSet, err)
	}
	replicas, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || replicas < 0 {
		return 0, fmt.Errorf("reading StatefulSet '%s' replica count returned invalid value %q", registryStatefulSet, strings.TrimSpace(string(out)))
	}

	slog.Info("[AddonBackup] Scaling registry StatefulSet to 0")
	if _, err := linuxAddonCommandOutput("kubectl", "scale", "statefulset", registryStatefulSet,
		"-n", registryNamespace, "--replicas=0"); err != nil {
		scaleErr := fmt.Errorf("scaling down StatefulSet '%s' failed: %w", registryStatefulSet, err)
		if restoreErr := restoreRegistryReplicas(replicas); restoreErr != nil {
			return 0, errors.Join(scaleErr,
				fmt.Errorf("restoring registry replica count to %d failed: %w", replicas, restoreErr))
		}
		return 0, scaleErr
	}
	if !waitForNoRegistryPods() {
		waitErr := fmt.Errorf("registry pods did not terminate within %s; backup was not created", registryPodsTerminationTimeout)
		if restoreErr := restoreRegistryReplicas(replicas); restoreErr != nil {
			return 0, errors.Join(waitErr,
				fmt.Errorf("restoring registry replica count to %d failed: %w", replicas, restoreErr))
		}
		return 0, waitErr
	}
	return replicas, nil
}

func restoreRegistryReplicas(replicas int) error {
	if _, err := linuxAddonCommandOutput("kubectl", "scale", "statefulset", registryStatefulSet,
		"-n", registryNamespace, fmt.Sprintf("--replicas=%d", replicas)); err != nil {
		return fmt.Errorf("scaling StatefulSet '%s' to %d failed: %w", registryStatefulSet, replicas, err)
	}
	if replicas == 0 {
		return nil
	}
	if _, err := linuxAddonCommandOutput("kubectl", "rollout", "status", "statefulset", registryStatefulSet,
		"-n", registryNamespace, "--timeout=300s"); err != nil {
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
	return validateRepositoryArchive(filepath.Join(backupDir, registryRepositoryArchive))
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
	archivePath := filepath.Join(backupDir, registryRepositoryArchive)
	repositoryDir := filepath.Join(linuxRegistryDataDir, "repository")

	slog.Info("[AddonRestore] Scaling registry StatefulSet to 0")
	if _, err := linuxAddonCommandOutput("kubectl", "scale", "statefulset", registryStatefulSet, "-n", registryNamespace, "--replicas=0"); err != nil {
		return fmt.Errorf("scaling down StatefulSet '%s' failed: %w", registryStatefulSet, err)
	}
	if !waitForNoRegistryPods() {
		// Do not touch the data directory while a pod may still write to it.
		scaleUpRegistryAfterFailure()
		return fmt.Errorf("registry pods did not terminate within %s; registry data was left unchanged", registryPodsTerminationTimeout)
	}

	slog.Info("[AddonRestore] Restoring registry repository", "dir", repositoryDir)
	if err := replaceRegistryRepository(archivePath, repositoryDir); err != nil {
		// The previous repository is still in place, so the registry can serve it again.
		scaleUpRegistryAfterFailure()
		return err
	}

	// Older Windows backups may carry the ConfigMap as YAML.
	for _, configFile := range []string{registryConfigBackupFile, "registry-config.yaml"} {
		if !slices.Contains(files, configFile) {
			continue
		}
		slog.Info("[AddonRestore] Restoring ConfigMap 'registry-config'", "file", configFile)
		if _, err := linuxAddonCommandOutput("kubectl", "apply", "--server-side", "--force-conflicts",
			"--field-manager=k2s-addon-restore", "-f", filepath.Join(backupDir, configFile)); err != nil {
			slog.Warn("[AddonRestore] Restoring ConfigMap 'registry-config' failed; keeping the current configuration", "error", err)
		}
		break
	}

	if _, err := linuxAddonCommandOutput("kubectl", "scale", "statefulset", registryStatefulSet, "-n", registryNamespace, "--replicas=1"); err != nil {
		return fmt.Errorf("scaling up StatefulSet '%s' failed: %w", registryStatefulSet, err)
	}
	if _, err := linuxAddonCommandOutput("kubectl", "rollout", "status", "statefulset", registryStatefulSet, "-n", registryNamespace, "--timeout=300s"); err != nil {
		return fmt.Errorf("registry did not become ready in time: %w", err)
	}
	return nil
}

// scaleUpRegistryAfterFailure brings the registry back after a failed restore
// step, so that the addon stays usable and the restore can be retried.
func scaleUpRegistryAfterFailure() {
	if _, err := linuxAddonCommandOutput("kubectl", "scale", "statefulset", registryStatefulSet, "-n", registryNamespace, "--replicas=1"); err != nil {
		slog.Warn("[AddonRestore] Scaling registry StatefulSet back up failed", "error", err)
	}
}

// replaceRegistryRepository extracts the archive next to the live repository
// and swaps the two directories, so a failed extraction (for example when the
// disk is full) leaves the existing repository untouched.
func replaceRegistryRepository(archivePath, repositoryDir string) error {
	stagingDir := filepath.Join(linuxRegistryDataDir, registryRestoreStagingDir)
	previousDir := filepath.Join(linuxRegistryDataDir, registryRestorePreviousDir)
	cleanup := func() {
		if _, err := linuxAddonCommandOutput("sudo", "rm", "-rf", stagingDir, previousDir); err != nil {
			slog.Warn("[AddonRestore] Removing temporary restore directories failed", "error", err)
		}
	}

	// A leftover previous repository can be the only copy of the original images
	// after an interrupted or failed swap, so never delete it automatically.
	if _, err := linuxAddonCommandOutput("sudo", "test", "-e", previousDir); err == nil {
		return fmt.Errorf("a previous repository from an earlier restore exists in '%s'; recover it as '%s' or remove it before restoring again", previousDir, repositoryDir)
	}
	if _, err := linuxAddonCommandOutput("sudo", "rm", "-rf", stagingDir); err != nil {
		return fmt.Errorf("removing stale restore directory failed: %w", err)
	}
	if _, err := linuxAddonCommandOutput("sudo", "mkdir", "-p", stagingDir); err != nil {
		return fmt.Errorf("creating '%s' failed: %w", stagingDir, err)
	}
	if _, err := linuxAddonCommandOutput("sudo", "tar", "-xzf", archivePath, "-C", stagingDir); err != nil {
		cleanup()
		return fmt.Errorf("extracting '%s' failed: %w", registryRepositoryArchive, err)
	}
	if _, err := linuxAddonCommandOutput("sudo", "mkdir", "-p", repositoryDir); err != nil {
		cleanup()
		return fmt.Errorf("creating '%s' failed: %w", repositoryDir, err)
	}
	if _, err := linuxAddonCommandOutput("sudo", "mv", repositoryDir, previousDir); err != nil {
		cleanup()
		return fmt.Errorf("moving '%s' aside failed: %w", repositoryDir, err)
	}
	if _, err := linuxAddonCommandOutput("sudo", "mv", filepath.Join(stagingDir, "repository"), repositoryDir); err != nil {
		if _, rollbackErr := linuxAddonCommandOutput("sudo", "mv", previousDir, repositoryDir); rollbackErr != nil {
			return fmt.Errorf("replacing '%s' failed: %w (rolling back failed, previous data is in '%s': %v)", repositoryDir, err, previousDir, rollbackErr)
		}
		cleanup()
		return fmt.Errorf("replacing '%s' failed: %w", repositoryDir, err)
	}
	cleanup()
	return nil
}

func waitForNoRegistryPods() bool {
	deadline := time.Now().Add(registryPodsTerminationTimeout)
	for {
		// Bound every request by the remaining time, so an unresponsive API server cannot outlast the deadline.
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false
		}
		requestTimeout := fmt.Sprintf("--request-timeout=%ds", int((remaining+time.Second-1)/time.Second))
		out, err := linuxAddonCommandOutput("kubectl", "get", "pods", "-n", registryNamespace, "-l", "app=registry", "-o", "name", requestTimeout)
		if err == nil && strings.TrimSpace(string(out)) == "" {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(min(registryPodsPollInterval, time.Until(deadline)))
	}
}

// isKubectlNotFound reports whether kubectl failed because the object does not
// exist ("Error from server (NotFound): ...").
func isKubectlNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "(NotFound)")
}
