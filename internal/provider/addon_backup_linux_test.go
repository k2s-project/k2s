// SPDX-FileCopyrightText: © 2026 The K2s Authors
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/k2s-project/k2s/internal/definitions"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Linux addon backup and restore", func() {
	It("rejects addons without a Linux implementation", func() {
		testBackupRejectsAddonsWithoutLinuxImplementation(newAddonBackupTestT())
	})
	It("requires an enabled addon", func() {
		testBackupRequiresEnabledAddon(newAddonBackupTestT())
	})
	It("rejects registry operation locks for non-root callers", func() {
		testRegistryOperationLockRequiresRoot(newAddonBackupTestT())
	})
	It("archives the registry repository and minimal ConfigMap", func() {
		testBackupRegistryArchivesRepositoryAndMinimalConfigMap(newAddonBackupTestT())
	})
	It("does not archive while registry pods remain and restores their replica count", func() {
		testBackupRegistryAbortsIfPodsDoNotTerminate(newAddonBackupTestT())
	})
	It("keeps the registry data archive when the ConfigMap is missing", func() {
		testBackupRegistryWithoutConfigMapKeepsDataArchive(newAddonBackupTestT())
	})
	It("fails when exporting the registry ConfigMap fails", func() {
		testBackupRegistryFailsOnConfigMapExportErrors(newAddonBackupTestT())
	})
	It("fails when the registry repository directory is missing", func() {
		testBackupRegistryFailsWithoutRepositoryDirectory(newAddonBackupTestT())
	})
	It("exports the nginx controller ConfigMap and skips a missing ingress", func() {
		testBackupIngressNginxExportsControllerConfigAndSkipsMissingIngress(newAddonBackupTestT())
	})
	It("requires the Traefik cluster-local ingress", func() {
		testBackupIngressTraefikRequiresClusterLocalIngress(newAddonBackupTestT())
	})
	It("rejects unsupported restore inputs before enabling the addon", func() {
		testRestoreRejectsUnsupportedInputsBeforeEnablingTheAddon(newAddonBackupTestT())
	})
	It("replaces the registry repository with backup content", func() {
		testRestoreRegistryReplacesRepositoryWithBackupContent(newAddonBackupTestT())
	})
	It("requires the registry repository archive", func() {
		testRestoreRegistryRequiresRepositoryArchive(newAddonBackupTestT())
	})
	It("reports restore-specific guidance for Linux-incompatible selectors", func() {
		testRestoreSelectorHasLinuxSpecificGuidance(newAddonBackupTestT())
	})
	It("binds kubectl arguments to the validated kubeconfig and context", func() {
		testRegistryKubectlArgsUseValidatedKubeconfig(newAddonBackupTestT())
	})
	It("returns ConfigMap apply errors after bringing the registry back up", func() {
		testRestoreRegistryReturnsConfigMapApplyErrors(newAddonBackupTestT())
	})
	It("replaces conflicting objects when applying backup files", func() {
		testApplyBackupFilesReplacesObjectsOnConflict(newAddonBackupTestT())
	})
	It("rejects invalid registry archives before touching the registry", func() {
		testRestoreRegistryRejectsInvalidArchivesBeforeTouchingTheRegistry(newAddonBackupTestT())
	})
	It("accepts hard links inside the registry repository", func() {
		testValidateRepositoryArchiveAcceptsHardLinksInsideRepository(newAddonBackupTestT())
	})
	It("rejects registry restores without an archive before enabling", func() {
		testRestoreRegistryBackupWithoutArchiveIsRejectedBeforeEnabling(newAddonBackupTestT())
	})
	It("aborts when registry pods do not terminate", func() {
		testRestoreRegistryAbortsWhenPodsDoNotTerminate(newAddonBackupTestT())
	})
	It("aborts when the registry pod termination deadline has expired", func() {
		testRestoreRegistryAbortsWhenTerminationDeadlineIsExpired(newAddonBackupTestT())
	})
	It("preserves repository data and scales up after extraction fails", func() {
		testRestoreRegistryKeepsRepositoryAndScalesUpWhenExtractionFails(newAddonBackupTestT())
	})
	It("does not replace objects for unrelated conflict text", func() {
		testApplyBackupFilesDoesNotReplaceOnUnrelatedConflictText(newAddonBackupTestT())
	})
	It("fails on other backup file application errors", func() {
		testApplyBackupFilesFailsOnOtherErrors(newAddonBackupTestT())
	})
	It("refuses a registry restore when the previous repository exists", func() {
		testRestoreRegistryRefusesWhenPreviousRepositoryExists(newAddonBackupTestT())
	})
	It("validates allowed restore resources and their Kubernetes identities", func() {
		testRestoreRejectsUnexpectedResourcesAndIdentities(newAddonBackupTestT())
	})
	It("rejects empty or incomplete Linux addon backups before enabling", func() {
		testRestoreRejectsEmptyOrIncompleteBackups(newAddonBackupTestT())
	})
	It("persists Linux ingress enable options in runtime configuration", func() {
		testLinuxIngressEnableOptionIsPersisted(newAddonBackupTestT())
	})
	It("replaces mounted registry repositories and recovers failed swaps", func() {
		testMountedRegistryRepositoryReplacement(newAddonBackupTestT())
	})
	It("restores registry replicas when restore context is cancelled", func() {
		testRegistryRestoreCancellationTriggersRecovery(newAddonBackupTestT())
	})
	It("cancels and waits for addon subprocesses", func() {
		testLinuxAddonCommandCancellation(newAddonBackupTestT())
	})
})

type addonBackupTestT struct {
	ginkgoT FullGinkgoTInterface
}

func newAddonBackupTestT() addonBackupTestT {
	return addonBackupTestT{ginkgoT: GinkgoT()}
}

func (t addonBackupTestT) Cleanup(f func()) { t.ginkgoT.Cleanup(f) }
func (t addonBackupTestT) Errorf(format string, args ...any) {
	Expect(false).To(BeTrue(), fmt.Sprintf(format, args...))
}
func (t addonBackupTestT) Fatal(args ...any) {
	Expect(false).To(BeTrue(), fmt.Sprint(args...))
	t.ginkgoT.FailNow()
}
func (t addonBackupTestT) Fatalf(format string, args ...any) {
	Expect(false).To(BeTrue(), fmt.Sprintf(format, args...))
	t.ginkgoT.FailNow()
}
func (t addonBackupTestT) Helper()         { t.ginkgoT.Helper() }
func (t addonBackupTestT) TempDir() string { return t.ginkgoT.TempDir() }

// fakeAddonCommands replaces linuxAddonCommandOutput for a test. kubectl calls
// are answered by the handler; sudo calls run the wrapped command without sudo
// so that archives are really created and extracted in temporary directories.
type fakeAddonCommands struct {
	calls   []string
	kubectl func(args []string) ([]byte, error)
}

func stubAddonCommands(t addonBackupTestT, kubectl func(args []string) ([]byte, error)) *fakeAddonCommands {
	t.Helper()
	fake := &fakeAddonCommands{kubectl: kubectl}
	original := linuxAddonCommandOutput
	originalWithContext := linuxAddonCommandOutputWithContext
	originalKubectlArgs := registryKubectlArgs
	registryKubectlArgs = func() ([]string, error) { return nil, nil }
	run := func(name string, args ...string) ([]byte, error) {
		fake.calls = append(fake.calls, strings.Join(append([]string{name}, args...), " "))
		switch name {
		case "kubectl":
			if fake.kubectl == nil {
				t.Fatalf("unexpected kubectl call: %v", args)
			}
			return fake.kubectl(args)
		case "sudo":
			out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
			if err != nil {
				return out, errors.New(string(out))
			}
			return out, nil
		default:
			t.Fatalf("unexpected command: %s %v", name, args)
			return nil, nil
		}
	}
	linuxAddonCommandOutput = run
	linuxAddonCommandOutputWithContext = func(_ context.Context, name string, args ...string) ([]byte, error) {
		return run(name, args...)
	}
	t.Cleanup(func() {
		linuxAddonCommandOutput = original
		linuxAddonCommandOutputWithContext = originalWithContext
		registryKubectlArgs = originalKubectlArgs
	})
	return fake
}

