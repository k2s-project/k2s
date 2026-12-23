// SPDX-FileCopyrightText: © 2026 The K2s Authors
//
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"archive/tar"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/k2s-project/k2s/internal/definitions"
	kjson "github.com/k2s-project/k2s/internal/json"
)

const testKubectlNodesDualJSON = `{
	"items": [
		{
			"metadata": {
				"name": "debian-host",
				"labels": {"node-role.kubernetes.io/control-plane": ""}
			},
			"status": {"nodeInfo": {"operatingSystem": "linux"}}
		},
		{
			"metadata": {
				"name": "win-worker-01",
				"labels": {"kubernetes.io/os": "windows"}
			},
			"status": {"nodeInfo": {"operatingSystem": "windows"}}
		}
	]
}`

func TestIsK8sImageDefaultRegistry(t *testing.T) {
	reg := "ghcr.io/k2s-project"
	if !isK8sImage(reg+"/k2s-clusterip-webhook", reg) {
		t.Fatalf("expected %s/k2s-clusterip-webhook to be classified as k8s image", reg)
	}
	if !isK8sImage(reg+"/k2s-pause-win", reg) {
		t.Fatalf("expected %s/k2s-pause-win to be classified as k8s image", reg)
	}
	if isK8sImage(reg+"/pause", reg) {
		t.Fatalf("expected %s/pause (non-win) not to match tightened k2s-pause-win prefix", reg)
	}
	if isK8sImage("other.registry.local/k2s-clusterip-webhook", reg) {
		t.Fatalf("expected non-configured registry not to match")
	}
}

const testKubectlNodesLinuxOnlyJSON = `{
	"items": [
		{
			"metadata": {
				"name": "debian-host",
				"labels": {"node-role.kubernetes.io/control-plane": ""}
			},
			"status": {"nodeInfo": {"operatingSystem": "linux"}}
		}
	]
}`

func extractDecodedPSScript(t *testing.T, sshArgs []string) string {
	t.Helper()
	if len(sshArgs) == 0 {
		t.Fatal("empty ssh args")
	}
	remoteCmd := sshArgs[len(sshArgs)-1]
	const marker = "-EncodedCommand "
	idx := strings.Index(remoteCmd, marker)
	if idx == -1 {
		t.Fatalf("expected -EncodedCommand in remote cmd: %q", remoteCmd)
	}
	return decodeUTF16LEBase64(t, strings.TrimSpace(remoteCmd[idx+len(marker):]))
}

func setupTestProvider(t *testing.T, linuxOnly bool, runner *mockCmdRunner) (*linuxImageProvider, string, string) {
	t.Helper()
	installDir := t.TempDir()
	configDir := t.TempDir()

	setupCfg := map[string]any{
		"SetupType":  "k2s",
		"LinuxOnly":  linuxOnly,
		"Registries": []any{},
	}
	setupPath := filepath.Join(configDir, definitions.K2sRuntimeConfigFileName)
	if err := kjson.ToFile(setupPath, &setupCfg); err != nil {
		t.Fatalf("writing setup.json: %v", err)
	}
	if !linuxOnly {
		workerPath := filepath.Join(configDir, windowsWorkerStateFileName)
		if err := os.WriteFile(workerPath, []byte(`{"name":"k2s-win-worker","ip":"172.19.1.101"}`), 0600); err != nil {
			t.Fatalf("writing windows-worker.json: %v", err)
		}
		khPath := filepath.Join(configDir, filepath.FromSlash(windowsWorkerKnownHostsRel))
		if err := os.MkdirAll(filepath.Dir(khPath), 0700); err != nil {
			t.Fatalf("creating ssh dir: %v", err)
		}
		if err := os.WriteFile(khPath, []byte("172.19.1.101 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey\n"), 0600); err != nil {
			t.Fatalf("writing windows-worker.known_hosts: %v", err)
		}
	}

	w := newWinWorkerClient(installDir, configDir, nil)
	w.runner = runner
	w.hostnameFn = func() (string, error) { return "debian-host", nil }
	w.getenvFn = func(string) string { return "" }

	p := &linuxImageProvider{
		installDir: installDir,
		configDir:  configDir,
		winWorker:  w,
		localRunner: runner,
	}
	return p, installDir, configDir
}

func createDummyScript(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("failed to create script dir: %v", err)
	}
	content := []byte("#!/usr/bin/env bash\nexit 0\n")
	if err := os.WriteFile(path, content, 0755); err != nil {
		t.Fatalf("failed to create dummy script: %v", err)
	}
}

func TestLinuxImageProvider_ScriptPath(t *testing.T) {
	p := &linuxImageProvider{installDir: "/test/k2s"}
	got := p.scriptPath("test.sh")
	want := filepath.Join("/test/k2s", "lib", "scripts", "linux", "debian", "host", "image", "test.sh")
	if got != want {
		t.Fatalf("scriptPath() = %q, want %q", got, want)
	}
}

func TestLinuxImageProvider_BuildRejectsWindowsOnLinuxOnly(t *testing.T) {
	runner := &mockCmdRunner{}
	p, _, _ := setupTestProvider(t, true, runner)
	err := p.Build(ImageBuildConfig{Windows: true})
	if err == nil {
		t.Fatal("Build(Windows=true) expected error, got nil")
	}
	want := "building Windows container images is not supported on a Linux-only installation"
	if err.Error() != want {
		t.Fatalf("got error %q, want %q", err.Error(), want)
	}
}

func TestLinuxImageProvider_BuildExecutesScript(t *testing.T) {
	tmpDir := t.TempDir()
	var gotScript string
	var gotArgs []string
	p := &linuxImageProvider{
		installDir: tmpDir,
		runScriptFn: func(script string, showOutput bool, args ...string) error {
			gotScript = script
			gotArgs = args
			return nil
		},
	}
	script := p.scriptPath("Build-Image.sh")
	createDummyScript(t, script)

	err := p.Build(ImageBuildConfig{
		InputFolder: tmpDir,
		ImageName:   "myimage",
		ImageTag:    "v1",
		BuildArgs:   map[string]string{"KEY": "VAL"},
	})
	if err != nil {
		t.Fatalf("Build() failed: %v", err)
	}
	if gotScript != script {
		t.Fatalf("script = %q, want %q", gotScript, script)
	}
	if !strings.Contains(strings.Join(gotArgs, " "), "--build-arg KEY=VAL") {
		t.Fatalf("expected build-arg in args, got %v", gotArgs)
	}
}

func TestLinuxImageProvider_BuildWindowsOnReverted(t *testing.T) {
	var psScripts []string
	var scpCalls []recordedCmd
	runner := &mockCmdRunner{
		fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
			switch name {
			case "ssh":
				psScripts = append(psScripts, extractDecodedPSScript(t, args))
			case "scp":
				scpCalls = append(scpCalls, recordedCmd{name: name, args: args})
			}
			return nil
		},
	}

	p, _, _ := setupTestProvider(t, false, runner)
	ctxDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ctxDir, "Dockerfile"), []byte("FROM mcr.microsoft.com/windows/nanoserver:ltsc2022\n"), 0644); err != nil {
		t.Fatal(err)
	}

	err := p.Build(ImageBuildConfig{
		InputFolder: ctxDir,
		ImageName:   "k2s.registry.local/win-app",
		ImageTag:    "1.0",
		Windows:     true,
		Push:        true,
		BuildArgs:   map[string]string{"ENV": "prod"},
		ShowOutput:  true,
	})
	if err != nil {
		t.Fatalf("Build(Windows=true) failed: %v", err)
	}

	if len(scpCalls) != 1 {
		t.Fatalf("expected 1 scp call, got %d", len(scpCalls))
	}
	if !strings.Contains(strings.Join(scpCalls[0].args, " "), "C:/ProgramData/K2s/tmp/build-") {
		t.Fatalf("expected scp destination under C:/ProgramData/K2s/tmp/build-, got %v", scpCalls[0].args)
	}

	allPS := strings.Join(psScripts, "\n---\n")
	for _, want := range []string{
		"tar.exe -xf",
		"Install-WinDocker",
		`C:\k2s\bin\docker\docker.exe`,
		"--build-arg",
		"ENV=prod",
		"save -o",
		`C:\k2s\bin\containerd\ctr.exe`,
		"images import",
		"rmi -f",
		`C:\k2s\bin\nerdctl.exe`,
		"--allow-nondistributable-artifacts",
		"Remove-Item -Path 'C:\\ProgramData\\K2s\\tmp\\build-",
	} {
		if !strings.Contains(allPS, want) {
			t.Errorf("expected PowerShell script to contain %q", want)
		}
	}
}

