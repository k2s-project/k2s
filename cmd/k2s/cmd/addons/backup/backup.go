// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package backup

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	ac "github.com/k2s-project/k2s/cmd/k2s/cmd/addons/common"
	"github.com/k2s-project/k2s/cmd/k2s/cmd/common"
	"github.com/k2s-project/k2s/cmd/k2s/utils"
	cconfig "github.com/k2s-project/k2s/internal/contracts/config"
	"github.com/k2s-project/k2s/internal/core/addons"
	"github.com/k2s-project/k2s/internal/core/config"
	"github.com/k2s-project/k2s/internal/definitions"
	k2sos "github.com/k2s-project/k2s/internal/os"
	"github.com/k2s-project/k2s/internal/provider"
	"github.com/spf13/cobra"
)

const (
	fileFlagName      = "file"
	fileFlagShorthand = "f"
)

type backupManifest struct {
	K2sVersion     string   `json:"k2sVersion"`
	Files          []string `json:"files"`
	Addon          string   `json:"addon"`
	Implementation string   `json:"implementation,omitempty"`
	CreatedAt      string   `json:"createdAt,omitempty"`
}

var backupExample = `
  # Backup addon "registry"
    k2s addons backup registry -f registry-backup.zip

  # Backup addon "ingress nginx"
    k2s addons backup "ingress nginx" -f ingress-nginx-backup.zip

  # Backup addon "ingress nginx" to default backup folder
    k2s addons backup "ingress nginx"
`

func NewCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "backup ADDON [IMPLEMENTATION]",
		Short:   "Backup addon data",
		Example: backupExample,
		Args:    cobra.RangeArgs(1, 2),
		RunE:    runBackup,
	}

	cmd.Flags().StringP(fileFlagName, fileFlagShorthand, "", "Output zip file path")
	cmd.Flags().SortFlags = false
	cmd.Flags().PrintDefaults()

	return cmd
}

func runBackup(cmd *cobra.Command, args []string) error {
	cmdSession := common.StartCmdSession(cmd.CommandPath())

	allAddons, addon, impl, err := loadAddonAndImpl(args)
	if err != nil {
		return err
	}
	ac.LogAddons(allAddons)

	psScriptPath := filepath.Join(impl.Directory, "Backup.ps1")
	if !k2sos.PathExists(psScriptPath) {
		slog.Info("No Backup.ps1 found for addon; nothing to backup", "addon", addon.Metadata.Name, "implementation", impl.Name)
		cmdSession.Finish()
		return nil
	}

	if err := ensureK8sContext(cmd); err != nil {
		return err
	}

	zipPath, err := cmd.Flags().GetString(fileFlagName)
	if err != nil {
		return err
	}
	zipPath, err = defaultZipPathIfEmpty(zipPath, impl.AddonsCmdName)
	if err != nil {
		return err
	}

	stagingDir, cleanup, err := createStagingDir("k2s-addon-backup-*")
	if err != nil {
		return err
	}
	defer cleanup()

	outputFlag, err := parseOutputFlag(cmd)
	if err != nil {
		return err
	}

	context := cmd.Context().Value(common.ContextKeyCmdContext).(*common.CmdContext)
	if err := context.Providers().Addon.Backup(provider.AddonBackupConfig{
		AddonName:      addon.Metadata.Name,
		Implementation: impl.Name,
		AddonDirectory: impl.Directory,
		BackupDir:      stagingDir,
		ShowOutput:     outputFlag,
	}); err != nil {
		return err
	}
	configPath := filepath.Join(context.Config().Host().K2sSetupConfigDir(), definitions.K2sRuntimeConfigFileName)
	if err := addPlacementMetadata(filepath.Join(stagingDir, "backup.json"), configPath, addon.Metadata.Name, impl.Name); err != nil {
		return err
	}

	manifest, err := readAndValidateManifest(filepath.Join(stagingDir, "backup.json"))
	if err != nil {
		return err
	}
	if len(manifest.Files) == 0 {
		slog.Info("Addon backup contains no files; creating metadata-only backup zip", "addon", addon.Metadata.Name, "implementation", impl.Name)
	}

	if err := createZipFromDir(stagingDir, zipPath); err != nil {
		return err
	}

	slog.Info("Addon backup created", "addon", addon.Metadata.Name, "implementation", impl.Name, "file", zipPath)
	cmdSession.Finish()
	return nil
}