func stubRegistryBackupCommands(t addonBackupTestT, replicas int, kubectl func(args []string) ([]byte, error), pods ...func(args []string) ([]byte, error)) *fakeAddonCommands {
	return stubAddonCommands(t, func(args []string) ([]byte, error) {
		switch {
		case strings.Join(args, " ") == "get statefulset registry -n registry -o jsonpath={.spec.replicas}":
			return []byte(strconv.Itoa(replicas)), nil
		case strings.HasPrefix(strings.Join(args, " "), "scale statefulset registry -n registry --replicas="):
			return nil, nil
		case strings.HasPrefix(strings.Join(args, " "), "rollout status statefulset registry -n registry --timeout="):
			return nil, nil
		case strings.HasPrefix(strings.Join(args, " "), "get pods -n registry -l app=registry -o name"):
			if len(pods) > 0 {
				return pods[0](args)
			}
			return nil, nil
		default:
			if kubectl == nil {
				t.Fatalf("unexpected kubectl call: %v", args)
			}
			return kubectl(args)
		}
	})
}

var requestTimeoutPattern = regexp.MustCompile(`--request-timeout=\d+s`)

func (f *fakeAddonCommands) kubectlCalls() []string {
	var calls []string
	for _, call := range f.calls {
		if strings.HasPrefix(call, "kubectl ") {
			// The request timeout depends on the time left, so keep it out of exact comparisons.
			calls = append(calls, requestTimeoutPattern.ReplaceAllString(strings.TrimPrefix(call, "kubectl "), "--request-timeout=<n>s"))
		}
	}
	return calls
}

func useRegistryDataDir(t addonBackupTestT) string {
	t.Helper()
	dir := t.TempDir()
	original := linuxRegistryDataDir
	linuxRegistryDataDir = dir
	t.Cleanup(func() { linuxRegistryDataDir = original })
	return dir
}

func newBackupTestProvider(t addonBackupTestT, enabledAddons ...map[string]string) *linuxAddonProvider {
	t.Helper()
	originalLockPath := registryOperationLockPath
	registryOperationLockPath = filepath.Join(t.TempDir(), "registry-addon.lock")
	originalIsRoot := registryOperationIsRoot
	registryOperationIsRoot = func() bool { return true }
	t.Cleanup(func() {
		registryOperationLockPath = originalLockPath
		registryOperationIsRoot = originalIsRoot
	})
	configDir := t.TempDir()
	data, err := json.Marshal(map[string]any{"EnabledAddons": enabledAddons})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, definitions.K2sRuntimeConfigFileName), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return &linuxAddonProvider{installDir: t.TempDir(), configDir: configDir}
}

func writeTestFile(t addonBackupTestT, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readBackupManifest(t addonBackupTestT, backupDir string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(backupDir, addonBackupManifestFileName))
	if err != nil {
		t.Fatalf("backup.json not written: %v", err)
	}
	var manifest map[string]any
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("backup.json is invalid: %v", err)
	}
	return manifest
}

func tarGzEntries(t addonBackupTestT, path string) []string {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(gz)
	var names []string
	for {
		header, err := reader.Next()
		if err == io.EOF {
			return names
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, strings.TrimSuffix(header.Name, "/"))
	}
}

func notFound(kind, name string) error {
	return errors.New(`Error from server (NotFound): ` + kind + ` "` + name + `" not found`)
}

const registryConfigMapJSON = `{
  "apiVersion": "v1",
  "kind": "ConfigMap",
  "metadata": {"name": "registry-config", "namespace": "registry", "resourceVersion": "4711", "managedFields": [{"manager": "kubectl"}]},
  "data": {"config.yml": "version: 0.1\n"}
}`

func testBackupRejectsAddonsWithoutLinuxImplementation(t addonBackupTestT) {
	fake := stubAddonCommands(t, nil)
	p := newBackupTestProvider(t, map[string]string{"Name": "monitoring"})
	backupDir := t.TempDir()

	err := p.Backup(AddonBackupConfig{AddonName: "monitoring", Implementation: "monitoring", BackupDir: backupDir})

	if !errors.Is(err, ErrNotSupported) || !strings.Contains(err.Error(), "'ingress nginx', 'ingress traefik', 'registry'") {
		t.Fatalf("expected NotSupportedError listing the supported addons, got: %v", err)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("expected no commands, got: %v", fake.calls)
	}
	if _, err := os.Stat(filepath.Join(backupDir, addonBackupManifestFileName)); !os.IsNotExist(err) {
		t.Fatalf("expected no backup.json, got stat error: %v", err)
	}
}

func testBackupRequiresEnabledAddon(t addonBackupTestT) {
	fake := stubAddonCommands(t, nil)
	p := newBackupTestProvider(t, map[string]string{"Name": "ingress", "Implementation": "traefik"})

	err := p.Backup(AddonBackupConfig{AddonName: "ingress", Implementation: "nginx", BackupDir: t.TempDir()})

	if err == nil || !strings.Contains(err.Error(), "addon 'ingress nginx' is not enabled") {
		t.Fatalf("expected not-enabled error, got: %v", err)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("expected no commands, got: %v", fake.calls)
	}
}

func testBackupRegistryArchivesRepositoryAndMinimalConfigMap(t addonBackupTestT) {
	dataDir := useRegistryDataDir(t)
	writeTestFile(t, filepath.Join(dataDir, "repository", "docker", "registry", "v2", "blobs", "data"), "layer")
	writeTestFile(t, filepath.Join(dataDir, "auth", "htpasswd"), "secret")
	fake := stubRegistryBackupCommands(t, 3, func(args []string) ([]byte, error) {
		if strings.Join(args, " ") != "get configmap registry-config -n registry -o json" {
			t.Fatalf("unexpected kubectl call: %v", args)
		}
		return []byte(registryConfigMapJSON), nil
	})
	p := newBackupTestProvider(t, map[string]string{"Name": "registry"})
	backupDir := t.TempDir()

	if err := p.Backup(AddonBackupConfig{AddonName: "registry", Implementation: "registry", BackupDir: backupDir}); err != nil {
		t.Fatalf("Backup() failed: %v", err)
	}

	manifest := readBackupManifest(t, backupDir)
	if manifest["addon"] != "registry" || manifest["k2sVersion"] == "" || manifest["createdAt"] == "" {
		t.Fatalf("unexpected backup.json: %v", manifest)
	}
	if _, ok := manifest["implementation"]; ok {
		t.Fatalf("single-implementation addon must not record an implementation: %v", manifest)
	}
	if files, _ := json.Marshal(manifest["files"]); string(files) != `["registry-repository.tar.gz","registry-config.json"]` {
		t.Fatalf("unexpected files: %s", files)
	}

	entries := tarGzEntries(t, filepath.Join(backupDir, registryRepositoryArchive))
	if !slices.Contains(entries, "repository/docker/registry/v2/blobs/data") {
		t.Fatalf("archive must keep the 'repository/' prefix used by Windows backups, got: %v", entries)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry, "auth") {
			t.Fatalf("archive must only contain the repository, got: %v", entries)
		}
	}

	var configMap map[string]any
	data, err := os.ReadFile(filepath.Join(backupDir, registryConfigBackupFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &configMap); err != nil {
		t.Fatal(err)
	}
	metadata, _ := json.Marshal(configMap["metadata"])
	if string(metadata) != `{"name":"registry-config","namespace":"registry"}` {
		t.Fatalf("expected metadata without resourceVersion/managedFields, got: %s", metadata)
	}
	if dataField, _ := json.Marshal(configMap["data"]); string(dataField) != `{"config.yml":"version: 0.1\n"}` {
		t.Fatalf("unexpected ConfigMap data: %s", dataField)
	}
	podsIndex := slices.IndexFunc(fake.calls, func(call string) bool { return strings.HasPrefix(call, "kubectl get pods ") })
	archiveIndex := slices.IndexFunc(fake.calls, func(call string) bool { return strings.HasPrefix(call, "sudo tar ") })
	scaleUpIndex := slices.Index(fake.calls, "kubectl scale statefulset registry -n registry --replicas=3")
	if podsIndex < 0 || archiveIndex <= podsIndex || scaleUpIndex <= archiveIndex {
		t.Fatalf("expected registry pods to terminate before archiving and replica count to be restored after, got: %v", fake.calls)
	}
	if !slices.Contains(fake.kubectlCalls(), "scale statefulset registry -n registry --replicas=3") {
		t.Fatalf("expected original replica count to be restored, got: %v", fake.kubectlCalls())
	}
}

