// SPDX-FileCopyrightText:  © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package dump

import (
	"archive/zip"
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var (
	dumpCreatedAt = regexp.MustCompile(`Dump created at (\S+\.zip)`)
	// dumpOpenAttempt matches the line printed when the dump folder is opened or, for example
	// on a headless host or without xdg-utils, the reason why it is not opened.
	dumpOpenAttempt = regexp.MustCompile(`(Opening|Not opening) the dump folder: `)
)

var _ = Describe("system dump on a Linux host", Label("linux-only", "sanity"), func() {
	It("creates a new zip with the Linux host diagnostics in the K2s log directory", func(ctx context.Context) {
		logsDir := suite.LogsDir()
		before := listDumpEntries(logsDir, "k2s-dump-*.zip")

		output := suite.K2sCli().MustExec(ctx, "system", "dump", "--skip-open")

		match := dumpCreatedAt.FindStringSubmatch(output)
		Expect(match).To(HaveLen(2), "the command must print the path of the created zip")
		zipPath := match[1]
		Expect(before).ToNot(ContainElement(zipPath), "the reported zip must be created by this run")
		DeferCleanup(func() { Expect(os.Remove(zipPath)).To(Succeed()) })
		Expect(filepath.Dir(zipPath)).To(Equal(filepath.Clean(logsDir)))
		info, err := os.Lstat(zipPath)
		Expect(err).ToNot(HaveOccurred())
		Expect(info.Mode().IsRegular()).To(BeTrue())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)))
		Expect(listDumpEntries(logsDir, ".k2s-dump-staging-*")).To(BeEmpty(), "the staging directory must be removed")
		Expect(output).To(ContainSubstring("Skipping opening the dump folder"))
		Expect(output).ToNot(MatchRegexp(dumpOpenAttempt.String()), "--skip-open must not try to open the dump folder")

		entries, errorsTxt := readLinuxDumpZip(zipPath)
		GinkgoWriter.Printf("errors.txt of %s:\n%s\n", zipPath, errorsTxt)
		for _, name := range []string{
			"errors.txt",
			"config/setup.json",
			"cluster/pods-wide.txt",
			"cluster/events.txt",
			"host/ip-addr.txt",
			"host/ip-route.txt",
			"host/processes.txt",
			"host/resources.txt",
			"host/systemd-crio.txt",
			"host/systemd-kubelet.txt",
			"networking/iptables.txt",
			"logs/k2s.log",
		} {
			Expect(entries).To(ContainElement(name), "%s not found in the dump", name)
		}
		Expect(entries).To(ContainElement(HavePrefix("cluster/cluster-info-dump/")))
		Expect(entries).To(ContainElement(MatchRegexp(`^node/.+-systemd-units\.txt$`)))
		Expect(entries).To(ContainElement(MatchRegexp(`^node/.+-processes\.txt$`)))
		Expect(entries).ToNot(ContainElement(MatchRegexp(`(^|/)(id_[^/]+|[^/]+\.key|[^/]*kubeconfig[^/]*|(super-)?admin\.conf|proxy\.conf)$`)),
			"the dump must not contain keys, kubeconfigs or proxy credentials")
	})

	// Opening the folder is best effort: on a headless host, without xdg-utils or when not run
	// with sudo by a non-root user, the dump succeeds and prints why it is not opened.
	It("succeeds without --skip-open whether or not the dump folder can be opened", func(ctx context.Context) {
		logsDir := suite.LogsDir()
		before := listDumpEntries(logsDir, "k2s-dump-*.zip")

		output := suite.K2sCli().MustExec(ctx, "system", "dump")

		match := dumpCreatedAt.FindStringSubmatch(output)
		Expect(match).To(HaveLen(2), "the command must print the path of the created zip")
		zipPath := match[1]
		Expect(before).ToNot(ContainElement(zipPath), "the reported zip must be created by this run")
		DeferCleanup(func() { Expect(os.Remove(zipPath)).To(Succeed()) })
		info, err := os.Lstat(zipPath)
		Expect(err).ToNot(HaveOccurred())
		Expect(info.Mode().IsRegular()).To(BeTrue())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)))
		Expect(listDumpEntries(logsDir, ".k2s-dump-staging-*")).To(BeEmpty(), "the staging directory must be removed")
		Expect(output).To(MatchRegexp(dumpOpenAttempt.String()))
		Expect(output).ToNot(ContainSubstring("Skipping opening the dump folder"))
	})
})

func listDumpEntries(dir, pattern string) []string {
	matches, err := filepath.Glob(filepath.Join(dir, pattern))
	Expect(err).ToNot(HaveOccurred())
	return matches
}

// readLinuxDumpZip returns the entry names below the dump root folder and the content of errors.txt.
func readLinuxDumpZip(zipPath string) ([]string, string) {
	r, err := zip.OpenReader(zipPath)
	Expect(err).ToNot(HaveOccurred())
	defer r.Close()

	root := strings.TrimSuffix(filepath.Base(zipPath), ".zip") + "/"
	var names []string
	var errorsTxt string
	for _, f := range r.File {
		Expect(f.Name).To(HavePrefix(root))
		name := strings.TrimPrefix(f.Name, root)
		names = append(names, name)
		if name == "errors.txt" {
			rc, err := f.Open()
			Expect(err).ToNot(HaveOccurred())
			data, err := io.ReadAll(rc)
			Expect(err).ToNot(HaveOccurred())
			Expect(rc.Close()).To(Succeed())
			errorsTxt = string(data)
		}
	}
	return names, errorsTxt
}
