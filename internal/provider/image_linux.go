// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/k2s-project/k2s/internal/core/config"
	"github.com/k2s-project/k2s/internal/definitions"
	"github.com/k2s-project/k2s/internal/host"
	kJson "github.com/k2s-project/k2s/internal/json"
	"github.com/k2s-project/k2s/internal/output"
	"github.com/k2s-project/k2s/internal/providers/bash"
)

const (
	// linuxRuntimeEnvVar tells a script the container runtime of the cluster, see lib/modules/linux/node/runtime.sh.
	linuxRuntimeEnvVar             = "K2S_LINUX_RUNTIME"
	defaultLinuxRegistriesDir      = "/etc/containers/registries.conf.d"
	defaultContainerdRegistriesDir = "/etc/containerd/certs.d"
	defaultContainerdConfigFile    = "/etc/containerd/config.toml"
	defaultBuildKitConfigFile      = "/etc/buildkit/buildkitd.toml"
	defaultContainersAuthDir       = "/root/.config/containers"
	defaultContainersAuthFile      = "/root/.config/containers/auth.json"
	fallbackDefaultRegistry        = "ghcr.io/k2s-project"
)

var containerdRegistryNameRegex = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?(:[0-9]{1,5})?$`)

type linuxImageProvider struct {
	installDir string
	configDir  string
	stdWriter  output.StreamWriter
	winWorker  *winWorkerClient

	// Optional hooks for unit testing; nil uses production defaults.
	localRunner             cmdRunner
	runScriptFn             func(script string, showOutput bool, args ...string) error
	linuxImagesFn           func(nodeName string) ([]ContainerImage, error)
	httpClient              *http.Client
	registriesDir           string
	containerdRegistriesDir string
	authFilePath            string
	clusterActiveFn   func(ctx context.Context) bool
	stdinReader       io.Reader
	confirmFn         func(prompt string) bool
	vmBootTimeout     time.Duration
	vmPollInterval    time.Duration
	vmShutdownTimeout time.Duration
}

func newLinuxImageProvider(cfg ProviderConfig) *linuxImageProvider {
	return &linuxImageProvider{
		installDir: cfg.InstallDir,
		configDir:  cfg.ConfigDir,
		stdWriter:  cfg.StdWriter,
		winWorker:  newWinWorkerClient(cfg.InstallDir, cfg.ConfigDir, cfg.StdWriter),
	}
}

func (p *linuxImageProvider) worker() *winWorkerClient {
	if p.winWorker == nil {
		p.winWorker = newWinWorkerClient(p.installDir, p.configDir, p.stdWriter)
	}
	return p.winWorker
}

func (p *linuxImageProvider) effectiveLocalRunner() cmdRunner {
	if p.localRunner != nil {
		return p.localRunner
	}
	return &execCmdRunner{}
}

func (p *linuxImageProvider) effectiveHTTPClient(timeout time.Duration) *http.Client {
	if p.httpClient != nil {
		return p.httpClient
	}
	return &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
		Timeout: timeout,
	}
}

func (p *linuxImageProvider) effectiveRegistriesDir() string {
	if p.registriesDir != "" {
		return p.registriesDir
	}
	return defaultLinuxRegistriesDir
}

func (p *linuxImageProvider) effectiveContainerdRegistriesDir() string {
	if p.containerdRegistriesDir != "" {
		return p.containerdRegistriesDir
	}
	return defaultContainerdRegistriesDir
}

func (p *linuxImageProvider) effectiveAuthFilePath() string {
	if p.authFilePath != "" {
		return p.authFilePath
	}
	return defaultContainersAuthFile
}

type capturingStreamWriter struct {
	delegate output.StreamWriter
	buf      bytes.Buffer
}

func (w *capturingStreamWriter) WriteStdOut(message string) {
	w.buf.WriteString(message)
	w.buf.WriteByte('\n')
	if w.delegate != nil {
		w.delegate.WriteStdOut(message)
	}
}

func (w *capturingStreamWriter) WriteStdErr(message string) {
	w.buf.WriteString(message)
	w.buf.WriteByte('\n')
	if w.delegate != nil {
		w.delegate.WriteStdErr(message)
	}
}

func (w *capturingStreamWriter) Flush() {
	if w.delegate != nil {
		w.delegate.Flush()
	}
}

func (p *linuxImageProvider) runScript(script string, showOutput bool, args ...string) error {
	if p.runScriptFn != nil {
		return p.runScriptFn(script, showOutput, args...)
	}
	capture := &capturingStreamWriter{delegate: p.stdWriter}
	err := bash.NewScript(script).
		WithArgs(args...).
		WithEnv(linuxRuntimeEnvVar, linuxContainerRuntime(p.configDir)).
		WithShowLogs(showOutput).
		WithStdWriter(capture).
		Exec()
	if err != nil {
		out := strings.TrimSpace(capture.buf.String())
		if out != "" {
			return fmt.Errorf("%w: %s", err, out)
		}
		return err
	}
	return nil
}

func (p *linuxImageProvider) runLocalCmd(ctx context.Context, showOutput bool, name string, args ...string) (string, error) {
	var stdoutBuf, stderrBuf bytes.Buffer
	var stdoutW io.Writer = &stdoutBuf
	var stderrW io.Writer = &stderrBuf
	if showOutput {
		stdoutW = io.MultiWriter(&stdoutBuf, os.Stdout)
		stderrW = io.MultiWriter(&stderrBuf, os.Stderr)
	}
	err := p.effectiveLocalRunner().Run(ctx, name, args, stdoutW, stderrW)
	out := strings.TrimSpace(stdoutBuf.String())
	if err != nil {
		errOut := strings.TrimSpace(stderrBuf.String())
		if errOut != "" {
			return out, fmt.Errorf("%s failed: %w: %s", name, err, errOut)
		}
		if out != "" {
			return out, fmt.Errorf("%s failed: %w: %s", name, err, out)
		}
		return out, fmt.Errorf("%s failed: %w", name, err)
	}
	return out, nil
}

// linuxContainerRuntime returns the container runtime of the Linux nodes from the setup of the cluster.
// A setup without a recorded runtime predates the runtime selection and runs CRI-O.
func linuxContainerRuntime(configDir string) string {
	if configDir == "" {
		configDir = host.K2sConfigDir()
	}
	cfgMap, err := kJson.FromFile[map[string]any](filepath.Join(configDir, definitions.K2sRuntimeConfigFileName))
	if err == nil {
		if runtime, ok := (*cfgMap)["LinuxContainerRuntime"].(string); ok && runtime != "" {
			return runtime
		}
	}
	return definitions.LegacyLinuxRuntime
}

func (p *linuxImageProvider) usesContainerd() bool {
	return linuxContainerRuntime(p.configDir) == definitions.LinuxRuntimeContainerd
}

// linuxRuntimeService returns the systemd service of the container runtime of the cluster.
func linuxRuntimeService(configDir string) string {
	if linuxContainerRuntime(configDir) == definitions.LinuxRuntimeContainerd {
		return "containerd"
	}
	return "crio"
}

// linuxRuntimeCRIEndpoint returns the CRI socket of the container runtime of the cluster.
func linuxRuntimeCRIEndpoint(configDir string) string {
	if linuxContainerRuntime(configDir) == definitions.LinuxRuntimeContainerd {
		return linuxContainerdCRIEndpoint
	}
	return linuxCRIEndpoint
}

func (p *linuxImageProvider) linuxRuntimeServiceName() string {
	return linuxRuntimeService(p.configDir)
}

// usesBuildah reports whether Buildah works on the image store of this node. That is the store of
// CRI-O; a containerd node can carry Buildah as well, but does not use that store.
func (p *linuxImageProvider) usesBuildah() bool {
	if p.usesContainerd() {
		return false
	}
	_, err := exec.LookPath("buildah")
	return err == nil
}

func (p *linuxImageProvider) scriptPath(script string) string {
	return filepath.Join(p.installDir, "lib", "scripts", "linux", "debian", "host", "image", script)
}

func (p *linuxImageProvider) List(cfg ImageListConfig) (*ImageListResult, error) {
	ctx := context.Background()
	slog.Debug("[Image] Listing images (Linux)", "nodes", cfg.Nodes, "includeK8s", cfg.IncludeK8sImages)

	target, err := p.worker().resolveNodeTarget(ctx, splitNodeSelector(cfg.Nodes), false, true)
	if err != nil {
		return nil, err
	}

	explicitNodes := strings.TrimSpace(cfg.Nodes) != ""
	baseline := p.loadK8sBaselineImages()
	result := &ImageListResult{}

	var errs []error
	var succeededCount int

	for _, node := range targetLinuxNodes(target) {
		var linuxImages []ContainerImage
		var lErr error
		if node.IsLocal {
			linuxImages, lErr = p.getLinuxImages(node.Name)
		} else {
			linuxImages, lErr = p.listRemoteLinuxImages(ctx, node)
		}
		if lErr != nil {
			nodeErr := fmt.Errorf("listing Linux node %q images: %w", node.Name, lErr)
			if explicitNodes {
				return nil, nodeErr
			}
			errs = append(errs, nodeErr)
			slog.Warn("[Image] Could not list Linux node images", "node", node.Name, "error", lErr)
			continue
		}
		succeededCount++
		defaultRegistry := p.effectiveDefaultRegistry()
		for _, img := range linuxImages {
			if img.Node == "" {
				img.Node = node.Name
			}
			if !cfg.IncludeK8sImages && isK8sBaselineImage(img.Repository, img.Tag, baseline, defaultRegistry) {
				continue
			}
			result.ContainerImages = append(result.ContainerImages, img)
		}
	}

	if target.IncludeWindows {
		winImages, err := p.listWindowsImages(ctx, target.WindowsNodeName)
		if err != nil {
			winErr := fmt.Errorf("listing Windows worker images: %w", err)
			if explicitNodes {
				return nil, winErr
			}
			errs = append(errs, winErr)
			slog.Warn("[Image] Could not list Windows worker images", "error", err)
		} else {
			succeededCount++
			defaultRegistry := p.effectiveDefaultRegistry()
			for _, img := range winImages {
				if img.Node == "" {
					img.Node = target.WindowsNodeName
				}
				if !cfg.IncludeK8sImages && (isK8sBaselineImage(img.Repository, img.Tag, baseline, defaultRegistry) || isWindowsPauseImage(img.Repository)) {
					continue
				}
				result.ContainerImages = append(result.ContainerImages, img)
			}
		}
	}

	if succeededCount == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	registryName, pushed := p.queryLocalRegistry(ctx, target.LinuxNodeName)
	if registryName != "" {
		result.ContainerRegistry = registryName
		result.PushedImages = pushed
	}

	return result, nil
}

func (p *linuxImageProvider) Pull(cfg ImagePullConfig) error {
	ctx := context.Background()
	requestedNodes := splitNodeSelector(cfg.Nodes)
	target, err := p.worker().resolveNodeTarget(ctx, requestedNodes, cfg.Windows, false)
	if err != nil {
		return err
	}

	for _, node := range targetLinuxNodes(target) {
		slog.Info("[Image] Pulling image on Linux node", "node", node.Name, "image", cfg.ImageName)
		var linuxErr error
		if node.IsLocal {
			linuxErr = p.pullLinuxImage(ctx, cfg)
		} else {
			linuxErr = p.pullRemoteLinuxImage(ctx, node, cfg)
		}
		if linuxErr != nil {
			// Auto-fallback to Windows worker on OS/platform mismatch when no explicit node or --windows was requested.
			if node.IsLocal && len(requestedNodes) == 0 && !cfg.Windows && !p.worker().isLinuxOnly() && isPlatformMismatchError(linuxErr) {
				slog.Info("[Image] Linux pull failed with platform mismatch; falling back to Windows worker", "image", cfg.ImageName, "error", linuxErr)
				return p.pullWindowsImage(ctx, cfg.ImageName, cfg.ShowOutput)
			}
			return linuxErr
		}
	}

	if target.IncludeWindows {
		slog.Info("[Image] Pulling image on Windows worker", "image", cfg.ImageName)
		if err := p.pullWindowsImage(ctx, cfg.ImageName, cfg.ShowOutput); err != nil {
			return err
		}
	}

	return nil
}

func (p *linuxImageProvider) pullLinuxImage(ctx context.Context, cfg ImagePullConfig) error {
	script := p.scriptPath("Pull-Image.sh")
	if _, err := os.Stat(script); err == nil {
		return p.runScript(script, cfg.ShowOutput, "-n", cfg.ImageName)
	}
	_, err := p.runLocalCmd(ctx, cfg.ShowOutput, "crictl", "pull", cfg.ImageName)
	return err
}

func (p *linuxImageProvider) Remove(cfg ImageRemoveConfig) error {
	if cfg.FromRegistry {
		return p.removeFromRegistry(cfg)
	}

	ctx := context.Background()
	target, err := p.worker().resolveNodeTarget(ctx, splitNodeSelector(cfg.Nodes), false, true)
	if err != nil {
		return err
	}

	linuxNodes := targetLinuxNodes(target)
	runLinuxNodes := linuxNodes
	runWindows := target.IncludeWindows

	if len(linuxNodes) > 1 || (len(linuxNodes) > 0 && target.IncludeWindows) {
		matchedLinux, onWin, err := p.locateImageOnClusterNodes(ctx, target, strings.TrimSpace(cfg.Nodes) != "", cfg.ImageId, cfg.ImageName)
		if err != nil {
			return err
		}
		if len(matchedLinux) > 0 || onWin {
			runLinuxNodes = matchedLinux
			runWindows = onWin
		} else {
			return fmt.Errorf("image not found on cluster nodes (id=%q, name=%q)", cfg.ImageId, cfg.ImageName)
		}
	}

	var errs []error
	for _, node := range runLinuxNodes {
		if node.IsLocal {
			if err := p.removeLinuxImage(ctx, cfg); err != nil {
				errs = append(errs, err)
			}
		} else {
			if err := p.removeRemoteLinuxImage(ctx, node, cfg); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if runWindows {
		if err := p.removeWindowsImage(ctx, cfg); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (p *linuxImageProvider) removeLinuxImage(ctx context.Context, cfg ImageRemoveConfig) error {
	ref := cfg.ImageId
	if ref == "" {
		ref = cfg.ImageName
	}
	slog.Info("[Image] Removing image on Linux node", "ref", ref)

	script := p.scriptPath("Remove-Image.sh")
	if _, err := os.Stat(script); err == nil {
		var args []string
		if cfg.ImageId != "" {
			args = append(args, "-i", cfg.ImageId)
		}
		if cfg.ImageName != "" {
			args = append(args, "-n", cfg.ImageName)
		}
		if cfg.Force {
			args = append(args, "--force")
		}
		return p.runScript(script, cfg.ShowOutput, args...)
	}

	if p.usesBuildah() {
		args := []string{"rmi"}
		if cfg.Force {
			args = append(args, "--force")
		}
		args = append(args, ref)
		if _, err := p.runLocalCmd(ctx, cfg.ShowOutput, "buildah", args...); err == nil {
			return nil
		}
		if !strings.HasPrefix(ref, "localhost/") {
			retryArgs := []string{"rmi"}
			if cfg.Force {
				retryArgs = append(retryArgs, "--force")
			}
			retryArgs = append(retryArgs, "localhost/"+ref)
			if _, err := p.runLocalCmd(ctx, cfg.ShowOutput, "buildah", retryArgs...); err == nil {
				return nil
			}
		}
	}

	if cfg.Force {
		selectors := []string{ref}
		if !strings.HasPrefix(ref, "localhost/") {
			selectors = append(selectors, "localhost/"+ref)
		}
		for _, sel := range selectors {
			out, err := p.runLocalCmd(ctx, false, "crictl", "ps", "-a", "-q", "--image", sel)
			if err == nil {
				for _, cid := range strings.Fields(out) {
					_, _ = p.runLocalCmd(ctx, false, "crictl", "stop", cid)
					_, _ = p.runLocalCmd(ctx, false, "crictl", "rm", cid)
				}
			}
		}
	}

	if _, err := p.runLocalCmd(ctx, cfg.ShowOutput, "crictl", "rmi", ref); err == nil {
		return nil
	} else if !strings.HasPrefix(ref, "localhost/") {
		if _, retryErr := p.runLocalCmd(ctx, cfg.ShowOutput, "crictl", "rmi", "localhost/"+ref); retryErr == nil {
			return nil
		}
		return err
	} else {
		return err
	}
}

func (p *linuxImageProvider) Build(cfg ImageBuildConfig) error {
	ctx := context.Background()
	if cfg.Windows {
		if p.worker().isLinuxOnly() {
			return errors.New("building Windows container images is not supported on a Linux-only installation")
		}
		slog.Info("[Image] Building Windows image on Windows worker", "name", cfg.ImageName, "input", cfg.InputFolder)
		return p.buildWindowsImage(ctx, cfg)
	}

	slog.Info("[Image] Building Linux image", "name", cfg.ImageName, "input", cfg.InputFolder)

	script := p.scriptPath("Build-Image.sh")
	if _, err := os.Stat(script); err == nil {
		args := []string{"-d", cfg.InputFolder}
		if cfg.Dockerfile != "" {
			args = append(args, "-f", cfg.Dockerfile)
		}
		if cfg.ImageName != "" {
			args = append(args, "-n", cfg.ImageName)
		}
		if cfg.ImageTag != "" {
			args = append(args, "-t", cfg.ImageTag)
		}
		if cfg.Push {
			args = append(args, "--push")
		}
		if len(cfg.BuildArgs) > 0 {
			keys := make([]string, 0, len(cfg.BuildArgs))
			for k := range cfg.BuildArgs {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				args = append(args, "--build-arg", k+"="+cfg.BuildArgs[k])
			}
		}
		return p.runScript(script, cfg.ShowOutput, args...)
	}

	args := []string{"bud", "--layers"}
	if cfg.Dockerfile != "" {
		args = append(args, "-f", cfg.Dockerfile)
	}
	name := cfg.ImageName
	if name != "" && cfg.ImageTag != "" {
		name = name + ":" + cfg.ImageTag
	}
	if name != "" {
		args = append(args, "-t", name)
	}
	for k, v := range cfg.BuildArgs {
		args = append(args, "--build-arg", k+"="+v)
	}
	args = append(args, cfg.InputFolder)

	if _, err := p.runLocalCmd(ctx, cfg.ShowOutput, "buildah", args...); err != nil {
		return fmt.Errorf("buildah build failed: %w", err)
	}

	if cfg.Push && name != "" {
		_, err := p.runLocalCmd(ctx, cfg.ShowOutput, "buildah", "push", name)
		return err
	}

	return nil
}

func (p *linuxImageProvider) Import(cfg ImageImportConfig) error {
	ctx := context.Background()
	target, err := p.worker().resolveNodeTarget(ctx, splitNodeSelector(cfg.Nodes), cfg.Windows, false)
	if err != nil {
		return err
	}

	for _, node := range targetLinuxNodes(target) {
		slog.Info("[Image] Importing image on Linux node", "node", node.Name, "tar", cfg.TarPath, "dir", cfg.DirPath)
		if node.IsLocal {
			if err := p.importLinuxImage(ctx, cfg); err != nil {
				return err
			}
		} else {
			if err := p.importRemoteLinuxImage(ctx, node, cfg); err != nil {
				return err
			}
		}
	}

	if target.IncludeWindows {
		slog.Info("[Image] Importing image on Windows worker", "tar", cfg.TarPath, "dir", cfg.DirPath)
		if err := p.importWindowsImages(ctx, cfg); err != nil {
			return err
		}
	}

	return nil
}

func (p *linuxImageProvider) importLinuxImage(ctx context.Context, cfg ImageImportConfig) error {
	script := p.scriptPath("Import-Image.sh")
	if _, err := os.Stat(script); err == nil {
		var args []string
		if cfg.TarPath != "" {
			args = append(args, "-t", cfg.TarPath)
		}
		if cfg.DirPath != "" {
			args = append(args, "-d", cfg.DirPath)
		}
		return p.runScript(script, cfg.ShowOutput, args...)
	}

	path := cfg.TarPath
	if path == "" {
		return errors.New("tar file path must be specified when Import-Image.sh is unavailable")
	}
	transport := "oci-archive:"
	if cfg.DockerArchive {
		transport = "docker-archive:"
	}
	_, err := p.runLocalCmd(ctx, cfg.ShowOutput, "buildah", "pull", transport+path)
	return err
}

func (p *linuxImageProvider) Export(cfg ImageExportConfig) error {
	ctx := context.Background()
	target, err := p.worker().resolveNodeTarget(ctx, splitNodeSelector(cfg.Nodes), false, true)
	if err != nil {
		return err
	}

	matchedLinux, onWindows, err := p.locateImageOnClusterNodes(ctx, target, strings.TrimSpace(cfg.Nodes) != "", cfg.ImageId, cfg.ImageName)
	if err != nil {
		return err
	}
	if len(matchedLinux) == 0 && !onWindows {
		return fmt.Errorf("image not found (id=%q, name=%q)", cfg.ImageId, cfg.ImageName)
	}

	totalMatches := len(matchedLinux)
	if onWindows {
		totalMatches++
	}

	for _, node := range matchedLinux {
		outPath := cfg.OutputPath
		if totalMatches > 1 {
			if len(matchedLinux) == 1 && onWindows {
				outPath = formatDualExportPath(cfg.OutputPath, "linux")
			} else {
				outPath = formatDualExportPath(cfg.OutputPath, node.Name)
			}
		}
		slog.Info("[Image] Exporting image from Linux node", "node", node.Name, "id", cfg.ImageId, "name", cfg.ImageName, "output", outPath)
		if node.IsLocal {
			if err := p.exportLinuxImage(ctx, cfg, outPath); err != nil {
				return err
			}
		} else {
			if err := p.exportRemoteLinuxImage(ctx, node, cfg, outPath); err != nil {
				return err
			}
		}
	}
	if onWindows {
		winOut := cfg.OutputPath
		if totalMatches > 1 {
			winOut = formatDualExportPath(cfg.OutputPath, "windows")
		}
		slog.Info("[Image] Exporting image from Windows worker", "id", cfg.ImageId, "name", cfg.ImageName, "output", winOut)
		if err := p.exportWindowsImage(ctx, cfg, winOut); err != nil {
			return err
		}
	}

	return nil
}

func (p *linuxImageProvider) exportLinuxImage(ctx context.Context, cfg ImageExportConfig, outputPath string) error {
	script := p.scriptPath("Export-Image.sh")
	if _, err := os.Stat(script); err == nil {
		var args []string
		if cfg.ImageId != "" {
			args = append(args, "-i", cfg.ImageId)
		}
		if cfg.ImageName != "" {
			args = append(args, "-n", cfg.ImageName)
		}
		if outputPath != "" {
			args = append(args, "-t", outputPath)
		}
		if cfg.DockerArchive {
			args = append(args, "--docker-archive")
		}
		return p.runScript(script, cfg.ShowOutput, args...)
	}

	ref := cfg.ImageId
	if ref == "" {
		ref = cfg.ImageName
	}
	format := "oci-archive"
	if cfg.DockerArchive {
		format = "docker-archive"
	}
	_, err := p.runLocalCmd(ctx, cfg.ShowOutput, "buildah", "push", ref, fmt.Sprintf("%s:%s", format, outputPath))
	return err
}

func (p *linuxImageProvider) Tag(cfg ImageTagConfig) error {
	ctx := context.Background()
	target, err := p.worker().resolveNodeTarget(ctx, splitNodeSelector(cfg.Nodes), false, true)
	if err != nil {
		return err
	}

	linuxNodes := targetLinuxNodes(target)
	runLinuxNodes := linuxNodes
	runWindows := target.IncludeWindows

	if len(linuxNodes) > 1 || (len(linuxNodes) > 0 && target.IncludeWindows) {
		matchedLinux, onWin, err := p.locateImageOnClusterNodes(ctx, target, strings.TrimSpace(cfg.Nodes) != "", cfg.ImageId, cfg.ImageName)
		if err != nil {
			return err
		}
		if len(matchedLinux) == 0 && !onWin {
			return fmt.Errorf("image not found on cluster nodes (id=%q, name=%q)", cfg.ImageId, cfg.ImageName)
		}
		runLinuxNodes = matchedLinux
		runWindows = onWin
	}

	for _, node := range runLinuxNodes {
		if node.IsLocal {
			if err := p.tagLinuxImage(ctx, cfg); err != nil {
				return err
			}
		} else {
			if err := p.tagRemoteLinuxImage(ctx, node, cfg); err != nil {
				return err
			}
		}
	}
	if runWindows {
		if err := p.tagWindowsImage(ctx, cfg); err != nil {
			return err
		}
	}
	return nil
}

func (p *linuxImageProvider) tagLinuxImage(ctx context.Context, cfg ImageTagConfig) error {
	ref := cfg.ImageId
	if ref == "" {
		ref = cfg.ImageName
	}
	target := cfg.TargetImageName
	if target == "" {
		target = cfg.ImageName
	}
	slog.Info("[Image] Tagging image on Linux node", "ref", ref, "target", target)

	script := p.scriptPath("Tag-Image.sh")
	if _, err := os.Stat(script); err == nil {
		var args []string
		if cfg.ImageId != "" {
			args = append(args, "-i", cfg.ImageId)
		}
		if cfg.ImageName != "" {
			args = append(args, "-n", cfg.ImageName)
		}
		if target != "" {
			args = append(args, "-t", target)
		}
		return p.runScript(script, cfg.ShowOutput, args...)
	}

	_, err := p.runLocalCmd(ctx, cfg.ShowOutput, "buildah", "tag", ref, target)
	return err
}

func (p *linuxImageProvider) Push(cfg ImagePushConfig) error {
	ctx := context.Background()
	target, err := p.worker().resolveNodeTarget(ctx, splitNodeSelector(cfg.Nodes), false, true)
	if err != nil {
		return err
	}

	linuxNodes := targetLinuxNodes(target)
	runLinuxNodes := linuxNodes
	runWindows := target.IncludeWindows

	if len(linuxNodes) > 1 || (len(linuxNodes) > 0 && target.IncludeWindows) {
		matchedLinux, onWin, err := p.locateImageOnClusterNodes(ctx, target, strings.TrimSpace(cfg.Nodes) != "", cfg.ImageId, cfg.ImageName)
		if err != nil {
			return err
		}
		if len(matchedLinux) == 0 && !onWin {
			return fmt.Errorf("image not found on cluster nodes (id=%q, name=%q)", cfg.ImageId, cfg.ImageName)
		}
		runLinuxNodes = matchedLinux
		runWindows = onWin
	}

	for _, node := range runLinuxNodes {
		if node.IsLocal {
			if err := p.pushLinuxImage(ctx, cfg); err != nil {
				return err
			}
		} else {
			if err := p.pushRemoteLinuxImage(ctx, node, cfg); err != nil {
				return err
			}
		}
	}
	if runWindows {
		if err := p.pushWindowsImage(ctx, cfg); err != nil {
			return err
		}
	}
	return nil
}

func (p *linuxImageProvider) pushLinuxImage(ctx context.Context, cfg ImagePushConfig) error {
	ref := cfg.ImageId
	if ref == "" {
		ref = cfg.ImageName
	}
	slog.Info("[Image] Pushing image from Linux node", "ref", ref)

	script := p.scriptPath("Push-Image.sh")
	if _, err := os.Stat(script); err == nil {
		var args []string
		if cfg.ImageId != "" {
			args = append(args, "-i", cfg.ImageId)
		}
		if cfg.ImageName != "" {
			args = append(args, "-n", cfg.ImageName)
		}
		return p.runScript(script, cfg.ShowOutput, args...)
	}

	_, err := p.runLocalCmd(ctx, cfg.ShowOutput, "buildah", "push", ref)
	return err
}

func (p *linuxImageProvider) Repair(cfg ImageRepairConfig) error {
	ctx := context.Background()
	var issues []string

	target, err := p.worker().resolveNodeTarget(ctx, nil, false, true)
	var linuxNodes []clusterNode
	if err == nil && target != nil {
		linuxNodes = targetLinuxNodes(target)
	}
	if len(linuxNodes) == 0 {
		linuxNodes = []clusterNode{{Name: getNodeName(), OS: "linux", IsLocal: true}}
	}

	runtimeSvc := p.linuxRuntimeServiceName()
	for _, node := range linuxNodes {
		if node.IsLocal {
			if _, err := p.runLocalCmd(ctx, false, "systemctl", "is-active", "--quiet", runtimeSvc); err != nil {
				issues = append(issues, fmt.Sprintf("Linux %s service is not active: %v", runtimeSvc, err))
			}
			if _, err := p.runLocalCmd(ctx, false, "crictl", "images"); err != nil {
				issues = append(issues, fmt.Sprintf("Linux crictl images check failed: %v", err))
			}
		} else {
			if _, err := p.worker().runLinuxNodeCmd(ctx, node, fmt.Sprintf("sudo systemctl is-active --quiet %s", runtimeSvc), nil, false); err != nil {
				issues = append(issues, fmt.Sprintf("Linux worker %q %s service is not active: %v", node.Name, runtimeSvc, err))
			}
			if _, err := p.worker().runLinuxNodeCmd(ctx, node, "sudo crictl images", nil, false); err != nil {
				issues = append(issues, fmt.Sprintf("Linux worker %q crictl images check failed: %v", node.Name, err))
			}
		}
	}

	if !p.worker().isLinuxOnly() {
		if err := p.checkWindowsContainerdHealth(ctx); err != nil {
			issues = append(issues, fmt.Sprintf("Windows worker containerd check failed: %v", err))
		}
	}

	if len(issues) > 0 {
		return fmt.Errorf("container runtime health check failed:\n - %s", strings.Join(issues, "\n - "))
	}
	slog.Info("[Image] Container runtime health checks passed")
	return nil
}

func (p *linuxImageProvider) Clean(cfg ImageCleanConfig) error {
	ctx := context.Background()
	target, err := p.worker().resolveNodeTarget(ctx, splitNodeSelector(cfg.Nodes), false, true)
	if err != nil {
		return err
	}

	var errs []error
	for _, node := range targetLinuxNodes(target) {
		slog.Info("[Image] Cleaning non-K8s images on Linux node", "node", node.Name)
		if node.IsLocal {
			if err := p.cleanLinuxImages(ctx, cfg); err != nil {
				errs = append(errs, err)
			}
		} else {
			if err := p.cleanRemoteLinuxImages(ctx, node, cfg); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if target.IncludeWindows {
		slog.Info("[Image] Cleaning non-K8s images on Windows worker")
		if err := p.cleanWindowsImages(ctx, cfg); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (p *linuxImageProvider) cleanLinuxImages(ctx context.Context, cfg ImageCleanConfig) error {
	script := p.scriptPath("Clean-Images.sh")
	if _, err := os.Stat(script); err == nil {
		return p.runScript(script, cfg.ShowOutput)
	}

	baseline := p.loadK8sBaselineImages()
	defaultRegistry := p.effectiveDefaultRegistry()
	if p.usesBuildah() {
		buildahImages, err := listBuildahImages(getNodeName())
		if err == nil {
			cleaned := make(map[string]bool)
			for _, img := range buildahImages {
				if isK8sBaselineImage(img.Repository, img.Tag, baseline, defaultRegistry) || cleaned[img.ImageId] {
					continue
				}
				cleaned[img.ImageId] = true
				if _, err := p.runLocalCmd(ctx, cfg.ShowOutput, "buildah", "rmi", "-f", img.ImageId); err != nil {
					slog.Warn("[Image] Could not remove buildah image", "id", img.ImageId, "error", err)
				}
			}
		}
	}

	images, err := listCrictlImages(getNodeName())
	if err != nil {
		return err
	}

	for _, img := range images {
		if isK8sBaselineImage(img.Repository, img.Tag, baseline, defaultRegistry) {
			continue
		}
		if _, err := p.runLocalCmd(ctx, cfg.ShowOutput, "crictl", "rmi", img.ImageId); err != nil {
			slog.Warn("[Image] Could not remove crictl image", "id", img.ImageId, "error", err)
		}
	}

	return nil
}

func (p *linuxImageProvider) RegistryAdd(cfg ImageRegistryAddConfig) error {
	ctx := context.Background()
	target, err := p.worker().resolveNodeTarget(ctx, splitNodeSelector(cfg.Nodes), false, true)
	if err != nil {
		return err
	}

	for _, node := range targetLinuxNodes(target) {
		if node.IsLocal {
			script := p.scriptPath(filepath.Join("registry", "Add-Registry.sh"))
			args := []string{"--registry", cfg.RegistryName}
			if cfg.Username != "" {
				args = append(args, "--username", cfg.Username)
			}
			if cfg.Password != "" {
				args = append(args, "--password", cfg.Password)
			}
			if cfg.SkipVerify {
				args = append(args, "--skip-verify")
			}
			if cfg.PlainHttp {
				args = append(args, "--plain-http")
			}

			if err := p.runScript(script, cfg.ShowOutput, args...); err != nil {
				return fmt.Errorf("failed to add registry '%s' on Linux node: %w", cfg.RegistryName, err)
			}
		} else {
			if err := p.addRemoteLinuxRegistry(ctx, node, cfg); err != nil {
				return fmt.Errorf("failed to add registry '%s' on Linux node %q: %w", cfg.RegistryName, node.Name, err)
			}
		}
	}

	if target.IncludeWindows {
		if err := p.addWindowsRegistry(ctx, cfg); err != nil {
			return fmt.Errorf("failed to add registry '%s' on Windows worker: %w", cfg.RegistryName, err)
		}
	}

	if strings.TrimSpace(cfg.Nodes) == "" {
		return p.addRegistryToConfig(cfg.RegistryName)
	}
	return nil
}

func (p *linuxImageProvider) RegistryRemove(cfg ImageRegistryRemoveConfig) error {
	ctx := context.Background()
	target, err := p.worker().resolveNodeTarget(ctx, splitNodeSelector(cfg.Nodes), false, true)
	if err != nil {
		return err
	}

	for _, node := range targetLinuxNodes(target) {
		if node.IsLocal {
			script := p.scriptPath(filepath.Join("registry", "Remove-Registry.sh"))
			if err := p.runScript(script, cfg.ShowOutput, "--registry", cfg.RegistryName); err != nil {
				return fmt.Errorf("failed to remove registry '%s' on Linux node: %w", cfg.RegistryName, err)
			}
		} else {
			if err := p.removeRemoteLinuxRegistry(ctx, node, cfg); err != nil {
				return fmt.Errorf("failed to remove registry '%s' on Linux node %q: %w", cfg.RegistryName, node.Name, err)
			}
		}
	}

	if target.IncludeWindows {
		if err := p.removeWindowsRegistry(ctx, cfg); err != nil {
			return fmt.Errorf("failed to remove registry '%s' on Windows worker: %w", cfg.RegistryName, err)
		}
	}

	if strings.TrimSpace(cfg.Nodes) == "" {
		return p.removeRegistryFromConfig(cfg.RegistryName)
	}
	return nil
}

func (p *linuxImageProvider) RegistryList(ctx context.Context, cfg ImageRegistryListConfig) ([]string, error) {
	if len(cfg.Nodes) == 0 {
		regs := p.getRegistriesFromConfig()
		if regs == nil {
			return []string{}, nil
		}
		return regs, nil
	}

	target, err := p.worker().resolveNodeTarget(ctx, cfg.Nodes, false, true)
	if err != nil {
		return nil, err
	}

	seen := make(map[string]bool)
	var combined []string
	addUnique := func(items []string) {
		for _, item := range items {
			trimmed := strings.TrimSpace(item)
			if trimmed != "" && !seen[trimmed] {
				seen[trimmed] = true
				combined = append(combined, trimmed)
			}
		}
	}

	for _, node := range targetLinuxNodes(target) {
		if node.IsLocal {
			linuxRegs, err := p.listLinuxRegistries()
			if err != nil {
				return nil, fmt.Errorf("listing registries on Linux node %q: %w", node.Name, err)
			}
			addUnique(linuxRegs)
		} else {
			remoteRegs, err := p.listRemoteLinuxRegistries(ctx, node)
			if err != nil {
				return nil, fmt.Errorf("listing registries on Linux node %q: %w", node.Name, err)
			}
			addUnique(remoteRegs)
		}
	}

	if target.IncludeWindows {
		winRegs, err := p.listWindowsRegistries(ctx)
		if err != nil {
			return nil, fmt.Errorf("listing registries on Windows worker: %w", err)
		}
		addUnique(winRegs)
	}

	sort.Strings(combined)
	if combined == nil {
		return []string{}, nil
	}
	return combined, nil
}

func (p *linuxImageProvider) ResetWinStorage(ctx context.Context, cfg ImageResetWinStorageConfig) error {
	if p.worker().isLinuxOnly() {
		return errors.New("Resetting WinContainerStorage for Linux-only setup is not supported.")
	}

	if p.isClusterRunning(ctx) {
		return errors.New("cluster is still running; please stop the cluster before resetting Windows container storage")
	}

	return p.resetWindowsStorage(ctx, cfg)
}

func (p *linuxImageProvider) isClusterRunning(ctx context.Context) bool {
	if p.clusterActiveFn != nil {
		return p.clusterActiveFn(ctx)
	}
	if _, err := p.runLocalCmd(ctx, false, "systemctl", "is-active", "--quiet", "kubelet"); err == nil {
		return true
	}
	if _, err := p.runLocalCmd(ctx, false, "kubectl", "cluster-info"); err == nil {
		return true
	}
	return false
}

func (p *linuxImageProvider) addRegistryToConfig(registry string) error {
	if p.configDir == "" {
		return nil
	}
	configPath := filepath.Join(p.configDir, definitions.K2sRuntimeConfigFileName)
	cfgMap, err := kJson.FromFile[map[string]any](configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("loading setup config: %w", err)
	}

	var registries []any
	if rawRegs, ok := (*cfgMap)["Registries"]; ok && rawRegs != nil {
		if list, ok := rawRegs.([]any); ok {
			registries = append(registries, list...)
		}
	}

	exists := false
	for _, r := range registries {
		if s, ok := r.(string); ok && s == registry {
			exists = true
			break
		}
	}
	if !exists {
		registries = append(registries, registry)
	}

	(*cfgMap)["Registries"] = registries
	return kJson.ToFile(configPath, cfgMap)
}

func (p *linuxImageProvider) removeRegistryFromConfig(registry string) error {
	if p.configDir == "" {
		return nil
	}
	configPath := filepath.Join(p.configDir, definitions.K2sRuntimeConfigFileName)
	cfgMap, err := kJson.FromFile[map[string]any](configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("loading setup config: %w", err)
	}

	var registries []any
	if rawRegs, ok := (*cfgMap)["Registries"]; ok && rawRegs != nil {
		if list, ok := rawRegs.([]any); ok {
			for _, r := range list {
				if s, ok := r.(string); ok && s == registry {
					continue
				}
				registries = append(registries, r)
			}
		}
	}

	(*cfgMap)["Registries"] = registries
	return kJson.ToFile(configPath, cfgMap)
}

// ---------- helpers ----------

func splitNodeSelector(nodes string) []string {
	if strings.TrimSpace(nodes) == "" {
		return nil
	}
	parts := strings.Split(nodes, ",")
	var out []string
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func isPlatformMismatchError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	patterns := []string{
		"no image found in manifest list",
		"no matching manifest",
		"platform",
		"not match",
		"unsupported",
		"os/arch",
		"image os",
	}
	for _, pat := range patterns {
		if strings.Contains(msg, pat) {
			return true
		}
	}
	return strings.Contains(msg, " os ")
}

func formatDualExportPath(outputPath, suffix string) string {
	ext := filepath.Ext(outputPath)
	if ext == "" {
		return outputPath + "_" + suffix + ".tar"
	}
	base := strings.TrimSuffix(outputPath, ext)
	return base + "_" + suffix + ext
}

func (p *linuxImageProvider) getLinuxImages(nodeName string) ([]ContainerImage, error) {
	if p.linuxImagesFn != nil {
		return p.linuxImagesFn(nodeName)
	}
	return listLinuxImages(nodeName, p.usesBuildah())
}

func shSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// containerdNodeProxyEnv exports the proxy of the containerd service of a node. nerdctl contacts a registry from its own
// process and reads no proxy setting of the node by itself.
const containerdNodeProxyEnv = `if [ -r /etc/systemd/system/containerd.service.d/http-proxy.conf ]; then while IFS= read -r a; do export "$a"; done < <(sed -n "s/^Environment=.\\(.*\\).$/\\1/p" /etc/systemd/system/containerd.service.d/http-proxy.conf | grep -iE "^(https?|no)_proxy=" || true); fi; `

// remoteNerdctlCommand returns the command that runs nerdctl on the image store of the kubelet of a remote containerd node,
// with the registry credentials and the proxy of the node. Arguments that the calling shell expands can follow it.
func remoteNerdctlCommand(args ...string) string {
	quoted := make([]string, 0, len(args))
	for _, arg := range args {
		quoted = append(quoted, shSingleQuote(arg))
	}
	script := containerdNodeProxyEnv + "DOCKER_CONFIG=" + defaultContainersAuthDir + ` exec nerdctl -n k8s.io "$@"`
	return "sudo bash -c " + shSingleQuote(script) + " _ " + strings.Join(quoted, " ")
}

// containerdArchiveNamePatterns returns the names that 'ctr images import' gives the images of an archive as the
// alternatives of a shell case pattern, or "" for an archive without names. A name that is only a tag matches the
// 'import-<date>:<tag>' that ctr stores for it.
func containerdArchiveNamePatterns(archivePath string) string {
	names, tagOnly := containerdArchiveImageNames(archivePath)
	patterns := make([]string, 0, len(names)+len(tagOnly))
	for _, name := range names {
		patterns = append(patterns, shSingleQuote(name))
	}
	for _, tag := range tagOnly {
		patterns = append(patterns, "import-[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]"+shSingleQuote(":"+tag))
	}
	return strings.Join(patterns, "|")
}

// containerdArchiveImageNames returns the names that 'ctr images import' gives the images of an archive: the tags of
// its Docker manifest as containerd completes them and the names of its OCI index. A name of the index that is only a
// tag is returned in tagOnly. An archive that cannot be read has no names.
func containerdArchiveImageNames(archivePath string) (names, tagOnly []string) {
	file, err := os.Open(archivePath)
	if err != nil {
		return nil, nil
	}
	defer file.Close()

	reader := tar.NewReader(file)
	for {
		header, err := reader.Next()
		if err != nil {
			return names, tagOnly
		}
		switch strings.TrimPrefix(header.Name, "./") {
		case "manifest.json":
			var manifest []struct{ RepoTags []string }
			if json.NewDecoder(reader).Decode(&manifest) == nil {
				for _, entry := range manifest {
					for _, tag := range entry.RepoTags {
						if tag != "" {
							names = append(names, containerdImageName(tag))
						}
					}
				}
			}
		case "index.json":
			var index struct {
				Manifests []struct{ Annotations map[string]string }
			}
			if json.NewDecoder(reader).Decode(&index) == nil {
				for _, manifest := range index.Manifests {
					reference := manifest.Annotations["org.opencontainers.image.ref.name"]
					switch {
					case manifest.Annotations["io.containerd.image.name"] != "":
						names = append(names, manifest.Annotations["io.containerd.image.name"])
					case strings.ContainsAny(reference, "/:@"):
						names = append(names, reference)
					case reference != "":
						tagOnly = append(tagOnly, reference)
					}
				}
			}
		}
	}
}

// containerdImageName returns a Docker reference as containerd stores it, e.g. 'app:1' as 'docker.io/library/app:1'.
func containerdImageName(reference string) string {
	domain, remainder := "docker.io", reference
	if first, rest, found := strings.Cut(reference, "/"); found &&
		(strings.ContainsAny(first, ".:") || first == "localhost" || first != strings.ToLower(first)) {
		domain, remainder = first, rest
	}
	if domain == "index.docker.io" {
		domain = "docker.io"
	}
	if domain == "docker.io" && !strings.Contains(remainder, "/") {
		remainder = "library/" + remainder
	}
	if !strings.ContainsAny(remainder[strings.LastIndex(remainder, "/")+1:], ":@") {
		remainder += ":latest"
	}
	return domain + "/" + remainder
}

func targetLinuxNodes(target *nodeTarget) []clusterNode {
	if target == nil {
		return nil
	}
	if len(target.LinuxNodes) > 0 {
		return target.LinuxNodes
	}
	if target.IncludeLinux {
		return []clusterNode{{Name: target.LinuxNodeName, OS: "linux", IsLocal: true}}
	}
	return nil
}

func remoteRegistryDropInFileName(registry string) string {
	s := strings.ReplaceAll(registry, "%", "%25")
	s = strings.ReplaceAll(s, ":", "%3A")
	s = strings.ReplaceAll(s, "/", "%2F")
	return s + ".conf"
}

func (p *linuxImageProvider) listRemoteLinuxImages(ctx context.Context, node clusterNode) ([]ContainerImage, error) {
	out, err := p.worker().runLinuxNodeCmd(ctx, node, "sudo crictl images -o json", nil, false)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(out) == "" {
		return nil, nil
	}
	return parseCrictlImagesJSON([]byte(out), node.Name)
}

func (p *linuxImageProvider) pullRemoteLinuxImage(ctx context.Context, node clusterNode, cfg ImagePullConfig) error {
	cmd := fmt.Sprintf("sudo crictl pull %s", shSingleQuote(cfg.ImageName))
	_, err := p.worker().runLinuxNodeCmd(ctx, node, cmd, nil, cfg.ShowOutput)
	return err
}

func (p *linuxImageProvider) importRemoteLinuxImage(ctx context.Context, node clusterNode, cfg ImageImportConfig) error {
	var tarFiles []string
	if cfg.TarPath != "" {
		if !isReadableFile(cfg.TarPath) {
			return fmt.Errorf("image archive %q does not exist or is not readable", cfg.TarPath)
		}
		tarFiles = append(tarFiles, cfg.TarPath)
	}
	if cfg.DirPath != "" {
		info, err := os.Stat(cfg.DirPath)
		if err != nil || !info.IsDir() {
			return fmt.Errorf("image directory %q does not exist or is not a directory", cfg.DirPath)
		}
		matches, err := filepath.Glob(filepath.Join(cfg.DirPath, "*.tar"))
		if err != nil {
			return fmt.Errorf("listing tar files in %q: %w", cfg.DirPath, err)
		}
		sort.Strings(matches)
		tarFiles = append(tarFiles, matches...)
	}
	if len(tarFiles) == 0 {
		if cfg.TarPath == "" && cfg.DirPath == "" {
			return errors.New("either tar file path or directory path must be specified")
		}
		return nil
	}

	transport := "oci-archive:"
	if cfg.DockerArchive {
		transport = "docker-archive:"
	}

	for _, tarFile := range tarFiles {
		remoteDir, err := p.worker().runLinuxNodeCmd(ctx, node, "mktemp -d /tmp/k2s-import-XXXXXX", nil, false)
		if err != nil {
			return fmt.Errorf("creating remote import directory on %q: %w", node.Name, err)
		}
		remoteDir = strings.TrimSpace(remoteDir)
		if remoteDir == "" {
			remoteDir = fmt.Sprintf("/tmp/k2s-import-%d", time.Now().UnixNano())
			if _, err := p.worker().runLinuxNodeCmd(ctx, node, "mkdir -p "+shSingleQuote(remoteDir), nil, false); err != nil {
				return fmt.Errorf("creating remote import directory on %q: %w", node.Name, err)
			}
		}
		remoteTar := remoteDir + "/image.tar"
		cleanup := func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_, _ = p.worker().runLinuxNodeCmd(cleanupCtx, node, "rm -rf "+shSingleQuote(remoteDir), nil, false)
		}
		if err := p.worker().scpToLinuxNode(ctx, node, tarFile, remoteTar); err != nil {
			cleanup()
			return fmt.Errorf("transferring %q to Linux node %q: %w", tarFile, node.Name, err)
		}
		var cmd string
		if p.usesContainerd() {
			// Match k2s_runtime_image_import_command (--local --sync-fs + sync). A failing unpack leaves the records that it
			// registered; other imports and image pulls of the kubelet can add names meanwhile, so only names of this archive are removed.
			rollback := "true"
			if patterns := containerdArchiveNamePatterns(tarFile); patterns != "" {
				rollback = fmt.Sprintf(
					`after=$(sudo ctr -n k8s.io images ls -q 2>/dev/null || true); for n in $after; do printf '%%s\n' "$before" | grep -Fxq "$n" && continue; case "$n" in %s) sudo ctr -n k8s.io images rm "$n" >/dev/null 2>&1 || true ;; esac; done`,
					patterns,
				)
			}
			cmd = fmt.Sprintf(
				`before=$(sudo ctr -n k8s.io images ls -q) || { echo 'The images of the node cannot be listed; the archive is not imported' >&2; exit 1; }; if ! sudo ctr -n k8s.io images import --local --sync-fs %s; then %s; exit 1; fi && sudo sync`,
				shSingleQuote(remoteTar), rollback,
			)
		} else {
			cmd = fmt.Sprintf("sudo buildah pull %s", shSingleQuote(transport+remoteTar))
		}
		_, err = p.worker().runLinuxNodeCmd(ctx, node, cmd, nil, cfg.ShowOutput)
		cleanup()
		if err != nil {
			return err
		}
	}
	return nil
}

func (p *linuxImageProvider) exportRemoteLinuxImage(ctx context.Context, node clusterNode, cfg ImageExportConfig, outputPath string) error {
	ref := cfg.ImageId
	if ref == "" {
		ref = cfg.ImageName
	}
	format := "oci-archive"
	if cfg.DockerArchive {
		format = "docker-archive"
	}

	remoteDir, err := p.worker().runLinuxNodeCmd(ctx, node, "mktemp -d /tmp/k2s-export-XXXXXX", nil, false)
	if err != nil {
		return fmt.Errorf("creating remote export directory on %q: %w", node.Name, err)
	}
	remoteDir = strings.TrimSpace(remoteDir)
	if remoteDir == "" {
		remoteDir = fmt.Sprintf("/tmp/k2s-export-%d", time.Now().UnixNano())
		if _, err := p.worker().runLinuxNodeCmd(ctx, node, "mkdir -p "+shSingleQuote(remoteDir), nil, false); err != nil {
			return fmt.Errorf("creating remote export directory on %q: %w", node.Name, err)
		}
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = p.worker().runLinuxNodeCmd(cleanupCtx, node, "rm -rf "+shSingleQuote(remoteDir), nil, false)
	}()

	remoteTar := remoteDir + "/export.tar"
	var cmd string
	if p.usesContainerd() {
		// ctr addresses an image only by a name that it stores; the requested name can be a short form of it
		var repoTags []string
		resolveCmd := fmt.Sprintf("sudo crictl inspecti %s 2>/dev/null | jq -r '.status.repoTags[]?'", shSingleQuote(ref))
		if resolved, rErr := p.worker().runLinuxNodeCmd(ctx, node, resolveCmd, nil, false); rErr == nil {
			repoTags = strings.Fields(resolved)
		}
		exportRef := containerdExportName(cfg.ImageName, repoTags)
		if exportRef == "" {
			exportRef = ref
		}
		cmd = fmt.Sprintf(
			`img=%s; if ! sudo ctr -n k8s.io images check "name==$img" 2>/dev/null | grep -q '[[:space:]]complete[[:space:]]'; then digest=$(sudo ctr -n k8s.io images ls "name==$img" 2>/dev/null | awk 'NR==2 { print $3 }'); repo=${img%%%%@*}; case ${repo##*/} in *:*) repo=${repo%%:*} ;; esac; [ -n "$digest" ] && %s "$repo@$digest" >/dev/null 2>&1 || true; fi; sudo ctr -n k8s.io images export --platform "linux/$(dpkg --print-architecture)" %s "$img" && sudo chmod 644 %s`,
			shSingleQuote(exportRef), remoteNerdctlCommand("pull", "--unpack=false", "-q"), shSingleQuote(remoteTar), shSingleQuote(remoteTar),
		)
	} else {
		cmd = fmt.Sprintf("sudo buildah push %s %s && sudo chmod 644 %s",
			shSingleQuote(ref), shSingleQuote(format+":"+remoteTar), shSingleQuote(remoteTar))
	}
	if _, err := p.worker().runLinuxNodeCmd(ctx, node, cmd, nil, cfg.ShowOutput); err != nil {
		return fmt.Errorf("exporting image %q on Linux node %q: %w", ref, node.Name, err)
	}

	if parent := filepath.Dir(outputPath); parent != "" && parent != "." {
		if err := os.MkdirAll(parent, 0755); err != nil {
			return fmt.Errorf("creating output directory %q: %w", parent, err)
		}
	}
	return p.worker().scpFromLinuxNode(ctx, node, remoteTar, outputPath)
}