func testBackupRegistryAbortsIfPodsDoNotTerminate(t addonBackupTestT) {
	dataDir := useRegistryDataDir(t)
	writeTestFile(t, filepath.Join(dataDir, "repository", "blob"), "layer")
	originalTimeout := registryPodsTerminationTimeout
	registryPodsTerminationTimeout = time.Millisecond
	t.Cleanup(func() { registryPodsTerminationTimeout = originalTimeout })
	fake := stubRegistryBackupCommands(t, 2, nil, func(args []string) ([]byte, error) {
		return []byte("pod/registry-0"), nil
	})
	p := newBackupTestProvider(t, map[string]string{"Name": "registry"})
	backupDir := t.TempDir()

	err := p.Backup(AddonBackupConfig{AddonName: "registry", Implementation: "registry", BackupDir: backupDir})

	if err == nil || !strings.Contains(err.Error(), "registry pods did not terminate") {
		t.Fatalf("expected backup to abort when registry pods remain, got: %v", err)
	}
	if _, err := os.Stat(filepath.Join(backupDir, registryRepositoryArchive)); !os.IsNotExist(err) {
		t.Fatalf("expected no archive when registry pods remain, got stat error: %v", err)
	}
	if slices.Contains(fake.calls, "sudo tar -czf "+filepath.Join(backupDir, registryRepositoryArchive)+" -C "+dataDir+" repository") {
		t.Fatalf("expected tar not to run while registry pods remain, got: %v", fake.calls)
	}
	if !slices.Contains(fake.kubectlCalls(), "scale statefulset registry -n registry --replicas=2") {
		t.Fatalf("expected original replica count to be restored after wait failure, got: %v", fake.kubectlCalls())
	}
}

func testBackupRegistryWithoutConfigMapKeepsDataArchive(t addonBackupTestT) {
	dataDir := useRegistryDataDir(t)
	writeTestFile(t, filepath.Join(dataDir, "repository", "blob"), "layer")
	stubRegistryBackupCommands(t, 1, func(args []string) ([]byte, error) {
		return nil, notFound("configmaps", "registry-config")
	})
	p := newBackupTestProvider(t, map[string]string{"Name": "registry"})
	backupDir := t.TempDir()

	if err := p.Backup(AddonBackupConfig{AddonName: "registry", Implementation: "registry", BackupDir: backupDir}); err != nil {
		t.Fatalf("Backup() failed: %v", err)
	}

	if files, _ := json.Marshal(readBackupManifest(t, backupDir)["files"]); string(files) != `["registry-repository.tar.gz"]` {
		t.Fatalf("unexpected files: %s", files)
	}
}

func testBackupRegistryFailsOnConfigMapExportErrors(t addonBackupTestT) {
	dataDir := useRegistryDataDir(t)
	writeTestFile(t, filepath.Join(dataDir, "repository", "blob"), "layer")
	fake := stubRegistryBackupCommands(t, 1, func(args []string) ([]byte, error) {
		return nil, errors.New("Unable to connect to the server: dial tcp 172.19.1.100:6443: connect: connection refused")
	})
	p := newBackupTestProvider(t, map[string]string{"Name": "registry"})
	backupDir := t.TempDir()

	err := p.Backup(AddonBackupConfig{AddonName: "registry", Implementation: "registry", BackupDir: backupDir})

	if err == nil || !strings.Contains(err.Error(), "backup of addon 'registry' failed") {
		t.Fatalf("expected backup failure, got: %v", err)
	}
	if _, err := os.Stat(filepath.Join(backupDir, addonBackupManifestFileName)); !os.IsNotExist(err) {
		t.Fatalf("expected no backup.json after a failed backup, got stat error: %v", err)
	}
	if !slices.Contains(fake.kubectlCalls(), "scale statefulset registry -n registry --replicas=1") {
		t.Fatalf("expected registry replicas to be restored after backup failure, got: %v", fake.kubectlCalls())
	}
}

func testBackupRegistryFailsWithoutRepositoryDirectory(t addonBackupTestT) {
	useRegistryDataDir(t)
	fake := stubAddonCommands(t, nil)
	p := newBackupTestProvider(t, map[string]string{"Name": "registry"})

	err := p.Backup(AddonBackupConfig{AddonName: "registry", Implementation: "registry", BackupDir: t.TempDir()})

	if err == nil || !strings.Contains(err.Error(), "repository") {
		t.Fatalf("expected missing repository error, got: %v", err)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("expected no commands, got: %v", fake.calls)
	}
}

func testBackupIngressNginxExportsControllerConfigAndSkipsMissingIngress(t addonBackupTestT) {
	const configMapYAML = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: ingress-nginx-controller\n"
	fake := stubAddonCommands(t, func(args []string) ([]byte, error) {
		switch strings.Join(args, " ") {
		case "get namespace ingress-nginx":
			return []byte("namespace/ingress-nginx"), nil
		case "get configmap ingress-nginx-controller -n ingress-nginx -o yaml":
			return []byte(configMapYAML), nil
		case "get ingress nginx-cluster-local -n ingress-nginx -o yaml":
			return nil, notFound("ingresses.networking.k8s.io", "nginx-cluster-local")
		}
		t.Fatalf("unexpected kubectl call: %v", args)
		return nil, nil
	})
	p := newBackupTestProvider(t, map[string]string{"Name": "ingress", "Implementation": "nginx"})
	configPath := filepath.Join(p.configDir, definitions.K2sRuntimeConfigFileName)
	configData, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var runtimeConfig map[string]any
	if err := json.Unmarshal(configData, &runtimeConfig); err != nil {
		t.Fatal(err)
	}
	runtimeConfig["EnabledAddons"].([]any)[0].(map[string]any)["OmitCertMgr"] = true
	configData, err = json.Marshal(runtimeConfig)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, configData, 0o600); err != nil {
		t.Fatal(err)
	}
	backupDir := t.TempDir()

	if err := p.Backup(AddonBackupConfig{AddonName: "ingress", Implementation: "nginx", BackupDir: backupDir}); err != nil {
		t.Fatalf("Backup() failed: %v", err)
	}

	manifest := readBackupManifest(t, backupDir)
	if manifest["addon"] != "ingress" || manifest["implementation"] != "nginx" {
		t.Fatalf("unexpected backup.json: %v", manifest)
	}
	if manifest["omitCertMgr"] != true {
		t.Fatalf("expected backup to preserve omitCertMgr, got: %v", manifest["omitCertMgr"])
	}
	if files, _ := json.Marshal(manifest["files"]); string(files) != `["ingress-nginx-controller-configmap.yaml"]` {
		t.Fatalf("unexpected files: %s", files)
	}
	if data, _ := os.ReadFile(filepath.Join(backupDir, "ingress-nginx-controller-configmap.yaml")); string(data) != configMapYAML {
		t.Fatalf("unexpected exported ConfigMap: %q", data)
	}
	if len(fake.kubectlCalls()) != 3 {
		t.Fatalf("unexpected kubectl calls: %v", fake.kubectlCalls())
	}
}

