// SPDX-FileCopyrightText: © 2026 The K2s Authors
// SPDX-License-Identifier: Apache-2.0

package certificate

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/k2s-project/k2s/internal/cli"
	"github.com/k2s-project/k2s/internal/healthcheck"
	"github.com/k2s-project/k2s/test/framework"
)

func TestCertificateRenew(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "system certificate renew Acceptance Tests", Label("cli", "system", "certificate", "acceptance", "setup-required", "system-running", "invasive", "linux-host"))
}

type certificateExpirationInfo struct {
	Certificates []struct {
		Name           string    `json:"name"`
		ExpirationDate time.Time `json:"expirationDate"`
	} `json:"certificates"`
}

const (
	// Commands that need K2s include 'k2s start', which waits several minutes for the control plane when it fails.
	commandTimeout       = 20 * time.Minute
	specTimeout          = 45 * time.Minute
	shortValidity        = time.Minute
	expiryMargin         = 30 * time.Second
	renewedValidity      = 300 * 24 * time.Hour
	shortKubeadmConfig   = "/tmp/k2s-e2e-kubeadm-short-validity.yaml"
	expiredCertsOutput   = "The following certificates have expired"
	checkExpirationCmd   = "sudo kubeadm certs check-expiration -o json"
	kubeadmConfigMapPath = "{.data.ClusterConfiguration}"
	adminClientCertCmd   = "sudo kubectl config view --raw --kubeconfig /etc/kubernetes/admin.conf -o jsonpath='{.users[0].user.client-certificate-data}'"
	userClientCertPath   = `{.users[?(@.name=="kubernetes-admin")].user.client-certificate-data}`
)

var suite *framework.K2sTestSuite

var _ = BeforeSuite(func(ctx context.Context) {
	suite = framework.Setup(ctx, framework.SystemMustBeRunning, framework.ClusterTestStepTimeout(commandTimeout))
})

var _ = AfterSuite(func(ctx context.Context) {
	suite.TearDown(ctx)
})

var _ = Describe("'k2s system certificate renew'", Ordered, func() {
	It("keeps valid certificates without --force", func(ctx context.Context) {
		before := certificateExpirations(ctx)

		suite.K2sCli().MustExec(ctx, "system", "certificate", "renew", "-o")

		Expect(certificateExpirations(ctx)).To(Equal(before))
		suite.Cluster().ExpectClusterIsRunning(ctx)
	}, SpecTimeout(specTimeout))

	It("renews and reloads all certificates with --force", func(ctx context.Context) {
		before := certificateExpirations(ctx)
		servedBefore := servedApiServerCertificate(ctx)

		suite.K2sCli().MustExec(ctx, "system", "certificate", "renew", "--force", "-o")

		after := certificateExpirations(ctx)
		Expect(after).To(HaveLen(len(before)))
		for name, expiration := range before {
			Expect(after).To(HaveKeyWithValue(name, BeTemporally(">", expiration)), "certificate '%s'", name)
		}
		servedAfter := servedApiServerCertificate(ctx)
		Expect(servedAfter.SerialNumber).ToNot(Equal(servedBefore.SerialNumber), "the API server must serve the renewed certificate")
		expectUserKubeconfigHasRenewedCredentials(ctx)
		suite.Cluster().ExpectClusterIsRunning(ctx)
	}, SpecTimeout(specTimeout))

	// Mirrors an installation whose certificates expire while K2s is stopped. 'k2s stop' does not use the API server,
	// so the certificates may expire while it runs.
	Describe("with expired certificates", Ordered, func() {
		var expiresAt time.Time
		recovered := false

		AfterAll(func(ctx context.Context) {
			if recovered {
				return
			}
			GinkgoWriter.Println("Expired-certificate scenario did not complete, restoring valid certificates..")
			suite.K2sCli().Exec(ctx, "start", "-o")
			suite.K2sCli().Exec(ctx, "system", "certificate", "renew", "--force", "-o")
			// A restart recreates the system pods, e.g. CoreDNS, that the interrupted scenario left in a broken state.
			suite.K2sCli().Exec(ctx, "stop", "-o")
			suite.K2sCli().Exec(ctx, "start", "-o")
		}, NodeTimeout(specTimeout))

		It("issues short-lived certificates and stops K2s", func(ctx context.Context) {
			expiresAt = issueShortLivedCertificates(ctx)
			Expect(expiresAt).To(BeTemporally("<", time.Now().Add(5*time.Minute)), "the short validity must have been applied")

			suite.K2sCli().MustExec(ctx, "stop", "-o")
		}, SpecTimeout(specTimeout))

		It("fails to start K2s once the certificates have expired", func(ctx context.Context) {
			waitUntil(ctx, expiresAt.Add(expiryMargin))

			suite.K2sCli().ExpectedExitCode(cli.ExitCodeFailure).Exec(ctx, "start", "-o")
		}, SpecTimeout(specTimeout))

		It("renews the expired certificates without --force", func(ctx context.Context) {
			output := suite.K2sCli().MustExec(ctx, "system", "certificate", "renew", "-o")

			Expect(unwrapLogOutput(output)).To(ContainSubstring(expiredCertsOutput))
			for name, expiration := range certificateExpirations(ctx) {
				Expect(expiration).To(BeTemporally(">", time.Now().Add(renewedValidity)), "certificate '%s'", name)
			}
		}, SpecTimeout(specTimeout))

		It("restarts K2s with the renewed certificates", func(ctx context.Context) {
			suite.K2sCli().MustExec(ctx, "stop", "-o")
			suite.K2sCli().MustExec(ctx, "start", "-o")

			suite.Cluster().ExpectClusterIsRunningAfterRestart(ctx)
			suite.Kubectl().MustExec(ctx, "get", "nodes")
			Expect(servedApiServerCertificate(ctx).NotAfter).To(BeTemporally(">", time.Now().Add(renewedValidity)))
			recovered = true
		}, SpecTimeout(specTimeout))
	})
})