func TestLinuxImageProvider_List(t *testing.T) {
	winCrictlJSON := `{
		"images": [
			{"id": "sha256:111111111111aaaa", "repoTags": ["mywinapp:v1"], "size": "50000000"},
			{"id": "sha256:222222222222bbbb", "repoTags": ["ghcr.io/k2s-project/k2s-pause-win:3.9"], "size": "10000000"}
		]
	}`

	linuxImgs := []ContainerImage{
		{ImageId: "aaaa11112222", Repository: "mylinuxapp", Tag: "v1", Node: "debian-host", Size: "1234"},
		{ImageId: "bbbb11112222", Repository: "registry.k8s.io/coredns/coredns", Tag: "v1.11.1", Node: "debian-host", Size: "5678"},
	}

	t.Run("linux-only filters k8s and sets node name", func(t *testing.T) {
		runner := &mockCmdRunner{
			fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				if name == "kubectl" {
					_, _ = io.WriteString(stdout, testKubectlNodesLinuxOnlyJSON)
				}
				return nil
			},
		}
		p, _, _ := setupTestProvider(t, true, runner)
		p.linuxImagesFn = func(nodeName string) ([]ContainerImage, error) {
			out := make([]ContainerImage, len(linuxImgs))
			for i, img := range linuxImgs {
				img.Node = nodeName
				out[i] = img
			}
			return out, nil
		}

		res, err := p.List(ImageListConfig{})
		if err != nil {
			t.Fatalf("List() failed: %v", err)
		}
		if len(res.ContainerImages) != 1 {
			t.Fatalf("expected 1 non-k8s image, got %d: %+v", len(res.ContainerImages), res.ContainerImages)
		}
		if res.ContainerImages[0].Node != "debian-host" {
			t.Fatalf("expected node 'debian-host', got %q", res.ContainerImages[0].Node)
		}
	})

	t.Run("reverted lists both nodes with real names and queries local registry", func(t *testing.T) {
		regServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v2/_catalog":
				_, _ = io.WriteString(w, `{"repositories":["demo/app"]}`)
			case "/v2/demo/app/tags/list":
				_, _ = io.WriteString(w, `{"name":"demo/app","tags":["v1","v2"]}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer regServer.Close()

		runner := &mockCmdRunner{
			fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				switch name {
				case "kubectl":
					_, _ = io.WriteString(stdout, testKubectlNodesDualJSON)
				case "ssh":
					_, _ = io.WriteString(stdout, winCrictlJSON)
				}
				return nil
			},
		}

		p, _, configDir := setupTestProvider(t, false, runner)
		// Configure local registry in setup.json and redirect HTTP transport to test server.
		setupPath := filepath.Join(configDir, definitions.K2sRuntimeConfigFileName)
		setupCfg := map[string]any{
			"SetupType":  "k2s",
			"LinuxOnly":  false,
			"Registries": []any{"k2s.registry.local"},
		}
		if err := kjson.ToFile(setupPath, &setupCfg); err != nil {
			t.Fatal(err)
		}
		p.httpClient = &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				reqCopy := req.Clone(req.Context())
				reqCopy.URL.Scheme = "http"
				reqCopy.URL.Host = strings.TrimPrefix(regServer.URL, "http://")
				return http.DefaultTransport.RoundTrip(reqCopy)
			}),
		}
		p.linuxImagesFn = func(nodeName string) ([]ContainerImage, error) {
			return linuxImgs, nil
		}

		res, err := p.List(ImageListConfig{})
		if err != nil {
			t.Fatalf("List() failed: %v", err)
		}
		if len(res.ContainerImages) != 2 {
			t.Fatalf("expected 2 non-k8s images (1 linux + 1 windows), got %d: %+v", len(res.ContainerImages), res.ContainerImages)
		}
		if res.ContainerImages[0].Node != "debian-host" || res.ContainerImages[1].Node != "win-worker-01" {
			t.Fatalf("unexpected node names: %+v", res.ContainerImages)
		}
		if res.ContainerRegistry != "k2s.registry.local" {
			t.Fatalf("expected ContainerRegistry 'k2s.registry.local', got %q", res.ContainerRegistry)
		}
		if len(res.PushedImages) != 2 {
			t.Fatalf("expected 2 pushed images, got %+v", res.PushedImages)
		}

		// --node Linux only
		resLinuxOnly, err := p.List(ImageListConfig{Nodes: "debian-host"})
		if err != nil {
			t.Fatalf("List(--node debian-host) failed: %v", err)
		}
		if len(resLinuxOnly.ContainerImages) != 1 || resLinuxOnly.ContainerImages[0].Node != "debian-host" {
			t.Fatalf("expected only Linux image, got %+v", resLinuxOnly.ContainerImages)
		}

		// --node Windows only (with IncludeK8sImages)
		resWinOnly, err := p.List(ImageListConfig{Nodes: "win-worker-01", IncludeK8sImages: true})
		if err != nil {
			t.Fatalf("List(--node win-worker-01) failed: %v", err)
		}
		if len(resWinOnly.ContainerImages) != 2 || resWinOnly.ContainerImages[0].Node != "win-worker-01" {
			t.Fatalf("expected 2 Windows images including pause, got %+v", resWinOnly.ContainerImages)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestLinuxImageProvider_Pull(t *testing.T) {
	t.Run("windows flag pulls on Windows worker", func(t *testing.T) {
		var psScript string
		runner := &mockCmdRunner{
			fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				switch name {
				case "kubectl":
					_, _ = io.WriteString(stdout, testKubectlNodesDualJSON)
				case "ssh":
					psScript = extractDecodedPSScript(t, args)
				}
				return nil
			},
		}
		p, _, _ := setupTestProvider(t, false, runner)
		if err := p.Pull(ImagePullConfig{ImageName: "mcr.microsoft.com/windows/nanoserver:ltsc2022", Windows: true}); err != nil {
			t.Fatalf("Pull(-w) failed: %v", err)
		}
		if !strings.Contains(psScript, `C:\k2s\bin\crictl.exe`) || !strings.Contains(psScript, `C:\k2s\bin\nerdctl.exe`) {
			t.Fatalf("unexpected Windows pull script: %s", psScript)
		}
	})

	t.Run("auto-fallback to Windows worker on platform mismatch", func(t *testing.T) {
		var winPulled bool
		runner := &mockCmdRunner{
			fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				switch name {
				case "kubectl":
					_, _ = io.WriteString(stdout, testKubectlNodesDualJSON)
				case "ssh":
					script := extractDecodedPSScript(t, args)
					if strings.Contains(script, "pull") && strings.Contains(script, "win-image:latest") {
						winPulled = true
					}
				}
				return nil
			},
		}
		p, _, _ := setupTestProvider(t, false, runner)
		scriptPath := p.scriptPath("Pull-Image.sh")
		createDummyScript(t, scriptPath)
		p.runScriptFn = func(script string, showOutput bool, args ...string) error {
			return errors.New("no matching manifest for linux/amd64 in the manifest list entries")
		}

		if err := p.Pull(ImagePullConfig{ImageName: "win-image:latest"}); err != nil {
			t.Fatalf("Pull() with auto-fallback failed: %v", err)
		}
		if !winPulled {
			t.Fatal("expected fallback pull on Windows worker")
		}
	})
}

func TestLinuxImageProvider_ImportWindows(t *testing.T) {
	var psScripts []string
	var scpCount int
	runner := &mockCmdRunner{
		fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
			switch name {
			case "kubectl":
				_, _ = io.WriteString(stdout, testKubectlNodesDualJSON)
			case "ssh":
				psScripts = append(psScripts, extractDecodedPSScript(t, args))
			case "scp":
				scpCount++
			}
			return nil
		},
	}

	p, _, _ := setupTestProvider(t, false, runner)
	tarDir := t.TempDir()
	tar1 := filepath.Join(tarDir, "a.tar")
	tar2 := filepath.Join(tarDir, "b.tar")
	if err := os.WriteFile(tar1, []byte("tar1"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tar2, []byte("tar2"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := p.Import(ImageImportConfig{DirPath: tarDir, Windows: true}); err != nil {
		t.Fatalf("Import(DirPath, Windows=true) failed: %v", err)
	}
	if scpCount != 2 {
		t.Fatalf("expected 2 scp uploads for 2 tar files, got %d", scpCount)
	}
	allPS := strings.Join(psScripts, "\n")
	if !strings.Contains(allPS, "images import --all-platforms") || !strings.Contains(allPS, "Remove-Item -Path 'C:\\ProgramData\\K2s\\tmp\\import-") {
		t.Fatalf("expected ctr import and cleanup in PS scripts, got: %s", allPS)
	}
}

func TestLinuxImageProvider_Export(t *testing.T) {
	winCrictlJSON := `{"images":[{"id":"sha256:9999888877776666","repoTags":["shared/app:v1"],"size":"42"}]}`

	t.Run("dual-node export splits into _linux.tar and _windows.tar", func(t *testing.T) {
		var linuxExportPath string
		var scpFromDest string
		runner := &mockCmdRunner{
			fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				switch name {
				case "kubectl":
					_, _ = io.WriteString(stdout, testKubectlNodesDualJSON)
				case "ssh":
					script := extractDecodedPSScript(t, args)
					if strings.Contains(script, "images -o json") {
						_, _ = io.WriteString(stdout, winCrictlJSON)
					} else if strings.Contains(script, "images ls -q") {
						_, _ = io.WriteString(stdout, "shared/app:v1\n")
					}
				case "scp":
					scpFromDest = args[len(args)-1]
				}
				return nil
			},
		}

		p, _, _ := setupTestProvider(t, false, runner)
		createDummyScript(t, p.scriptPath("Export-Image.sh"))
		p.linuxImagesFn = func(nodeName string) ([]ContainerImage, error) {
			return []ContainerImage{{ImageId: "1234567890ab", Repository: "shared/app", Tag: "v1", Node: nodeName}}, nil
		}
		p.runScriptFn = func(script string, showOutput bool, args ...string) error {
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "-t" {
					linuxExportPath = args[i+1]
				}
			}
			return nil
		}

		outPath := filepath.Join(t.TempDir(), "myexport.tar")
		if err := p.Export(ImageExportConfig{ImageName: "shared/app:v1", OutputPath: outPath}); err != nil {
			t.Fatalf("Export() dual-node failed: %v", err)
		}

		wantLinux := strings.TrimSuffix(outPath, ".tar") + "_linux.tar"
		wantWin := strings.TrimSuffix(outPath, ".tar") + "_windows.tar"
		if linuxExportPath != wantLinux {
			t.Fatalf("linux export path = %q, want %q", linuxExportPath, wantLinux)
		}
		if scpFromDest != wantWin {
			t.Fatalf("windows export path = %q, want %q", scpFromDest, wantWin)
		}
	})

	t.Run("not found returns error", func(t *testing.T) {
		runner := &mockCmdRunner{
			fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				if name == "kubectl" {
					_, _ = io.WriteString(stdout, testKubectlNodesLinuxOnlyJSON)
				}
				return nil
			},
		}
		p, _, _ := setupTestProvider(t, true, runner)
		p.linuxImagesFn = func(nodeName string) ([]ContainerImage, error) { return nil, nil }

		err := p.Export(ImageExportConfig{ImageName: "missing:v1", OutputPath: filepath.Join(t.TempDir(), "out.tar")})
		if err == nil || !strings.Contains(err.Error(), "image not found") {
			t.Fatalf("expected image not found error, got %v", err)
		}
	})
}

func TestLinuxImageProvider_TagPushRemoveCleanWindows(t *testing.T) {
	winCrictlJSON := `{"images":[{"id":"sha256:abcdef1234567890","repoTags":["k2s.registry.local/winapp:v1"],"size":"100"},{"id":"sha256:0000111122223333","repoTags":["ghcr.io/k2s-project/k2s-pause-win:3.9"],"size":"50"}]}`
	winPsJSON := `{"containers":[{"id":"ctr-123","image":{"image":"k2s.registry.local/winapp:v1"},"imageRef":"sha256:abcdef1234567890"}]}`

	var psScripts []string
	runner := &mockCmdRunner{
		fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
			switch name {
			case "kubectl":
				_, _ = io.WriteString(stdout, testKubectlNodesDualJSON)
			case "ssh":
				script := extractDecodedPSScript(t, args)
				psScripts = append(psScripts, script)
				if strings.Contains(script, "images -o json") {
					_, _ = io.WriteString(stdout, winCrictlJSON)
				} else if strings.Contains(script, "images ls -q") {
					_, _ = io.WriteString(stdout, "k2s.registry.local/winapp:v1\n")
				} else if strings.Contains(script, "ps -a -o json") {
					_, _ = io.WriteString(stdout, winPsJSON)
				}
			}
			return nil
		},
	}

	p, _, _ := setupTestProvider(t, false, runner)
	p.linuxImagesFn = func(nodeName string) ([]ContainerImage, error) { return nil, nil }

	// Tag on Windows
	if err := p.Tag(ImageTagConfig{ImageName: "k2s.registry.local/winapp:v1", TargetImageName: "k2s.registry.local/winapp:v2"}); err != nil {
		t.Fatalf("Tag() failed: %v", err)
	}
	// Push on Windows
	if err := p.Push(ImagePushConfig{ImageName: "k2s.registry.local/winapp:v1"}); err != nil {
		t.Fatalf("Push() failed: %v", err)
	}
	// Remove with --force on Windows
	if err := p.Remove(ImageRemoveConfig{ImageName: "k2s.registry.local/winapp:v1", Force: true}); err != nil {
		t.Fatalf("Remove(--force) failed: %v", err)
	}
	// Clean on Windows only
	if err := p.Clean(ImageCleanConfig{Nodes: "win-worker-01"}); err != nil {
		t.Fatalf("Clean(win-worker-01) failed: %v", err)
	}

	allPS := strings.Join(psScripts, "\n---\n")
	for _, want := range []string{
		"-n k8s.io tag",
		"--allow-nondistributable-artifacts",
		"stop 'ctr-123'",
		"rm 'ctr-123'",
		"rmi 'k2s.registry.local/winapp:v1'",
		"rmi 'abcdef123456'",
	} {
		if !strings.Contains(allPS, want) {
			t.Errorf("expected Windows PS commands to contain %q", want)
		}
	}
	if strings.Contains(allPS, "rmi '000011112222'") {
		t.Error("Clean should not remove pause-win baseline image")
	}
}

func TestLinuxImageProvider_RemoveFromRegistryWithBasicAuth(t *testing.T) {
	var gotAuthHeader string
	var deletedPath string
	regServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthHeader = r.Header.Get("Authorization")
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Docker-Content-Digest", "sha256:deadbeef")
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			deletedPath = r.URL.Path
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer regServer.Close()

	runner := &mockCmdRunner{}
	p, _, _ := setupTestProvider(t, true, runner)

	authFile := filepath.Join(t.TempDir(), "auth.json")
	authB64 := base64.StdEncoding.EncodeToString([]byte("admin:secret"))
	if err := os.WriteFile(authFile, []byte(`{"auths":{"k2s.registry.local":{"auth":"`+authB64+`"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	p.authFilePath = authFile
	p.httpClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			reqCopy := req.Clone(req.Context())
			reqCopy.URL.Scheme = "http"
			reqCopy.URL.Host = strings.TrimPrefix(regServer.URL, "http://")
			return http.DefaultTransport.RoundTrip(reqCopy)
		}),
	}

	err := p.Remove(ImageRemoveConfig{ImageName: "k2s.registry.local/demo/app:v1", FromRegistry: true})
	if err != nil {
		t.Fatalf("Remove(FromRegistry=true) failed: %v", err)
	}
	if gotAuthHeader != "Basic "+authB64 {
		t.Fatalf("auth header = %q, want %q", gotAuthHeader, "Basic "+authB64)
	}
	if deletedPath != "/v2/demo/app/manifests/sha256:deadbeef" {
		t.Fatalf("deletedPath = %q", deletedPath)
	}
}

func TestLinuxImageProvider_RegistryAddRemoveListReverted(t *testing.T) {
	var psScripts []string
	runner := &mockCmdRunner{
		fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
			switch name {
			case "kubectl":
				_, _ = io.WriteString(stdout, testKubectlNodesDualJSON)
			case "ssh":
				script := extractDecodedPSScript(t, args)
				psScripts = append(psScripts, script)
				if strings.Contains(script, "Get-ChildItem") && strings.Contains(script, "hosts.toml") {
					_, _ = io.WriteString(stdout, "my.win.reg:5000\nshared.reg.io\n")
				}
			}
			return nil
		},
	}

	p, _, configDir := setupTestProvider(t, false, runner)
	p.runScriptFn = func(script string, showOutput bool, args ...string) error { return nil }

	// RegistryAdd on both nodes
	err := p.RegistryAdd(ImageRegistryAddConfig{
		RegistryName: "my.reg:5000",
		Username:     "user",
		Password:     "pass",
		SkipVerify:   true,
	})
	if err != nil {
		t.Fatalf("RegistryAdd() failed: %v", err)
	}

	// RegistryList with empty nodes reads setup.json
	regs, err := p.RegistryList(context.Background(), ImageRegistryListConfig{})
	if err != nil {
		t.Fatalf("RegistryList(empty) failed: %v", err)
	}
	if !reflect.DeepEqual(regs, []string{"my.reg:5000"}) {
		t.Fatalf("RegistryList(empty) = %v, want [my.reg:5000]", regs)
	}

	// RegistryList with --nodes queries Linux conf.d and Windows certs.d, deduplicated & sorted
	regDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(regDir, "shared.conf"), []byte("[[registry]]\nlocation = \"shared.reg.io\"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(regDir, "linux.conf"), []byte("[[registry]]\nlocation = \"my.linux.reg\"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(regDir, "00-default.conf"), []byte("location = \"ignored\"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	p.registriesDir = regDir

	byNode, err := p.RegistryList(context.Background(), ImageRegistryListConfig{Nodes: []string{"debian-host", "win-worker-01"}})
	if err != nil {
		t.Fatalf("RegistryList(both nodes) failed: %v", err)
	}
	wantCombined := []string{"my.linux.reg", "my.win.reg:5000", "shared.reg.io"}
	if !reflect.DeepEqual(byNode, wantCombined) {
		t.Fatalf("RegistryList(both nodes) = %v, want %v", byNode, wantCombined)
	}

	// RegistryRemove on both nodes
	if err := p.RegistryRemove(ImageRegistryRemoveConfig{RegistryName: "my.reg:5000"}); err != nil {
		t.Fatalf("RegistryRemove() failed: %v", err)
	}

	setupPath := filepath.Join(configDir, definitions.K2sRuntimeConfigFileName)
	loadedConfig, err := kjson.FromFile[map[string]any](setupPath)
	if err != nil {
		t.Fatal(err)
	}
	if raw, ok := (*loadedConfig)["Registries"].([]any); ok && len(raw) != 0 {
		t.Fatalf("expected empty Registries after removal, got %v", raw)
	}

	allPS := strings.Join(psScripts, "\n---\n")
	for _, want := range []string{
		`C:\etc\containerd\certs.d\my.reg5000\hosts.toml`,
		"#add_new_registry_auth",
		"Restart-Service -Name 'containerd' -Force",
		"logout 'my.reg:5000'",
	} {
		if !strings.Contains(allPS, want) {
			t.Errorf("expected Windows registry PS script to contain %q", want)
		}
	}
}

func TestLinuxImageProvider_ResetWinStorage(t *testing.T) {
	t.Run("rejects Linux-only setup", func(t *testing.T) {
		p, _, _ := setupTestProvider(t, true, &mockCmdRunner{})
		err := p.ResetWinStorage(context.Background(), ImageResetWinStorageConfig{})
		want := "Resetting WinContainerStorage for Linux-only setup is not supported."
		if err == nil || err.Error() != want {
			t.Fatalf("got %v, want %q", err, want)
		}
	})

	t.Run("rejects when cluster is still running", func(t *testing.T) {
		p, _, _ := setupTestProvider(t, false, &mockCmdRunner{})
		p.clusterActiveFn = func(ctx context.Context) bool { return true }
		err := p.ResetWinStorage(context.Background(), ImageResetWinStorageConfig{})
		if err == nil || !strings.Contains(err.Error(), "still running") {
			t.Fatalf("expected 'still running' error, got %v", err)
		}
	})

	t.Run("cleans storage on Windows worker when stopped", func(t *testing.T) {
		var psScript string
		runner := &mockCmdRunner{
			fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				switch name {
				case "virsh":
					if len(args) >= 1 && args[0] == "domstate" {
						_, _ = io.WriteString(stdout, "running\n")
					}
				case "ssh":
					psScript = extractDecodedPSScript(t, args)
				}
				return nil
			},
		}
		p, _, _ := setupTestProvider(t, false, runner)
		p.clusterActiveFn = func(ctx context.Context) bool { return false }

		err := p.ResetWinStorage(context.Background(), ImageResetWinStorageConfig{
			Containerd: `C:\containerd`,
			Docker:     `C:\docker`,
			MaxRetry:   3,
			ForceZap:   true,
			Force:      true,
		})
		if err != nil {
			t.Fatalf("ResetWinStorage() failed: %v", err)
		}
		for _, want := range []string{`C:\containerd`, `C:\docker`, `$maxRetry = 3`, `$forceZap = $true`, `C:\k2s\bin\zap.exe`} {
			if !strings.Contains(psScript, want) {
				t.Errorf("expected ResetWinStorage PS script to contain %q", want)
			}
		}
	})
}

func TestLinuxImageProvider_RegistryAddAndRemoveSyncsSetupJson(t *testing.T) {
	runner := &mockCmdRunner{
		fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
			if name == "kubectl" {
				_, _ = io.WriteString(stdout, testKubectlNodesLinuxOnlyJSON)
			}
			return nil
		},
	}
	p, _, configDir := setupTestProvider(t, true, runner)
	p.runScriptFn = func(script string, showOutput bool, args ...string) error { return nil }

	// Create initial setup.json
	setupJsonPath := filepath.Join(configDir, definitions.K2sRuntimeConfigFileName)
	initialConfig := map[string]any{
		"SetupType":  "k2s",
		"LinuxOnly":  true,
		"Registries": []any{"existing.registry.io"},
	}
	if err := kjson.ToFile(setupJsonPath, &initialConfig); err != nil {
		t.Fatalf("failed to write initial setup.json: %v", err)
	}

	// RegistryAdd
	err := p.RegistryAdd(ImageRegistryAddConfig{
		RegistryName: "my.new.registry:5000",
		Username:     "user",
		Password:     "pass",
		SkipVerify:   true,
		PlainHttp:    true,
	})
	if err != nil {
		t.Fatalf("RegistryAdd() failed: %v", err)
	}

	// Verify setup.json contains both registries
	loadedConfig, err := kjson.FromFile[map[string]any](setupJsonPath)
	if err != nil {
		t.Fatalf("failed to read setup.json: %v", err)
	}
	regs := (*loadedConfig)["Registries"].([]any)
	if len(regs) != 2 {
		t.Fatalf("expected 2 registries, got %d: %v", len(regs), regs)
	}
	if regs[0] != "existing.registry.io" || regs[1] != "my.new.registry:5000" {
		t.Fatalf("unexpected registries list: %v", regs)
	}

	// RegistryAdd duplicate should not duplicate
	if err := p.RegistryAdd(ImageRegistryAddConfig{RegistryName: "my.new.registry:5000"}); err != nil {
		t.Fatalf("RegistryAdd() duplicate failed: %v", err)
	}
	loadedConfig, _ = kjson.FromFile[map[string]any](setupJsonPath)
	regs = (*loadedConfig)["Registries"].([]any)
	if len(regs) != 2 {
		t.Fatalf("expected 2 registries after adding duplicate, got %d", len(regs))
	}

	// RegistryRemove
	err = p.RegistryRemove(ImageRegistryRemoveConfig{
		RegistryName: "existing.registry.io",
	})
	if err != nil {
		t.Fatalf("RegistryRemove() failed: %v", err)
	}

	loadedConfig, err = kjson.FromFile[map[string]any](setupJsonPath)
	if err != nil {
		t.Fatalf("failed to read setup.json: %v", err)
	}
	regs = (*loadedConfig)["Registries"].([]any)
	if len(regs) != 1 || regs[0] != "my.new.registry:5000" {
		t.Fatalf("expected only 'my.new.registry:5000' remaining, got %v", regs)
	}
}