func testBackupIngressTraefikRequiresClusterLocalIngress(t addonBackupTestT) {
	stubAddonCommands(t, func(args []string) ([]byte, error) {
		if strings.Join(args, " ") == "get namespace ingress-traefik" {
			return []byte("namespace/ingress-traefik"), nil
		}
		return nil, notFound("ingresses.networking.k8s.io", "traefik-cluster-local")
	})
	p := newBackupTestProvider(t, map[string]string{"Name": "ingress", "Implementation": "traefik"})

	err := p.Backup(AddonBackupConfig{AddonName: "ingress", Implementation: "traefik", BackupDir: t.TempDir()})

	if err == nil || !strings.Contains(err.Error(), "exporting ingress 'traefik-cluster-local' failed") {
		t.Fatalf("expected export failure, got: %v", err)
	}
}

func testRestoreRejectsUnsupportedInputsBeforeEnablingTheAddon(t addonBackupTestT) {
	validBackup := t.TempDir()
	writeTestFile(t, filepath.Join(validBackup, addonBackupManifestFileName), `{"k2sVersion":"v1","addon":"registry","files":[]}`)

	traversalBackup := t.TempDir()
	writeTestFile(t, filepath.Join(traversalBackup, addonBackupManifestFileName), `{"k2sVersion":"v1","addon":"registry","files":["../registry-repository.tar.gz"]}`)

	missingFileBackup := t.TempDir()
	writeTestFile(t, filepath.Join(missingFileBackup, addonBackupManifestFileName), `{"k2sVersion":"v1","addon":"registry","files":["registry-repository.tar.gz"]}`)

	directoryEntryBackup := t.TempDir()
	writeTestFile(t, filepath.Join(directoryEntryBackup, addonBackupManifestFileName), `{"k2sVersion":"v1","addon":"ingress","files":["manifests"]}`)
	if err := os.Mkdir(filepath.Join(directoryEntryBackup, "manifests"), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range map[string]struct {
		cfg     AddonRestoreConfig
		want    string
		notSupp bool
	}{
		"unsupported addon": {
			cfg:     AddonRestoreConfig{AddonName: "dashboard", Implementation: "dashboard", BackupDir: validBackup},
			want:    "cannot be backed up or restored on Linux hosts",
			notSupp: true,
		},
		"infrastructure placement": {
			cfg:     AddonRestoreConfig{AddonName: "registry", Implementation: "registry", BackupDir: validBackup, InfraNodeSelector: "kubernetes.io/hostname=infra-1"},
			want:    "Windows-hosted",
			notSupp: true,
		},
		"path traversal": {
			cfg:  AddonRestoreConfig{AddonName: "registry", Implementation: "registry", BackupDir: traversalBackup},
			want: "is not a plain file name",
		},
		"missing backup file": {
			cfg:  AddonRestoreConfig{AddonName: "registry", Implementation: "registry", BackupDir: missingFileBackup},
			want: "backup file 'registry-repository.tar.gz' not found",
		},
		"directory entry": {
			cfg:  AddonRestoreConfig{AddonName: "ingress", Implementation: "traefik", BackupDir: directoryEntryBackup},
			want: "is not a regular file",
		},
		"missing backup.json": {
			cfg:  AddonRestoreConfig{AddonName: "registry", Implementation: "registry", BackupDir: t.TempDir()},
			want: "reading backup.json failed",
		},
	} {
		fake := stubAddonCommands(t, nil)
		p := newBackupTestProvider(t)

		err := p.Restore(tc.cfg)

		if err == nil || !strings.Contains(err.Error(), tc.want) || errors.Is(err, ErrNotSupported) != tc.notSupp {
			t.Fatalf("expected error containing %q (not supported: %v), got: %v", tc.want, tc.notSupp, err)
		}
		if len(fake.calls) != 0 {
			t.Fatalf("expected no commands, got: %v", fake.calls)
		}
	}
}

func testRestoreRegistryReplacesRepositoryWithBackupContent(t addonBackupTestT) {
	// Create the backup from one data directory ...
	sourceDir := useRegistryDataDir(t)
	writeTestFile(t, filepath.Join(sourceDir, "repository", "docker", "registry", "v2", "blobs", "data"), "layer")
	stubRegistryBackupCommands(t, 1, func(args []string) ([]byte, error) {
		return []byte(registryConfigMapJSON), nil
	})
	backupDir := t.TempDir()
	files, err := backupRegistry(backupDir)
	if err != nil {
		t.Fatalf("backupRegistry() failed: %v", err)
	}

	// ... and restore it into another one that holds stale data.
	targetDir := useRegistryDataDir(t)
	writeTestFile(t, filepath.Join(targetDir, "repository", "stale"), "old")
	writeTestFile(t, filepath.Join(targetDir, "auth", "htpasswd"), "secret")
	fake := stubAddonCommands(t, func(args []string) ([]byte, error) {
		return nil, nil
	})

	if err := restoreRegistry(backupDir, files); err != nil {
		t.Fatalf("restoreRegistry() failed: %v", err)
	}

	if data, err := os.ReadFile(filepath.Join(targetDir, "repository", "docker", "registry", "v2", "blobs", "data")); err != nil || string(data) != "layer" {
		t.Fatalf("expected restored blob, got %q (%v)", data, err)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "repository", "stale")); !os.IsNotExist(err) {
		t.Fatalf("expected stale repository content to be removed, got stat error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "auth", "htpasswd")); err != nil {
		t.Fatalf("expected data outside the repository to be kept: %v", err)
	}

	want := []string{
		"scale statefulset registry -n registry --replicas=0",
		"get pods -n registry -l app=registry -o name --request-timeout=<n>s",
		"apply --server-side --force-conflicts --field-manager=k2s-addon-restore -f " + filepath.Join(backupDir, registryConfigBackupFile),
		"scale statefulset registry -n registry --replicas=1",
		"rollout status statefulset registry -n registry --timeout=300s",
	}
	if got := fake.kubectlCalls(); !slices.Equal(got, want) {
		t.Fatalf("unexpected kubectl calls:\n got: %v\nwant: %v", got, want)
	}
}

func testRestoreRegistryRequiresRepositoryArchive(t addonBackupTestT) {
	useRegistryDataDir(t)
	fake := stubAddonCommands(t, nil)

	err := restoreRegistry(t.TempDir(), []string{registryConfigBackupFile})

	if err == nil || !strings.Contains(err.Error(), "required archive 'registry-repository.tar.gz'") {
		t.Fatalf("expected missing archive error, got: %v", err)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("expected no commands, got: %v", fake.calls)
	}
}

func testRestoreSelectorHasLinuxSpecificGuidance(t addonBackupTestT) {
	err := validateLinuxAddonRestore(AddonRestoreConfig{
		AddonName:         "registry",
		Implementation:    "registry",
		InfraNodeSelector: "pool=infra",
		BackupDir:         t.TempDir(),
	})

	if !errors.Is(err, ErrNotSupported) || !strings.Contains(err.Error(), "Windows-hosted clusters") ||
		strings.Contains(err.Error(), "--infra-node-selector") {
		t.Fatalf("expected restore-specific Linux support guidance, got: %v", err)
	}
}

func testRegistryKubectlArgsUseValidatedKubeconfig(t addonBackupTestT) {
	path := filepath.Join(t.TempDir(), "config")
	originalLocalPath := registryLocalKubeconfigPath
	registryLocalKubeconfigPath = path
	t.Cleanup(func() { registryLocalKubeconfigPath = originalLocalPath })
	writeTestFile(t, path, "apiVersion: v1\ncurrent-context: k2s-context\ncontexts:\n- name: k2s-context\n  context:\n    cluster: k2s\n    user: admin\n")
	previous := os.Getenv("KUBECONFIG")
	if err := os.Setenv("KUBECONFIG", path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Setenv("KUBECONFIG", previous) })

	args, err := registryKubectlArgs()
	if err != nil {
		t.Fatalf("registryKubectlArgs() failed: %v", err)
	}
	want := []string{"--kubeconfig", path, "--context", "k2s-context"}
	if !slices.Equal(args, want) {
		t.Fatalf("kubectl context args = %v, want %v", args, want)
	}
}