// containerdExportName returns the stored name under which a containerd image is exported, chosen as
// Export-Image.sh chooses it: the requested name, then that name as containerd completes it, then a name
// that ends with it, and else the first name of the image. Without a requested name it is the first name.
func containerdExportName(requested string, repoTags []string) string {
	if requested != "" {
		for _, candidate := range []string{requested, requested + ":latest", "docker.io/library/" + requested,
			"docker.io/library/" + requested + ":latest", "docker.io/" + requested, "docker.io/" + requested + ":latest"} {
			if slices.Contains(repoTags, candidate) {
				return candidate
			}
		}
		for _, tag := range repoTags {
			if strings.HasSuffix(tag, "/"+requested) || strings.HasSuffix(tag, "/"+requested+":latest") {
				return tag
			}
		}
	}
	if len(repoTags) > 0 {
		return repoTags[0]
	}
	return requested
}

func (p *linuxImageProvider) tagRemoteLinuxImage(ctx context.Context, node clusterNode, cfg ImageTagConfig) error {
	ref := cfg.ImageId
	if ref == "" {
		ref = cfg.ImageName
	}
	target := cfg.TargetImageName
	if target == "" {
		target = cfg.ImageName
	}
	var cmd string
	if p.usesContainerd() {
		source := shSingleQuote(ref)
		if cfg.ImageId != "" {
			// nerdctl knows an image by its names and digests, not by the ID that the image list of the node shows
			source = `"$src"`
			cmd = fmt.Sprintf(`id=%s; src=$(sudo crictl inspecti "$id" 2>/dev/null | jq -r '.status.repoTags[0] // .status.repoDigests[0] // empty'); [ -n "$src" ] || { echo "No image with ID $id was found on the node" >&2; exit 1; }; `,
				shSingleQuote(cfg.ImageId))
		}
		cmd += fmt.Sprintf("sudo DOCKER_CONFIG=%s nerdctl -n k8s.io tag %s %s", defaultContainersAuthDir, source, shSingleQuote(target))
	} else {
		cmd = fmt.Sprintf("sudo buildah tag %s %s", shSingleQuote(ref), shSingleQuote(target))
	}
	_, err := p.worker().runLinuxNodeCmd(ctx, node, cmd, nil, cfg.ShowOutput)
	return err
}

