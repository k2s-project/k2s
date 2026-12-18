// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package roundtrip

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/k2s-project/k2s/test/framework"
)

var suite *framework.K2sTestSuite

func TestImageRoundTrip(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "image CLI Round-Trip Acceptance Tests", Label("cli", "image", "acceptance", "setup-required", "system-running", "invasive"))
}

var _ = BeforeSuite(func(ctx context.Context) {
	suite = framework.Setup(ctx, framework.SystemMustBeRunning, framework.ClusterTestStepPollInterval(100*time.Millisecond))
})

var _ = AfterSuite(func(ctx context.Context) {
	suite.TearDown(ctx)
})

// One pass through the commands that work on the image store of the Linux container runtime. The image comes from an
// archive that the test writes, so the round trip needs no registry and runs in offline setups as well.
var _ = Describe("image round-trip on the Linux node", Ordered, func() {
	var (
		sourceImage  string
		taggedImage  string
		sourcePath   string
		exportedPath string
	)

	BeforeAll(func(ctx context.Context) {
		sourceImage = fmt.Sprintf("k2s.local/e2e-image-round-trip-source:%d", GinkgoRandomSeed())
		taggedImage = fmt.Sprintf("k2s.local/e2e-image-round-trip:%d", GinkgoRandomSeed())
		tempDir := GinkgoT().TempDir()
		sourcePath = filepath.Join(tempDir, "image-round-trip-source.tar")
		exportedPath = filepath.Join(tempDir, "image-round-trip.tar")
		writeDockerArchive(sourcePath, sourceImage)
	})

	AfterAll(func(ctx context.Context) {
		suite.K2sCli().Exec(ctx, "image", "rm", "--name", taggedImage)
		suite.K2sCli().Exec(ctx, "image", "rm", "--name", sourceImage)
	})

	It("imports an image archive", func(ctx context.Context) {
		suite.K2sCli().MustExec(ctx, "image", "import", "-t", sourcePath, "--docker-archive")

		expectImageListed(ctx, sourceImage, true)
	})

	It("tags the image", func(ctx context.Context) {
		suite.K2sCli().MustExec(ctx, "image", "tag", "-n", sourceImage, "-t", taggedImage)

		expectImageListed(ctx, taggedImage, true)
	})

	It("exports the image by its new name", func(ctx context.Context) {
		suite.K2sCli().MustExec(ctx, "image", "export", "-n", taggedImage, "-t", exportedPath)

		Expect(exportedPath).To(BeARegularFile())
	})

	It("removes the new name and leaves the image its first name", func(ctx context.Context) {
		suite.K2sCli().MustExec(ctx, "image", "rm", "--name", taggedImage)

		expectImageListed(ctx, taggedImage, false)
		expectImageListed(ctx, sourceImage, true)
	})

	It("imports the exported archive under its exported name", func(ctx context.Context) {
		suite.K2sCli().MustExec(ctx, "image", "import", "-t", exportedPath)

		expectImageListed(ctx, taggedImage, true)
	})
})

// isImageListed reports whether 'k2s image ls' lists an image under the given name.
func isImageListed(ctx context.Context, name string) bool {
	output := suite.K2sCli().MustExec(ctx, "image", "ls", "-o", "json")

	var images struct {
		ContainerImages []struct {
			Repository string `json:"repository"`
			Tag        string `json:"tag"`
		} `json:"containerimages"`
	}
	Expect(json.Unmarshal([]byte(output), &images)).To(Succeed())

	for _, image := range images.ContainerImages {
		if image.Repository+":"+image.Tag == name {
			return true
		}
	}
	return false
}

// expectImageListed waits until 'k2s image ls' lists the image, or no longer lists it.
func expectImageListed(ctx context.Context, name string, listed bool) {
	Eventually(func(g Gomega) {
		g.Expect(isImageListed(ctx, name)).To(Equal(listed), "image %s listed", name)
	}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(2 * time.Second).Should(Succeed())
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// writeDockerArchive writes a Linux image with one small layer in the layout of 'docker save': content-addressed
// blobs, 'manifest.json', an OCI 'index.json' and 'oci-layout'. Buildah and containerd both import this layout.
func writeDockerArchive(path string, image string) {
	var layer bytes.Buffer
	layerWriter := tar.NewWriter(&layer)
	content := []byte("k2s image round-trip\n")
	Expect(layerWriter.WriteHeader(&tar.Header{Name: "round-trip.txt", Mode: 0o644, Size: int64(len(content)), ModTime: time.Unix(0, 0), Typeflag: tar.TypeReg})).To(Succeed())
	_, err := layerWriter.Write(content)
	Expect(err).ToNot(HaveOccurred())
	Expect(layerWriter.Close()).To(Succeed())
	layerBlob := layer.Bytes()

	config, err := json.Marshal(map[string]any{
		"architecture": "amd64",
		"os":           "linux",
		"created":      "2026-01-01T00:00:00Z",
		"config":       map[string]any{"Cmd": []string{"/bin/true"}},
		"rootfs":       map[string]any{"type": "layers", "diff_ids": []string{"sha256:" + sha256Hex(layerBlob)}},
	})
	Expect(err).ToNot(HaveOccurred())

	ociManifest, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"config":        map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": "sha256:" + sha256Hex(config), "size": len(config)},
		"layers":        []map[string]any{{"mediaType": "application/vnd.oci.image.layer.v1.tar", "digest": "sha256:" + sha256Hex(layerBlob), "size": len(layerBlob)}},
	})
	Expect(err).ToNot(HaveOccurred())

	manifest, err := json.Marshal([]map[string]any{{
		"Config":   "blobs/sha256/" + sha256Hex(config),
		"RepoTags": []string{image},
		"Layers":   []string{"blobs/sha256/" + sha256Hex(layerBlob)},
	}})
	Expect(err).ToNot(HaveOccurred())

	index, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.index.v1+json",
		"manifests": []map[string]any{{
			"mediaType":   "application/vnd.oci.image.manifest.v1+json",
			"digest":      "sha256:" + sha256Hex(ociManifest),
			"size":        len(ociManifest),
			"annotations": map[string]string{"io.containerd.image.name": image},
		}},
	})
	Expect(err).ToNot(HaveOccurred())

	file, err := os.Create(path)
	Expect(err).ToNot(HaveOccurred())
	defer func() { Expect(file.Close()).To(Succeed()) }()

	archive := tar.NewWriter(file)
	writeEntry := func(name string, data []byte) {
		Expect(archive.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), ModTime: time.Unix(0, 0), Typeflag: tar.TypeReg})).To(Succeed())
		_, err := archive.Write(data)
		Expect(err).ToNot(HaveOccurred())
	}
	for _, dir := range []string{"blobs/", "blobs/sha256/"} {
		Expect(archive.WriteHeader(&tar.Header{Name: dir, Mode: 0o755, ModTime: time.Unix(0, 0), Typeflag: tar.TypeDir})).To(Succeed())
	}
	blobs := map[string][]byte{sha256Hex(layerBlob): layerBlob, sha256Hex(config): config, sha256Hex(ociManifest): ociManifest}
	digests := make([]string, 0, len(blobs))
	for digest := range blobs {
		digests = append(digests, digest)
	}
	sort.Strings(digests)
	for _, digest := range digests {
		writeEntry("blobs/sha256/"+digest, blobs[digest])
	}
	writeEntry("index.json", index)
	writeEntry("manifest.json", manifest)
	writeEntry("oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`))
	Expect(archive.Close()).To(Succeed())
}