func testRestoreRegistryReturnsConfigMapApplyErrors(t addonBackupTestT) {
	dataDir := useRegistryDataDir(t)
	writeTestFile(t, filepath.Join(dataDir, "repository", "old"), "old data")
	backupDir := t.TempDir()
	writeTestArchive(t, filepath.Join(backupDir, registryRepositoryArchive), []tar.Header{
		{Name: "repository/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "repository/new", Typeflag: tar.TypeReg, Mode: 0o644},
	})
	writeTestFile(t, filepath.Join(backupDir, registryConfigBackupFile), registryConfigMapJSON)
	fake := stubAddonCommands(t, func(args []string) ([]byte, error) {
		if args[0] == "apply" {
			return nil, errors.New("API unavailable")
		}
		return nil, nil
	})

	err := restoreRegistry(backupDir, []string{registryRepositoryArchive, registryConfigBackupFile})

	if err == nil || !strings.Contains(err.Error(), "restoring ConfigMap 'registry-config' failed") ||
		!strings.Contains(err.Error(), "API unavailable") {
		t.Fatalf("expected ConfigMap restore failure, got: %v", err)
	}
	want := []string{
		"scale statefulset registry -n registry --replicas=0",
		"get pods -n registry -l app=registry -o name --request-timeout=<n>s",
		"apply --server-side --force-conflicts --field-manager=k2s-addon-restore -f " + filepath.Join(backupDir, registryConfigBackupFile),
		"scale statefulset registry -n registry --replicas=1",
		"rollout status statefulset registry -n registry --timeout=300s",
	}
	if got := fake.kubectlCalls(); !slices.Equal(got, want) {
		t.Fatalf("unexpected kubectl calls:\n got: %v\nwant: %v", got, want)
	}
}

func testApplyBackupFilesReplacesObjectsOnConflict(t addonBackupTestT) {
	backupDir := t.TempDir()
	fake := stubAddonCommands(t, func(args []string) ([]byte, error) {
		if args[0] == "apply" {
			return nil, errors.New(`Error from server (Conflict): Operation cannot be fulfilled on configmaps "ingress-nginx-controller": the object has been modified`)
		}
		return nil, nil
	})

	if err := applyBackupFiles(backupDir, []string{"ingress-nginx-controller-configmap.yaml"}); err != nil {
		t.Fatalf("applyBackupFiles() failed: %v", err)
	}

	path := filepath.Join(backupDir, "ingress-nginx-controller-configmap.yaml")
	want := []string{"apply -f " + path, "replace --force -f " + path}
	if got := fake.kubectlCalls(); !slices.Equal(got, want) {
		t.Fatalf("unexpected kubectl calls:\n got: %v\nwant: %v", got, want)
	}
}

func writeTestArchive(t addonBackupTestT, path string, headers []tar.Header) {
	t.Helper()
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gz := gzip.NewWriter(file)
	tw := tar.NewWriter(gz)
	for i := range headers {
		if err := tw.WriteHeader(&headers[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
}

func testRestoreRegistryRejectsInvalidArchivesBeforeTouchingTheRegistry(t addonBackupTestT) {
	for _, tc := range map[string]struct {
		write func(t addonBackupTestT, path string)
		want  string
	}{
		"corrupt archive": {
			write: func(t addonBackupTestT, path string) { writeTestFile(t, path, "not a tar.gz") },
			want:  "invalid archive",
		},
		"entry outside repository": {
			write: func(t addonBackupTestT, path string) {
				writeTestArchive(t, path, []tar.Header{
					{Name: "repository/", Typeflag: tar.TypeDir, Mode: 0o755},
					{Name: "repository/../auth/htpasswd", Typeflag: tar.TypeReg, Mode: 0o644},
				})
			},
			want: "'..' path component",
		},
		"entry outside repository without parent components": {
			write: func(t addonBackupTestT, path string) {
				writeTestArchive(t, path, []tar.Header{
					{Name: "repository/", Typeflag: tar.TypeDir, Mode: 0o755},
					{Name: "auth/htpasswd", Typeflag: tar.TypeReg, Mode: 0o644},
				})
			},
			want: "outside of 'repository'",
		},
		"parent component staying inside repository": {
			write: func(t addonBackupTestT, path string) {
				writeTestArchive(t, path, []tar.Header{
					{Name: "repository/", Typeflag: tar.TypeDir, Mode: 0o755},
					{Name: "repository/sub/../blob", Typeflag: tar.TypeReg, Mode: 0o644},
				})
			},
			want: "'..' path component",
		},
		"hard link target with parent component": {
			write: func(t addonBackupTestT, path string) {
				writeTestArchive(t, path, []tar.Header{
					{Name: "repository/", Typeflag: tar.TypeDir, Mode: 0o755},
					{Name: "repository/a", Typeflag: tar.TypeReg, Mode: 0o644},
					{Name: "repository/b", Typeflag: tar.TypeLink, Linkname: "repository/sub/../a", Mode: 0o644},
				})
			},
			want: "'..' path component",
		},
		"device node": {
			write: func(t addonBackupTestT, path string) {
				writeTestArchive(t, path, []tar.Header{
					{Name: "repository/", Typeflag: tar.TypeDir, Mode: 0o755},
					{Name: "repository/disk", Typeflag: tar.TypeBlock, Devmajor: 8, Mode: 0o666},
				})
			},
			want: "not a regular file, directory or hard link",
		},
		"setuid file": {
			write: func(t addonBackupTestT, path string) {
				writeTestArchive(t, path, []tar.Header{
					{Name: "repository/", Typeflag: tar.TypeDir, Mode: 0o755},
					{Name: "repository/suid", Typeflag: tar.TypeReg, Mode: 0o4755},
				})
			},
			want: "setuid or setgid",
		},
		"repository is a regular file": {
			write: func(t addonBackupTestT, path string) {
				writeTestArchive(t, path, []tar.Header{
					{Name: "repository", Typeflag: tar.TypeReg, Mode: 0o644},
				})
			},
			want: "'repository' must be a directory",
		},
		"hard link to a directory": {
			write: func(t addonBackupTestT, path string) {
				writeTestArchive(t, path, []tar.Header{
					{Name: "repository/", Typeflag: tar.TypeDir, Mode: 0o755},
					{Name: "repository/link", Typeflag: tar.TypeLink, Linkname: "repository", Mode: 0o755},
				})
			},
			want: "missing entry",
		},
		"symlink entry": {
			write: func(t addonBackupTestT, path string) {
				writeTestArchive(t, path, []tar.Header{
					{Name: "repository/", Typeflag: tar.TypeDir, Mode: 0o755},
					{Name: "repository/link", Typeflag: tar.TypeSymlink, Linkname: "../auth", Mode: 0o777},
				})
			},
			want: "symbolic link entry",
		},
		"hard link leaving repository": {
			write: func(t addonBackupTestT, path string) {
				writeTestArchive(t, path, []tar.Header{
					{Name: "repository/", Typeflag: tar.TypeDir, Mode: 0o755},
					{Name: "repository/link", Typeflag: tar.TypeLink, Linkname: "auth/htpasswd", Mode: 0o644},
				})
			},
			want: "outside of 'repository'",
		},
		"hard link to missing entry": {
			write: func(t addonBackupTestT, path string) {
				writeTestArchive(t, path, []tar.Header{
					{Name: "repository/", Typeflag: tar.TypeDir, Mode: 0o755},
					{Name: "repository/link", Typeflag: tar.TypeLink, Linkname: "repository/missing", Mode: 0o644},
				})
			},
			want: "missing entry",
		},
		"corrupt gzip checksum": {
			write: func(t addonBackupTestT, path string) {
				writeTestArchive(t, path, []tar.Header{
					{Name: "repository/", Typeflag: tar.TypeDir, Mode: 0o755},
				})
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				data[len(data)-8] ^= 0xff // CRC32 in the gzip trailer
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: "invalid archive",
		},
		"no repository content": {
			write: func(t addonBackupTestT, path string) { writeTestArchive(t, path, nil) },
			want:  "no 'repository' content",
		},
	} {
		dataDir := useRegistryDataDir(t)
		writeTestFile(t, filepath.Join(dataDir, "repository", "keep"), "data")
		backupDir := t.TempDir()
		tc.write(t, filepath.Join(backupDir, registryRepositoryArchive))
		fake := stubAddonCommands(t, nil)

		err := restoreRegistry(backupDir, []string{registryRepositoryArchive})

		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("expected error containing %q, got: %v", tc.want, err)
		}
		if len(fake.calls) != 0 {
			t.Fatalf("expected no commands, got: %v", fake.calls)
		}
		if _, statErr := os.Stat(filepath.Join(dataDir, "repository", "keep")); statErr != nil {
			t.Fatalf("expected repository data to be untouched: %v", statErr)
		}
	}
}

func testValidateRepositoryArchiveAcceptsHardLinksInsideRepository(t addonBackupTestT) {
	path := filepath.Join(t.TempDir(), registryRepositoryArchive)
	writeTestArchive(t, path, []tar.Header{
		{Name: "repository/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "repository/blobs/a", Typeflag: tar.TypeReg, Mode: 0o644},
		{Name: "repository/blobs/b", Typeflag: tar.TypeLink, Linkname: "repository/blobs/a", Mode: 0o644},
	})

	if err := validateRepositoryArchive(path); err != nil {
		t.Fatalf("expected archive with in-repository hard link to be accepted: %v", err)
	}
}

func testRestoreRegistryBackupWithoutArchiveIsRejectedBeforeEnabling(t addonBackupTestT) {
	backupDir := t.TempDir()
	writeTestFile(t, filepath.Join(backupDir, registryConfigBackupFile), "{}")
	writeTestFile(t, filepath.Join(backupDir, addonBackupManifestFileName), `{"k2sVersion":"v1","addon":"registry","files":["registry-config.json"]}`)
	fake := stubAddonCommands(t, nil)

	err := newBackupTestProvider(t).Restore(AddonRestoreConfig{AddonName: "registry", Implementation: "registry", BackupDir: backupDir})

	if err == nil || !strings.Contains(err.Error(), "required archive") {
		t.Fatalf("expected missing archive error, got: %v", err)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("expected no commands, got: %v", fake.calls)
	}
}

func testRestoreRegistryAbortsWhenPodsDoNotTerminate(t addonBackupTestT) {
	dataDir := useRegistryDataDir(t)
	writeTestFile(t, filepath.Join(dataDir, "repository", "keep"), "data")
	backupDir := t.TempDir()
	writeTestArchive(t, filepath.Join(backupDir, registryRepositoryArchive), []tar.Header{
		{Name: "repository/", Typeflag: tar.TypeDir, Mode: 0o755},
	})

	previousPoll := registryPodsPollInterval
	registryPodsPollInterval = time.Millisecond
	t.Cleanup(func() { registryPodsPollInterval = previousPoll })
	previous := registryPodsTerminationTimeout
	registryPodsTerminationTimeout = 10 * time.Millisecond
	t.Cleanup(func() { registryPodsTerminationTimeout = previous })

	fake := stubAddonCommands(t, func(args []string) ([]byte, error) {
		if args[0] == "get" {
			return []byte("pod/registry-0\n"), nil
		}
		return nil, nil
	})

	err := restoreRegistry(backupDir, []string{registryRepositoryArchive})

	if err == nil || !strings.Contains(err.Error(), "did not terminate") {
		t.Fatalf("expected termination timeout error, got: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dataDir, "repository", "keep")); statErr != nil {
		t.Fatalf("expected repository data to be untouched: %v", statErr)
	}
	want := []string{
		"scale statefulset registry -n registry --replicas=0",
		"get pods -n registry -l app=registry -o name --request-timeout=<n>s",
		"scale statefulset registry -n registry --replicas=1",
		"rollout status statefulset registry -n registry --timeout=300s",
	}
	// The pods are polled until the deadline, so repeated polls collapse into one.
	if got := slices.Compact(fake.kubectlCalls()); !slices.Equal(got, want) {
		t.Fatalf("unexpected kubectl calls:\n got: %v\nwant: %v", got, want)
	}
}

func testRestoreRegistryAbortsWhenTerminationDeadlineIsExpired(t addonBackupTestT) {
	dataDir := useRegistryDataDir(t)
	writeTestFile(t, filepath.Join(dataDir, "repository", "keep"), "data")
	backupDir := t.TempDir()
	writeTestArchive(t, filepath.Join(backupDir, registryRepositoryArchive), []tar.Header{
		{Name: "repository/", Typeflag: tar.TypeDir, Mode: 0o755},
	})

	previous := registryPodsTerminationTimeout
	registryPodsTerminationTimeout = 0
	t.Cleanup(func() { registryPodsTerminationTimeout = previous })

	fake := stubAddonCommands(t, func(args []string) ([]byte, error) {
		if args[0] == "get" {
			t.Errorf("expected no request after the deadline expired, got: %v", args)
		}
		return nil, nil
	})

	err := restoreRegistry(backupDir, []string{registryRepositoryArchive})

	if err == nil || !strings.Contains(err.Error(), "did not terminate") {
		t.Fatalf("expected termination timeout error, got: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dataDir, "repository", "keep")); statErr != nil {
		t.Fatalf("expected repository data to be untouched: %v", statErr)
	}
	want := []string{
		"scale statefulset registry -n registry --replicas=0",
		"scale statefulset registry -n registry --replicas=1",
		"rollout status statefulset registry -n registry --timeout=300s",
	}
	if got := fake.kubectlCalls(); !slices.Equal(got, want) {
		t.Fatalf("unexpected kubectl calls:\n got: %v\nwant: %v", got, want)
	}
}

func testRestoreRegistryKeepsRepositoryAndScalesUpWhenExtractionFails(t addonBackupTestT) {
	dataDir := useRegistryDataDir(t)
	writeTestFile(t, filepath.Join(dataDir, "repository", "keep"), "data")
	backupDir := t.TempDir()
	writeTestArchive(t, filepath.Join(backupDir, registryRepositoryArchive), []tar.Header{
		{Name: "repository/", Typeflag: tar.TypeDir, Mode: 0o755},
	})
	fake := stubAddonCommands(t, func(args []string) ([]byte, error) {
		return nil, nil
	})
	original := linuxAddonCommandOutputWithContext
	linuxAddonCommandOutputWithContext = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "sudo" && len(args) > 0 && args[0] == "tar" {
			fake.calls = append(fake.calls, name+" "+strings.Join(args, " "))
			return nil, errors.New("no space left on device")
		}
		return original(ctx, name, args...)
	}
	t.Cleanup(func() { linuxAddonCommandOutputWithContext = original })

	err := restoreRegistry(backupDir, []string{registryRepositoryArchive})

	if err == nil || !strings.Contains(err.Error(), "extracting") {
		t.Fatalf("expected extraction error, got: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dataDir, "repository", "keep")); statErr != nil {
		t.Fatalf("expected repository data to be untouched: %v", statErr)
	}
	for _, leftover := range []string{registryRestoreStagingDir, registryRestorePreviousDir} {
		if _, statErr := os.Stat(filepath.Join(dataDir, leftover)); !os.IsNotExist(statErr) {
			t.Fatalf("expected '%s' to be removed, got stat error: %v", leftover, statErr)
		}
	}
	want := []string{
		"scale statefulset registry -n registry --replicas=0",
		"get pods -n registry -l app=registry -o name --request-timeout=<n>s",
		"scale statefulset registry -n registry --replicas=1",
		"rollout status statefulset registry -n registry --timeout=300s",
	}
	if got := fake.kubectlCalls(); !slices.Equal(got, want) {
		t.Fatalf("unexpected kubectl calls:\n got: %v\nwant: %v", got, want)
	}
}

func testApplyBackupFilesDoesNotReplaceOnUnrelatedConflictText(t addonBackupTestT) {
	fake := stubAddonCommands(t, func(args []string) ([]byte, error) {
		return nil, errors.New(`admission webhook denied the request: host conflicts with another ingress`)
	})

	err := applyBackupFiles(t.TempDir(), []string{"x.yaml"})

	if err == nil {
		t.Fatal("expected apply failure")
	}
	if len(fake.calls) != 1 {
		t.Fatalf("expected no replace attempt, got: %v", fake.calls)
	}
}

func testApplyBackupFilesFailsOnOtherErrors(t addonBackupTestT) {
	fake := stubAddonCommands(t, func(args []string) ([]byte, error) {
		return nil, errors.New(`error: error validating "x.yaml": unknown field "foo"`)
	})

	err := applyBackupFiles(t.TempDir(), []string{"traefik-cluster-local-ingress.yaml", "other.yaml"})

	if err == nil || !strings.Contains(err.Error(), "applying 'traefik-cluster-local-ingress.yaml' failed") {
		t.Fatalf("expected apply failure, got: %v", err)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("expected the restore to stop after the first failure, got: %v", fake.calls)
	}
}

func testRestoreRegistryRefusesWhenPreviousRepositoryExists(t addonBackupTestT) {
	sourceDir := useRegistryDataDir(t)
	writeTestFile(t, filepath.Join(sourceDir, "repository", "blob"), "layer")
	stubRegistryBackupCommands(t, 1, func(args []string) ([]byte, error) {
		return []byte(registryConfigMapJSON), nil
	})
	backupDir := t.TempDir()
	files, err := backupRegistry(backupDir)
	if err != nil {
		t.Fatalf("backupRegistry() failed: %v", err)
	}

	targetDir := useRegistryDataDir(t)
	writeTestFile(t, filepath.Join(targetDir, "repository", "current"), "data")
	writeTestFile(t, filepath.Join(targetDir, registryRestorePreviousDir, "original"), "only copy")
	stubAddonCommands(t, func(args []string) ([]byte, error) {
		return nil, nil
	})

	err = restoreRegistry(backupDir, files)

	if err == nil || !strings.Contains(err.Error(), "previous repository") {
		t.Fatalf("expected error about the previous repository, got: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(targetDir, registryRestorePreviousDir, "original")); err != nil || string(data) != "only copy" {
		t.Fatalf("expected previous repository to be kept, got %q (%v)", data, err)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "repository", "current")); err != nil {
		t.Fatalf("expected current repository to be untouched: %v", err)
	}
}

func testRestoreRejectsUnexpectedResourcesAndIdentities(t addonBackupTestT) {
	tests := []struct {
		name           string
		addon          string
		implementation string
		file           string
		content        string
		want           string
		withArchive    bool
	}{
		{
			name:           "registry ConfigMap identity",
			addon:          "registry",
			implementation: "registry",
			file:           registryConfigBackupFile,
			content:        `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"registry-config","namespace":"other"}}`,
			want:           "expected ConfigMap registry-config in namespace registry",
			withArchive:    true,
		},
		{
			name:           "registry ConfigMap missing apiVersion",
			addon:          "registry",
			implementation: "registry",
			file:           registryConfigBackupFile,
			content:        `{"kind":"ConfigMap","metadata":{"name":"registry-config","namespace":"registry"}}`,
			want:           "apiVersion is required",
			withArchive:    true,
		},
		{
			name:           "registry ConfigMap unsupported apiVersion",
			addon:          "registry",
			implementation: "registry",
			file:           registryConfigBackupFile,
			content:        `{"apiVersion":"example.invalid/v1","kind":"ConfigMap","metadata":{"name":"registry-config","namespace":"registry"}}`,
			want:           "expected apiVersion v1",
			withArchive:    true,
		},
		{
			name:           "ingress resource kind",
			addon:          "ingress",
			implementation: "nginx",
			file:           "ingress-nginx-controller-configmap.yaml",
			content:        "apiVersion: v1\nkind: ClusterRole\nmetadata:\n  name: ingress-nginx-controller\n  namespace: ingress-nginx\n",
			want:           "expected ConfigMap ingress-nginx-controller in namespace ingress-nginx",
		},
		{
			name:           "unlisted ingress file",
			addon:          "ingress",
			implementation: "nginx",
			file:           "clusterrole.yaml",
			content:        "apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\nmetadata:\n  name: privileged\n",
			want:           "file 'clusterrole.yaml' is not allowed",
		},
	}

	for _, tc := range tests {
		backupDir := t.TempDir()
		files := []string{tc.file}
		if tc.name == "unlisted ingress file" {
			writeTestFile(t, filepath.Join(backupDir, "ingress-nginx-controller-configmap.yaml"),
				"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: ingress-nginx-controller\n  namespace: ingress-nginx\n")
			files = append(files, "ingress-nginx-controller-configmap.yaml")
		}
		if tc.withArchive {
			writeTestArchive(t, filepath.Join(backupDir, registryRepositoryArchive), []tar.Header{
				{Name: "repository/", Typeflag: tar.TypeDir, Mode: 0o755},
			})
		}
		writeTestFile(t, filepath.Join(backupDir, tc.file), tc.content)
		fileList, _ := json.Marshal(files)
		manifest := fmt.Sprintf(`{"k2sVersion":"v1","addon":%q,"implementation":%q,"files":%s}`,
			tc.addon, tc.implementation, fileList)
		if tc.withArchive {
			fileList, _ = json.Marshal([]string{registryRepositoryArchive, tc.file})
			manifest = fmt.Sprintf(`{"k2sVersion":"v1","addon":%q,"files":%s}`, tc.addon, fileList)
		}
		writeTestFile(t, filepath.Join(backupDir, addonBackupManifestFileName), manifest)
		fake := stubAddonCommands(t, nil)

		err := newBackupTestProvider(t).Restore(AddonRestoreConfig{
			AddonName: tc.addon, Implementation: tc.implementation, BackupDir: backupDir,
		})

		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: expected error containing %q, got: %v", tc.name, tc.want, err)
		}
		if len(fake.calls) != 0 {
			t.Fatalf("%s: expected no cluster commands before validation, got: %v", tc.name, fake.calls)
		}
	}
}

func testRegistryOperationLockRequiresRoot(t addonBackupTestT) {
	originalLockPath := registryOperationLockPath
	registryOperationLockPath = filepath.Join(t.TempDir(), "registry-addon.lock")
	t.Cleanup(func() { registryOperationLockPath = originalLockPath })
	originalIsRoot := registryOperationIsRoot
	registryOperationIsRoot = func() bool { return false }
	t.Cleanup(func() { registryOperationIsRoot = originalIsRoot })

	if _, err := lockRegistryAddonOperation(); err == nil || !strings.Contains(err.Error(), "require root privileges") {
		t.Fatalf("expected root privilege error, got: %v", err)
	}
	if _, err := os.Stat(registryOperationLockPath); !os.IsNotExist(err) {
		t.Fatalf("expected lock not to be created, got: %v", err)
	}
}

func testRestoreRejectsEmptyOrIncompleteBackups(t addonBackupTestT) {
	for _, tc := range []struct {
		addon          string
		implementation string
		files          []string
		want           string
	}{
		{addon: "registry", implementation: "registry", files: []string{}, want: "required archive"},
		{addon: "ingress", implementation: "nginx", files: []string{}, want: "required file 'ingress-nginx-controller-configmap.yaml'"},
		{addon: "ingress", implementation: "nginx", files: []string{"nginx-cluster-local-ingress.yaml"}, want: "required file 'ingress-nginx-controller-configmap.yaml'"},
		{addon: "ingress", implementation: "traefik", files: []string{}, want: "required file 'traefik-cluster-local-ingress.yaml'"},
	} {
		backupDir := t.TempDir()
		if len(tc.files) > 0 {
			writeTestFile(t, filepath.Join(backupDir, tc.files[0]), "apiVersion: networking.k8s.io/v1\nkind: Ingress\nmetadata:\n  name: nginx-cluster-local\n  namespace: ingress-nginx\n")
		}
		manifest, err := json.Marshal(addonBackupManifest{
			Addon:          tc.addon,
			Implementation: tc.implementation,
			Files:          tc.files,
		})
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(backupDir, addonBackupManifestFileName), string(manifest))

		err = newBackupTestProvider(t).ValidateRestore(AddonRestoreConfig{
			AddonName: tc.addon, Implementation: tc.implementation, BackupDir: backupDir,
		})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s %s: expected error containing %q, got: %v", tc.addon, tc.implementation, tc.want, err)
		}
	}
}

func testLinuxIngressEnableOptionIsPersisted(t addonBackupTestT) {
	p := newBackupTestProvider(t, map[string]string{"Name": "ingress", "Implementation": "nginx"})

	if err := p.setAddonOptionInConfig("ingress", "nginx", "OmitCertMgr", true); err != nil {
		t.Fatalf("setAddonOptionInConfig() failed: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(p.configDir, definitions.K2sRuntimeConfigFileName))
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		EnabledAddons []map[string]any
	}
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	if config.EnabledAddons[0]["OmitCertMgr"] != true {
		t.Fatalf("expected OmitCertMgr to be persisted, got: %v", config.EnabledAddons)
	}
}

func testMountedRegistryRepositoryReplacement(t addonBackupTestT) {
	for _, tc := range []struct {
		name            string
		failInitialMove bool
		failNewMove     bool
		failRollback    bool
	}{
		{name: "success"},
		{name: "initial move failure", failInitialMove: true},
		{name: "new repository move failure", failNewMove: true},
		{name: "rollback failure", failNewMove: true, failRollback: true},
	} {
		repositoryDir := t.TempDir()
		writeTestFile(t, filepath.Join(repositoryDir, "old"), "original data")
		backupDir := t.TempDir()
		writeTestArchive(t, filepath.Join(backupDir, registryRepositoryArchive), []tar.Header{
			{Name: "repository/", Typeflag: tar.TypeDir, Mode: 0o755},
			{Name: "repository/new", Typeflag: tar.TypeReg, Mode: 0o644},
		})
		stubAddonCommands(t, nil)
		original := linuxAddonCommandOutputWithContext
		failed := false
		linuxAddonCommandOutputWithContext = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if name == "sudo" && len(args) > 1 && args[0] == "find" && !failed {
				if tc.failInitialMove && args[1] == repositoryDir {
					failed = true
					return nil, errors.New("initial move failed")
				}
				if tc.failNewMove && args[1] == filepath.Join(repositoryDir, registryRestoreStagingDir, "repository") {
					failed = true
					return nil, errors.New("new repository move failed")
				}
			} else if name == "sudo" && tc.failRollback && len(args) > 1 && args[0] == "find" &&
				args[1] == filepath.Join(repositoryDir, registryRestorePreviousDir) {
				return nil, errors.New("rollback failed")
			}
			return original(ctx, name, args...)
		}
		t.Cleanup(func() { linuxAddonCommandOutputWithContext = original })

		recovered, err := replaceMountedRegistryRepositoryContext(context.Background(),
			filepath.Join(backupDir, registryRepositoryArchive), repositoryDir)

		switch tc.name {
		case "success":
			if err != nil || !recovered {
				t.Fatalf("%s: expected successful replacement, got recovered=%v err=%v", tc.name, recovered, err)
			}
			if _, err := os.Stat(filepath.Join(repositoryDir, "old")); !os.IsNotExist(err) {
				t.Fatalf("%s: expected old content to be replaced, stat error: %v", tc.name, err)
			}
			if _, err := os.Stat(filepath.Join(repositoryDir, "new")); err != nil {
				t.Fatalf("%s: expected new content, got: %v", tc.name, err)
			}
		case "rollback failure":
			if err == nil || recovered {
				t.Fatalf("%s: expected unrecovered error, got recovered=%v err=%v", tc.name, recovered, err)
			}
			if data, err := os.ReadFile(filepath.Join(repositoryDir, registryRestorePreviousDir, "old")); err != nil || string(data) != "original data" {
				t.Fatalf("%s: expected original content preserved in previous repository, got %q (%v)", tc.name, data, err)
			}
		default:
			if err == nil || !recovered {
				t.Fatalf("%s: expected recovered error, got recovered=%v err=%v", tc.name, recovered, err)
			}
			if data, err := os.ReadFile(filepath.Join(repositoryDir, "old")); err != nil || string(data) != "original data" {
				t.Fatalf("%s: expected original content recovered, got %q (%v)", tc.name, data, err)
			}
		}
	}
}

func testRegistryRestoreCancellationTriggersRecovery(t addonBackupTestT) {
	fake := stubRegistryBackupCommands(t, 1, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := restoreRegistryValidated(ctx, t.TempDir(), []string{registryRepositoryArchive})

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled restore error, got: %v", err)
	}
	want := []string{
		"scale statefulset registry -n registry --replicas=1",
		"rollout status statefulset registry -n registry --timeout=300s",
	}
	if got := fake.kubectlCalls(); !slices.Equal(got, want) {
		t.Fatalf("expected replica recovery after cancellation:\n got: %v\nwant: %v", got, want)
	}
}

func testLinuxAddonCommandCancellation(t addonBackupTestT) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	started := time.Now()

	_, err := runLinuxAddonCommandOutputWithContext(ctx, "sh", "-c", "sleep 10")

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected command cancellation, got: %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("command process group was not stopped promptly: %s", elapsed)
	}
}