func (p *linuxImageProvider) pushRemoteLinuxImage(ctx context.Context, node clusterNode, cfg ImagePushConfig) error {
	ref := cfg.ImageId
	if ref == "" {
		ref = cfg.ImageName
	}
	var cmd string
	if p.usesContainerd() {
		if cfg.ImageName == "" {
			// nerdctl knows an image by its names, not by the ID that the image list of the node shows; a push needs a name
			cmd = fmt.Sprintf(`id=%s; src=$(sudo crictl inspecti "$id" 2>/dev/null | jq -r '.status.repoTags[0] // empty'); [ -n "$src" ] || { echo "No image with ID $id and a name to push it to was found on the node" >&2; exit 1; }; %s "$src"`,
				shSingleQuote(cfg.ImageId), remoteNerdctlCommand("push", "-q"))
		} else {
			cmd = remoteNerdctlCommand("push", "-q", cfg.ImageName)
		}
	} else {
		cmd = fmt.Sprintf("sudo buildah push %s", shSingleQuote(ref))
	}
	_, err := p.worker().runLinuxNodeCmd(ctx, node, cmd, nil, cfg.ShowOutput)
	return err
}

func (p *linuxImageProvider) removeRemoteLinuxImage(ctx context.Context, node clusterNode, cfg ImageRemoveConfig) error {
	ref := cfg.ImageId
	if ref == "" {
		ref = cfg.ImageName
	}
	if cfg.Force {
		qRef := shSingleQuote(ref)
		stopCmd := fmt.Sprintf("for cid in $(sudo crictl ps -a -q --image %s 2>/dev/null); do sudo crictl stop \"$cid\" >/dev/null 2>&1 || true; sudo crictl rm \"$cid\" >/dev/null 2>&1 || true; done", qRef)
		_, _ = p.worker().runLinuxNodeCmd(ctx, node, stopCmd, nil, false)
	}
	cmd := fmt.Sprintf("sudo crictl rmi %s", shSingleQuote(ref))
	_, err := p.worker().runLinuxNodeCmd(ctx, node, cmd, nil, cfg.ShowOutput)
	return err
}

