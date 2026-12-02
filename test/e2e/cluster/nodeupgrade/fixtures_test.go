// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package nodeupgrade

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/k2s-project/k2s/internal/core/clusterconfig"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// The offline fixture specs run in the shared unit test job (-Tags unit) and
// never touch a cluster; cluster specs carry clusterLabels and requireCluster.
var _ = Describe("node upgrade suite helpers", Label("unit", "ci"), func() {
	Describe("worker selection", func() {
		cp := clusterconfig.Node{Name: "kubemaster", Role: clusterconfig.RoleControlPlane, OS: clusterconfig.OsTypeLinux, NodeType: clusterconfig.NodeType("VM"), IpAddress: "172.19.1.100", Username: "remote"}
		winWorker := clusterconfig.Node{Name: "win-host", Role: clusterconfig.RoleWorker, OS: clusterconfig.OsTypeWindows, NodeType: clusterconfig.NodeTypeHost, IpAddress: "172.19.1.1", Username: "admin"}
		genericLinux := clusterconfig.Node{Name: "linux-worker-1", Role: clusterconfig.RoleWorker, OS: clusterconfig.OsTypeLinux, NodeType: clusterconfig.NodeTypeHost, IpAddress: "192.168.1.20", Username: "k2s"}
		preferredDeb13 := clusterconfig.Node{Name: "k2s-nodepkg-debian13", Role: clusterconfig.RoleWorker, OS: clusterconfig.OsTypeLinux, NodeType: clusterconfig.NodeTypeVMExisting, IpAddress: "192.168.1.21", Username: "remote"}
		missingUser := clusterconfig.Node{Name: "broken-worker", Role: clusterconfig.RoleWorker, OS: clusterconfig.OsTypeLinux, NodeType: clusterconfig.NodeTypeHost, IpAddress: "192.168.1.22"}

		It("prefers a known CI worker name over a generic Linux worker", func() {
			got, err := selectTargetLinuxWorker(&clusterconfig.Cluster{Nodes: []clusterconfig.Node{cp, winWorker, genericLinux, preferredDeb13}}, "")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Name).To(Equal(preferredDeb13.Name))
		})

		It("falls back to the first managed Linux worker when preferred names are absent", func() {
			got, err := selectTargetLinuxWorker(&clusterconfig.Cluster{Nodes: []clusterconfig.Node{cp, winWorker, missingUser, genericLinux}}, "")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Name).To(Equal(genericLinux.Name))
		})

		It("honors an explicit override case-insensitively and rejects invalid targets", func() {
			cfg := &clusterconfig.Cluster{Nodes: []clusterconfig.Node{cp, winWorker, genericLinux, preferredDeb13, missingUser}}
			got, err := selectTargetLinuxWorker(cfg, "LINUX-WORKER-1")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Name).To(Equal(genericLinux.Name))

			for _, invalid := range []string{"does-not-exist", "win-host", "broken-worker"} {
				_, err := selectTargetLinuxWorker(cfg, invalid)
				Expect(err).To(HaveOccurred(), "override %q", invalid)
			}
		})

		It("rejects a duplicate explicit override and a nil config", func() {
			_, err := selectTargetLinuxWorker(nil, "")
			Expect(err).To(HaveOccurred())
			_, err = selectTargetLinuxWorker(&clusterconfig.Cluster{Nodes: []clusterconfig.Node{genericLinux, genericLinux}}, genericLinux.Name)
			Expect(err).To(HaveOccurred())
		})

		It("maps a mixed-case cluster.json worker name to its lowercase Kubernetes Node name", func() {
			mixed := genericLinux
			mixed.Name = " Node-Deb13 "
			got, err := selectTargetLinuxWorker(&clusterconfig.Cluster{Nodes: []clusterconfig.Node{cp, mixed}}, "node-deb13")
			Expect(err).NotTo(HaveOccurred())
			Expect(kubernetesNodeName(got)).To(Equal("node-deb13"))
		})
	})

	Describe("package inspection", func() {
		It("parses the distribution key", func() {
			Expect(parseDistroKey(" Debian \r\n", " 13 \n")).To(Equal("debian13"))
			_, err := parseDistroKey("", "13")
			Expect(err).To(HaveOccurred())
			_, err = parseDistroKey("Debian", "   ")
			Expect(err).To(HaveOccurred())
		})

		It("derives Debian package names from .deb paths", func() {
			Expect(debFilenameToPackageName("kubernetes/kubelet_1.35.2-1.1_amd64.deb")).To(Equal("kubelet"))
			Expect(debFilenameToPackageName(`packages\debian13\buildah\cri-o_1.35.deb`)).To(Equal("cri-o"))
			Expect(debFilenameToPackageName("standalone.deb")).To(Equal("standalone"))
		})

		It("parses a node delta manifest with a BOM and PowerShell 5.1 single-element lists", func() {
			rawJSON := "\xef\xbb\xbf" + `{
  "ManifestVersion": "2.0",
  "DeltaType": "node-package",
  "BasePackage": "old.zip",
  "TargetPackage": "new.zip",
  "Added": "packages/debian13/kubernetes/kubectl_1.35.0_amd64.deb",
  "Changed": ["packages/debian13/kubernetes/kubeadm_1.35.0_amd64.deb", "images/pause.tar"],
  "Removed": [],
  "AddedCount": 1,
  "ChangedCount": 2,
  "RemovedCount": 0,
  "HashAlgorithm": "SHA256",
  "DebianDeltaRelativePath": "packages/debian13",
  "DebianPackageDiff": {
    "Processed": true,
    "Error": null,
    "Added": "kubernetes/kubectl_1.35.0_amd64.deb",
    "Changed": ["kubernetes/kubeadm_1.35.0_amd64.deb"],
    "Removed": [],
    "AddedCount": 1,
    "ChangedCount": 1,
    "RemovedCount": 0
  },
  "ContainerImageDiff": {
    "AddedImages": {},
    "ChangedImages": {
      "pause.tar": { "FullName": "registry.k8s.io/pause:3.10", "ImageId": "abc123def456", "Size": 736000 }
    },
    "RemovedImages": {},
    "AddedCount": 0,
    "ChangedCount": 1,
    "RemovedCount": 0
  }
}`
			manifest, err := parseNodeDeltaManifest([]byte(rawJSON))
			Expect(err).NotTo(HaveOccurred())
			Expect(manifest.DeltaType).To(Equal(expectedNodeDeltaType))
			Expect([]string(manifest.Added)).To(Equal([]string{"packages/debian13/kubernetes/kubectl_1.35.0_amd64.deb"}))
			Expect([]string(manifest.DebianPackageDiff.Added)).To(Equal([]string{"kubernetes/kubectl_1.35.0_amd64.deb"}))
			Expect(manifest.ContainerImageDiff.ChangedImages["pause.tar"].FullName).To(Equal("registry.k8s.io/pause:3.10"))
		})

		It("validates full and delta node package ZIPs", func() {
			dir := GinkgoT().TempDir()

			// Windows-style backslash entry names must be normalized.
			fullZip := filepath.Join(dir, "full-winsep.zip")
			f, err := os.Create(fullZip)
			Expect(err).NotTo(HaveOccurred())
			zw := zip.NewWriter(f)
			for name, content := range map[string]string{
				`packages\debian13\kubernetes\kubelet_1.35.0_amd64.deb`: "kubelet",
				`packages\debian13\kubernetes\kubeadm_1.35.0_amd64.deb`: "kubeadm",
				`packages\debian13\kubernetes\kubectl_1.35.0_amd64.deb`: "kubectl",
				`packages\debian13\buildah\buildah_1.38.0_amd64.deb`:    "buildah",
				`images\pause.tar`: "pause",
			} {
				w, err := zw.Create(name)
				Expect(err).NotTo(HaveOccurred())
				_, err = w.Write([]byte(content))
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(zw.Close()).To(Succeed())
			Expect(f.Close()).To(Succeed())

			fullArchive, err := inspectNodePackageZip(fullZip)
			Expect(err).NotTo(HaveOccurred())
			Expect(validateFullNodePackage(fullArchive, "debian13")).To(Succeed())
			Expect(validateFullNodePackage(fullArchive, "debian12")).NotTo(Succeed())

			manifestPayload, err := json.Marshal(nodeDeltaManifest{
				ManifestVersion:         "2.0",
				DeltaType:               "node-package",
				HashAlgorithm:           "SHA256",
				DebianDeltaRelativePath: "packages/debian13",
				Added:                   stringList{"packages/debian13/kubernetes/kubectl_1.35.0_amd64.deb", "images/flannel.tar"},
				Changed:                 stringList{"packages/debian13/kubernetes/kubeadm_1.35.0_amd64.deb"},
				Removed:                 stringList{"packages/debian13/kubernetes/old_1.0.0_amd64.deb", "images/old.tar"},
				AddedCount:              2,
				ChangedCount:            1,
				RemovedCount:            2,
				DebianPackageDiff: debianPackageDiff{
					Processed:    true,
					Added:        stringList{"kubernetes/kubectl_1.35.0_amd64.deb"},
					Changed:      stringList{"kubernetes/kubeadm_1.35.0_amd64.deb"},
					Removed:      stringList{"kubernetes/old_1.0.0_amd64.deb"},
					AddedCount:   1,
					ChangedCount: 1,
					RemovedCount: 1,
				},
				ContainerImageDiff: containerImageDiff{
					AddedImages:   map[string]imageMetadataEntry{"flannel.tar": {FullName: "flannel:v1"}},
					ChangedImages: map[string]imageMetadataEntry{},
					RemovedImages: map[string]imageMetadataEntry{"old.tar": {FullName: "old:v1"}},
					AddedCount:    1,
					RemovedCount:  1,
				},
			})
			Expect(err).NotTo(HaveOccurred())

			deltaZip := filepath.Join(dir, "delta-valid.zip")
			Expect(writeZipFixture(deltaZip, map[string][]byte{
				"delta-manifest.json":  append([]byte{0xEF, 0xBB, 0xBF}, manifestPayload...),
				"apply-node-delta.sh":  []byte("#!/usr/bin/env bash\n"),
				"verify-node-delta.sh": []byte("#!/usr/bin/env bash\n"),
				"Apply-Delta.ps1":      []byte("# apply\n"),
				"packages/debian13/kubernetes/kubectl_1.35.0_amd64.deb": []byte("kubectl"),
				"packages/debian13/kubernetes/kubeadm_1.35.0_amd64.deb": []byte("kubeadm"),
				"images/flannel.tar": []byte("flannel"),
				"packages.removed":   []byte("kubernetes/old_1.0.0_amd64.deb\n"),
				"images.removed":     []byte("old.tar\n"),
			})).To(Succeed())

			deltaArchive, err := inspectNodePackageZip(deltaZip)
			Expect(err).NotTo(HaveOccurred())
			Expect(validateNodeDeltaPackage(deltaArchive, "debian13")).To(Succeed())

			deltaArchive.DeltaManifest.DeltaType = "cluster"
			Expect(validateNodeDeltaPackage(deltaArchive, "debian13")).NotTo(Succeed())
		})

		It("derives a base package that exercises Added and Changed diffs", func() {
			dir := GinkgoT().TempDir()
			fullZip := filepath.Join(dir, "full.zip")
			baseZip := filepath.Join(dir, "derived-base.zip")
			Expect(writeZipFixture(fullZip, map[string][]byte{
				"packages/debian13/kubernetes/kubelet_1.35.0_amd64.deb": []byte(strings.Repeat("L", 500)),
				"packages/debian13/kubernetes/kubeadm_1.35.0_amd64.deb": []byte(strings.Repeat("A", 300)),
				"packages/debian13/kubernetes/kubectl_1.35.0_amd64.deb": []byte(strings.Repeat("C", 200)),
				"packages/debian13/buildah/buildah_1.38.0_amd64.deb":    []byte(strings.Repeat("B", 100)),
				"images/pause.tar":   []byte(strings.Repeat("p", 50)),
				"images/coredns.tar": []byte(strings.Repeat("d", 150)),
				"images/flannel.tar": []byte(strings.Repeat("f", 400)),
			})).To(Succeed())

			plan, err := deriveBaseNodePackage(fullZip, "debian13", baseZip)
			Expect(err).NotTo(HaveOccurred())
			Expect(plan.AddedDeb).To(Equal("kubernetes/kubectl_1.35.0_amd64.deb"))
			Expect(plan.ChangedDeb).To(Equal("kubernetes/kubeadm_1.35.0_amd64.deb"))
			Expect(plan.AddedImage).To(Equal("pause.tar"))
			Expect(plan.ChangedImage).To(Equal("coredns.tar"))

			baseArchive, err := inspectNodePackageZip(baseZip)
			Expect(err).NotTo(HaveOccurred())
			Expect(baseArchive.Entries).NotTo(HaveKey("packages/debian13/" + plan.AddedDeb))
			Expect(baseArchive.Entries).NotTo(HaveKey("images/" + plan.AddedImage))
			Expect(baseArchive.Entries).To(HaveKey("packages/debian13/" + plan.ChangedDeb))
			Expect(baseArchive.Entries).To(HaveKeyWithValue("packages/debian13/kubernetes/kubelet_1.35.0_amd64.deb", BeEquivalentTo(500)))
			Expect(baseArchive.Entries).To(HaveKeyWithValue("images/flannel.tar", BeEquivalentTo(400)))
		})

		It("validates upgrade phase log ordering for both modes", func() {
			buildLog := func(modeLine string) string {
				return strings.Join([]string{
					"[NodeUpgrade] === Phase 1: Validating inputs ===",
					"[NodeUpgrade] === Phase 2: Locating node and determining OS ===",
					"[NodeUpgrade] === Phase 3: Extracting node package ===",
					"[NodeUpgrade] " + modeLine,
					"[NodeUpgrade] === Phase 4: Detecting OS distribution on node 'node-deb13' ===",
					"[NodeUpgrade] === Phase 5: Cordoning and draining node 'node-deb13' ===",
					"[NodeUpgrade] === Phase 6: Applying upgrade for OS family 'debian' ===",
					"[NodeUpgrade] === Phase 7: Uncordoning node 'node-deb13' ===",
					"[NodeUpgrade] === Phase 8: Waiting for node 'node-deb13' to become Ready ===",
					"[NodeUpgrade] Node 'node-deb13' upgraded successfully.",
				}, "\n")
			}
			fullLog := buildLog("Upgrade mode: FULL (no delta-manifest.json found)")
			deltaLog := buildLog("Upgrade mode: DELTA (node package delta detected)")

			Expect(validateUpgradeLogOrdering(fullLog, upgradeModeFull)).To(Succeed())
			Expect(validateUpgradeLogOrdering(deltaLog, upgradeModeDelta)).To(Succeed())
			Expect(validateUpgradeLogOrdering(fullLog, upgradeModeDelta)).NotTo(Succeed())
			Expect(validateUpgradeLogOrdering("missing phases", upgradeModeFull)).NotTo(Succeed())
		})
	})

	Describe("Debian package verification", func() {
		It("parses .deb file names including the encoded epoch separator", func() {
			name, version, arch, ok := parseDebFilename(`packages\debian13\kubernetes\kubelet_1.35.2-1.1_amd64.deb`)
			Expect(ok).To(BeTrue())
			Expect([]string{name, version, arch}).To(Equal([]string{"kubelet", "1.35.2-1.1", "amd64"}))

			_, version, _, ok = parseDebFilename("misc/libfoo_1%3a2.3-1_all.deb")
			Expect(ok).To(BeTrue())
			Expect(version).To(Equal("1:2.3-1"))

			for _, invalid := range []string{"standalone.deb", "a_b.deb", "a_b_c_d.deb", "kubelet_1.0_amd64.tar"} {
				_, _, _, ok = parseDebFilename(invalid)
				Expect(ok).To(BeFalse(), invalid)
			}
		})

		It("derives the expected package versions and rejects ambiguous packages", func() {
			debs := []string{
				"kubernetes/kubectl_1.35.2-1.1_amd64.deb",
				"kubernetes/kubelet_1.35.2-1.1_amd64.deb",
				"kubernetes/kubeadm_1.35.2-1.1_amd64.deb",
				"buildah/buildah_1.38.0_amd64.deb",
				"other/kubelet_1.35.2-1.1_amd64.deb",
			}
			got, err := expectedDebsFromPackage(debs, []string{"kubelet", "kubeadm", "kubectl"})
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal([]expectedDeb{
				{Name: "kubeadm", Version: "1.35.2-1.1", Arch: "amd64"},
				{Name: "kubectl", Version: "1.35.2-1.1", Arch: "amd64"},
				{Name: "kubelet", Version: "1.35.2-1.1", Arch: "amd64"},
			}))

			all, err := expectedDebsFromPackage(debs, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(all).To(HaveLen(4))

			_, err = expectedDebsFromPackage(debs, []string{"kubelet", "cri-o"})
			Expect(err).To(MatchError(ContainSubstring(`"cri-o" not found`)))

			_, err = expectedDebsFromPackage(append(debs, "old/kubelet_1.34.0-1.1_amd64.deb"), nil)
			Expect(err).To(MatchError(ContainSubstring("conflicting versions")))
		})

		It("compares installed versions with file-name versions that may omit the epoch", func() {
			Expect(debVersionMatches("1.35.0", "1.35.0")).To(BeTrue())
			Expect(debVersionMatches("1:1.35.0", "1.35.0")).To(BeTrue())
			Expect(debVersionMatches("anything", "")).To(BeTrue())
			Expect(debVersionMatches("1.34.0", "1.35.0")).To(BeFalse())
			Expect(debVersionMatches("1:1.35.0", "2:1.35.0")).To(BeFalse())
			Expect(debVersionMatches("1.35.0", "1:1.35.0")).To(BeFalse())
		})

		It("rejects .deb files for another architecture than the worker", func() {
			debs := []string{"kubernetes/kubelet_1.35.0_amd64.deb", "misc/tzdata_2025a_all.deb", "unparseable.deb"}
			Expect(validateDebArchitectures(debs, "amd64")).To(Succeed())
			Expect(validateDebArchitectures(debs, "arm64")).To(MatchError(ContainSubstring("kubelet_1.35.0_amd64.deb (amd64)")))
			Expect(validateDebArchitectures(debs, "")).NotTo(Succeed())
		})

		It("reads dpkg.log entries written after a mark, including across log rotation", func() {
			mark, err := parseDpkgLogMark("1234 56\n")
			Expect(err).NotTo(HaveOccurred())
			Expect(mark).To(Equal(dpkgLogMark{Inode: "1234", Lines: 56}))
			for _, invalid := range []string{"", "1234", "abc 5", "1234 -1", "1 2 3"} {
				_, err := parseDpkgLogMark(invalid)
				Expect(err).To(HaveOccurred(), invalid)
			}

			cmd := dpkgLogSinceCommand(mark)
			Expect(cmd).To(ContainSubstring(`= "1234"`))
			Expect(cmd).To(ContainSubstring(`tail -n +57 "$f"`))
			Expect(cmd).To(ContainSubstring(`tail -n +57 "$f.1"`))
			Expect(cmd).To(HaveSuffix("; true"))
			Expect(dpkgLogSinceCommand(dpkgLogMark{Inode: "0"})).To(Equal("sudo -n cat /var/log/dpkg.log 2>/dev/null; true"))
		})

		It("requires a dpkg 'status installed' entry with the expected version", func() {
			logText := strings.Join([]string{
				"2026-11-27 10:00:00 install kubelet:amd64 1.35.0-1.1 1.35.2-1.1",
				"2026-11-27 10:00:01 status half-configured kubelet:amd64 1.35.2-1.1",
				"2026-11-27 10:00:02 status installed kubelet:amd64 1.35.2-1.1",
				"2026-11-27 10:00:03 status installed libfoo:amd64 1:2.3-1",
				"2026-11-27 10:00:04 status half-installed kubeadm:amd64 1.35.2-1.1",
			}, "\n")
			Expect(dpkgLogInstalled(logText, "kubelet", "1.35.2-1.1")).To(BeTrue())
			Expect(dpkgLogInstalled(logText, "libfoo", "2.3-1")).To(BeTrue())
			Expect(dpkgLogInstalled(logText, "kubelet", "1.35.3-1.1")).To(BeFalse())
			Expect(dpkgLogInstalled(logText, "kubeadm", "1.35.2-1.1")).To(BeFalse())
			Expect(dpkgLogInstalled("", "kubelet", "")).To(BeFalse())
		})
	})

	Describe("container image verification", func() {
		var pauseTar, corednsTar []byte
		var pauseID, corednsID string

		BeforeEach(func() {
			pauseTar, pauseID = buildOCIArchive(ociArchiveFixture{
				annotationKey: "io.containerd.image.name", ref: "registry.k8s.io/pause:3.10", arch: "amd64",
			})
			corednsTar, corednsID = buildOCIArchive(ociArchiveFixture{
				annotationKey: "org.opencontainers.image.ref.name", ref: "registry.k8s.io/coredns/coredns:v1.12.0", arch: "arm64",
			})
		})

		It("reads image names, IDs and architectures from the top-level images/*.tar archives", func() {
			zipPath := filepath.Join(GinkgoT().TempDir(), "node.zip")
			Expect(writeZipFixture(zipPath, map[string][]byte{
				"images/pause.tar":         pauseTar,
				"images/coredns.tar":       corednsTar,
				"images/nested/broken.tar": []byte("not a tar"),
				"images/readme.txt":        []byte("ignored"),
				"packages/debian13/x.tar":  []byte("not a tar"),
			})).To(Succeed())

			refs, err := readOCIArchiveRefs(zipPath)
			Expect(err).NotTo(HaveOccurred())
			Expect(refs).To(Equal([]ociImageRef{
				{TarName: "coredns.tar", Ref: "registry.k8s.io/coredns/coredns:v1.12.0", ImageID: corednsID, Architecture: "arm64", Size: uint64(len(corednsTar))},
				{TarName: "pause.tar", Ref: "registry.k8s.io/pause:3.10", ImageID: pauseID, Architecture: "amd64", Size: uint64(len(pauseTar))},
			}))

			Expect(validateImageArchitectures(refs, "arm64")).To(MatchError(ContainSubstring("pause.tar (amd64)")))
			Expect(validateImageArchitectures(refs[:1], "arm64")).To(Succeed())
		})

		It("keeps the name of a multi-platform index without inventing an image ID", func() {
			indexTar, _ := buildOCIArchive(ociArchiveFixture{
				annotationKey: "io.containerd.image.name", ref: "docker.io/library/busybox:1.36", arch: "amd64",
				mediaType: ociImageIndexMediaType,
			})
			ref, err := parseOCIArchive(bytes.NewReader(indexTar))
			Expect(err).NotTo(HaveOccurred())
			Expect(ref.Ref).To(Equal("docker.io/library/busybox:1.36"))
			Expect(ref.ImageID).To(BeEmpty())

			unnamed, unnamedID := buildOCIArchive(ociArchiveFixture{arch: "amd64"})
			ref, err = parseOCIArchive(bytes.NewReader(unnamed))
			Expect(err).NotTo(HaveOccurred())
			Expect(ref.ImageID).To(Equal(unnamedID))

			unresolvable, _ := buildOCIArchive(ociArchiveFixture{arch: "amd64", mediaType: ociImageIndexMediaType})
			_, err = parseOCIArchive(bytes.NewReader(unresolvable))
			Expect(err).To(MatchError(ContainSubstring("neither an image name annotation nor a resolvable config digest")))
		})

		It("cross-checks delta manifest image IDs with the packed archives", func() {
			images := []ociImageRef{{TarName: "pause.tar", ImageID: pauseID}, {TarName: "coredns.tar", ImageID: corednsID}}
			diff := containerImageDiff{
				AddedImages:   map[string]imageMetadataEntry{"pause.tar": {ImageId: pauseID[:12]}},
				ChangedImages: map[string]imageMetadataEntry{"coredns.tar": {ImageId: "sha256:" + strings.ToUpper(corednsID[:12])}},
			}
			Expect(validateDeltaImageMetadata(diff, images)).To(Succeed())

			diff.ChangedImages["coredns.tar"] = imageMetadataEntry{ImageId: pauseID[:12]}
			diff.AddedImages["flannel.tar"] = imageMetadataEntry{ImageId: "0123456789ab"}
			err := validateDeltaImageMetadata(diff, images)
			Expect(err).To(MatchError(ContainSubstring("does not match archive config digest")))
			Expect(err).To(MatchError(ContainSubstring("flannel.tar is not packed")))
		})

		It("normalizes image references like the CRI image store", func() {
			for in, want := range map[string]string{
				"docker.io/library/nginx":         "nginx:latest",
				"docker.io/curlimages/curl:8.5.0": "curlimages/curl:8.5.0",
				"localhost/pause:3.10":            "pause:3.10",
				"registry.k8s.io/pause":           "registry.k8s.io/pause:latest",
				"localhost:5000/img":              "localhost:5000/img:latest",
				"repo/img@sha256:abc":             "repo/img@sha256:abc",
				"":                                "",
			} {
				Expect(normalizeImageRef(in)).To(Equal(want), in)
			}
		})

		It("parses 'crictl images -o json' output", func() {
			raw := "time=\"2026-11-27\" level=warning msg=\"deprecated endpoint\"\n" + fmt.Sprintf(`{"images":[{"id":"sha256:%s","repoTags":["registry.k8s.io/pause:3.10"],"repoDigests":["registry.k8s.io/pause@sha256:%s"]},{"id":"%s","repoTags":[],"repoDigests":[]}]}`,
				strings.ToUpper(pauseID), corednsID, corednsID)
			images, err := parseCrictlImages(raw)
			Expect(err).NotTo(HaveOccurred())
			Expect(images).To(Equal([]runtimeImage{
				{ID: pauseID, Names: []string{"registry.k8s.io/pause:3.10", "registry.k8s.io/pause@sha256:" + corednsID}},
				{ID: corednsID, Names: []string{}},
			}))

			_, err = parseCrictlImages("no json here")
			Expect(err).To(HaveOccurred())
		})

		It("requires the packaged image ID rather than any image with the same name", func() {
			expected := []ociImageRef{{TarName: "pause.tar", Ref: "registry.k8s.io/pause:3.10", ImageID: pauseID}}

			Expect(imageProblems(expected, []runtimeImage{{ID: pauseID, Names: []string{"registry.k8s.io/pause:3.10"}}})).To(BeEmpty())
			Expect(imageProblems(expected, []runtimeImage{{ID: pauseID[:13]}})).To(BeEmpty())

			// A preexisting image with the same tag but another ID must not pass.
			Expect(imageProblems(expected, []runtimeImage{{ID: corednsID, Names: []string{"registry.k8s.io/pause:3.10"}}})).
				To(ConsistOf(ContainSubstring("image ID " + pauseID + " from pause.tar is not present")))

			// The packaged ID is present, but the name still points to an older image.
			Expect(imageProblems(expected, []runtimeImage{
				{ID: corednsID, Names: []string{"registry.k8s.io/pause:3.10"}},
				{ID: pauseID},
			})).To(ConsistOf(ContainSubstring("resolves to ID " + corednsID)))

			byName := []ociImageRef{{TarName: "busybox.tar", Ref: "docker.io/library/busybox"}}
			Expect(imageProblems(byName, []runtimeImage{{ID: corednsID, Names: []string{"busybox:latest"}}})).To(BeEmpty())
			Expect(imageProblems(byName, []runtimeImage{{ID: corednsID, Names: []string{"busybox:1.36"}}})).
				To(ConsistOf(ContainSubstring("is not present")))
		})

		It("finds only bare image IDs, not sha256 digests", func() {
			text := fmt.Sprintf("Copying config sha256:%s\nWriting manifest\n%s\n%s0\n", corednsID, pauseID, pauseID)
			Expect(bareImageIDs(text)).To(Equal([]string{pauseID}))
			Expect(bareImageIDs(strings.ToUpper(pauseID))).To(Equal([]string{pauseID}))
		})

		It("proves each image import from the buildah output of its own archive", func() {
			images := []ociImageRef{
				{TarName: "pause.tar", Ref: "registry.k8s.io/pause:3.10", ImageID: pauseID},
				{TarName: "busybox.tar", Ref: "docker.io/library/busybox:1.36"},
			}
			output := strings.Join([]string{
				"[NodeUpgrade] === Phase 6: Applying upgrade for OS family 'debian' ===",
				"[NodeUpgrade] Loading 'pause.tar' via buildah",
				"Copying config sha256:" + pauseID,
				pauseID,
				"[NodeUpgrade] Loading 'busybox.tar' via buildah",
				"Copying config sha256:" + corednsID,
				corednsID,
				"[NodeUpgrade] Container image import complete.",
			}, "\n")
			resolved, err := resolveImportedImages(output, images)
			Expect(err).NotTo(HaveOccurred())
			Expect(resolved[0].ImageID).To(Equal(pauseID))
			Expect(resolved[1].ImageID).To(Equal(corednsID))
			Expect(images[1].ImageID).To(BeEmpty(), "input must not be mutated")

			digestOnly := strings.Join([]string{
				"[NodeUpgrade] Loading 'pause.tar' via buildah",
				"Copying config sha256:" + pauseID,
				"Error: writing manifest: no space left on device",
				"[NodeUpgrade] Loading 'busybox.tar' via buildah",
				pauseID,
				"[NodeUpgrade] Container image import complete.",
			}, "\n")
			_, err = resolveImportedImages(digestOnly, images)
			Expect(err).To(MatchError(ContainSubstring("did not report storing image ID " + pauseID + " for pause.tar")))

			_, err = resolveImportedImages("[NodeUpgrade] Container image import complete.", images[:1])
			Expect(err).To(MatchError(ContainSubstring(`no "Loading 'pause.tar' via buildah" entry`)))

			_, err = resolveImportedImages("[NodeUpgrade] Loading 'busybox.tar' via buildah\nError: no such file", images[1:])
			Expect(err).To(MatchError(ContainSubstring("did not report a stored image ID for busybox.tar")))
		})
	})

	Describe("Node lifecycle observation", func() {
		nodeUID := types.UID("worker-uid-1")
		readyNode := func(rv string, unschedulable bool) *corev1.Node {
			return &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "node-deb13", UID: nodeUID, ResourceVersion: rv},
				Spec:       corev1.NodeSpec{Unschedulable: unschedulable},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
				},
			}
		}

		It("resumes from the last consumed resourceVersion and waits for queued events", func(ctx SpecContext) {
			kubeClient := fake.NewClientset(readyNode("1", false))
			w1, w2 := watch.NewFake(), watch.NewFake()
			watches := &scriptedWatches{watchers: []watch.Interface{w1, w2}}
			kubeClient.PrependWatchReactor("nodes", watches.react)

			obs, err := observeNodeUpgrade(ctx, kubeClient, "node-deb13", nodeUID)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(obs.stop)

			w1.Modify(readyNode("2", true))
			w1.Stop()
			w2.Modify(readyNode("3", false))

			Expect(obs.waitForResourceVersion(ctx, "3", 5*time.Second)).To(Succeed())
			Expect(obs.verify()).To(Succeed())
			Expect(watches.requested()).To(HaveLen(2))
			Expect(watches.requested()[1]).To(Equal("2"), "the second watch must resume after the cordon event")

			w2.Delete(readyNode("4", false))
			Expect(obs.waitForResourceVersion(ctx, "4", 5*time.Second)).To(Succeed())
			Expect(obs.verify()).To(MatchError(ContainSubstring("deleted")))
		})

		It("reports an observation gap when the server expired the watch history", func(ctx SpecContext) {
			kubeClient := fake.NewClientset(readyNode("1", false))
			w1 := watch.NewFake()
			watches := &scriptedWatches{
				watchers: []watch.Interface{w1},
				errs:     []error{nil, apierrors.NewResourceExpired("too old resource version: 2 (9)")},
			}
			kubeClient.PrependWatchReactor("nodes", watches.react)

			obs, err := observeNodeUpgrade(ctx, kubeClient, "node-deb13", nodeUID)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(obs.stop)

			w1.Modify(readyNode("2", true))
			w1.Stop()

			Expect(obs.waitForResourceVersion(ctx, "3", 5*time.Second)).To(MatchError(ContainSubstring("observation gap")))
			Expect(obs.verify()).To(MatchError(ContainSubstring(`history after resourceVersion "2" is no longer available`)))
			Expect(watches.requested()[1]).To(Equal("2"))
		})

		It("reports an observation gap for a 410 error event on an open watch", func(ctx SpecContext) {
			kubeClient := fake.NewClientset(readyNode("1", false))
			w1 := watch.NewFake()
			kubeClient.PrependWatchReactor("nodes", (&scriptedWatches{watchers: []watch.Interface{w1}}).react)

			obs, err := observeNodeUpgrade(ctx, kubeClient, "node-deb13", nodeUID)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(obs.stop)

			w1.Error(&metav1.Status{Status: metav1.StatusFailure, Code: http.StatusGone, Reason: metav1.StatusReasonExpired, Message: "too old resource version"})
			Eventually(obs.verify).WithTimeout(5 * time.Second).Should(MatchError(ContainSubstring("observation gap")))
		})

		It("times out instead of verifying before the final resourceVersion was consumed", func(ctx SpecContext) {
			kubeClient := fake.NewClientset(readyNode("1", false))
			kubeClient.PrependWatchReactor("nodes", (&scriptedWatches{}).react)

			obs, err := observeNodeUpgrade(ctx, kubeClient, "node-deb13", nodeUID)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(obs.stop)

			Expect(obs.waitForResourceVersion(ctx, "50", 150*time.Millisecond)).To(MatchError(ContainSubstring(`did not consume resourceVersion "50"`)))
			obs.stop()
			Expect(obs.waitForResourceVersion(ctx, "50", time.Second)).To(MatchError(ContainSubstring("stopped at resourceVersion")))
		})

		It("compares resource versions numerically", func() {
			for _, tc := range []struct {
				current, target string
				want            bool
			}{
				{"", "", true}, {"5", "5", true}, {"10", "9", true}, {"9", "10", false}, {"", "3", false},
			} {
				Expect(resourceVersionReached(tc.current, tc.target)).To(Equal(tc.want), "%q >= %q", tc.current, tc.target)
			}
			_, err := resourceVersionReached("abc", "3")
			Expect(err).To(HaveOccurred())
			Expect(maxPodResourceVersion([]corev1.Pod{
				{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "9"}},
				{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "12"}},
				{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "x"}},
			})).To(Equal("12"))
			Expect(maxPodResourceVersion(nil)).To(BeEmpty())
		})

		It("rejects a missing cordon, an unexpected deletion, and a UID mutation", func() {
			obs := newUpgradeObserver("node-deb13", nodeUID)
			obs.observe(watch.Modified, readyNode("2", false))
			Expect(obs.verify()).To(MatchError(ContainSubstring("never observed cordoned")))

			delObs := newUpgradeObserver("node-deb13", nodeUID)
			delObs.observe(watch.Modified, readyNode("2", true))
			delObs.observe(watch.Deleted, readyNode("3", true))
			Expect(delObs.verify()).To(MatchError(ContainSubstring("deleted")))

			uidObs := newUpgradeObserver("node-deb13", nodeUID)
			uidObs.observe(watch.Modified, readyNode("2", true))
			mutated := readyNode("3", false)
			mutated.UID = "different-uid"
			uidObs.observe(watch.Modified, mutated)
			Expect(uidObs.verify()).To(MatchError(ContainSubstring("UID changed")))

			notReady := newUpgradeObserver("node-deb13", nodeUID)
			notReady.observe(watch.Modified, readyNode("2", true))
			uncordoned := readyNode("3", false)
			uncordoned.Status.Conditions[0].Status = corev1.ConditionFalse
			notReady.observe(watch.Modified, uncordoned)
			Expect(notReady.verify()).To(MatchError(ContainSubstring("never observed Ready after uncordon")))
		})
	})

	Describe("workloads", func() {
		readyPod := func(name, node string, uid types.UID, restarts int32) corev1.Pod {
			return corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns-test", UID: uid, Labels: map[string]string{"app": canaryWorkloadName}, ResourceVersion: "10"},
				Spec:       corev1.PodSpec{NodeName: node},
				Status: corev1.PodStatus{
					Phase:             corev1.PodRunning,
					Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
					ContainerStatuses: []corev1.ContainerStatus{{Name: "canary", RestartCount: restarts, Ready: true}},
				},
			}
		}

		It("defines and validates worker and control-plane workload placement", func() {
			workerDep := workerWorkloadDeployment("ns-test", "node-deb13", defaultWorkloadImage)
			Expect(workerDep.Spec.Template.Spec.NodeSelector).To(HaveKeyWithValue("kubernetes.io/hostname", "node-deb13"))
			Expect(workerDep.Spec.Template.Spec.Tolerations).To(ContainElement(SatisfyAll(
				HaveField("Key", metadataKey), HaveField("Effect", corev1.TaintEffectNoSchedule))))

			canaryDep := controlPlaneCanaryDeployment("ns-test", "kubemaster", defaultWorkloadImage)
			Expect(canaryDep.Spec.Template.Spec.NodeSelector).To(HaveKeyWithValue("kubernetes.io/hostname", "kubemaster"))

			_, err := validateSinglePodOnNode([]corev1.Pod{readyPod("worker-1", "node-deb13", "uid-old", 0)}, "node-deb13", "uid-old")
			Expect(err).To(MatchError(ContainSubstring("kept pre-upgrade UID")))
			matched, err := validateSinglePodOnNode([]corev1.Pod{readyPod("worker-2", "node-deb13", "uid-new", 0)}, "node-deb13", "uid-old")
			Expect(err).NotTo(HaveOccurred())
			Expect(matched.UID).To(Equal(types.UID("uid-new")))
		})

		It("rejects a canary that was replaced or restarted with the same UID", func() {
			baseline := map[string]int32{"canary": 2}
			Expect(validateCanaryPodUnchanged([]corev1.Pod{readyPod("canary-1", "kubemaster", "canary-uid", 2)}, "kubemaster", "canary-uid", baseline)).To(Succeed())
			Expect(validateCanaryPodUnchanged([]corev1.Pod{readyPod("canary-1", "kubemaster", "canary-uid", 2)}, "kubemaster", "other-uid", baseline)).
				To(MatchError(ContainSubstring("UID changed")))
			Expect(validateCanaryPodUnchanged([]corev1.Pod{readyPod("canary-1", "kubemaster", "canary-uid", 3)}, "kubemaster", "canary-uid", baseline)).
				To(MatchError(ContainSubstring("restartCount 2 -> 3")))
		})

		It("records canary readiness loss and restarts that recover before the final check", func(ctx SpecContext) {
			pod := readyPod("canary-1", "kubemaster", "canary-uid", 2)
			kubeClient := fake.NewClientset(pod.DeepCopy())
			w := watch.NewFake()
			kubeClient.PrependWatchReactor("pods", (&scriptedWatches{watchers: []watch.Interface{w}}).react)

			mon, err := monitorCanaryContinuity(ctx, kubeClient, "ns-test", "app="+canaryWorkloadName, "kubemaster", "canary-uid")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(mon.stop)
			Expect(mon.baselineRestarts).To(Equal(map[string]int32{"canary": 2}))

			healthy := pod.DeepCopy()
			healthy.ResourceVersion = "11"
			w.Modify(healthy)
			Expect(mon.waitForResourceVersion(ctx, "11", 5*time.Second)).To(Succeed())
			Expect(mon.verify()).To(Succeed())

			unready := pod.DeepCopy()
			unready.ResourceVersion = "12"
			unready.Status.Conditions[0].Status = corev1.ConditionFalse
			w.Modify(unready)
			recovered := readyPod("canary-1", "kubemaster", "canary-uid", 3)
			recovered.ResourceVersion = "13"
			w.Modify(&recovered)

			Expect(mon.waitForResourceVersion(ctx, "13", 5*time.Second)).To(Succeed())
			err = mon.verify()
			Expect(err).To(MatchError(ContainSubstring("was not Running and Ready")))
			Expect(err).To(MatchError(ContainSubstring("restartCount 2 -> 3")))
		})

		It("reports canary replacement, deletion and node moves once each", func() {
			mon := newCanaryMonitor("kubemaster", "canary-uid", map[string]int32{"canary": 0})
			replacement := readyPod("canary-2", "kubemaster", "new-uid", 0)
			mon.observe(watch.Added, &replacement)
			mon.observe(watch.Added, &replacement)
			moved := readyPod("canary-1", "node-deb13", "canary-uid", 0)
			mon.observe(watch.Modified, &moved)
			original := readyPod("canary-1", "kubemaster", "canary-uid", 0)
			mon.observe(watch.Deleted, &original)

			err := mon.verify()
			Expect(err).To(MatchError(ContainSubstring("replacement canary pod canary-2")))
			Expect(err).To(MatchError(ContainSubstring(`moved to node "node-deb13"`)))
			Expect(err).To(MatchError(ContainSubstring("was deleted")))
			Expect(strings.Count(err.Error(), "replacement canary pod")).To(Equal(1))

			for i := range maxRecordedCanaryViolations + 5 {
				mon.violate(fmt.Sprintf("violation %d", i))
			}
			Expect(mon.violations).To(HaveLen(maxRecordedCanaryViolations))
		})

		It("matches only DaemonSet Pods that belong exclusively to the synthetic node", func() {
			controller := true
			daemonPod := func(nodeName string, terms ...corev1.NodeSelectorTerm) *corev1.Pod {
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "DaemonSet", Name: "ds", Controller: &controller}}},
					Spec:       corev1.PodSpec{NodeName: nodeName},
				}
				if len(terms) > 0 {
					pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
						RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: terms},
					}}
				}
				return pod
			}
			pin := func(values ...string) corev1.NodeSelectorTerm {
				return corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: values}}}
			}

			Expect(daemonPodTargetsNode(daemonPod("synthetic"), "synthetic")).To(BeTrue())
			Expect(daemonPodTargetsNode(daemonPod("", pin("synthetic")), "synthetic")).To(BeTrue())

			Expect(daemonPodTargetsNode(daemonPod("real-node", pin("synthetic")), "synthetic")).To(BeFalse(), "bound to another node")
			Expect(daemonPodTargetsNode(daemonPod("", pin("synthetic", "real-node")), "synthetic")).To(BeFalse(), "affinity allows other nodes")
			Expect(daemonPodTargetsNode(daemonPod("", pin("synthetic"), pin("real-node")), "synthetic")).To(BeFalse(), "multiple terms")
			Expect(daemonPodTargetsNode(daemonPod(""), "synthetic")).To(BeFalse(), "no affinity")

			notController := daemonPod("synthetic")
			notController.OwnerReferences[0].Controller = nil
			Expect(daemonPodTargetsNode(notController, "synthetic")).To(BeFalse(), "DaemonSet owner is not the controller")
			replicaSetPod := daemonPod("synthetic")
			replicaSetPod.OwnerReferences[0].Kind = "ReplicaSet"
			Expect(daemonPodTargetsNode(replicaSetPod, "synthetic")).To(BeFalse(), "not a DaemonSet Pod")
		})

		It("detects a kubelet restart", func() {
			before, err := parseKubeletState("ActiveState=active\nMainPID=1234\nExecMainStartTimestampMonotonic=100000\n")
			Expect(err).NotTo(HaveOccurred())
			after, err := parseKubeletState("ActiveState=active\nMainPID=5678\nExecMainStartTimestampMonotonic=250000\n")
			Expect(err).NotTo(HaveOccurred())
			Expect(validateKubeletRestarted(before, after)).To(Succeed())
			Expect(validateKubeletRestarted(before, before)).NotTo(Succeed())
			inactive := after
			inactive.Active = "activating"
			Expect(validateKubeletRestarted(before, inactive)).NotTo(Succeed())
		})

		It("keeps a synthetic node Ready with a renewed node Lease", func(ctx SpecContext) {
			synthetic := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "unmanaged-node-test", UID: types.UID("synthetic-uid-1")},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionFalse}},
				},
			}
			kubeClient := fake.NewClientset(synthetic.DeepCopy())

			stop, err := startSyntheticNodeHeartbeat(ctx, kubeClient, synthetic, 25*time.Millisecond)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(stop)

			node, err := kubeClient.CoreV1().Nodes().Get(ctx, synthetic.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(isNodeReady(node)).To(BeTrue())
			Expect(node.Status.Conditions).To(HaveLen(2), "existing non-Ready conditions must be preserved")

			lease, err := kubeClient.CoordinationV1().Leases(nodeLeaseNamespace).Get(ctx, synthetic.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(lease.Spec.RenewTime).NotTo(BeNil())
			Expect(lease.Spec.HolderIdentity).To(HaveValue(Equal(synthetic.Name)))
			Expect(lease.OwnerReferences).To(ConsistOf(HaveField("UID", synthetic.UID)))
			firstRenew := lease.Spec.RenewTime.Time

			Eventually(func(g Gomega) {
				renewed, err := kubeClient.CoordinationV1().Leases(nodeLeaseNamespace).Get(ctx, synthetic.Name, metav1.GetOptions{})
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(renewed.Spec.RenewTime).NotTo(BeNil())
				g.Expect(renewed.Spec.RenewTime.Time.After(firstRenew)).To(BeTrue())
			}).WithTimeout(2 * time.Second).WithPolling(20 * time.Millisecond).Should(Succeed())

			// stop must be idempotent and must not hang.
			stop()
			stop()
		})
	})
})