func TestLinuxImageProvider_DelegatesToScripts(t *testing.T) {
	runner := &mockCmdRunner{
		fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
			if name == "kubectl" {
				_, _ = io.WriteString(stdout, testKubectlNodesLinuxOnlyJSON)
			}
			return nil
		},
	}
	p, _, _ := setupTestProvider(t, true, runner)
	p.runScriptFn = func(script string, showOutput bool, args ...string) error { return nil }
	p.linuxImagesFn = func(nodeName string) ([]ContainerImage, error) {
		return []ContainerImage{{ImageId: "abc123456789", Repository: "test", Tag: "latest", Node: nodeName}}, nil
	}

	for _, script := range []string{
		"Clean-Images.sh",
		"Remove-Image.sh",
		"Export-Image.sh",
		"Import-Image.sh",
		"Pull-Image.sh",
		"Push-Image.sh",
		"Tag-Image.sh",
	} {
		createDummyScript(t, p.scriptPath(script))
	}

	outTar := filepath.Join(t.TempDir(), "out.tar")
	inTar := filepath.Join(t.TempDir(), "in.tar")

	if err := p.Clean(ImageCleanConfig{}); err != nil {
		t.Fatalf("Clean() failed: %v", err)
	}
	if err := p.Remove(ImageRemoveConfig{ImageName: "test"}); err != nil {
		t.Fatalf("Remove() failed: %v", err)
	}
	if err := p.Export(ImageExportConfig{ImageName: "test", OutputPath: outTar}); err != nil {
		t.Fatalf("Export() failed: %v", err)
	}
	if err := p.Import(ImageImportConfig{TarPath: inTar}); err != nil {
		t.Fatalf("Import() failed: %v", err)
	}
	if err := p.Pull(ImagePullConfig{ImageName: "test"}); err != nil {
		t.Fatalf("Pull() failed: %v", err)
	}
	if err := p.Push(ImagePushConfig{ImageName: "test"}); err != nil {
		t.Fatalf("Push() failed: %v", err)
	}
	if err := p.Tag(ImageTagConfig{ImageName: "test", TargetImageName: "test2"}); err != nil {
		t.Fatalf("Tag() failed: %v", err)
	}
}

