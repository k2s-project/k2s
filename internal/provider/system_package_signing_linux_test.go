// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Linux package signing", func() {
	It("stops signed packaging on missing signing tools without installing them", func() {
		output, aptLog := runSignedPackageWithoutSigningTools()
		Expect(output).To(ContainSubstring("signing a package needs openssl, osslsigncode, zip, unzip, python3 on this host"))
		Expect(output).To(ContainSubstring("'sudo apt-get install openssl osslsigncode zip unzip python3'"))
		Expect(aptLog).NotTo(BeAnExistingFile())
	})

	It("names the missing signing tools for the early node package check", func() {
		lookPath := func(command string) (string, error) {
			if command == "osslsigncode" || command == "unzip" {
				return "", exec.ErrNotFound
			}
			return "/usr/bin/" + command, nil
		}
		Expect(requireSigningTools(lookPath)).To(MatchError(
			"signing a package needs osslsigncode, unzip on this host; install it with 'sudo apt-get install osslsigncode unzip'"))
		Expect(requireSigningTools(func(command string) (string, error) { return "/usr/bin/" + command, nil })).To(Succeed())
	})

	It("signs Linux files individually and detects tampering and sidecar collisions", func() {
		for _, tool := range []string{"bash", "openssl", "python3"} {
			if _, err := exec.LookPath(tool); err != nil {
				Skip(tool + " is required for signing tests")
			}
		}
		dir := GinkgoT().TempDir()
		stage, work := filepath.Join(dir, "stage"), filepath.Join(dir, "work")
		Expect(os.Mkdir(stage, 0700)).To(Succeed())
		Expect(os.Mkdir(work, 0700)).To(Succeed())
		cert, key, pfx := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"), filepath.Join(dir, "cert.pfx")
		signingCommand("openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
			"-subj", "/CN=K2s test", "-keyout", key, "-out", cert)
		signingCommand("openssl", "pkcs12", "-export", "-inkey", key, "-in", cert, "-out", pfx, "-passout", "pass:test")
		for name, content := range map[string]string{
			"script.sh": "#!/bin/sh\n", "package.deb": "deb", "image.tar": "tar",
			"tool": "\x7fELFbinary", "windows.ps1": "script", "archive.zip": "zip",
		} {
			Expect(os.WriteFile(filepath.Join(stage, name), []byte(content), 0644)).To(Succeed())
		}
		helper, err := filepath.Abs(filepath.Join("..", "..", "lib", "scripts", "linux", "debian", "host", "system", "package", "Sign-K2sPackage.sh"))
		Expect(err).NotTo(HaveOccurred())
		command := `set -euo pipefail
source "$1"; certificate=$2; pfx_password=test
k2s_log() { :; }
k2s_prepare_signing_verification "$4"
k2s_sign_linux_files "$3" "$4"`
		signingCommand("bash", "-c", command, "_", helper, pfx, stage, work)
		for _, name := range []string{"script.sh", "package.deb", "image.tar", "tool"} {
			file := filepath.Join(stage, name)
			signingCommand("openssl", "cms", "-verify", "-binary", "-inform", "DER", "-in", file+".p7s",
				"-content", file, "-CAfile", cert, "-purpose", "any", "-out", os.DevNull)
		}
		Expect(filepath.Join(stage, "windows.ps1.p7s")).NotTo(BeAnExistingFile())
		Expect(filepath.Join(stage, "archive.zip.p7s")).NotTo(BeAnExistingFile())
		Expect(exec.Command("bash", "-c", command, "_", helper, pfx, stage, work).Run()).NotTo(Succeed())
		file := filepath.Join(stage, "script.sh")
		Expect(os.WriteFile(file, []byte("tampered"), 0644)).To(Succeed())
		Expect(exec.Command("openssl", "cms", "-verify", "-binary", "-inform", "DER", "-in", file+".p7s",
			"-content", file, "-noverify", "-out", os.DevNull).Run()).NotTo(Succeed())
	})

	It("creates a node delta without purging upgraded Debian packages", func() {
		for _, tool := range []string{"bash", "python3", "zip", "unzip"} {
			if _, err := exec.LookPath(tool); err != nil {
				Skip(tool + " is required for node delta tests")
			}
		}
		root, err := filepath.Abs(filepath.Join("..", ".."))
		Expect(err).NotTo(HaveOccurred())
		dir := GinkgoT().TempDir()
		GinkgoT().Setenv("K2S_LOG_FILE", filepath.Join(dir, "k2s.log"))
		base, target := filepath.Join(dir, "base.zip"), filepath.Join(dir, "target.zip")
		signingDeltaZip(base, map[string]string{
			"packages/debian13/keep_1_amd64.deb":   "old",
			"packages/debian13/remove_1_amd64.deb": "remove",
			"images/image.tar":                     "old",
		})
		signingDeltaZip(target, map[string]string{
			"packages/debian13/keep_2_amd64.deb": "new",
			"images/image.tar":                   "new",
		})
		cfg := SystemPackageConfig{OutputDir: dir, PackageName: "delta.zip", BasePackagePath: base, TargetPackagePath: target, ForDeltaPackage: true}
		Expect((&linuxSystemProvider{installDir: root}).buildNodeDeltaPackage(cfg)).To(Succeed())
		extracted := filepath.Join(dir, "extracted")
		signingCommand("unzip", "-q", filepath.Join(dir, "delta.zip"), "-d", extracted)
		Expect(filepath.Join(extracted, "packages", "debian13", "keep_2_amd64.deb")).To(BeAnExistingFile())
		Expect(filepath.Join(extracted, "images", "image.tar")).To(BeAnExistingFile())
		data, err := os.ReadFile(filepath.Join(extracted, "delta-manifest.json"))
		Expect(err).NotTo(HaveOccurred())
		var manifest struct {
			DeltaType         string `json:"DeltaType"`
			DebianPackageDiff struct {
				Removed []string `json:"Removed"`
			} `json:"DebianPackageDiff"`
		}
		Expect(json.Unmarshal(data, &manifest)).To(Succeed())
		Expect(manifest.DeltaType).To(Equal("node-package"))
		Expect(manifest.DebianPackageDiff.Removed).To(ConsistOf("remove_1_amd64.deb"))
		signingDeltaZip(target, map[string]string{"../escape": "unsafe"})
		cfg.PackageName = "unsafe.zip"
		Expect((&linuxSystemProvider{installDir: root}).buildNodeDeltaPackage(cfg)).NotTo(Succeed())
		Expect(filepath.Join(dir, "unsafe.zip")).NotTo(BeAnExistingFile())
	})

	It("compares node delta images by OCI manifest digest instead of archive bytes", func() {
		for _, tool := range []string{"bash", "python3", "zip", "unzip"} {
			if _, err := exec.LookPath(tool); err != nil {
				Skip(tool + " is required for node delta tests")
			}
		}
		root, err := filepath.Abs(filepath.Join("..", ".."))
		Expect(err).NotTo(HaveOccurred())
		dir := GinkgoT().TempDir()
		GinkgoT().Setenv("K2S_LOG_FILE", filepath.Join(dir, "k2s.log"))
		base, target := filepath.Join(dir, "base.zip"), filepath.Join(dir, "target.zip")
		oldDigest, newDigest := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
		firstExport, secondExport := time.Unix(1000, 0), time.Unix(2000, 0)
		signingDeltaZip(base, map[string]string{
			"packages/debian13/keep_1_amd64.deb": "same",
			"images/reexported.tar":              ociImageArchive(oldDigest, firstExport),
			"images/updated.tar":                 ociImageArchive(oldDigest, firstExport),
		})
		signingDeltaZip(target, map[string]string{
			"packages/debian13/keep_1_amd64.deb": "same",
			"images/reexported.tar":              ociImageArchive(oldDigest, secondExport),
			"images/updated.tar":                 ociImageArchive(newDigest, secondExport),
		})
		Expect(ociImageArchive(oldDigest, firstExport)).NotTo(Equal(ociImageArchive(oldDigest, secondExport)))
		cfg := SystemPackageConfig{OutputDir: dir, PackageName: "delta.zip", BasePackagePath: base, TargetPackagePath: target, ForDeltaPackage: true}
		Expect((&linuxSystemProvider{installDir: root}).buildNodeDeltaPackage(cfg)).To(Succeed())
		extracted := filepath.Join(dir, "extracted")
		signingCommand("unzip", "-q", filepath.Join(dir, "delta.zip"), "-d", extracted)
		Expect(filepath.Join(extracted, "images", "updated.tar")).To(BeAnExistingFile())
		Expect(filepath.Join(extracted, "images", "reexported.tar")).NotTo(BeAnExistingFile())
		data, err := os.ReadFile(filepath.Join(extracted, "delta-manifest.json"))
		Expect(err).NotTo(HaveOccurred())
		var manifest struct {
			Added   []string `json:"Added"`
			Changed []string `json:"Changed"`
		}
		Expect(json.Unmarshal(data, &manifest)).To(Succeed())
		Expect(manifest.Added).To(BeEmpty())
		Expect(manifest.Changed).To(ConsistOf("images/updated.tar"))
	})

	It("selects only the Windows signing formats recursively", func() {
		for _, tool := range []string{"bash", "python3"} {
			if _, err := exec.LookPath(tool); err != nil {
				Skip(tool + " is required for signing tests")
			}
		}
		dir := GinkgoT().TempDir()
		stage, work, tools := filepath.Join(dir, "stage"), filepath.Join(dir, "work"), filepath.Join(dir, "tools")
		Expect(os.MkdirAll(filepath.Join(stage, "nested"), 0700)).To(Succeed())
		Expect(os.Mkdir(work, 0700)).To(Succeed())
		Expect(os.Mkdir(tools, 0700)).To(Succeed())
		mockSigner := `#!/usr/bin/env bash
if [[ "$1" == verify ]]; then [[ "${K2S_TEST_FAIL_VERIFY:-}" != 1 ]]; exit; fi
while [[ $# -gt 0 ]]; do
  case "$1" in
    -in) input="$2"; shift 2 ;;
    -out) output="$2"; shift 2 ;;
    *) shift ;;
  esac
done
cp "$input" "$output"
printf ' signed' >> "$output"
`
		Expect(os.WriteFile(filepath.Join(tools, "osslsigncode"), []byte(mockSigner), 0700)).To(Succeed())
		GinkgoT().Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
		for _, name := range []string{"script.ps1", "module.psm1", "app.exe", "lib.dll", "install.msi", "linux.sh", "linux.deb", "archive.zip"} {
			Expect(os.WriteFile(filepath.Join(stage, "nested", name), []byte("content"), 0644)).To(Succeed())
		}
		helper, err := filepath.Abs(filepath.Join("..", "..", "lib", "scripts", "linux", "debian", "host", "system", "package", "Sign-K2sPackage.sh"))
		Expect(err).NotTo(HaveOccurred())
		signingCommand("bash", "-c", `set -euo pipefail
source "$1"; certificate=unused; pfx_password=test
k2s_log() { :; }
k2s_sign_windows_files "$2" "$3"`, "_", helper, stage, work)
		for _, name := range []string{"script.ps1", "module.psm1", "app.exe", "lib.dll", "install.msi"} {
			Expect(os.ReadFile(filepath.Join(stage, "nested", name))).To(Equal([]byte("content signed")))
		}
		for _, name := range []string{"linux.sh", "linux.deb", "archive.zip"} {
			Expect(os.ReadFile(filepath.Join(stage, "nested", name))).To(Equal([]byte("content")))
		}
		GinkgoT().Setenv("K2S_TEST_FAIL_VERIFY", "1")
		err = exec.Command("bash", "-c", `set -euo pipefail
source "$1"; certificate=unused; pfx_password=test
k2s_log() { :; }
k2s_sign_windows_files "$2" "$3"`, "_", helper, stage, work).Run()
		Expect(err).To(HaveOccurred())
		for _, name := range []string{"script.ps1", "module.psm1", "app.exe", "lib.dll", "install.msi"} {
			Expect(os.ReadFile(filepath.Join(stage, "nested", name))).To(Equal([]byte("content signed")))
		}
		GinkgoT().Setenv("K2S_TEST_FAIL_VERIFY", "")
		unsafeScript := filepath.Join(stage, "nested", "unsafe.ps1")
		unsafeContent := "Write-Output 'first'\n# SIG # Begin signature block\n# signature\n# SIG # End signature block\nWrite-Output 'after'\n"
		Expect(os.WriteFile(unsafeScript, []byte(unsafeContent), 0644)).To(Succeed())
		err = exec.Command("bash", "-c", `set -euo pipefail
source "$1"; certificate=unused; pfx_password=test
k2s_log() { :; }
k2s_sign_windows_files "$2" "$3"`, "_", helper, stage, work).Run()
		Expect(err).To(HaveOccurred())
		Expect(os.ReadFile(unsafeScript)).To(Equal([]byte(unsafeContent)))
	})

	It("passes the password through stdin without an interactive terminal or subprocess arguments", func() {
		if _, err := exec.LookPath("bash"); err != nil {
			Skip("bash is required for signing tests")
		}
		dir := GinkgoT().TempDir()
		script := filepath.Join(dir, filepath.FromSlash(fullPackageScript))
		Expect(os.MkdirAll(filepath.Dir(script), 0700)).To(Succeed())
		Expect(os.WriteFile(script, []byte(`#!/usr/bin/env bash
IFS= read -r password
[[ "$password" == 'correct password' ]] || exit 1
[[ "$*" != *'correct password'* ]] || exit 1
`), 0700)).To(Succeed())
		provider := &linuxSystemProvider{installDir: dir}
		Expect(provider.buildFullPackage(SystemPackageConfig{
			OutputDir: dir, PackageName: "package.zip",
			CertificatePath: "cert.pfx", CertificatePassword: "correct password",
		})).To(Succeed())
	})

	It("signs Windows files in folders and nested artifacts without signing Linux files", func() {
		for _, tool := range []string{"bash", "openssl", "osslsigncode", "python3", "zip"} {
			if _, err := exec.LookPath(tool); err != nil {
				Skip(tool + " is required for signing tests")
			}
		}
		dir := GinkgoT().TempDir()
		stage := filepath.Join(dir, "stage")
		work := filepath.Join(dir, "work")
		Expect(os.MkdirAll(filepath.Join(stage, "bin"), 0700)).To(Succeed())
		Expect(os.Mkdir(work, 0700)).To(Succeed())
		cert, key, pfx := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"), filepath.Join(dir, "cert.pfx")
		signingCommand("openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
			"-subj", "/CN=K2s test", "-keyout", key, "-out", cert)
		signingCommand("openssl", "pkcs12", "-export", "-inkey", key, "-in", cert, "-out", pfx, "-passout", "pass:test")
		Expect(os.Mkdir(filepath.Join(stage, "folder"), 0700)).To(Succeed())
		script := filepath.Join(stage, "folder", "test.ps1")
		module := filepath.Join(stage, "folder", "test.psm1")
		bashScript := filepath.Join(stage, "folder", "test.sh")
		Expect(os.WriteFile(script, []byte("Write-Output 'test'\n"), 0644)).To(Succeed())
		Expect(os.WriteFile(module, []byte("function Test-K2s { 'test' }\n"), 0644)).To(Succeed())
		Expect(os.WriteFile(bashScript, []byte("#!/bin/sh\necho test\n"), 0644)).To(Succeed())
		archive := filepath.Join(stage, "bin", "WindowsNodeArtifacts.zip")
		signingZip(archive, "nested.ps1", 0755)
		helper, err := filepath.Abs(filepath.Join("..", "..", "lib", "scripts", "linux", "debian", "host", "system", "package", "Sign-K2sPackage.sh"))
		Expect(err).NotTo(HaveOccurred())
		signingCommand("bash", "-c", `set -euo pipefail
source "$1"; certificate=$2; pfx_password=test
k2s_log() { :; }
k2s_prepare_signing_verification "$4"
k2s_sign_windows_files "$3" "$4"
k2s_sign_windows_artifacts "$3/bin/WindowsNodeArtifacts.zip" "$4"`, "_", helper, pfx, stage, work)
		signingCommand("osslsigncode", "verify", "-CAfile", cert, "-in", script)
		signingCommand("osslsigncode", "verify", "-CAfile", cert, "-in", module)
		Expect(os.ReadFile(bashScript)).To(Equal([]byte("#!/bin/sh\necho test\n")))
		z, err := zip.OpenReader(archive)
		Expect(err).NotTo(HaveOccurred())
		Expect(z.File).To(HaveLen(1))
		Expect(z.File[0].Mode().Perm()).To(Equal(os.FileMode(0755)))
		nested, err := z.File[0].Open()
		Expect(err).NotTo(HaveOccurred())
		content, err := io.ReadAll(nested)
		Expect(err).NotTo(HaveOccurred())
		Expect(nested.Close()).To(Succeed())
		Expect(z.Close()).To(Succeed())
		nestedPath := filepath.Join(dir, "nested.ps1")
		Expect(os.WriteFile(nestedPath, content, 0600)).To(Succeed())
		signingCommand("osslsigncode", "verify", "-CAfile", cert, "-in", nestedPath)
		Expect(os.WriteFile(script, []byte("Write-Output 'tampered'\n"), 0644)).To(Succeed())
		err = exec.Command("osslsigncode", "verify", "-CAfile", cert, "-in", script).Run()
		Expect(err).To(HaveOccurred())
	})

	It("creates a signed delta without carrying over the source manifest signature", func() {
		for _, tool := range []string{"bash", "openssl", "osslsigncode", "python3", "zip", "unzip", "sha256sum"} {
			if _, err := exec.LookPath(tool); err != nil {
				Skip(tool + " is required for delta signing tests")
			}
		}
		root, err := filepath.Abs(filepath.Join("..", ".."))
		Expect(err).NotTo(HaveOccurred())
		dir := GinkgoT().TempDir()
		GinkgoT().Setenv("K2S_LOG_FILE", filepath.Join(dir, "k2s.log"))
		cert, key, pfx := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"), filepath.Join(dir, "cert.pfx")
		signingCommand("openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
			"-subj", "/CN=K2s test", "-keyout", key, "-out", cert)
		signingCommand("openssl", "pkcs12", "-export", "-inkey", key, "-in", cert, "-out", pfx, "-passout", "pass:test")
		base, target := filepath.Join(dir, "base.zip"), filepath.Join(dir, "target.zip")
		nestedZip := filepath.Join(dir, "WindowsNodeArtifacts.zip")
		signingZip(nestedZip, "nested.ps1", 0644)
		nestedContent, err := os.ReadFile(nestedZip)
		Expect(err).NotTo(HaveOccurred())
		signingDeltaZip(base, map[string]string{"script.ps1": "Write-Output 'old'\n", "SHA256SUMS.p7s": "old signature"})
		signingDeltaZip(target, map[string]string{"script.ps1": "Write-Output 'new'\n", "tool.sh": "#!/bin/sh\necho test\n",
			"SHA256SUMS.p7s": "new signature", "bin/WindowsNodeArtifacts.zip": string(nestedContent)})
		cfg := SystemPackageConfig{OutputDir: dir, PackageName: "delta.zip", BasePackagePath: base, TargetPackagePath: target,
			ForDeltaPackage: true, CertificatePath: pfx, CertificatePassword: "test"}
		provider := &linuxSystemProvider{installDir: root}
		Expect(provider.buildDeltaPackage(cfg)).To(Succeed())
		archive := filepath.Join(dir, cfg.PackageName)
		Expect(archive + ".p7s").NotTo(BeAnExistingFile())
		extracted := filepath.Join(dir, "extracted")
		signingCommand("unzip", "-q", archive, "-d", extracted)
		signingCommand("osslsigncode", "verify", "-CAfile", cert, "-in", filepath.Join(extracted, "script.ps1"))
		nestedDir := filepath.Join(dir, "nested")
		signingCommand("unzip", "-q", filepath.Join(extracted, "bin", "WindowsNodeArtifacts.zip"), "-d", nestedDir)
		signingCommand("osslsigncode", "verify", "-CAfile", cert, "-in", filepath.Join(nestedDir, "nested.ps1"))
		Expect(filepath.Join(extracted, "SHA256SUMS.p7s")).NotTo(BeAnExistingFile())
		Expect(os.ReadFile(filepath.Join(extracted, "tool.sh"))).To(Equal([]byte("#!/bin/sh\necho test\n")))
		check := exec.Command("sha256sum", "--check", "SHA256SUMS")
		check.Dir = extracted
		output, err := check.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "%s", output)
		data, err := os.ReadFile(filepath.Join(extracted, "delta-manifest.json"))
		Expect(err).NotTo(HaveOccurred())
		var delta struct {
			Added   []string `json:"added"`
			Changed []string `json:"changed"`
			Removed []string `json:"removed"`
		}
		Expect(json.Unmarshal(data, &delta)).To(Succeed())
		Expect(delta.Added).To(ConsistOf("tool.sh", "bin/WindowsNodeArtifacts.zip"))
		Expect(delta.Changed).To(ConsistOf("script.ps1"))
		Expect(delta.Removed).To(BeEmpty())
		cfg.PackageName = "wrong.zip"
		cfg.CertificatePassword = "wrong"
		Expect(provider.buildDeltaPackage(cfg)).NotTo(Succeed())
		Expect(filepath.Join(dir, "wrong.zip")).NotTo(BeAnExistingFile())
		cfg.PackageName = "delta.zip"
		cfg.CertificatePath, cfg.CertificatePassword = "", ""
		Expect(provider.buildDeltaPackage(cfg)).To(Succeed())
		Expect(archive + ".p7s").NotTo(BeAnExistingFile())
	})

	It("rejects unsafe nested archive paths", func() {
		for _, tool := range []string{"bash", "python3"} {
			if _, err := exec.LookPath(tool); err != nil {
				Skip(tool + " is required for signing tests")
			}
		}
		dir := GinkgoT().TempDir()
		archive := filepath.Join(dir, "unsafe.zip")
		signingZip(archive, "../escape.ps1", 0644)
		helper, err := filepath.Abs(filepath.Join("..", "..", "lib", "scripts", "linux", "debian", "host", "system", "package", "Sign-K2sPackage.sh"))
		Expect(err).NotTo(HaveOccurred())
		err = exec.Command("bash", "-c", `set -euo pipefail; source "$1"; k2s_log() { :; }; k2s_sign_windows_artifacts "$2" "$3"`, "_", helper, archive, dir).Run()
		Expect(err).To(HaveOccurred())
		Expect(filepath.Join(dir, "escape.ps1")).NotTo(BeAnExistingFile())
	})
})