func (p *linuxImageProvider) cleanRemoteLinuxImages(ctx context.Context, node clusterNode, cfg ImageCleanConfig) error {
	images, err := p.listRemoteLinuxImages(ctx, node)
	if err != nil {
		return fmt.Errorf("listing images on Linux node %q for clean: %w", node.Name, err)
	}
	baseline := p.loadK8sBaselineImages()
	defaultRegistry := p.effectiveDefaultRegistry()
	protectedIDs := make(map[string]bool)
	for _, img := range images {
		if img.ImageId != "" && isK8sBaselineImage(img.Repository, img.Tag, baseline, defaultRegistry) {
			protectedIDs[img.ImageId] = true
		}
	}
	seen := make(map[string]bool)
	var errs []error
	for _, img := range images {
		if img.ImageId == "" || protectedIDs[img.ImageId] || seen[img.ImageId] {
			continue
		}
		if isK8sBaselineImage(img.Repository, img.Tag, baseline, defaultRegistry) {
			continue
		}
		seen[img.ImageId] = true
		cmd := fmt.Sprintf("sudo crictl rmi %s", shSingleQuote(img.ImageId))
		if _, err := p.worker().runLinuxNodeCmd(ctx, node, cmd, nil, cfg.ShowOutput); err != nil {
			errs = append(errs, fmt.Errorf("removing image %q on Linux node %q: %w", img.ImageId, node.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (p *linuxImageProvider) addRemoteLinuxRegistry(ctx context.Context, node clusterNode, cfg ImageRegistryAddConfig) error {
	if p.usesContainerd() {
		return p.addRemoteLinuxContainerdRegistry(ctx, node, cfg)
	}
	insecure := cfg.SkipVerify || cfg.PlainHttp
	dropInPath := defaultLinuxRegistriesDir + "/" + remoteRegistryDropInFileName(cfg.RegistryName)
	dropInContent := fmt.Sprintf("[[registry]]\nlocation = %q\ninsecure = %t\n", cfg.RegistryName, insecure)

	writeCmd := fmt.Sprintf("sudo mkdir -p %s && printf '%%s' %s | sudo tee %s >/dev/null",
		shSingleQuote(defaultLinuxRegistriesDir), shSingleQuote(dropInContent), shSingleQuote(dropInPath))
	if _, err := p.worker().runLinuxNodeCmd(ctx, node, writeCmd, nil, cfg.ShowOutput); err != nil {
		return err
	}

	if cfg.Username != "" {
		tlsFlag := ""
		if insecure {
			tlsFlag = " --tls-verify=false"
		}
		loginCmd := fmt.Sprintf("sudo buildah login%s --username %s --password-stdin %s",
			tlsFlag, shSingleQuote(cfg.Username), shSingleQuote(cfg.RegistryName))
		if _, err := p.worker().runLinuxNodeCmd(ctx, node, loginCmd, strings.NewReader(cfg.Password+"\n"), cfg.ShowOutput); err != nil {
			return err
		}
	}

	_, err := p.worker().runLinuxNodeCmd(ctx, node, "sudo systemctl restart crio", nil, cfg.ShowOutput)
	return err
}

func (p *linuxImageProvider) addRemoteLinuxContainerdRegistry(ctx context.Context, node clusterNode, cfg ImageRegistryAddConfig) error {
	if !containerdRegistryNameRegex.MatchString(cfg.RegistryName) {
		return fmt.Errorf("invalid registry name %q: containerd needs a host name with an optional port", cfg.RegistryName)
	}
	scheme := "https"
	if cfg.PlainHttp {
		scheme = "http"
	}
	skipVerify := cfg.SkipVerify || cfg.PlainHttp
	regDir := defaultContainerdRegistriesDir + "/" + cfg.RegistryName
	hostsPath := regDir + "/hosts.toml"
	hostsContent := fmt.Sprintf("[host.\"%s://%s\"]\n  capabilities = [\"pull\", \"resolve\", \"push\"]\n  skip_verify = %t\n  plain_http = %t\n",
		scheme, cfg.RegistryName, skipVerify, cfg.PlainHttp)
	pattern := strings.ReplaceAll(cfg.RegistryName, ".", "[.]")
	bkBlock := fmt.Sprintf("\n# K2s registry %s begin\n[registry.\"%s\"]\n  http = %t\n  insecure = %t\n# K2s registry %s end\n",
		cfg.RegistryName, cfg.RegistryName, cfg.PlainHttp, skipVerify, cfg.RegistryName)

	writeCmd := fmt.Sprintf(
		"sudo mkdir -p %s && printf '%%s' %s | sudo tee %s >/dev/null && sudo chmod 644 %s && if [ -f %s ]; then sudo sed -i '/^# K2s registry %s begin$/,/^# K2s registry %s end$/d' %s && printf '%%s' %s | sudo tee -a %s >/dev/null && sudo systemctl try-restart buildkit; fi",
		shSingleQuote(regDir), shSingleQuote(hostsContent), shSingleQuote(hostsPath), shSingleQuote(hostsPath),
		defaultBuildKitConfigFile, pattern, pattern, defaultBuildKitConfigFile, shSingleQuote(bkBlock), defaultBuildKitConfigFile,
	)
	if _, err := p.worker().runLinuxNodeCmd(ctx, node, writeCmd, nil, cfg.ShowOutput); err != nil {
		return err
	}

	if cfg.Username != "" {
		insecureFlag := ""
		if skipVerify {
			insecureFlag = "--insecure-registry"
		}
		// Read password from stdin and pass registry/user as positional args so neither password nor shell-special chars enter the script body.
		const authScript = `IFS= read -r pw; user=$1; reg=$2; pat=$3; flag=$4; ` +
			containerdNodeProxyEnv +
			`printf "%s" "$pw" | DOCKER_CONFIG=/root/.config/containers nerdctl -n k8s.io ${flag:+$flag} login -u "$user" --password-stdin "$reg"; ` +
			`sed -i "/^# K2s registry auth ${pat} begin$/,/^# K2s registry auth ${pat} end$/d" /etc/containerd/config.toml; ` +
			`if ! grep -q "registry[.]configs[.].${pat}.[.]auth" /etc/containerd/config.toml; then ` +
			`auth=$(printf "%s:%s" "$user" "$pw" | base64 | tr -d "\n"); ` +
			`printf "\n# K2s registry auth %s begin\n[plugins.\"io.containerd.grpc.v1.cri\".registry.configs.\"%s\".auth]\n  auth = \"%s\"\n# K2s registry auth %s end\n" "$reg" "$reg" "$auth" "$reg" >> /etc/containerd/config.toml; ` +
			`systemctl restart containerd; fi`
		authCmd := fmt.Sprintf("sudo bash -euo pipefail -c %s _ %s %s %s %s",
			shSingleQuote(authScript), shSingleQuote(cfg.Username), shSingleQuote(cfg.RegistryName), shSingleQuote(pattern), shSingleQuote(insecureFlag))
		if _, err := p.worker().runLinuxNodeCmd(ctx, node, authCmd, strings.NewReader(cfg.Password+"\n"), cfg.ShowOutput); err != nil {
			return err
		}
	}
	return nil
}

func (p *linuxImageProvider) removeRemoteLinuxRegistry(ctx context.Context, node clusterNode, cfg ImageRegistryRemoveConfig) error {
	if p.usesContainerd() {
		if !containerdRegistryNameRegex.MatchString(cfg.RegistryName) {
			return fmt.Errorf("invalid registry name %q: containerd needs a host name with an optional port", cfg.RegistryName)
		}
		regDir := defaultContainerdRegistriesDir + "/" + cfg.RegistryName
		pattern := strings.ReplaceAll(cfg.RegistryName, ".", "[.]")
		cmd := fmt.Sprintf(
			`sudo rm -rf %s && (sudo DOCKER_CONFIG=%s nerdctl -n k8s.io logout %s >/dev/null 2>&1 || true) && if [ -f %s ]; then sudo sed -i '/^# K2s registry %s begin$/,/^# K2s registry %s end$/d' %s && sudo systemctl try-restart buildkit; fi && if [ -f %s ] && sudo grep -qs '^# K2s registry auth %s begin$' %s; then sudo sed -i '/^# K2s registry auth %s begin$/,/^# K2s registry auth %s end$/d' %s && sudo systemctl restart containerd; fi`,
			shSingleQuote(regDir), defaultContainersAuthDir, shSingleQuote(cfg.RegistryName),
			defaultBuildKitConfigFile, pattern, pattern, defaultBuildKitConfigFile,
			defaultContainerdConfigFile, pattern, defaultContainerdConfigFile, pattern, pattern, defaultContainerdConfigFile,
		)
		_, err := p.worker().runLinuxNodeCmd(ctx, node, cmd, nil, cfg.ShowOutput)
		return err
	}
	dropInPath := defaultLinuxRegistriesDir + "/" + remoteRegistryDropInFileName(cfg.RegistryName)
	legacyPath := defaultLinuxRegistriesDir + "/" + strings.ReplaceAll(cfg.RegistryName, ":", "") + ".conf"
	cmd := fmt.Sprintf("sudo rm -f %s %s && (sudo buildah logout %s >/dev/null 2>&1 || true) && sudo systemctl restart crio",
		shSingleQuote(dropInPath), shSingleQuote(legacyPath), shSingleQuote(cfg.RegistryName))
	_, err := p.worker().runLinuxNodeCmd(ctx, node, cmd, nil, cfg.ShowOutput)
	return err
}

func (p *linuxImageProvider) listRemoteLinuxRegistries(ctx context.Context, node clusterNode) ([]string, error) {
	if p.usesContainerd() {
		cmd := fmt.Sprintf(`for f in %s/*/hosts.toml; do [ -f "$f" ] || continue; basename "$(dirname "$f")"; done`, defaultContainerdRegistriesDir)
		out, err := p.worker().runLinuxNodeCmd(ctx, node, cmd, nil, false)
		if err != nil {
			return nil, err
		}
		var registries []string
		for _, line := range strings.Split(out, "\n") {
			if name := strings.TrimSpace(line); name != "" {
				registries = append(registries, name)
			}
		}
		return registries, nil
	}
	cmd := fmt.Sprintf("for f in %s/*.conf; do [ -f \"$f\" ] || continue; b=$(basename \"$f\"); case \"$b\" in 00-*|crio.conf|shortnames.conf) continue;; esac; cat \"$f\"; printf '\\n'; done",
		defaultLinuxRegistriesDir)
	out, err := p.worker().runLinuxNodeCmd(ctx, node, cmd, nil, false)
	if err != nil {
		return nil, err
	}
	locRegex := regexp.MustCompile(`(?m)^\s*location\s*=\s*["']?([^"'\s]+)["']?`)
	var registries []string
	for _, m := range locRegex.FindAllStringSubmatch(out, -1) {
		if len(m) > 1 {
			registries = append(registries, m[1])
		}
	}
	return registries, nil
}

func (p *linuxImageProvider) locateImageOnClusterNodes(ctx context.Context, target *nodeTarget, explicitNodes bool, imageID, imageName string) (matchedLinux []clusterNode, onWindows bool, err error) {
	var errs []error
	var succeededCount int

	for _, node := range targetLinuxNodes(target) {
		var imgs []ContainerImage
		var lErr error
		if node.IsLocal {
			imgs, lErr = p.getLinuxImages(node.Name)
		} else {
			imgs, lErr = p.listRemoteLinuxImages(ctx, node)
		}
		if lErr != nil {
			nodeErr := fmt.Errorf("querying Linux node %q images: %w", node.Name, lErr)
			if explicitNodes {
				return nil, false, nodeErr
			}
			errs = append(errs, nodeErr)
			slog.Warn("[Image] Could not query Linux node images", "node", node.Name, "error", lErr)
			continue
		}
		succeededCount++
		for _, img := range imgs {
			if imageMatchesFilter(img, imageID, imageName) {
				matchedLinux = append(matchedLinux, node)
				break
			}
		}
	}
	if target.IncludeWindows {
		imgs, wErr := p.listWindowsImages(ctx, target.WindowsNodeName)
		if wErr != nil {
			winErr := fmt.Errorf("querying Windows worker images: %w", wErr)
			if explicitNodes {
				return nil, false, winErr
			}
			errs = append(errs, winErr)
			slog.Warn("[Image] Could not query Windows worker images", "error", wErr)
		} else {
			succeededCount++
			for _, img := range imgs {
				if imageMatchesFilter(img, imageID, imageName) {
					onWindows = true
					break
				}
			}
		}
	}
	if succeededCount == 0 && len(errs) > 0 {
		return nil, false, errors.Join(errs...)
	}
	return matchedLinux, onWindows, nil
}

func imageMatchesFilter(img ContainerImage, imageID, imageName string) bool {
	if imageID != "" {
		cleanID := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(imageID)), "sha256:")
		imgID := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(img.ImageId)), "sha256:")
		if cleanID != "" && imgID != "" && (strings.HasPrefix(imgID, cleanID) || strings.HasPrefix(cleanID, imgID)) {
			return true
		}
	}
	if imageName != "" {
		want := strings.ToLower(strings.TrimSpace(imageName))
		repo := strings.ToLower(img.Repository)
		tag := strings.ToLower(img.Tag)
		full := repo + ":" + tag
		if full == want || repo == want {
			return true
		}
		if strings.TrimPrefix(full, "localhost/") == want || strings.TrimPrefix(repo, "localhost/") == want {
			return true
		}
		if strings.TrimPrefix(full, "docker.io/library/") == want || strings.TrimPrefix(repo, "docker.io/library/") == want {
			return true
		}
		if strings.TrimPrefix(full, "docker.io/") == want || strings.TrimPrefix(repo, "docker.io/") == want {
			return true
		}
		if !strings.Contains(lastPathSegment(want), ":") {
			wantLatest := want + ":latest"
			if full == wantLatest ||
				strings.TrimPrefix(full, "localhost/") == wantLatest ||
				strings.TrimPrefix(full, "docker.io/library/") == wantLatest ||
				strings.TrimPrefix(full, "docker.io/") == wantLatest {
				return true
			}
		}
	}
	return false
}

// listLinuxImages lists the images of the local node: with crictl the images of its container runtime,
// and with Buildah, if it works on the image store of the node, also the images that it built.
func listLinuxImages(nodeName string, withBuildah bool) ([]ContainerImage, error) {
	if nodeName == "" {
		nodeName = getNodeName()
	}
	var combined []ContainerImage
	seen := make(map[string]bool)

	addImages := func(images []ContainerImage) {
		for _, img := range images {
			key := fmt.Sprintf("%s:%s", img.Repository, img.Tag)
			if key != "<none>:<none>" {
				if seen[key] {
					continue
				}
				seen[key] = true
			} else {
				idKey := fmt.Sprintf("id:%s", img.ImageId)
				if seen[idKey] {
					continue
				}
				seen[idKey] = true
			}
			combined = append(combined, img)
		}
	}

	var buildahErr, crictlErr error
	if withBuildah {
		bImages, err := listBuildahImages(nodeName)
		if err == nil {
			addImages(bImages)
		} else {
			buildahErr = err
			slog.Debug("[Image] listBuildahImages failed", "error", err)
		}
	}

	if _, err := exec.LookPath("crictl"); err == nil {
		cImages, err := listCrictlImages(nodeName)
		if err == nil {
			addImages(cImages)
		} else {
			crictlErr = err
			slog.Debug("[Image] listCrictlImages failed", "error", err)
		}
	} else if !withBuildah {
		crictlErr = err
	}

	// without Buildah, crictl is the only source: a node whose runtime does not answer has no empty image list
	if !withBuildah && crictlErr != nil {
		return nil, fmt.Errorf("listing images failed (crictl: %w)", crictlErr)
	}
	if len(combined) == 0 && buildahErr != nil && crictlErr != nil {
		return nil, fmt.Errorf("listing images failed (buildah: %v, crictl: %v)", buildahErr, crictlErr)
	}

	// Filter out <none> entries for image IDs that have real tags
	hasRealTag := make(map[string]bool)
	for _, img := range combined {
		if img.Repository != "<none>" && img.Tag != "<none>" {
			hasRealTag[img.ImageId] = true
		}
	}

	var deduplicated []ContainerImage
	for _, img := range combined {
		if (img.Repository == "<none>" || img.Tag == "<none>") && hasRealTag[img.ImageId] {
			continue
		}
		deduplicated = append(deduplicated, img)
	}

	return deduplicated, nil
}

type flexibleSize string

func (f *flexibleSize) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || string(data) == "null" {
		*f = ""
		return nil
	}

	var str string
	if err := json.Unmarshal(data, &str); err == nil {
		*f = flexibleSize(str)
		return nil
	}

	var i int64
	if err := json.Unmarshal(data, &i); err == nil {
		*f = flexibleSize(strconv.FormatInt(i, 10))
		return nil
	}

	var u uint64
	if err := json.Unmarshal(data, &u); err == nil {
		*f = flexibleSize(strconv.FormatUint(u, 10))
		return nil
	}

	var fl float64
	if err := json.Unmarshal(data, &fl); err == nil {
		if fl >= math.MinInt64 && fl <= math.MaxInt64 && math.Trunc(fl) == fl {
			*f = flexibleSize(strconv.FormatInt(int64(fl), 10))
		} else {
			*f = flexibleSize(strconv.FormatFloat(fl, 'f', -1, 64))
		}
		return nil
	}

	return fmt.Errorf("flexibleSize: cannot unmarshal %s", string(data))
}