func TestLinuxContainerRuntime_ReadsTheSetupOfTheCluster(t *testing.T) {
	for name, test := range map[string]struct {
		setup string
		want  string
	}{
		"containerd cluster":      {setup: `{"LinuxContainerRuntime":"containerd"}`, want: definitions.LinuxRuntimeContainerd},
		"CRI-O cluster":           {setup: `{"LinuxContainerRuntime":"crio"}`, want: definitions.LinuxRuntimeCrio},
		"setup without a runtime": {setup: `{"SetupType":"k2s"}`, want: definitions.LinuxRuntimeCrio},
		"no setup":                {want: definitions.LinuxRuntimeCrio},
	} {
		t.Run(name, func(t *testing.T) {
			configDir := t.TempDir()
			if test.setup != "" {
				if err := os.WriteFile(filepath.Join(configDir, definitions.K2sRuntimeConfigFileName), []byte(test.setup), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			if got := linuxContainerRuntime(configDir); got != test.want {
				t.Fatalf("linuxContainerRuntime() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestContainerdImageName(t *testing.T) {
	for reference, want := range map[string]string{
		"app:1":                               "docker.io/library/app:1",
		"app":                                 "docker.io/library/app:latest",
		"team/app:1":                          "docker.io/team/app:1",
		"index.docker.io/team/app:1":          "docker.io/team/app:1",
		"localhost/app:1":                     "localhost/app:1",
		"registry.local:5000/app":             "registry.local:5000/app:latest",
		"ghcr.io/k2s-project/app@sha256:feed": "ghcr.io/k2s-project/app@sha256:feed",
	} {
		if got := containerdImageName(reference); got != want {
			t.Errorf("containerdImageName(%q) = %q, want %q", reference, got, want)
		}
	}
}

func TestContainerdArchiveImageNames_TakesTheNamesThatCtrGivesTheImagesOfTheArchive(t *testing.T) {
	archive := writeImageTestArchive(t,
		"manifest.json", `[{"RepoTags":["app:1","example.local/team/tool:2"]}]`,
		"./index.json", `{"manifests":[{"annotations":{"io.containerd.image.name":"ghcr.io/k2s-project/x:1","org.opencontainers.image.ref.name":"1"}},`+
			`{"annotations":{"org.opencontainers.image.ref.name":"docker.io/library/y:3"}},{"annotations":{"org.opencontainers.image.ref.name":"v2"}},{}]}`,
	)

	names, tagOnly := containerdArchiveImageNames(archive)

	wantNames := []string{"docker.io/library/app:1", "example.local/team/tool:2", "ghcr.io/k2s-project/x:1", "docker.io/library/y:3"}
	if !reflect.DeepEqual(names, wantNames) || !reflect.DeepEqual(tagOnly, []string{"v2"}) {
		t.Fatalf("containerdArchiveImageNames() = %v, %v; want %v, [v2]", names, tagOnly, wantNames)
	}
	want := `'docker.io/library/app:1'|'example.local/team/tool:2'|'ghcr.io/k2s-project/x:1'|'docker.io/library/y:3'|import-[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]':v2'`
	if got := containerdArchiveNamePatterns(archive); got != want {
		t.Fatalf("containerdArchiveNamePatterns() = %s, want %s", got, want)
	}
}

func TestContainerdArchiveImageNames_AnArchiveThatCannotBeReadHasNoNames(t *testing.T) {
	notAnArchive := filepath.Join(t.TempDir(), "image.tar")
	if err := os.WriteFile(notAnArchive, []byte("tar-data"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{notAnArchive, filepath.Join(t.TempDir(), "missing.tar")} {
		if patterns := containerdArchiveNamePatterns(path); patterns != "" {
			t.Errorf("containerdArchiveNamePatterns(%q) = %q, want none", path, patterns)
		}
	}
}

func TestContainerdExportName_ChoosesTheStoredNameAsExportImageShDoes(t *testing.T) {
	tags := []string{"k2s.registry.local/app:1", "docker.io/library/app:1"}
	for name, tc := range map[string]struct {
		requested string
		repoTags  []string
		want      string
	}{
		"requested name is stored":          {requested: "k2s.registry.local/app:1", repoTags: tags, want: "k2s.registry.local/app:1"},
		"short name completed by docker.io": {requested: "app:1", repoTags: tags, want: "docker.io/library/app:1"},
		"name without tag":                  {requested: "app", repoTags: []string{"docker.io/library/app:latest"}, want: "docker.io/library/app:latest"},
		"name that ends a stored name":      {requested: "team/app:1", repoTags: []string{"registry.local/team/app:1"}, want: "registry.local/team/app:1"},
		"other name of the image":           {requested: "sha256:0123", repoTags: tags, want: "k2s.registry.local/app:1"},
		"no requested name":                 {repoTags: tags, want: "k2s.registry.local/app:1"},
		"image not inspected":               {requested: "app:1", want: "app:1"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := containerdExportName(tc.requested, tc.repoTags); got != tc.want {
				t.Fatalf("containerdExportName(%q, %v) = %q, want %q", tc.requested, tc.repoTags, got, tc.want)
			}
		})
	}
}

func TestLinuxImageProvider_TellsTheScriptsTheRuntimeOfTheCluster(t *testing.T) {
	p := &linuxImageProvider{installDir: t.TempDir(), configDir: t.TempDir()}
	writeSetupWithLinuxRuntime(t, p.configDir, definitions.LinuxRuntimeContainerd)
	record := filepath.Join(t.TempDir(), "runtime")
	writeExecutable(t, p.scriptPath("Pull-Image.sh"), "#!/usr/bin/env bash\nprintf '%s' \"$K2S_LINUX_RUNTIME\" > '"+record+"'\n")

	if err := p.Pull(ImagePullConfig{ImageName: "test"}); err != nil {
		t.Fatalf("Pull() failed: %v", err)
	}

	got, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != definitions.LinuxRuntimeContainerd {
		t.Fatalf("the script got the runtime %q, want %q", got, definitions.LinuxRuntimeContainerd)
	}
}

func TestLinuxImageProvider_UsesBuildahOnlyOnTheImageStoreOfCrio(t *testing.T) {
	stubs := t.TempDir()
	writeExecutable(t, filepath.Join(stubs, "buildah"), "#!/bin/sh\n")
	t.Setenv("PATH", stubs+string(os.PathListSeparator)+os.Getenv("PATH"))

	for runtime, want := range map[string]bool{definitions.LinuxRuntimeContainerd: false, definitions.LinuxRuntimeCrio: true} {
		p := &linuxImageProvider{installDir: t.TempDir(), configDir: t.TempDir()}
		writeSetupWithLinuxRuntime(t, p.configDir, runtime)

		if got := p.usesBuildah(); got != want {
			t.Fatalf("usesBuildah() on a %s cluster = %t, want %t", runtime, got, want)
		}
	}
}

func TestListLinuxImages_WithoutBuildahReportsAFailingCrictl(t *testing.T) {
	stubs := t.TempDir()
	writeExecutable(t, filepath.Join(stubs, "crictl"), "#!/bin/sh\necho 'connect: connection refused' >&2\nexit 1\n")
	t.Setenv("PATH", stubs)

	images, err := listLinuxImages("node", false)

	if err == nil || !strings.Contains(err.Error(), "crictl") {
		t.Fatalf("listLinuxImages() = %v, %v; want the crictl failure", images, err)
	}
}

func TestFlexibleSize(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "string with unit",
			input:    `"97.1 MB"`,
			expected: "97.1 MB",
		},
		{
			name:     "string numeric",
			input:    `"97114485"`,
			expected: "97114485",
		},
		{
			name:     "numeric int64",
			input:    `97114485`,
			expected: "97114485",
		},
		{
			name:     "numeric float64 whole",
			input:    `97114485.0`,
			expected: "97114485",
		},
		{
			name:     "numeric float64 fractional",
			input:    `12345.5`,
			expected: "12345.5",
		},
		{
			name:     "large float exceeding int64",
			input:    `1e20`,
			expected: "100000000000000000000",
		},
		{
			name:     "null",
			input:    `null`,
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var sz flexibleSize
			if err := json.Unmarshal([]byte(tt.input), &sz); err != nil {
				t.Fatalf("UnmarshalJSON failed: %v", err)
			}
			if string(sz) != tt.expected {
				t.Fatalf("expected %q, got %q", tt.expected, string(sz))
			}
			if sz.String() != tt.expected {
				t.Fatalf("String() expected %q, got %q", tt.expected, sz.String())
			}
		})
	}
}

func TestCrictlImageParsing_FlexibleSizeAndSha256Stripping(t *testing.T) {
	jsonData := `{
		"images": [
			{
				"id": "sha256:7c7f3b8908f972b22bb89a244431e67bb93406f36ebc24f6530a6c22cb8bbdf7",
				"repoTags": ["docker.io/library/nginx:latest"],
				"repoDigests": ["docker.io/library/nginx@sha256:..."],
				"size": 97114485
			},
			{
				"id": "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
				"repoTags": ["docker.io/library/alpine:latest"],
				"repoDigests": [],
				"size": "97.1 MB"
			}
		]
	}`

	var result struct {
		Images []struct {
			Id          string       `json:"id"`
			RepoTags    []string     `json:"repoTags"`
			RepoDigests []string     `json:"repoDigests"`
			Size        flexibleSize `json:"size"`
		} `json:"images"`
	}

	if err := json.Unmarshal([]byte(jsonData), &result); err != nil {
		t.Fatalf("failed to unmarshal crictl JSON: %v", err)
	}

	if len(result.Images) != 2 {
		t.Fatalf("expected 2 images, got %d", len(result.Images))
	}

	img1 := result.Images[0]
	shortId1 := strings.TrimPrefix(img1.Id, "sha256:")
	if len(shortId1) > 12 {
		shortId1 = shortId1[:12]
	}
	if shortId1 != "7c7f3b8908f9" {
		t.Fatalf("expected shortId '7c7f3b8908f9', got %q", shortId1)
	}
	if string(img1.Size) != "97114485" {
		t.Fatalf("expected size '97114485', got %q", string(img1.Size))
	}

	img2 := result.Images[1]
	shortId2 := strings.TrimPrefix(img2.Id, "sha256:")
	if len(shortId2) > 12 {
		shortId2 = shortId2[:12]
	}
	if shortId2 != "e3b0c44298fc" {
		t.Fatalf("expected shortId 'e3b0c44298fc', got %q", shortId2)
	}
	if string(img2.Size) != "97.1 MB" {
		t.Fatalf("expected size '97.1 MB', got %q", string(img2.Size))
	}
}

func TestLinuxImageProvider_ReviewFixes(t *testing.T) {
	t.Run("1. addWindowsRegistry uses --password-stdin and checks LASTEXITCODE before config.toml", func(t *testing.T) {
		var psScript string
		runner := &mockCmdRunner{
			fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				switch name {
				case "kubectl":
					_, _ = io.WriteString(stdout, testKubectlNodesDualJSON)
				case "ssh":
					psScript = extractDecodedPSScript(t, args)
				}
				return nil
			},
		}
		p, _, _ := setupTestProvider(t, false, runner)
		p.runScriptFn = func(script string, showOutput bool, args ...string) error { return nil }

		err := p.RegistryAdd(ImageRegistryAddConfig{
			RegistryName: "my.reg:5000",
			Username:     "alice",
			Password:     "s3cr3t",
			SkipVerify:   true,
		})
		if err != nil {
			t.Fatalf("RegistryAdd failed: %v", err)
		}
		if !strings.Contains(psScript, "--password-stdin") {
			t.Fatalf("expected --password-stdin in PS script, got:\n%s", psScript)
		}
		if strings.Contains(psScript, " -p ") {
			t.Fatalf("expected no -p flag in PS script, got:\n%s", psScript)
		}
		loginIdx := strings.Index(psScript, "login")
		exitIdx := strings.Index(psScript, "if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }")
		cfgIdx := strings.Index(psScript, "config.toml")
		if loginIdx == -1 || exitIdx == -1 || cfgIdx == -1 || !(loginIdx < exitIdx && exitIdx < cfgIdx) {
			t.Fatalf("expected LASTEXITCODE check between login and config.toml modification, got:\n%s", psScript)
		}
	})

	t.Run("2. Windows PS scripts check LASTEXITCODE and cleanWindowsImages tracks per-image failure", func(t *testing.T) {
		winCrictlJSON := `{"images":[{"id":"sha256:abcdef1234567890","repoTags":["mywin:v1"],"size":"100"}]}`
		winPsJSON := `{"containers":[{"id":"ctr-1","image":{"image":"mywin:v1"},"imageRef":"sha256:abcdef1234567890"}]}`
		var psScripts []string
		runner := &mockCmdRunner{
			fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				if name == "ssh" {
					script := extractDecodedPSScript(t, args)
					psScripts = append(psScripts, script)
					switch {
					case strings.Contains(script, "images -o json"):
						_, _ = io.WriteString(stdout, winCrictlJSON)
					case strings.Contains(script, "images ls -q"):
						_, _ = io.WriteString(stdout, "mywin:v1\n")
					case strings.Contains(script, "ps -a -o json"):
						_, _ = io.WriteString(stdout, winPsJSON)
					}
				}
				return nil
			},
		}
		p, _, _ := setupTestProvider(t, false, runner)

		if _, err := p.listWindowsImages(context.Background(), "win-worker-01"); err != nil {
			t.Fatalf("listWindowsImages failed: %v", err)
		}
		if _, err := p.resolveWindowsImageRef(context.Background(), "", "mywin:v1"); err != nil {
			t.Fatalf("resolveWindowsImageRef failed: %v", err)
		}
		if err := p.stopAndRemoveWindowsContainersForImages(context.Background(), []ContainerImage{{ImageId: "abcdef123456", Repository: "mywin", Tag: "v1"}}); err != nil {
			t.Fatalf("stopAndRemoveWindowsContainersForImages failed: %v", err)
		}
		if err := p.cleanWindowsImages(context.Background(), ImageCleanConfig{}); err != nil {
			t.Fatalf("cleanWindowsImages failed: %v", err)
		}

		if len(psScripts) < 6 {
			t.Fatalf("expected at least 6 PS scripts, got %d", len(psScripts))
		}
		// listWindowsImages
		if !strings.Contains(psScripts[0], "if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }") {
			t.Errorf("listWindowsImages missing LASTEXITCODE check: %s", psScripts[0])
		}
		// resolveWindowsImageRef (ctr images ls -q)
		if !strings.Contains(psScripts[1], "if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }") {
			t.Errorf("resolveWindowsImageRef missing LASTEXITCODE check: %s", psScripts[1])
		}
		// stopAndRemoveWindowsContainersForImages (ps -a -o json and stop/rm)
		if !strings.Contains(psScripts[2], "if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }") {
			t.Errorf("stopAndRemoveWindowsContainersForImages ps missing LASTEXITCODE check: %s", psScripts[2])
		}
		if !strings.Contains(psScripts[3], "if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }") {
			t.Errorf("stopAndRemoveWindowsContainersForImages stop/rm missing LASTEXITCODE check: %s", psScripts[3])
		}
		// cleanWindowsImages (list + rmi loop)
		cleanRmiScript := psScripts[len(psScripts)-1]
		if !strings.Contains(cleanRmiScript, "$failed = $true") || !strings.Contains(cleanRmiScript, "if ($failed) { exit 1 }") {
			t.Errorf("cleanWindowsImages missing $failed tracking: %s", cleanRmiScript)
		}
	})

	t.Run("3. importSingleWindowsTar uses fixed safe remote filename image.tar", func(t *testing.T) {
		var scpDest string
		runner := &mockCmdRunner{
			fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				if name == "scp" {
					scpDest = args[len(args)-1]
				}
				return nil
			},
		}
		p, _, _ := setupTestProvider(t, false, runner)
		tarPath := filepath.Join(t.TempDir(), "my:weird image.tar")
		if err := os.WriteFile(tarPath, []byte("tar"), 0644); err != nil {
			t.Fatal(err)
		}

		if err := p.importSingleWindowsTar(context.Background(), tarPath, false); err != nil {
			t.Fatalf("importSingleWindowsTar failed: %v", err)
		}
		if !strings.HasSuffix(scpDest, `/image.tar`) && !strings.HasSuffix(scpDest, `\image.tar`) {
			t.Fatalf("expected fixed remote filename image.tar, got %q", scpDest)
		}
		if strings.Contains(scpDest, "my:weird") {
			t.Fatalf("remote filename should not contain unsafe local filename, got %q", scpDest)
		}
	})

	t.Run("4. isPlatformMismatchError rejects unrelated errors on windows-named images", func(t *testing.T) {
		if isPlatformMismatchError(errors.New("401 unauthorized pulling my-windows-app:latest")) {
			t.Error("401 error on windows-named image should not trigger platform fallback")
		}
		if isPlatformMismatchError(errors.New("404 not found: no image found for windows-exporter")) {
			t.Error("404 'no image found' error should not trigger platform fallback")
		}
		if !isPlatformMismatchError(errors.New("no image found in manifest list for linux/amd64")) {
			t.Error("'no image found in manifest list' should trigger platform fallback")
		}
		if !isPlatformMismatchError(errors.New("no matching manifest for linux/amd64 in the manifest list entries")) {
			t.Error("'no matching manifest' should trigger platform fallback")
		}
	})

	t.Run("5. List and locateImageOnNodes surface errors for explicit or all-failing nodes", func(t *testing.T) {
		runner := &mockCmdRunner{
			fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				switch name {
				case "kubectl":
					_, _ = io.WriteString(stdout, testKubectlNodesDualJSON)
				case "ssh":
					return errors.New("ssh connection refused")
				}
				return nil
			},
		}
		p, _, _ := setupTestProvider(t, false, runner)
		p.linuxImagesFn = func(nodeName string) ([]ContainerImage, error) {
			return []ContainerImage{{ImageId: "abc", Repository: "app", Tag: "v1", Node: nodeName}}, nil
		}

		// Explicit node selector failing must return error
		if _, err := p.List(ImageListConfig{Nodes: "win-worker-01"}); err == nil {
			t.Fatal("expected error when explicit node win-worker-01 fails in List")
		}

		// Default multi-node scope with one healthy node succeeds partially
		res, err := p.List(ImageListConfig{})
		if err != nil {
			t.Fatalf("expected partial success in default List, got error: %v", err)
		}
		if len(res.ContainerImages) != 1 {
			t.Fatalf("expected 1 linux image in partial List, got %d", len(res.ContainerImages))
		}

		// Explicit node failing in Export (locateImageOnNodes) returns error instead of "image not found"
		err = p.Export(ImageExportConfig{ImageName: "app:v1", Nodes: "win-worker-01", OutputPath: filepath.Join(t.TempDir(), "out.tar")})
		if err == nil || strings.Contains(err.Error(), "image not found") {
			t.Fatalf("expected query error instead of 'image not found', got: %v", err)
		}

		// All targeted nodes failing in List and Export returns error
		p.linuxImagesFn = func(nodeName string) ([]ContainerImage, error) {
			return nil, errors.New("linux runtime down")
		}
		if _, err := p.List(ImageListConfig{}); err == nil {
			t.Fatal("expected error when all targeted nodes fail in List")
		}
		err = p.Export(ImageExportConfig{ImageName: "app:v1", OutputPath: filepath.Join(t.TempDir(), "out.tar")})
		if err == nil || strings.Contains(err.Error(), "image not found") {
			t.Fatalf("expected query error when all nodes fail in Export, got: %v", err)
		}
	})

	t.Run("6. RegistryAdd and RegistryRemove only update setup.json when Nodes is empty", func(t *testing.T) {
		runner := &mockCmdRunner{
			fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				if name == "kubectl" {
					_, _ = io.WriteString(stdout, testKubectlNodesDualJSON)
				}
				return nil
			},
		}
		p, _, configDir := setupTestProvider(t, false, runner)
		p.runScriptFn = func(script string, showOutput bool, args ...string) error { return nil }

		setupPath := filepath.Join(configDir, definitions.K2sRuntimeConfigFileName)
		initialCfg := map[string]any{
			"SetupType":  "k2s",
			"LinuxOnly":  false,
			"Registries": []any{"keep.reg.io"},
		}
		if err := kjson.ToFile(setupPath, &initialCfg); err != nil {
			t.Fatal(err)
		}

		if err := p.RegistryAdd(ImageRegistryAddConfig{RegistryName: "scoped.reg.io", Nodes: "win-worker-01"}); err != nil {
			t.Fatalf("RegistryAdd(Nodes) failed: %v", err)
		}
		if err := p.RegistryRemove(ImageRegistryRemoveConfig{RegistryName: "keep.reg.io", Nodes: "debian-host"}); err != nil {
			t.Fatalf("RegistryRemove(Nodes) failed: %v", err)
		}

		loaded, err := kjson.FromFile[map[string]any](setupPath)
		if err != nil {
			t.Fatal(err)
		}
		regs := (*loaded)["Registries"].([]any)
		if len(regs) != 1 || regs[0] != "keep.reg.io" {
			t.Fatalf("expected setup.json Registries unchanged when Nodes is set, got %v", regs)
		}
	})

	t.Run("7. resetWindowsStorage defaults empty Docker dir to C:\\docker", func(t *testing.T) {
		var psScript string
		runner := &mockCmdRunner{
			fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				switch name {
				case "virsh":
					if len(args) >= 1 && args[0] == "domstate" {
						_, _ = io.WriteString(stdout, "running\n")
					}
				case "ssh":
					psScript = extractDecodedPSScript(t, args)
				}
				return nil
			},
		}
		p, _, _ := setupTestProvider(t, false, runner)
		p.clusterActiveFn = func(ctx context.Context) bool { return false }

		if err := p.ResetWinStorage(context.Background(), ImageResetWinStorageConfig{Force: true}); err != nil {
			t.Fatalf("ResetWinStorage failed: %v", err)
		}
		if !strings.Contains(psScript, `$dockerDir = 'C:\docker'`) {
			t.Fatalf("expected default docker dir C:\\docker in PS script, got:\n%s", psScript)
		}
	})

	t.Run("8. buildWindowsImage uses state.Proxy when set and falls back to winDefaultProxy", func(t *testing.T) {
		var psScripts []string
		runner := &mockCmdRunner{
			fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				if name == "ssh" {
					psScripts = append(psScripts, extractDecodedPSScript(t, args))
				}
				return nil
			},
		}
		p, _, configDir := setupTestProvider(t, false, runner)
		ctxDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(ctxDir, "Dockerfile"), []byte("FROM mcr.microsoft.com/windows/nanoserver:ltsc2022\n"), 0644); err != nil {
			t.Fatal(err)
		}

		// With custom proxy in windows-worker.json
		workerPath := filepath.Join(configDir, windowsWorkerStateFileName)
		if err := os.WriteFile(workerPath, []byte(`{"name":"k2s-win-worker","ip":"172.19.1.101","proxy":"http://10.0.0.1:3128"}`), 0600); err != nil {
			t.Fatal(err)
		}
		if err := p.Build(ImageBuildConfig{InputFolder: ctxDir, ImageName: "winapp", Windows: true}); err != nil {
			t.Fatalf("Build with custom proxy failed: %v", err)
		}
		if !strings.Contains(strings.Join(psScripts, "\n"), "Install-WinDocker -Proxy 'http://10.0.0.1:3128' -AutoStart") {
			t.Errorf("expected custom proxy and -AutoStart in Install-WinDocker call")
		}

		// Without proxy in windows-worker.json -> fallback to winDefaultProxy
		psScripts = nil
		if err := os.WriteFile(workerPath, []byte(`{"name":"k2s-win-worker","ip":"172.19.1.101"}`), 0600); err != nil {
			t.Fatal(err)
		}
		if err := p.Build(ImageBuildConfig{InputFolder: ctxDir, ImageName: "winapp", Windows: true}); err != nil {
			t.Fatalf("Build with default proxy failed: %v", err)
		}
		if !strings.Contains(strings.Join(psScripts, "\n"), "Install-WinDocker -Proxy '"+winDefaultProxy+"' -AutoStart") {
			t.Errorf("expected default proxy %q and -AutoStart in Install-WinDocker call", winDefaultProxy)
		}
	})
}

