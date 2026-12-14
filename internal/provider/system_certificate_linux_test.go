// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package provider

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type certificateRenewalFixture struct {
	renewal         *linuxCertificateRenewal
	writer          *recordingWriter
	commands        []string
	kubernetesDir   string
	kubeletPKIDir   string
	homeDir         string
	expiration      string
	readyAfter      int
	readyChecks     int
	webhookRenewals []bool
	webhookErr      error
	running         bool
	kubeletStopped  bool
	removedPods     []string
	failingCommands []string
	kubeadmConfig   string
}

const (
	validCertificateExpiration   = `{"certificates":[{"name":"apiserver","expirationDate":"2027-12-08T00:00:00Z","residualTime":31536000,"missing":false}]}`
	expiredCertificateExpiration = `{"certificates":[{"name":"apiserver","expirationDate":"2026-12-01T00:00:00Z","residualTime":0,"missing":false}]}`
	missingCertificateExpiration = `{"certificates":[{"name":"apiserver","expirationDate":"0001-01-01T00:00:00Z","residualTime":31536000,"missing":true}]}`
	adminKubeconfigFixture       = `apiVersion: v1
kind: Config
clusters:
- name: kubernetes
  cluster:
    server: https://172.19.1.100:6443
`
	kubeletClientCertificateFixture = "kubelet-client-2026-01-01-00-00-00.pem"
)