// scriptedWatches hands out prepared watchers (or errors) in order and records
// the resourceVersion each watch was opened from. Calls beyond the script get
// an idle watcher that stays open until the observer stops.
type scriptedWatches struct {
	watchers []watch.Interface
	errs     []error

	mu  sync.Mutex
	rvs []string
}

func (s *scriptedWatches) react(action k8stesting.Action) (bool, watch.Interface, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := len(s.rvs)
	s.rvs = append(s.rvs, action.(k8stesting.WatchAction).GetWatchRestrictions().ResourceVersion)
	if i < len(s.errs) && s.errs[i] != nil {
		return true, nil, s.errs[i]
	}
	if i < len(s.watchers) {
		return true, s.watchers[i], nil
	}
	return true, watch.NewFake(), nil
}

func (s *scriptedWatches) requested() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.rvs)
}

type ociArchiveFixture struct {
	annotationKey string
	ref           string
	arch          string
	// mediaType of the index.json manifest descriptor; defaults to an image manifest.
	mediaType string
}

// buildOCIArchive writes a minimal OCI image layout tar as 'buildah push
// oci-archive:' produces it and returns it with its image ID (config digest hex).
func buildOCIArchive(f ociArchiveFixture) ([]byte, string) {
	digestHex := func(data []byte) string {
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:])
	}
	config := []byte(fmt.Sprintf(`{"architecture":%q,"os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`, f.arch))
	configHex := digestHex(config)
	manifest := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:%s","size":%d},"layers":[]}`,
		configHex, len(config)))
	manifestHex := digestHex(manifest)

	mediaType := f.mediaType
	if mediaType == "" {
		mediaType = "application/vnd.oci.image.manifest.v1+json"
	}
	descriptor := map[string]any{"mediaType": mediaType, "digest": "sha256:" + manifestHex, "size": len(manifest)}
	if f.annotationKey != "" {
		descriptor["annotations"] = map[string]string{f.annotationKey: f.ref}
	}
	index, err := json.Marshal(map[string]any{"schemaVersion": 2, "manifests": []any{descriptor}})
	Expect(err).NotTo(HaveOccurred())

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, entry := range []struct {
		name string
		data []byte
	}{
		{"oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`)},
		{"blobs/sha256/" + configHex, config},
		{"blobs/sha256/" + manifestHex, manifest},
		{"index.json", index},
	} {
		Expect(tw.WriteHeader(&tar.Header{Name: entry.name, Mode: 0o644, Size: int64(len(entry.data)), Typeflag: tar.TypeReg})).To(Succeed())
		_, err := tw.Write(entry.data)
		Expect(err).NotTo(HaveOccurred())
	}
	Expect(tw.Close()).To(Succeed())
	return buf.Bytes(), configHex
}