func addPlacementMetadata(manifestPath, configPath, addonName, implementation string) error {
	// Best effort: a missing or unreadable runtime config must not fail a backup.
	configData, err := os.ReadFile(configPath)
	if err != nil {
		slog.Warn("Skipping addon placement metadata; runtime config unreadable", "path", configPath, "error", err)
		return nil
	}
	var config struct {
		EnabledAddons []struct {
			Name              string
			Implementation    string
			InfraNodeSelector string
			StorageNode       string
			Ingress           string
			OmitGrafana       *bool
			OmitOpensearch    *bool
			OmitCertMgr       *bool
		}
	}
	if err := json.Unmarshal(bytes.TrimPrefix(configData, []byte{0xEF, 0xBB, 0xBF}), &config); err != nil {
		slog.Warn("Skipping addon placement metadata; runtime config invalid", "path", configPath, "error", err)
		return nil
	}
	var owner *struct {
		Name              string
		Implementation    string
		InfraNodeSelector string
		StorageNode       string
		Ingress           string
		OmitGrafana       *bool
		OmitOpensearch    *bool
		OmitCertMgr       *bool
	}
	for i := range config.EnabledAddons {
		if config.EnabledAddons[i].Name == addonName && config.EnabledAddons[i].Implementation == implementation {
			owner = &config.EnabledAddons[i]
			break
		}
	}
	if owner == nil && addonName == implementation {
		for i := range config.EnabledAddons {
			if config.EnabledAddons[i].Name == addonName && config.EnabledAddons[i].Implementation == "" {
				owner = &config.EnabledAddons[i]
				break
			}
		}
	}
	if owner == nil || owner.InfraNodeSelector == "" && owner.StorageNode == "" && owner.Ingress == "" &&
		owner.OmitGrafana == nil && owner.OmitOpensearch == nil && owner.OmitCertMgr == nil {
		return nil
	}
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return err
	}
	var manifest map[string]json.RawMessage
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}), &manifest); err != nil {
		return err
	}
	if manifest == nil {
		return errors.New("invalid backup.json: expected an object")
	}
	if owner.InfraNodeSelector != "" {
		if err := setManifestField(manifest, "infraNodeSelector", owner.InfraNodeSelector); err != nil {
			return err
		}
	}
	if owner.StorageNode != "" {
		if err := setManifestField(manifest, "storageNode", owner.StorageNode); err != nil {
			return err
		}
	}
	if owner.Ingress != "" {
		if err := setManifestField(manifest, "ingress", owner.Ingress); err != nil {
			return err
		}
	}
	if owner.OmitGrafana != nil {
		if err := setManifestField(manifest, "omitGrafana", *owner.OmitGrafana); err != nil {
			return err
		}
	}
	if owner.OmitOpensearch != nil {
		if err := setManifestField(manifest, "omitOpensearch", *owner.OmitOpensearch); err != nil {
			return err
		}
	}
	if owner.OmitCertMgr != nil {
		if err := setManifestField(manifest, "omitCertMgr", *owner.OmitCertMgr); err != nil {
			return err
		}
	}
	data, err = json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(manifestPath, data, 0o600)
}

func setManifestField(manifest map[string]json.RawMessage, key string, value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	manifest[key] = encoded
	return nil
}

func loadAddonAndImpl(args []string) (allAddons addons.Addons, addon addons.Addon, impl addons.Implementation, err error) {
	allAddons, err = addons.LoadAddons(utils.InstallDir())
	if err != nil {
		return nil, addon, impl, err
	}

	addon, impl, err = ac.FindImplementation(allAddons, args)
	if err != nil {
		return allAddons, addon, impl, err
	}
	return allAddons, addon, impl, nil
}

func ensureK8sContext(cmd *cobra.Command) error {
	context := cmd.Context().Value(common.ContextKeyCmdContext).(*common.CmdContext)
	runtimeConfig, err := config.ReadRuntimeConfig(context.Config().Host().K2sSetupConfigDir())
	if err != nil {
		if errors.Is(err, cconfig.ErrSystemInCorruptedState) {
			return common.CreateSystemInCorruptedStateCmdFailure()
		}
		if errors.Is(err, cconfig.ErrSystemNotInstalled) {
			return common.CreateSystemNotInstalledCmdFailure()
		}
		return err
	}

	return context.EnsureK2sK8sContext(runtimeConfig.ClusterConfig().Name())
}

func createStagingDir(pattern string) (dir string, cleanup func(), err error) {
	parent, err := ac.EnsureAddonStagingDir()
	if err != nil {
		return "", nil, err
	}
	return createStagingDirIn(parent, pattern)
}