var _ = Describe("Linux certificate renewal", Label("unit", "ci", "provider"), func() {
	It("warns that a running system is required", func() {
		f := newCertificateRenewalFixture(GinkgoT())
		f.running = false

		err := f.renewal.Run(true)

		failure, ok := errors.AsType[*ProviderFailure](err)
		Expect(ok).To(BeTrue(), "got %v", err)
		Expect(failure.Severity).To(Equal(SeverityWarning))
		Expect(failure.Code).To(Equal("system-not-running"))
		Expect(failure.Message).To(Equal(linuxSystemNotRunningMessage))
		Expect(f.commands).To(BeEmpty())
	})

	It("requires root privileges", func() {
		f := newCertificateRenewalFixture(GinkgoT())
		f.renewal.isRoot = func() bool { return false }

		Expect(f.renewal.Run(true)).To(MatchError(ContainSubstring("sudo")))
		Expect(f.commands).To(BeEmpty())
	})

	It("refreshes the kubeconfig and renews the webhook certificates when the cluster certificates are valid", func() {
		f := newCertificateRenewalFixture(GinkgoT())

		Expect(f.renewal.Run(false)).To(Succeed())

		Expect(f.commands).ToNot(ContainElement("kubeadm certs renew all"))
		Expect(f.commands).ToNot(ContainElement("systemctl stop kubelet"))
		Expect(f.webhookRenewals).To(Equal([]bool{false}))
		Expect(readFixtureFile(f.homeDir, ".kube", "config")).To(Equal("merged-config"))
		Expect(readFixtureFile(f.homeDir, ".kube", "config_backup")).To(Equal("old-user-config"))
	})

	It("keeps an up-to-date kubeconfig and its backup unchanged", func() {
		f := newCertificateRenewalFixture(GinkgoT())
		writeFixtureFile(GinkgoT(), "merged-config", f.homeDir, ".kube", "config")

		Expect(f.renewal.Run(false)).To(Succeed())

		Expect(filepath.Join(f.homeDir, ".kube", "config_backup")).ToNot(BeAnExistingFile())
	})

	DescribeTable("renews and reloads the cluster certificates",
		func(expiration string, force bool) {
			f := newCertificateRenewalFixture(GinkgoT())
			f.expiration = expiration

			Expect(f.renewal.Run(force)).To(Succeed())

			Expect(f.commands).To(ContainElements(
				"kubeadm certs check-expiration -o json",
				"kubeadm version -o short",
				"kubeadm certs renew all",
				"systemctl stop kubelet",
				"systemctl start kubelet",
				"KUBECONFIG="+filepath.Join(f.kubernetesDir, "admin.conf")+":"+filepath.Join(f.homeDir, ".kube", "config")+" kubectl config view --raw",
			))
			Expect(f.commands).To(ContainElement(MatchRegexp(`^kubeadm kubeconfig user --config \S+ --org system:nodes --client-name system:node:k2s-control-plane$`)))
			Expect(f.kubeadmConfig).To(And(
				ContainSubstring("kubernetesVersion: v1.37.4\n"),
				ContainSubstring("certificatesDir: "+filepath.Join(f.kubernetesDir, "pki")+"\n"),
				ContainSubstring("controlPlaneEndpoint: 172.19.1.100:6443\n"),
			), "kubeadm needs no network access to look up the version or the API server address")
			Expect(commandIndex(f.commands, "kubeadm certs renew all")).To(BeNumerically("<", commandIndex(f.commands, "systemctl stop kubelet")))
			Expect(f.removedPods).To(Equal(linuxControlPlaneStaticPods), "the control-plane pods are removed while the kubelet is stopped")
			Expect(readFixtureFile(f.kubernetesDir, "kubelet.conf")).To(Equal("new-kubelet-config"))
			Expect(readFixtureFile(f.kubernetesDir, "backup", "kubelet.conf.bak")).To(Equal("old-kubelet-config"))
			Expect(readFixtureFile(f.kubernetesDir, "backup", "kubelet-client-current.pem")).To(Equal("old-client-certificate"))
			Expect(filepath.Join(f.kubeletPKIDir, "kubelet-client-current.pem")).ToNot(BeAnExistingFile())
			Expect(readFixtureFile(f.homeDir, ".kube", "config")).To(Equal("merged-config"))
			Expect(readFixtureFile(f.homeDir, ".kube", "config_backup")).To(Equal("old-user-config"))
			Expect(f.webhookRenewals).To(Equal([]bool{force}))
			Expect(filepath.Join(f.kubernetesDir, "backup", linuxReloadPendingFile)).ToNot(BeAnExistingFile())
		},
		Entry("when forced", validCertificateExpiration, true),
		Entry("when a certificate has expired", expiredCertificateExpiration, false),
	)

	DescribeTable("rejects missing certificates before changing anything",
		func(force bool) {
			f := newCertificateRenewalFixture(GinkgoT())
			f.expiration = missingCertificateExpiration

			err := f.renewal.Run(force)

			Expect(err).To(MatchError(ContainSubstring("the following certificates are missing: apiserver")))
			Expect(f.commands).To(Equal([]string{"kubeadm certs check-expiration -o json"}))
			Expect(readFixtureFile(f.kubernetesDir, "kubelet.conf")).To(Equal("old-kubelet-config"))
			Expect(f.webhookRenewals).To(BeEmpty())
		},
		Entry("without force", false),
		Entry("when forced", true),
	)

	It("starts the kubelet again when a control-plane pod cannot be removed", func() {
		f := newCertificateRenewalFixture(GinkgoT())
		f.failingCommands = []string{"crictl --runtime-endpoint " + linuxCRIEndpoint + " rmp pod-etcd"}

		err := f.renewal.Run(true)

		Expect(err).To(MatchError(ContainSubstring("failed to remove the control-plane pod 'etcd'")))
		Expect(f.kubeletStopped).To(BeFalse())
		Expect(f.webhookRenewals).To(BeEmpty())
	})

	It("reloads the renewed certificates on a retry without force after the control-plane pods could not be restarted", func() {
		f := newCertificateRenewalFixture(GinkgoT())
		f.failingCommands = []string{"crictl --runtime-endpoint " + linuxCRIEndpoint + " rmp pod-etcd"}
		Expect(f.renewal.Run(true)).ToNot(Succeed())
		f.failingCommands = nil
		f.commands = nil
		f.removedPods = nil

		Expect(f.renewal.Run(false)).To(Succeed())

		Expect(f.commands).ToNot(ContainElement("kubeadm certs renew all"))
		Expect(f.removedPods).To(Equal(linuxControlPlaneStaticPods))
		Expect(f.commands).To(ContainElement("kubectl --kubeconfig " + filepath.Join(f.kubernetesDir, "admin.conf") + " get --raw=/readyz --request-timeout=5s"))
		Expect(filepath.Join(f.kubernetesDir, "backup", linuxReloadPendingFile)).ToNot(BeAnExistingFile())
		Expect(f.webhookRenewals).To(Equal([]bool{false}))
	})

	It("reports both errors when the kubelet cannot be started again", func() {
		f := newCertificateRenewalFixture(GinkgoT())
		f.failingCommands = []string{"crictl --runtime-endpoint " + linuxCRIEndpoint + " rmp pod-etcd", "systemctl start kubelet"}

		err := f.renewal.Run(true)

		Expect(err).To(MatchError(ContainSubstring("failed to remove the control-plane pod 'etcd'")))
		Expect(err).To(MatchError(ContainSubstring("failed to start kubelet")))
	})

	It("renews the certificates again and keeps the backups after an interrupted renewal left a dangling kubelet client certificate link", func() {
		f := newCertificateRenewalFixture(GinkgoT())
		Expect(os.Remove(filepath.Join(f.kubeletPKIDir, kubeletClientCertificateFixture))).To(Succeed())
		writeFixtureFile(GinkgoT(), "old-client-certificate", f.kubernetesDir, "backup", kubeletClientCertificateFixture)

		Expect(f.renewal.Run(true)).To(Succeed())

		Expect(readFixtureFile(f.kubernetesDir, "kubelet.conf")).To(Equal("new-kubelet-config"))
		Expect(readFixtureFile(f.kubernetesDir, "backup", kubeletClientCertificateFixture)).To(Equal("old-client-certificate"))
		_, err := os.Lstat(filepath.Join(f.kubeletPKIDir, "kubelet-client-current.pem"))
		Expect(err).To(MatchError(os.ErrNotExist))
	})

	It("stops when the API server does not become ready", func() {
		f := newCertificateRenewalFixture(GinkgoT())
		f.readyAfter = 1000

		err := f.renewal.Run(true)

		Expect(err).To(MatchError(ContainSubstring("kube-apiserver is not healthy")))
		Expect(f.commands).ToNot(ContainElement(ContainSubstring("kubectl config view")))
		Expect(f.webhookRenewals).To(BeEmpty())
	})

	It("fails when the webhook certificates cannot be renewed", func() {
		f := newCertificateRenewalFixture(GinkgoT())
		f.webhookErr = errors.New("clusterip-webhook deployment did not become ready")

		Expect(f.renewal.Run(false)).To(MatchError(ContainSubstring("clusterip-webhook deployment did not become ready")))
	})
})