// certificateExpirations returns the expiration date of each kubeadm-managed certificate on the control plane.
func certificateExpirations(ctx context.Context) map[string]time.Time {
	output := execOnControlPlane(ctx, checkExpirationCmd)

	var info certificateExpirationInfo
	Expect(json.Unmarshal([]byte(jsonObject(output)), &info)).To(Succeed(), "output: %s", output)
	Expect(info.Certificates).ToNot(BeEmpty())

	expirations := make(map[string]time.Time, len(info.Certificates))
	for _, certificate := range info.Certificates {
		expirations[certificate.Name] = certificate.ExpirationDate
	}
	return expirations
}

// issueShortLivedCertificates renews the control-plane certificates with a validity of shortValidity, using the
// cluster's kubeadm configuration, and returns when the first of them expires.
func issueShortLivedCertificates(ctx context.Context) time.Time {
	command := fmt.Sprintf("sudo kubectl --kubeconfig /etc/kubernetes/admin.conf -n kube-system get configmap kubeadm-config -o jsonpath='%s' > %s"+
		" && sed -i '/^certificateValidityPeriod:/d' %s"+
		" && echo 'certificateValidityPeriod: %s' >> %s"+
		" && sudo kubeadm certs renew all --config %s"+
		"; status=$?; rm -f %s; exit $status",
		kubeadmConfigMapPath, shortKubeadmConfig, shortKubeadmConfig, shortValidity, shortKubeadmConfig, shortKubeadmConfig, shortKubeadmConfig)
	execOnControlPlane(ctx, command)

	var earliest time.Time
	for _, expiration := range certificateExpirations(ctx) {
		if earliest.IsZero() || expiration.Before(earliest) {
			earliest = expiration
		}
	}
	return earliest
}

// servedApiServerCertificate returns the certificate that the API server of the current kubeconfig presents.
func servedApiServerCertificate(ctx context.Context) *x509.Certificate {
	server := suite.Kubectl().MustExec(ctx, "config", "view", "--minify", "-o", "jsonpath={.clusters[0].cluster.server}")
	serverUrl, err := url.Parse(strings.TrimSpace(server))
	Expect(err).ToNot(HaveOccurred())

	var chain []*x509.Certificate
	Eventually(func() error {
		chain, err = healthcheck.GetPeerCertificates(net.JoinHostPort(serverUrl.Hostname(), serverUrl.Port()))
		return err
	}).WithContext(ctx).WithTimeout(suite.TestStepTimeout()).WithPolling(suite.TestStepPollInterval()).Should(Succeed())
	Expect(chain).ToNot(BeEmpty())
	return chain[0]
}

// expectUserKubeconfigHasRenewedCredentials compares the client certificates, because the previous, still valid
// certificate in the user's kubeconfig would also connect.
func expectUserKubeconfigHasRenewedCredentials(ctx context.Context) {
	renewed := strings.TrimSpace(execOnControlPlane(ctx, adminClientCertCmd))
	Expect(renewed).ToNot(BeEmpty())

	kubeconfigPath := userKubeconfigPath()
	current := suite.Kubectl().MustExec(ctx, "--kubeconfig", kubeconfigPath, "config", "view", "--raw", "-o", "jsonpath="+userClientCertPath)
	Expect(strings.TrimSpace(current)).To(Equal(renewed), "the kubeconfig '%s' must contain the renewed client certificate", kubeconfigPath)

	suite.Kubectl().MustExec(ctx, "--kubeconfig", kubeconfigPath, "get", "nodes")
}

func waitUntil(ctx context.Context, deadline time.Time) {
	GinkgoWriter.Println("Waiting until", deadline.UTC(), "for the certificates to expire..")
	select {
	case <-time.After(time.Until(deadline)):
	case <-ctx.Done():
		Fail("interrupted while waiting for the certificates to expire")
	}
}

// unwrapLogOutput joins log messages that the CLI log handler wraps at the terminal width.
func unwrapLogOutput(output string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(output, "│", " ")), " ")
}

// jsonObject strips log lines that kubeadm may print around its JSON output.
func jsonObject(output string) string {
	start := strings.Index(output, "{")
	end := strings.LastIndex(output, "}")
	if start < 0 || end < start {
		return output
	}
	return output[start : end+1]
}