type stdinMockCmdRunner struct {
	calls     []recordedCmd
	stdinData []string
	fn        func(ctx context.Context, name string, args []string, stdin string, stdout, stderr io.Writer) error
}

func (m *stdinMockCmdRunner) Run(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
	return m.RunWithStdin(ctx, name, args, nil, stdout, stderr)
}

func (m *stdinMockCmdRunner) RunWithStdin(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	argsCopy := append([]string(nil), args...)
	m.calls = append(m.calls, recordedCmd{name: name, args: argsCopy})
	var inStr string
	if stdin != nil {
		raw, _ := io.ReadAll(stdin)
		inStr = string(raw)
	}
	m.stdinData = append(m.stdinData, inStr)
	if m.fn != nil {
		return m.fn(ctx, name, args, inStr, stdout, stderr)
	}
	return nil
}

const testKubectlNodesMultiLinuxJSON = `{
	"items": [
		{
			"metadata": {
				"name": "debian-host",
				"labels": {"node-role.kubernetes.io/control-plane": ""}
			},
			"status": {
				"addresses": [{"type": "InternalIP", "address": "10.0.0.10"}],
				"nodeInfo": {"operatingSystem": "linux"}
			}
		},
		{
			"metadata": {
				"name": "debian-worker-01",
				"labels": {"kubernetes.io/os": "linux"}
			},
			"status": {
				"addresses": [{"type": "InternalIP", "address": "10.0.0.20"}],
				"nodeInfo": {"operatingSystem": "linux"}
			}
		}
	]
}`