func (f flexibleSize) String() string {
	return string(f)
}

func listBuildahImages(nodeName string) ([]ContainerImage, error) {
	if nodeName == "" {
		nodeName = getNodeName()
	}
	output, err := exec.Command("buildah", "images", "--json").Output()
	if err != nil {
		return nil, fmt.Errorf("buildah images: %w", err)
	}

	var rawImages []struct {
		Id    string       `json:"id"`
		Names []string     `json:"names"`
		Size  flexibleSize `json:"size"`
	}

	if err := json.Unmarshal(output, &rawImages); err != nil {
		return nil, fmt.Errorf("parsing buildah output: %w", err)
	}

	var images []ContainerImage
	for _, img := range rawImages {
		shortId := img.Id
		if len(shortId) > 12 {
			shortId = shortId[:12]
		}

		names := img.Names
		if len(names) == 0 {
			names = []string{"<none>:<none>"}
		}

		for _, repoTag := range names {
			repo, tag := splitRepoTag(repoTag)
			images = append(images, ContainerImage{
				ImageId:    shortId,
				Repository: repo,
				Tag:        tag,
				Node:       nodeName,
				Size:       string(img.Size),
			})
		}
	}

	return images, nil
}

func listCrictlImages(nodeName string) ([]ContainerImage, error) {
	if nodeName == "" {
		nodeName = getNodeName()
	}
	output, err := exec.Command("crictl", "images", "-o", "json").Output()
	if err != nil {
		return nil, fmt.Errorf("crictl images: %w", err)
	}
	return parseCrictlImagesJSON(output, nodeName)
}