func createStagingDirIn(parent, pattern string) (dir string, cleanup func(), err error) {
	if parent != "" {
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return "", nil, fmt.Errorf("failed to create staging directory parent: %w", err)
		}
	}
	dir, err = os.MkdirTemp(parent, pattern)
	if err != nil {
		return "", nil, fmt.Errorf("failed to create temp dir: %w", err)
	}
	return dir, func() { _ = os.RemoveAll(dir) }, nil
}

func parseOutputFlag(cmd *cobra.Command) (bool, error) {
	return strconv.ParseBool(cmd.Flags().Lookup(common.OutputFlagName).Value.String())
}

func readAndValidateManifest(manifestPath string) (backupManifest, error) {
	manifestData, err := os.ReadFile(manifestPath)
	if err != nil {
		return backupManifest{}, fmt.Errorf("backup script did not create required backup.json: %w", err)
	}

	manifestData = bytes.TrimPrefix(manifestData, []byte{0xEF, 0xBB, 0xBF})

	var manifest backupManifest
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		return backupManifest{}, fmt.Errorf("invalid backup.json: %w", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(manifestData, &raw); err != nil {
		return backupManifest{}, fmt.Errorf("invalid backup.json: %w", err)
	}
	if strings.TrimSpace(manifest.K2sVersion) == "" {
		return backupManifest{}, errors.New("invalid backup.json: missing 'k2sVersion'")
	}
	if _, ok := raw["files"]; !ok {
		return backupManifest{}, errors.New("invalid backup.json: missing 'files'")
	}
	return manifest, nil
}

func defaultZipPathIfEmpty(zipPath string, addonsCmdName string) (string, error) {
	zipPath = strings.TrimSpace(zipPath)
	if zipPath == "" {
		wd, err := ac.EnsureDefaultBackupDir()
		if err != nil {
			return "", err
		}
		safe := strings.NewReplacer(" ", "_", "\\", "_", "/", "_").Replace(addonsCmdName)
		zipPath = filepath.Join(wd, fmt.Sprintf("%s_backup_%s_%s.zip", safe, time.Now().Format("20060102_150405"), rand.Text()))
	}
	if !strings.HasSuffix(strings.ToLower(zipPath), ".zip") {
		zipPath += ".zip"
	}
	return zipPath, nil
}

func createZipFromDir(sourceDir, zipPath string) error {
	outputDir := filepath.Dir(zipPath)
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return fmt.Errorf("failed to create output directory: %w", err)
	}
	output, err := os.OpenRoot(outputDir)
	if err != nil {
		return fmt.Errorf("failed to open output directory: %w", err)
	}
	defer output.Close()

	// Write to a new owner-only file and replace the destination directory entry
	// only after the zip is complete. Never open the existing destination.
	tempName := ".k2s-backup-" + rand.Text() + ".tmp"
	zipFile, err := output.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("failed to create temporary zip file: %w", err)
	}
	closed := false
	published := false
	defer func() {
		if !closed {
			_ = zipFile.Close()
		}
		if !published {
			_ = output.Remove(tempName)
		}
	}()

	zipWriter := zip.NewWriter(zipFile)
	if err := filepath.WalkDir(sourceDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		return addFileToZip(zipWriter, sourceDir, path, d)
	}); err != nil {
		return err
	}
	if err := zipWriter.Close(); err != nil {
		return fmt.Errorf("failed to finalize zip archive: %w", err)
	}
	err = zipFile.Close()
	closed = true
	if err != nil {
		return fmt.Errorf("failed to close zip file: %w", err)
	}
	if err := output.Rename(tempName, filepath.Base(zipPath)); err != nil {
		return fmt.Errorf("failed to publish zip file: %w", err)
	}
	published = true
	return nil
}

func addFileToZip(zipWriter *zip.Writer, sourceDir string, filePath string, d fs.DirEntry) error {
	rel, err := filepath.Rel(sourceDir, filePath)
	if err != nil {
		return err
	}
	rel = filepath.ToSlash(rel)

	info, err := d.Info()
	if err != nil {
		return err
	}

	header, err := zip.FileInfoHeader(info)
	if err != nil {
		return err
	}
	header.Name = rel
	header.Method = zip.Deflate

	writer, err := zipWriter.CreateHeader(header)
	if err != nil {
		return err
	}

	file, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer file.Close()

	_, err = io.Copy(writer, file)
	return err
}
