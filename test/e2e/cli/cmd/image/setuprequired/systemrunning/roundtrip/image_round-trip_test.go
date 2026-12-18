// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package roundtrip

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/k2s-project/k2s/test/framework"
)

var suite *framework.K2sTestSuite

func TestImageRoundTrip(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "image CLI Round-Trip Acceptance Tests", Label("cli", "image", "acceptance", "setup-required", "system-running", "internet-required", "invasive"))
}

var _ = BeforeSuite(func(ctx context.Context) {
	suite = framework.Setup(ctx, framework.SystemMustBeRunning, framework.ClusterTestStepPollInterval(100*time.Millisecond))
})

var _ = AfterSuite(func(ctx context.Context) {
	suite.TearDown(ctx)
})

// One pass through the commands that work on the image store of the Linux container runtime
var _ = Describe("image round-trip on the Linux node", Ordered, func() {
	const sourceImage = "ghcr.io/k2s-project/k2s-example.albums-golang-linux:v1.0.0"

	var (
		taggedImage        string
		archivePath        string
		sourceImageExisted bool
	)

	BeforeAll(func(ctx context.Context) {
		// the round trip starts with a pull from the internet
		if suite.IsOfflineMode() {
			Skip("Offline-Mode")
		}
		taggedImage = fmt.Sprintf("k2s.local/e2e-image-round-trip:%d", GinkgoRandomSeed())
		archivePath = filepath.Join(GinkgoT().TempDir(), "image-round-trip.tar")
		sourceImageExisted = isImageListed(ctx, sourceImage)
	})

	AfterAll(func(ctx context.Context) {
		if taggedImage == "" {
			return
		}
		suite.K2sCli().Exec(ctx, "image", "rm", "--name", taggedImage)
		if !sourceImageExisted {
			suite.K2sCli().Exec(ctx, "image", "rm", "--name", sourceImage)
		}
	})

	It("pulls an image", func(ctx context.Context) {
		suite.K2sCli().MustExec(ctx, "image", "pull", sourceImage)

		expectImageListed(ctx, sourceImage, true)
	})

	It("tags the image", func(ctx context.Context) {
		suite.K2sCli().MustExec(ctx, "image", "tag", "-n", sourceImage, "-t", taggedImage)

		expectImageListed(ctx, taggedImage, true)
	})

	It("exports the image by its new name", func(ctx context.Context) {
		suite.K2sCli().MustExec(ctx, "image", "export", "-n", taggedImage, "-t", archivePath)

		Expect(archivePath).To(BeARegularFile())
	})

	It("removes the new name and leaves the image its first name", func(ctx context.Context) {
		suite.K2sCli().MustExec(ctx, "image", "rm", "--name", taggedImage)

		expectImageListed(ctx, taggedImage, false)
		expectImageListed(ctx, sourceImage, true)
	})

	It("imports the image from the archive under its exported name", func(ctx context.Context) {
		suite.K2sCli().MustExec(ctx, "image", "import", "-t", archivePath)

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