func parseCrictlImagesJSON(data []byte, nodeName string) ([]ContainerImage, error) {
	var result struct {
		Images []struct {
			Id          string       `json:"id"`
			RepoTags    []string     `json:"repoTags"`
			RepoDigests []string     `json:"repoDigests"`
			Size        flexibleSize `json:"size"`
		} `json:"images"`
	}

	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("parsing crictl output: %w", err)
	}

	var images []ContainerImage
	for _, img := range result.Images {
		shortId := strings.TrimPrefix(img.Id, "sha256:")
		if len(shortId) > 12 {
			shortId = shortId[:12]
		}

		tags := img.RepoTags
		if len(tags) == 0 {
			tags = []string{"<none>:<none>"}
		}

		for _, repoTag := range tags {
			repo, tag := splitRepoTag(repoTag)
			images = append(images, ContainerImage{
				ImageId:    shortId,
				Repository: repo,
				Tag:        tag,
				Node:       nodeName,
				Size:       string(img.Size),
			})
		}
	}

	return images, nil
}

func splitRepoTag(repoTag string) (repo string, tag string) {
	repo = "<none>"
	tag = "<none>"
	if repoTag != "" && repoTag != "<none>:<none>" {
		lastColon := strings.LastIndex(repoTag, ":")
		lastSlash := strings.LastIndex(repoTag, "/")
		if lastColon != -1 && lastColon > lastSlash {
			repo = repoTag[:lastColon]
			tag = repoTag[lastColon+1:]
		} else {
			repo = repoTag
		}
	}
	return repo, tag
}