// runSignedPackageWithoutSigningTools runs the full-package script with a certificate on a PATH that has no
// signing tools and returns its output and the path of the log a mocked apt-get would write.
func runSignedPackageWithoutSigningTools() (string, string) {
	dir := GinkgoT().TempDir()
	tools := filepath.Join(dir, "tools")
	scripts := filepath.Join(dir, "scripts")
	moduleDir := filepath.Join(dir, "lib", "modules", "linux", "common")
	for _, path := range []string{tools, scripts, moduleDir} {
		ExpectWithOffset(1, os.MkdirAll(path, 0700)).To(Succeed())
	}
	packageDir := filepath.Join("..", "..", filepath.FromSlash(filepath.Dir(fullPackageScript)))
	for _, name := range []string{"New-K2sPackage.sh", "Sign-K2sPackage.sh"} {
		source, err := os.ReadFile(filepath.Join(packageDir, name))
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		ExpectWithOffset(1, os.WriteFile(filepath.Join(scripts, name), source, 0700)).To(Succeed())
	}
	aptLog := filepath.Join(dir, "apt.log")
	for path, content := range map[string]string{
		filepath.Join(moduleDir, "logging.sh"):    `k2s_log() { printf '%s\n' "$*" >&2; }`,
		filepath.Join(moduleDir, "validation.sh"): "",
		filepath.Join(tools, "apt-get"):           "#!/bin/bash\nprintf '%s\\n' \"$*\" >> \"$K2S_TEST_APT_LOG\"\n",
	} {
		ExpectWithOffset(1, os.WriteFile(path, []byte(content), 0700)).To(Succeed())
	}
	for _, name := range []string{"dirname", "realpath"} {
		path, err := exec.LookPath(name)
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		ExpectWithOffset(1, os.Symlink(path, filepath.Join(tools, name))).To(Succeed())
	}
	bash, err := exec.LookPath("bash")
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	cmd := exec.Command(bash, filepath.Join(scripts, "New-K2sPackage.sh"), "--target-dir", dir, "--name", "test.zip",
		"--certificate", filepath.Join(dir, "cert.pfx"))
	cmd.Env = environmentWithOverrides(map[string]string{"PATH": tools, "K2S_INSTALL_DIR": dir, "K2S_TEST_APT_LOG": aptLog})
	output, err := cmd.CombinedOutput()
	ExpectWithOffset(1, err).To(HaveOccurred())
	return string(output), aptLog
}