func newCertificateRenewalFixture(t GinkgoTInterface) *certificateRenewalFixture {
	t.Helper()
	root := t.TempDir()
	f := &certificateRenewalFixture{
		writer:        &recordingWriter{},
		kubernetesDir: filepath.Join(root, "etc", "kubernetes"),
		kubeletPKIDir: filepath.Join(root, "var", "lib", "kubelet", "pki"),
		homeDir:       filepath.Join(root, "home", "admin"),
		expiration:    validCertificateExpiration,
		running:       true,
	}
	configDir := filepath.Join(root, "var", "lib", "k2s")

	writeFixtureFile(t, adminKubeconfigFixture, f.kubernetesDir, "admin.conf")
	writeFixtureFile(t, "old-kubelet-config", f.kubernetesDir, "kubelet.conf")
	writeFixtureFile(t, "old-client-certificate", f.kubeletPKIDir, kubeletClientCertificateFixture)
	Expect(os.Symlink(kubeletClientCertificateFixture, filepath.Join(f.kubeletPKIDir, "kubelet-client-current.pem"))).To(Succeed())
	writeFixtureFile(t, "old-user-config", f.homeDir, ".kube", "config")
	writeFixtureFile(t, `{"ControlPlaneNodeHostname":"K2S-Control-Plane"}`, configDir, "setup.json")

	f.renewal = &linuxCertificateRenewal{
		kubernetesDir:       f.kubernetesDir,
		kubeletPKIDir:       f.kubeletPKIDir,
		configDir:           configDir,
		stdWriter:           f.writer,
		isRoot:              func() bool { return true },
		controlPlaneRunning: func() (bool, error) { return f.running, nil },
		run:                 f.run,
		sleep:               func(time.Duration) {},
		invokingUser: func() (*user.User, error) {
			return &user.User{Uid: "1000", Gid: "1000", Username: "admin", HomeDir: f.homeDir}, nil
		},
		chown: func(string, int, int) error { return nil },
		renewWebhook: func(force bool) error {
			f.webhookRenewals = append(f.webhookRenewals, force)
			return f.webhookErr
		},
	}
	return f
}