func getNodeName() string {
	h, err := os.Hostname()
	if err == nil && h != "" {
		return strings.ToLower(h)
	}
	return "linux"
}

func (p *linuxImageProvider) loadK8sBaselineImages() map[string]bool {
	baseline := make(map[string]bool)
	if p.installDir == "" {
		return baseline
	}
	jsonPath := filepath.Join(p.installDir, "cfg", "kubernetes-images.json")
	data, err := os.ReadFile(jsonPath)
	if err != nil {
		return baseline
	}

	var strList []string
	if err := json.Unmarshal(data, &strList); err == nil {
		for _, item := range strList {
			if trimmed := strings.ToLower(strings.TrimSpace(item)); trimmed != "" {
				baseline[trimmed] = true
			}
		}
		return baseline
	}

	var objMap map[string]any
	if err := json.Unmarshal(data, &objMap); err == nil {
		for _, v := range objMap {
			if list, ok := v.([]any); ok {
				for _, elem := range list {
					if s, ok := elem.(string); ok {
						if trimmed := strings.ToLower(strings.TrimSpace(s)); trimmed != "" {
							baseline[trimmed] = true
						}
					}
				}
			}
		}
	}
	return baseline
}

func (p *linuxImageProvider) effectiveDefaultRegistry() string {
	if p.installDir != "" {
		if reg, err := config.ReadDefaultRegistry(p.installDir); err == nil && reg != "" {
			return reg
		}
	}
	return fallbackDefaultRegistry
}