func TestLinuxImageProvider_PR3473Fixes(t *testing.T) {
	t.Run("r4715852949: cleanWindowsImages excludes protected image IDs and all their tag aliases", func(t *testing.T) {
		winCrictlJSON := `{
			"images": [
				{
					"id": "sha256:0000111122223333",
					"repoTags": ["ghcr.io/k2s-project/k2s-pause-win:3.9", "myrepo/custom-pause-alias:v1"],
					"size": "50"
				},
				{
					"id": "sha256:4444555566667777",
					"repoTags": ["registry.k8s.io/coredns/coredns:v1.11.1", "myrepo/coredns-alias:latest"],
					"size": "80"
				},
				{
					"id": "sha256:abcdef1234567890",
					"repoTags": ["myrepo/user-app:v1"],
					"size": "100"
				}
			]
		}`
		var rmiScript string
		runner := &mockCmdRunner{
			fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				if name == "ssh" {
					script := extractDecodedPSScript(t, args)
					if strings.Contains(script, "images -o json") {
						_, _ = io.WriteString(stdout, winCrictlJSON)
					} else {
						rmiScript = script
					}
				}
				return nil
			},
		}
		p, _, _ := setupTestProvider(t, false, runner)
		if err := p.cleanWindowsImages(context.Background(), ImageCleanConfig{}); err != nil {
			t.Fatalf("cleanWindowsImages failed: %v", err)
		}
		if !strings.Contains(rmiScript, "rmi 'abcdef123456'") {
			t.Errorf("expected user image to be removed, got:\n%s", rmiScript)
		}
		if strings.Contains(rmiScript, "000011112222") {
			t.Errorf("expected pause-win image ID (with user alias) to be protected, got:\n%s", rmiScript)
		}
		if strings.Contains(rmiScript, "444455556666") {
			t.Errorf("expected k8s baseline image ID (with user alias) to be protected, got:\n%s", rmiScript)
		}
	})

	t.Run("r4715852993: addWindowsRegistry keeps password and authB64 out of EncodedCommand and passes password via stdin", func(t *testing.T) {
		var psScript string
		var gotStdin string
		runner := &stdinMockCmdRunner{
			fn: func(ctx context.Context, name string, args []string, stdin string, stdout, stderr io.Writer) error {
				if name == "ssh" {
					psScript = extractDecodedPSScript(t, args)
					gotStdin = stdin
				}
				return nil
			},
		}
		p, _, _ := setupTestProvider(t, false, nil)
		p.winWorker.runner = runner
		p.localRunner = runner

		secretPass := "SuperSecret!Pass#99"
		authB64 := base64.StdEncoding.EncodeToString([]byte("alice:" + secretPass))

		err := p.addWindowsRegistry(context.Background(), ImageRegistryAddConfig{
			RegistryName: "my.reg:5000",
			Username:     "alice",
			Password:     secretPass,
			SkipVerify:   true,
		})
		if err != nil {
			t.Fatalf("addWindowsRegistry failed: %v", err)
		}
		if strings.Contains(psScript, secretPass) {
			t.Fatalf("password must NEVER appear in PowerShell -EncodedCommand script")
		}
		if strings.Contains(psScript, authB64) {
			t.Fatalf("base64(user:pass) must NEVER appear in PowerShell -EncodedCommand script")
		}
		if gotStdin != secretPass+"\n" {
			t.Fatalf("expected password piped via stdin, got %q", gotStdin)
		}
		for _, want := range []string{
			"[Console]::In.ReadLine()",
			"--password-stdin",
			"if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }",
			"[System.Text.Encoding]::UTF8.GetBytes($regUser + ':' + $regPassword)",
			"[Convert]::ToBase64String($authBytes)",
		} {
			if !strings.Contains(psScript, want) {
				t.Errorf("expected PowerShell script to contain %q, got:\n%s", want, psScript)
			}
		}
	})

	t.Run("r4715853180: buildWindowsImage extracts ImageName from Dockerfile when --image-name is omitted", func(t *testing.T) {
		var psScripts []string
		runner := &mockCmdRunner{
			fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				if name == "ssh" {
					psScripts = append(psScripts, extractDecodedPSScript(t, args))
				}
				return nil
			},
		}
		p, _, _ := setupTestProvider(t, false, runner)

		// Case 1: Dockerfile contains # ImageName: metadata
		ctxDir := t.TempDir()
		dfContent := "# ImageName: k2s.registry.local/from-dockerfile\nFROM mcr.microsoft.com/windows/nanoserver:ltsc2022\n"
		if err := os.WriteFile(filepath.Join(ctxDir, "Dockerfile"), []byte(dfContent), 0644); err != nil {
			t.Fatal(err)
		}
		if err := p.Build(ImageBuildConfig{InputFolder: ctxDir, ImageTag: "v2", Windows: true}); err != nil {
			t.Fatalf("Build with Dockerfile ImageName failed: %v", err)
		}
		if !strings.Contains(strings.Join(psScripts, "\n"), "$imageName = 'k2s.registry.local/from-dockerfile:v2'") {
			t.Fatalf("expected imageName from Dockerfile + tag, got:\n%s", strings.Join(psScripts, "\n"))
		}

		// Case 2: Both cfg.ImageName and Dockerfile # ImageName: are missing -> error even if ImageTag is set
		ctxDirNoName := t.TempDir()
		if err := os.WriteFile(filepath.Join(ctxDirNoName, "Dockerfile"), []byte("FROM mcr.microsoft.com/windows/nanoserver:ltsc2022\n"), 0644); err != nil {
			t.Fatal(err)
		}
		err := p.Build(ImageBuildConfig{InputFolder: ctxDirNoName, ImageTag: "local", Windows: true})
		if err == nil || !strings.Contains(err.Error(), "image name must be specified") {
			t.Fatalf("expected error when both ImageName and Dockerfile metadata are missing, got %v", err)
		}
	})

	t.Run("r4715853032: resetWindowsStorage honors Force and confirms before execution", func(t *testing.T) {
		// Cancel on 'n'
		runner := &mockCmdRunner{}
		p, _, _ := setupTestProvider(t, false, runner)
		p.clusterActiveFn = func(ctx context.Context) bool { return false }
		p.stdinReader = strings.NewReader("n\n")

		err := p.ResetWinStorage(context.Background(), ImageResetWinStorageConfig{Force: false})
		if err == nil || err.Error() != "Resetting Windows container storage cancelled." {
			t.Fatalf("expected cancellation on 'n', got %v", err)
		}
		if len(runner.calls) != 0 {
			t.Fatalf("expected no virsh/ssh calls when cancelled, got %v", runner.calls)
		}

		// Cancel on EOF (non-interactive)
		p.stdinReader = strings.NewReader("")
		err = p.ResetWinStorage(context.Background(), ImageResetWinStorageConfig{Force: false})
		if err == nil || err.Error() != "Resetting Windows container storage cancelled." {
			t.Fatalf("expected cancellation on EOF, got %v", err)
		}

		// Confirm on 'Y'
		var sshRan bool
		runnerConfirm := &mockCmdRunner{
			fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				if name == "virsh" && len(args) > 0 && args[0] == "domstate" {
					_, _ = io.WriteString(stdout, "running\n")
				}
				if name == "ssh" {
					sshRan = true
				}
				return nil
			},
		}
		p2, _, _ := setupTestProvider(t, false, runnerConfirm)
		p2.clusterActiveFn = func(ctx context.Context) bool { return false }
		p2.stdinReader = strings.NewReader("Y\n")

		if err := p2.ResetWinStorage(context.Background(), ImageResetWinStorageConfig{Force: false}); err != nil {
			t.Fatalf("expected confirmation on 'Y' to succeed, got %v", err)
		}
		if !sshRan {
			t.Fatal("expected SSH reset script to run after 'Y' confirmation")
		}
	})

	t.Run("r4715853213+r4715853065+r4715853093: resetWindowsStorage resolves parent, validates layout, and destroys snapshot layers first", func(t *testing.T) {
		var psScript string
		runner := &mockCmdRunner{
			fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				if name == "virsh" && len(args) > 0 && args[0] == "domstate" {
					_, _ = io.WriteString(stdout, "running\n")
				}
				if name == "ssh" {
					psScript = extractDecodedPSScript(t, args)
				}
				return nil
			},
		}
		p, _, _ := setupTestProvider(t, false, runner)
		p.clusterActiveFn = func(ctx context.Context) bool { return false }

		if err := p.ResetWinStorage(context.Background(), ImageResetWinStorageConfig{Force: true, ForceZap: false}); err != nil {
			t.Fatalf("ResetWinStorage failed: %v", err)
		}

		// r4715853213: resolve parent when root ends in \root
		if !strings.Contains(psScript, `(Split-Path -Leaf $rootVal) -ieq 'root'`) || !strings.Contains(psScript, `Split-Path -Parent $rootVal`) {
			t.Errorf("expected containerd root parent resolution in PS script")
		}
		// r4715853065: validate layout (drive root rejection + root/state + io.containerd.* check) before deletion
		for _, want := range []string{
			"function Test-IsContainerdStorage",
			`^[A-Za-z]:$`,
			`Join-Path $ContainerdPath 'root'`,
			`Join-Path $ContainerdPath 'state'`,
			`StartsWith('io.containerd.'`,
			"Aborting cleanup - no ownership changes or deletions were performed",
		} {
			if !strings.Contains(psScript, want) {
				t.Errorf("expected layout validation %q in PS script", want)
			}
		}
		// r4715853093: per-layer snapshotter zap BEFORE generic Remove-StorageDir
		for _, want := range []string{
			"function Remove-WindowsSnapshotterLayers",
			`root\io.containerd.snapshotter.v1.windows\snapshots`,
			`[long]$_.Name`,
			`-Descending`,
			`& $zapExe -folder $_.FullName`,
		} {
			if !strings.Contains(psScript, want) {
				t.Errorf("expected snapshotter layer cleanup %q in PS script", want)
			}
		}
		validateIdx := strings.Index(psScript, "Test-IsContainerdStorage -ContainerdPath $containerdDir")
		layersIdx := strings.Index(psScript, "Remove-WindowsSnapshotterLayers -ContainerdDir $containerdDir")
		genericIdx := strings.Index(psScript, "Remove-StorageDir $containerdDir")
		if validateIdx == -1 || layersIdx == -1 || genericIdx == -1 || !(validateIdx < layersIdx && layersIdx < genericIdx) {
			t.Fatalf("expected order validate (%d) < Remove-WindowsSnapshotterLayers (%d) < Remove-StorageDir (%d)", validateIdx, layersIdx, genericIdx)
		}
		for _, want := range []string{
			"function Test-IsDockerStorage",
			"Test-IsDockerStorage -DockerPath $dockerDir",
			"finally {",
			"Start-Service -Name 'containerd'",
			"failed to restart containerd",
		} {
			if !strings.Contains(psScript, want) {
				t.Errorf("expected Docker validation / finally recovery %q in PS script", want)
			}
		}
	})

	t.Run("r4715853120: resetWindowsStorage starts stopped VM, waits for SSH, and restores power state", func(t *testing.T) {
		var sequence []string
		sshProbes := 0
		domstateCalls := 0
		runner := &mockCmdRunner{
			fn: func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
				switch name {
				case "virsh":
					sub := args[0]
					sequence = append(sequence, "virsh:"+sub)
					if sub == "domstate" {
						domstateCalls++
						if domstateCalls == 1 {
							_, _ = io.WriteString(stdout, "shut off\n")
						} else {
							_, _ = io.WriteString(stdout, "shut off\n")
						}
					}
				case "ssh":
					script := extractDecodedPSScript(t, args)
					if strings.Contains(script, "echo ok") {
						sshProbes++
						sequence = append(sequence, "ssh:probe")
						if sshProbes == 1 {
							return errors.New("connection refused")
						}
						return nil
					}
					if strings.Contains(script, "shutdown.exe") {
						sequence = append(sequence, "ssh:shutdown")
						return nil
					}
					sequence = append(sequence, "ssh:reset")
				}
				return nil
			},
		}
		p, _, _ := setupTestProvider(t, false, runner)
		p.clusterActiveFn = func(ctx context.Context) bool { return false }
		p.vmBootTimeout = 2 * time.Second
		p.vmPollInterval = 1 * time.Millisecond
		p.vmShutdownTimeout = 2 * time.Second

		if err := p.ResetWinStorage(context.Background(), ImageResetWinStorageConfig{Force: true}); err != nil {
			t.Fatalf("ResetWinStorage with stopped VM failed: %v", err)
		}

		wantOrder := []string{"virsh:domstate", "virsh:start", "ssh:probe", "ssh:probe", "ssh:reset", "ssh:shutdown", "virsh:shutdown", "virsh:domstate"}
		if !reflect.DeepEqual(sequence, wantOrder) {
			t.Fatalf("VM lifecycle sequence = %v, want %v", sequence, wantOrder)
		}
	})

	t.Run("r4715853243: multi-Linux-node dispatch across local and external Debian worker", func(t *testing.T) {
		homeDir := t.TempDir()
		khPath := filepath.Join(homeDir, ".ssh", "known_hosts")
		if err := os.MkdirAll(filepath.Dir(khPath), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(khPath, []byte("10.0.0.20 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey\n"), 0600); err != nil {
			t.Fatal(err)
		}

		var remoteSSHCommands []string
		var remoteSSHStdins []string
		var scpCalls []recordedCmd
		remoteCrictlJSON := `{"images":[{"id":"sha256:fedcba9876543210","repoTags":["myrepo/worker-app:v1"],"size":"200"},{"id":"sha256:9999000011112222","repoTags":["registry.k8s.io/pause:3.9"],"size":"10"}]}`

		runner := &stdinMockCmdRunner{
			fn: func(ctx context.Context, name string, args []string, stdin string, stdout, stderr io.Writer) error {
				switch name {
				case "kubectl":
					_, _ = io.WriteString(stdout, testKubectlNodesMultiLinuxJSON)
				case "ssh":
					remoteCmd := args[len(args)-1]
					remoteSSHCommands = append(remoteSSHCommands, remoteCmd)
					remoteSSHStdins = append(remoteSSHStdins, stdin)
					switch {
					case strings.Contains(remoteCmd, "crictl images -o json"):
						_, _ = io.WriteString(stdout, remoteCrictlJSON)
					case strings.HasPrefix(remoteCmd, "mktemp -d"):
						_, _ = io.WriteString(stdout, "/tmp/k2s-test-dir\n")
					case strings.Contains(remoteCmd, "/etc/containers/registries.conf.d/*.conf"):
						_, _ = io.WriteString(stdout, "[[registry]]\nlocation = \"remote.reg:5000\"\n")
					}
				case "scp":
					scpCalls = append(scpCalls, recordedCmd{name: name, args: append([]string(nil), args...)})
				}
				return nil
			},
		}

		p, _, configDir := setupTestProvider(t, true, nil)
		p.winWorker.runner = runner
		p.localRunner = runner
		p.winWorker.getenvFn = func(k string) string {
			if k == "HOME" {
				return homeDir
			}
			return ""
		}

		// Write cluster.json with external Linux worker SSH username.
		clusterCfg := map[string]any{
			"nodes": []map[string]any{
				{"Name": "debian-worker-01", "IpAddress": "10.0.0.20", "Username": "k2sworker", "OS": "linux", "Role": "worker"},
			},
		}
		if err := kjson.ToFile(filepath.Join(configDir, "cluster.json"), &clusterCfg); err != nil {
			t.Fatal(err)
		}

		p.runScriptFn = func(script string, showOutput bool, args ...string) error { return nil }
		p.linuxImagesFn = func(nodeName string) ([]ContainerImage, error) {
			return []ContainerImage{{ImageId: "111122223333", Repository: "myrepo/local-app", Tag: "v1", Node: nodeName}}, nil
		}
		regDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(regDir, "local.conf"), []byte("[[registry]]\nlocation = \"local.reg:5000\"\n"), 0644); err != nil {
			t.Fatal(err)
		}
		p.registriesDir = regDir

		// 1. List across both Linux nodes
		res, err := p.List(ImageListConfig{})
		if err != nil {
			t.Fatalf("List() multi-linux failed: %v", err)
		}
		if len(res.ContainerImages) != 2 {
			t.Fatalf("expected 2 images (1 local + 1 remote), got %+v", res.ContainerImages)
		}
		if res.ContainerImages[0].Node != "debian-host" || res.ContainerImages[1].Node != "debian-worker-01" {
			t.Fatalf("unexpected node names: %+v", res.ContainerImages)
		}

		// 2. Pull targeting remote worker
		if err := p.Pull(ImagePullConfig{ImageName: "myrepo/worker-app:v1", Nodes: "debian-worker-01"}); err != nil {
			t.Fatalf("Pull(remote) failed: %v", err)
		}

		// 3. Import targeting remote worker
		tarPath := filepath.Join(t.TempDir(), "img.tar")
		if err := os.WriteFile(tarPath, []byte("tar-data"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := p.Import(ImageImportConfig{TarPath: tarPath, Nodes: "debian-worker-01"}); err != nil {
			t.Fatalf("Import(remote) failed: %v", err)
		}

		// 4. Export from remote worker
		exportOut := filepath.Join(t.TempDir(), "exported.tar")
		if err := p.Export(ImageExportConfig{ImageName: "myrepo/worker-app:v1", OutputPath: exportOut}); err != nil {
			t.Fatalf("Export(remote) failed: %v", err)
		}

		// 5. Tag, Push, Remove, Clean on remote worker
		if err := p.Tag(ImageTagConfig{ImageName: "myrepo/worker-app:v1", TargetImageName: "myrepo/worker-app:v2"}); err != nil {
			t.Fatalf("Tag(remote) failed: %v", err)
		}
		if err := p.Push(ImagePushConfig{ImageName: "myrepo/worker-app:v1"}); err != nil {
			t.Fatalf("Push(remote) failed: %v", err)
		}
		if err := p.Remove(ImageRemoveConfig{ImageName: "myrepo/worker-app:v1", Force: true}); err != nil {
			t.Fatalf("Remove(remote) failed: %v", err)
		}
		if err := p.Clean(ImageCleanConfig{Nodes: "debian-worker-01"}); err != nil {
			t.Fatalf("Clean(remote) failed: %v", err)
		}

		// 6. RegistryAdd (password via stdin!), RegistryList, RegistryRemove
		if err := p.RegistryAdd(ImageRegistryAddConfig{
			RegistryName: "remote.reg:5000",
			Username:     "bob",
			Password:     "remote-secret",
			SkipVerify:   true,
		}); err != nil {
			t.Fatalf("RegistryAdd(multi-linux) failed: %v", err)
		}
		regs, err := p.RegistryList(context.Background(), ImageRegistryListConfig{Nodes: []string{"debian-host", "debian-worker-01"}})
		if err != nil {
			t.Fatalf("RegistryList(multi-linux) failed: %v", err)
		}
		if !reflect.DeepEqual(regs, []string{"local.reg:5000", "remote.reg:5000"}) {
			t.Fatalf("RegistryList = %v, want [local.reg:5000 remote.reg:5000]", regs)
		}
		if err := p.RegistryRemove(ImageRegistryRemoveConfig{RegistryName: "remote.reg:5000"}); err != nil {
			t.Fatalf("RegistryRemove(multi-linux) failed: %v", err)
		}

		// 7. Repair across both Linux nodes
		if err := p.Repair(ImageRepairConfig{}); err != nil {
			t.Fatalf("Repair(multi-linux) failed: %v", err)
		}

		allRemote := strings.Join(remoteSSHCommands, "\n")
		for _, want := range []string{
			"sudo crictl images -o json",
			"sudo crictl pull 'myrepo/worker-app:v1'",
			"sudo buildah pull 'oci-archive:/tmp/k2s-test-dir/image.tar'",
			"sudo buildah push 'myrepo/worker-app:v1' 'oci-archive:/tmp/k2s-test-dir/export.tar'",
			"sudo buildah tag 'myrepo/worker-app:v1' 'myrepo/worker-app:v2'",
			"sudo buildah push 'myrepo/worker-app:v1'",
			"sudo crictl rmi 'myrepo/worker-app:v1'",
			"sudo crictl rmi 'fedcba987654'",
			"/etc/containers/registries.conf.d/remote.reg%3A5000.conf",
			"sudo buildah login --tls-verify=false --username 'bob' --password-stdin 'remote.reg:5000'",
			"sudo systemctl restart crio",
			"sudo systemctl is-active --quiet crio",
		} {
			if !strings.Contains(allRemote, want) {
				t.Errorf("expected remote Linux SSH commands to contain %q", want)
			}
		}
		if strings.Contains(allRemote, "remote-secret") {
			t.Error("remote registry password must NOT appear in SSH command line")
		}
		if !strings.Contains(strings.Join(remoteSSHStdins, "\n"), "remote-secret\n") {
			t.Error("expected remote registry password to be piped via stdin")
		}
		if strings.Contains(allRemote, "999900001111") {
			t.Error("Clean on remote Linux node should not remove k8s baseline pause image")
		}
		if len(scpCalls) != 2 {
			t.Fatalf("expected 2 scp calls (1 import + 1 export) for remote Linux worker, got %d", len(scpCalls))
		}
	})
}

func TestLinuxImageProvider_ContainerdMultiNode(t *testing.T) {
	homeDir := t.TempDir()
	khPath := filepath.Join(homeDir, ".ssh", "known_hosts")
	if err := os.MkdirAll(filepath.Dir(khPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(khPath, []byte("10.0.0.20 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey\n"), 0600); err != nil {
		t.Fatal(err)
	}

	var localCommands []string
	var remoteSSHCommands []string
	var remoteSSHStdins []string
	remoteCrictlJSON := `{"images":[{"id":"sha256:fedcba9876543210","repoTags":["myrepo/worker-app:v1"],"size":"200"}]}`

	runner := &stdinMockCmdRunner{
		fn: func(ctx context.Context, name string, args []string, stdin string, stdout, stderr io.Writer) error {
			switch name {
			case "kubectl":
				_, _ = io.WriteString(stdout, testKubectlNodesMultiLinuxJSON)
			case "ssh":
				remoteCmd := args[len(args)-1]
				remoteSSHCommands = append(remoteSSHCommands, remoteCmd)
				remoteSSHStdins = append(remoteSSHStdins, stdin)
				switch {
				case strings.Contains(remoteCmd, "crictl images -o json"):
					_, _ = io.WriteString(stdout, remoteCrictlJSON)
				case strings.HasPrefix(remoteCmd, "mktemp -d"):
					_, _ = io.WriteString(stdout, "/tmp/k2s-test-dir\n")
				case strings.Contains(remoteCmd, "/etc/containerd/certs.d/*/hosts.toml"):
					_, _ = io.WriteString(stdout, "remote.reg:5000\n")
				}
			case "scp":
				return nil
			default:
				localCommands = append(localCommands, name+" "+strings.Join(args, " "))
			}
			return nil
		},
	}

	p, _, configDir := setupTestProvider(t, true, nil)
	setupCfg := map[string]any{
		"LinuxOnly":             true,
		"LinuxContainerRuntime": "containerd",
	}
	if err := kjson.ToFile(filepath.Join(configDir, "setup.json"), &setupCfg); err != nil {
		t.Fatal(err)
	}
	clusterCfg := map[string]any{
		"nodes": []map[string]any{
			{"Name": "debian-worker-01", "IpAddress": "10.0.0.20", "Username": "k2sworker", "OS": "linux", "Role": "worker"},
		},
	}
	if err := kjson.ToFile(filepath.Join(configDir, "cluster.json"), &clusterCfg); err != nil {
		t.Fatal(err)
	}

	p.winWorker.runner = runner
	p.localRunner = runner
	p.winWorker.getenvFn = func(k string) string {
		if k == "HOME" {
			return homeDir
		}
		return ""
	}
	p.runScriptFn = func(script string, showOutput bool, args ...string) error { return nil }
	p.linuxImagesFn = func(nodeName string) ([]ContainerImage, error) {
		return []ContainerImage{{ImageId: "111122223333", Repository: "myrepo/local-app", Tag: "v1", Node: nodeName}}, nil
	}
	cdRegDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cdRegDir, "local.reg:5000"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cdRegDir, "local.reg:5000", "hosts.toml"), []byte("[host.\"https://local.reg:5000\"]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	p.containerdRegistriesDir = cdRegDir

	tarPath := filepath.Join(t.TempDir(), "img.tar")
	if err := os.WriteFile(tarPath, []byte("tar-data"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := p.Import(ImageImportConfig{TarPath: tarPath, Nodes: "debian-worker-01"}); err != nil {
		t.Fatalf("Import(remote containerd) failed: %v", err)
	}
	exportOut := filepath.Join(t.TempDir(), "exported.tar")
	if err := p.Export(ImageExportConfig{ImageName: "myrepo/worker-app:v1", OutputPath: exportOut}); err != nil {
		t.Fatalf("Export(remote containerd) failed: %v", err)
	}
	if err := p.Tag(ImageTagConfig{ImageName: "myrepo/worker-app:v1", TargetImageName: "myrepo/worker-app:v2"}); err != nil {
		t.Fatalf("Tag(remote containerd) failed: %v", err)
	}
	if err := p.Tag(ImageTagConfig{ImageId: "111122223333", TargetImageName: "myrepo/worker-app:v3", Nodes: "debian-worker-01"}); err != nil {
		t.Fatalf("Tag(remote containerd, by ID) failed: %v", err)
	}
	if err := p.Push(ImagePushConfig{ImageName: "myrepo/worker-app:v1"}); err != nil {
		t.Fatalf("Push(remote containerd) failed: %v", err)
	}
	if err := p.Push(ImagePushConfig{ImageId: "111122223333", Nodes: "debian-worker-01"}); err != nil {
		t.Fatalf("Push(remote containerd, by ID) failed: %v", err)
	}
	if err := p.RegistryAdd(ImageRegistryAddConfig{
		RegistryName: "remote.reg:5000",
		Username:     "bob",
		Password:     "remote-secret",
		SkipVerify:   true,
	}); err != nil {
		t.Fatalf("RegistryAdd(remote containerd) failed: %v", err)
	}
	regs, err := p.RegistryList(context.Background(), ImageRegistryListConfig{Nodes: []string{"debian-host", "debian-worker-01"}})
	if err != nil {
		t.Fatalf("RegistryList(containerd) failed: %v", err)
	}
	if !reflect.DeepEqual(regs, []string{"local.reg:5000", "remote.reg:5000"}) {
		t.Fatalf("RegistryList(containerd) = %v, want [local.reg:5000 remote.reg:5000]", regs)
	}
	if err := p.RegistryRemove(ImageRegistryRemoveConfig{RegistryName: "remote.reg:5000"}); err != nil {
		t.Fatalf("RegistryRemove(remote containerd) failed: %v", err)
	}
	if err := p.Repair(ImageRepairConfig{}); err != nil {
		t.Fatalf("Repair(containerd) failed: %v", err)
	}

	allLocal := strings.Join(localCommands, "\n")
	if !strings.Contains(allLocal, "systemctl is-active --quiet containerd") {
		t.Errorf("expected local CheckStorage to check containerd, got:\n%s", allLocal)
	}
	if strings.Contains(allLocal, "crio") {
		t.Errorf("local CheckStorage must not check crio on containerd, got:\n%s", allLocal)
	}

	allRemote := strings.Join(remoteSSHCommands, "\n")
	for _, want := range []string{
		"ctr -n k8s.io images import --local --sync-fs '/tmp/k2s-test-dir/image.tar'",
		// without the image names of the node a failed import could not tell its own names from those of the node
		"before=$(sudo ctr -n k8s.io images ls -q) || {",
		"ctr -n k8s.io images export --platform",
		// the content that an image lacks is fetched from its repository, also for a name with a digest or a registry port
		`repo=${img%%@*}; case ${repo##*/} in *:*) repo=${repo%:*} ;; esac`,
		"nerdctl -n k8s.io tag 'myrepo/worker-app:v1' 'myrepo/worker-app:v2'",
		// nerdctl gets the proxy of the containerd service of the node, which it does not read by itself
		`containerd.service.d/http-proxy.conf`,
		`exec nerdctl -n k8s.io "$@"' _ 'push' '-q' 'myrepo/worker-app:v1'`,
		`exec nerdctl -n k8s.io "$@"' _ 'pull' '--unpack=false' '-q' "$repo@$digest"`,
		// nerdctl knows an image by its names, not by the ID of the image list
		`id='111122223333'; src=$(sudo crictl inspecti "$id"`,
		`nerdctl -n k8s.io tag "$src" 'myrepo/worker-app:v3'`,
		`id='111122223333'; src=$(sudo crictl inspecti "$id" 2>/dev/null | jq -r '.status.repoTags[0] // empty')`,
		`exec nerdctl -n k8s.io "$@"' _ 'push' '-q' "$src"`,
		"/etc/containerd/certs.d/remote.reg:5000/hosts.toml",
		"nerdctl -n k8s.io ${flag:+$flag} login",
		"sudo systemctl is-active --quiet containerd",
	} {
		if !strings.Contains(allRemote, want) {
			t.Errorf("expected remote containerd SSH commands to contain %q", want)
		}
	}
	for _, forbidden := range []string{"buildah", "systemctl restart crio", "is-active --quiet crio", "remote-secret"} {
		if strings.Contains(allRemote, forbidden) {
			t.Errorf("remote containerd SSH commands must NOT contain %q", forbidden)
		}
	}
	if !strings.Contains(strings.Join(remoteSSHStdins, "\n"), "remote-secret\n") {
		t.Error("expected remote registry password to be piped via stdin")
	}
}

// writeImageTestArchive writes a tar archive with the given member names and contents, in the given order.
func writeImageTestArchive(t *testing.T, namesAndContents ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "image.tar")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	writer := tar.NewWriter(file)
	for i := 0; i+1 < len(namesAndContents); i += 2 {
		content := []byte(namesAndContents[i+1])
		if err := writer.WriteHeader(&tar.Header{Name: namesAndContents[i], Mode: 0o644, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}