func (f *certificateRenewalFixture) run(env []string, name string, args ...string) ([]byte, []byte, error) {
	command := strings.Join(append(append(append([]string{}, env...), name), args...), " ")
	f.commands = append(f.commands, command)
	admin := "kubectl --kubeconfig " + filepath.Join(f.kubernetesDir, "admin.conf") + " "
	crictl := "crictl --runtime-endpoint " + linuxCRIEndpoint + " "

	if slices.Contains(f.failingCommands, command) {
		return nil, []byte("command failed"), errors.New("exit status 1")
	}

	switch {
	case command == "kubeadm certs check-expiration -o json":
		return []byte(f.expiration), nil, nil
	case command == "kubeadm version -o short":
		return []byte("v1.37.4\n"), nil, nil
	case strings.HasPrefix(command, "kubeadm kubeconfig user --config "):
		config, err := os.ReadFile(args[3])
		Expect(err).ToNot(HaveOccurred())
		f.kubeadmConfig = string(config)
		return []byte("new-kubelet-config"), nil, nil
	case command == "kubeadm certs renew all":
		return []byte("certificates renewed"), nil, nil
	case command == "systemctl stop kubelet":
		f.kubeletStopped = true
		return nil, nil, nil
	case command == "systemctl start kubelet":
		f.kubeletStopped = false
		return nil, nil, nil
	case strings.HasPrefix(command, crictl+"pods --quiet --namespace kube-system --label component="):
		return []byte("pod-" + strings.TrimPrefix(command, crictl+"pods --quiet --namespace kube-system --label component=") + "\n"), nil, nil
	case strings.HasPrefix(command, crictl+"stopp pod-"):
		return nil, nil, nil
	case strings.HasPrefix(command, crictl+"rmp pod-"):
		if f.kubeletStopped {
			f.removedPods = append(f.removedPods, strings.TrimPrefix(command, crictl+"rmp pod-"))
		}
		return nil, nil, nil
	case command == admin+"get --raw=/readyz --request-timeout=5s":
		f.readyChecks++
		if f.readyChecks <= f.readyAfter {
			return nil, []byte("not ready"), errors.New("exit status 1")
		}
		return []byte("ok"), nil, nil
	case strings.HasSuffix(command, "kubectl config view --raw"):
		return []byte("merged-config"), nil, nil
	}
	Fail("unexpected command: " + command)
	return nil, nil, nil
}

func writeFixtureFile(t GinkgoTInterface, content string, pathElements ...string) {
	t.Helper()
	path := filepath.Join(pathElements...)
	Expect(os.MkdirAll(filepath.Dir(path), 0o700)).To(Succeed())
	Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
}

func readFixtureFile(pathElements ...string) string {
	content, err := os.ReadFile(filepath.Join(pathElements...))
	Expect(err).ToNot(HaveOccurred())
	return string(content)
}

func commandIndex(commands []string, command string) int {
	for index, current := range commands {
		if current == command {
			return index
		}
	}
	return -1
}