func isK8sBaselineImage(repo, tag string, baseline map[string]bool, defaultRegistry string) bool {
	if isK8sImage(repo, defaultRegistry) {
		return true
	}
	if len(baseline) == 0 {
		return false
	}
	lowerRepo := strings.ToLower(repo)
	if baseline[lowerRepo] {
		return true
	}
	if tag != "" && tag != "<none>" {
		if baseline[lowerRepo+":"+strings.ToLower(tag)] {
			return true
		}
	}
	return false
}

func isWindowsPauseImage(repo string) bool {
	lower := strings.ToLower(repo)
	return strings.Contains(lower, "pause-win") || strings.Contains(lower, "/pause")
}

func isK8sImage(repo, defaultRegistry string) bool {
	k8sPrefixes := []string{
		"registry.k8s.io/",
		"k8s.gcr.io/",
		"docker.io/flannel",
		"docker.io/calico",
		"quay.io/coreos",
	}
	if defaultRegistry != "" {
		k8sPrefixes = append(k8sPrefixes,
			defaultRegistry+"/k2s-clusterip-webhook",
			defaultRegistry+"/k2s-pause-win",
		)
	}
	for _, prefix := range k8sPrefixes {
		if strings.HasPrefix(repo, prefix) {
			return true
		}
	}
	return false
}

func (p *linuxImageProvider) listLinuxRegistries() ([]string, error) {
	if p.usesContainerd() {
		regDir := p.effectiveContainerdRegistriesDir()
		entries, err := os.ReadDir(regDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			return nil, err
		}
		var registries []string
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			if _, err := os.Stat(filepath.Join(regDir, entry.Name(), "hosts.toml")); err == nil {
				registries = append(registries, entry.Name())
			}
		}
		return registries, nil
	}
	regDir := p.effectiveRegistriesDir()
	entries, err := os.ReadDir(regDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}

	locRegex := regexp.MustCompile(`(?m)^\s*location\s*=\s*["']?([^"'\s]+)["']?`)
	var registries []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".conf") {
			continue
		}
		fname := entry.Name()
		if fname == "crio.conf" || fname == "shortnames.conf" || strings.HasPrefix(fname, "00-") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(regDir, fname))
		if err != nil {
			continue
		}
		if m := locRegex.FindSubmatch(data); len(m) > 1 {
			registries = append(registries, string(m[1]))
		} else {
			registries = append(registries, strings.TrimSuffix(fname, ".conf"))
		}
	}
	return registries, nil
}

func (p *linuxImageProvider) queryLocalRegistry(ctx context.Context, nodeName string) (string, []PushedImage) {
	var registryHost string
	for _, r := range p.getRegistriesFromConfig() {
		if r == "k2s.registry.local" || r == "k2s.registry.local:30500" || strings.HasPrefix(r, "k2s.registry.local:") {
			registryHost = r
			break
		}
	}
	if registryHost == "" {
		return "", nil
	}

	client := p.effectiveHTTPClient(3 * time.Second)
	authHeader := p.lookupRegistryBasicAuth(registryHost)

	var baseURLs []string
	if strings.Contains(registryHost, ":") {
		baseURLs = append(baseURLs, "http://"+registryHost)
	} else {
		baseURLs = append(baseURLs, "https://"+registryHost, "http://"+registryHost)
	}
	baseURLs = append(baseURLs, "http://127.0.0.1:30500")

	for _, baseURL := range baseURLs {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v2/_catalog", nil)
		if err != nil {
			continue
		}
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			continue
		}
		var catalog struct {
			Repositories []string `json:"repositories"`
		}
		decErr := json.NewDecoder(resp.Body).Decode(&catalog)
		resp.Body.Close()
		if decErr != nil {
			continue
		}

		var pushed []PushedImage
		for _, repo := range catalog.Repositories {
			tagReq, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/v2/%s/tags/list", baseURL, repo), nil)
			if err != nil {
				continue
			}
			if authHeader != "" {
				tagReq.Header.Set("Authorization", authHeader)
			}
			tagResp, err := client.Do(tagReq)
			if err != nil {
				continue
			}
			if tagResp.StatusCode != http.StatusOK {
				tagResp.Body.Close()
				continue
			}
			var tagList struct {
				Tags []string `json:"tags"`
			}
			tErr := json.NewDecoder(tagResp.Body).Decode(&tagList)
			tagResp.Body.Close()
			if tErr != nil {
				continue
			}
			for _, tag := range tagList.Tags {
				pushed = append(pushed, PushedImage{
					Name: fmt.Sprintf("%s/%s", registryHost, repo),
					Tag:  tag,
					Node: nodeName,
				})
			}
		}
		return registryHost, pushed
	}

	return registryHost, nil
}

func (p *linuxImageProvider) lookupRegistryBasicAuth(registryHost string) string {
	data, err := os.ReadFile(p.effectiveAuthFilePath())
	if err != nil {
		return ""
	}
	var authCfg struct {
		Auths map[string]struct {
			Auth     string `json:"auth"`
			Username string `json:"username"`
			Password string `json:"password"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(data, &authCfg); err != nil {
		return ""
	}
	candidates := []string{
		registryHost,
		"https://" + registryHost,
		"http://" + registryHost,
	}
	for _, key := range candidates {
		if entry, ok := authCfg.Auths[key]; ok {
			if entry.Auth != "" {
				return "Basic " + entry.Auth
			}
			if entry.Username != "" {
				return "Basic " + base64.StdEncoding.EncodeToString([]byte(entry.Username+":"+entry.Password))
			}
		}
	}
	return ""
}

func (p *linuxImageProvider) getRegistriesFromConfig() []string {
	configDir := p.configDir
	if configDir == "" {
		configDir = host.K2sConfigDir()
	}
	configPath := filepath.Join(configDir, definitions.K2sRuntimeConfigFileName)
	cfgMap, err := kJson.FromFile[map[string]any](configPath)
	if err != nil {
		return nil
	}
	var res []string
	if raw, ok := (*cfgMap)["Registries"]; ok && raw != nil {
		if list, ok := raw.([]any); ok {
			for _, item := range list {
				if s, ok := item.(string); ok {
					res = append(res, s)
				}
			}
		}
	}
	return res
}

func (p *linuxImageProvider) removeFromRegistry(cfg ImageRemoveConfig) error {
	imageName := cfg.ImageName
	if imageName == "" {
		return fmt.Errorf("image name is required to remove image from registry")
	}

	registryHost := "k2s.registry.local"
	registries := p.getRegistriesFromConfig()
	for _, r := range registries {
		if strings.Contains(r, "k2s.registry") {
			registryHost = r
			break
		}
	}

	trimmed := imageName
	if strings.HasPrefix(trimmed, registryHost+"/") {
		trimmed = strings.TrimPrefix(trimmed, registryHost+"/")
	} else if idx := strings.Index(trimmed, "/"); idx != -1 && strings.Contains(trimmed[:idx], ".") {
		registryHost = trimmed[:idx]
		trimmed = trimmed[idx+1:]
	}

	colonIdx := strings.LastIndex(trimmed, ":")
	if colonIdx == -1 {
		return fmt.Errorf("tag is required in image name to remove from registry: %s", imageName)
	}
	repo := trimmed[:colonIdx]
	tag := trimmed[colonIdx+1:]

	var urls []string
	if strings.Contains(registryHost, ":") {
		urls = append(urls, "http://"+registryHost)
	} else {
		urls = append(urls, "https://"+registryHost, "http://"+registryHost)
	}
	urls = append(urls, "http://127.0.0.1:30500", "http://k2s.registry.local:30500")

	client := p.effectiveHTTPClient(10 * time.Second)
	authHeader := p.lookupRegistryBasicAuth(registryHost)

	var lastErr error
	for _, baseURL := range urls {
		manifestURL := fmt.Sprintf("%s/v2/%s/manifests/%s", baseURL, repo, tag)
		req, err := http.NewRequest(http.MethodGet, manifestURL, nil)
		if err != nil {
			lastErr = err
			continue
		}
		req.Header.Set("Accept", "application/vnd.docker.distribution.manifest.v2+json, application/vnd.oci.image.manifest.v1+json")
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("registry %s returned status %d for manifest", baseURL, resp.StatusCode)
			continue
		}

		digest := resp.Header.Get("Docker-Content-Digest")
		deleteRef := digest
		if deleteRef == "" {
			deleteRef = tag
		}

		delURL := fmt.Sprintf("%s/v2/%s/manifests/%s", baseURL, repo, deleteRef)
		delReq, err := http.NewRequest(http.MethodDelete, delURL, nil)
		if err != nil {
			lastErr = err
			continue
		}
		if authHeader != "" {
			delReq.Header.Set("Authorization", authHeader)
		}
		delResp, err := client.Do(delReq)
		if err != nil {
			lastErr = err
			continue
		}
		delResp.Body.Close()
		if delResp.StatusCode == http.StatusOK || delResp.StatusCode == http.StatusAccepted || delResp.StatusCode == http.StatusNoContent {
			slog.Info("[Image] Successfully removed image from registry", "image", imageName, "url", delURL)
			return nil
		}
		lastErr = fmt.Errorf("registry returned status %d when deleting manifest", delResp.StatusCode)
	}

	return fmt.Errorf("failed to remove image '%s' from registry: %w", imageName, lastErr)
}

// exportWithContext exports an image from the local node only; used by system backup.
func (p *linuxImageProvider) exportWithContext(ctx context.Context, cfg ImageExportConfig) error {
	return p.exportLinuxImage(ctx, cfg, cfg.OutputPath)
}