func signingCommand(name string, args ...string) {
	output, err := exec.Command(name, args...).CombinedOutput()
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "%s", output)
}

func signingZip(path, name string, mode os.FileMode) {
	file, err := os.Create(path)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	writer := zip.NewWriter(file)
	header := &zip.FileHeader{Name: name, Method: zip.Deflate}
	header.SetMode(mode)
	entry, err := writer.CreateHeader(header)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	_, err = entry.Write([]byte("Write-Output 'nested'\n"))
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	ExpectWithOffset(1, writer.Close()).To(Succeed())
	ExpectWithOffset(1, file.Close()).To(Succeed())
}

// ociImageArchive returns an OCI archive (tar) whose index.json names manifestDigest; modTime only changes the archive bytes.
func ociImageArchive(manifestDigest string, modTime time.Time) string {
	var buffer bytes.Buffer
	writer := tar.NewWriter(&buffer)
	index := `{"schemaVersion":2,"manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"` + manifestDigest + `","size":2}]}`
	for _, file := range [][2]string{{"blobs/sha256/layer", "layer"}, {"index.json", index}, {"oci-layout", `{"imageLayoutVersion":"1.0.0"}`}} {
		header := &tar.Header{Name: file[0], Mode: 0644, Size: int64(len(file[1])), ModTime: modTime}
		ExpectWithOffset(1, writer.WriteHeader(header)).To(Succeed())
		_, err := writer.Write([]byte(file[1]))
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
	}
	ExpectWithOffset(1, writer.Close()).To(Succeed())
	return buffer.String()
}

func signingDeltaZip(path string, files map[string]string) {
	file, err := os.Create(path)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	writer := zip.NewWriter(file)
	for name, content := range files {
		entry, err := writer.Create(name)
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		_, err = io.WriteString(entry, content)
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
	}
	ExpectWithOffset(1, writer.Close()).To(Succeed())
	ExpectWithOffset(1, file.Close()).To(Succeed())
}
