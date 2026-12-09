// SPDX-FileCopyrightText: © 2026 The K2s Authors
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionv1 "k8s.io/api/admission/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
)

const (
	// webhookHost is the name under which the kube-apiserver calls the webhook. It
	// verifies the serving certificate against this name and selects its client
	// certificate by it.
	webhookHost = "clusterip-webhook.k2s-webhook.svc"

	// webhookArgsEnv passes the arguments of the webhook to TestWebhookProcess.
	webhookArgsEnv = "K2S_CLUSTERIP_WEBHOOK_TEST_ARGS"

	noClientCertificate  = "no client certificate"
	apiServerClient      = "client certificate of the kube-apiserver"
	untrustedClient      = "certificate of an untrusted CA"
	expiredClient        = "expired certificate"
	notYetValidClient    = "certificate that is not yet valid"
	serverAuthOnlyClient = "certificate for server authentication only"
	servingCertificate   = "serving certificate of the webhook"
	servingCAClient      = "client certificate of the webhook serving CA"

	// rotationIdleWait is the default of K2S_WA_IDLE_WAIT in clusterip-webhook-auth.sh.
	rotationIdleWait = 15 * time.Second
	// idleCloseMargin is the time that the admission server may take to close a
	// connection after its idle timeout has elapsed.
	idleCloseMargin = time.Second
)

var _ = Describe("client CA file", func() {
	DescribeTable("is refused",
		func(content func() []byte, reason string) {
			path := filepath.Join(GinkgoT().TempDir(), "ca.crt")
			Expect(os.WriteFile(path, content(), 0o600)).To(Succeed())

			clientCAs, err := loadClientCAs(path)

			Expect(err).To(MatchError(ContainSubstring(reason)))
			Expect(clientCAs).To(BeNil())
		},
		Entry("when it is empty", func() []byte { return nil }, "contains no certificate"),
		Entry("when it is not PEM encoded", func() []byte { return []byte("not a certificate") }, "contains no certificate"),
		Entry("when a certificate is damaged", func() []byte {
			return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("damaged")})
		}, "parse certificate"),
		Entry("when it contains a private key", func() []byte {
			ca := newTestCA(nil)
			key, err := x509.MarshalECPrivateKey(ca.key)
			Expect(err).NotTo(HaveOccurred())
			return append(certificatePEM(ca.certificate), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: key})...)
		}, `contains a "EC PRIVATE KEY" block`),
		Entry("when it contains a block of another type", func() []byte {
			return pem.EncodeToMemory(&pem.Block{Type: "TRUSTED CERTIFICATE", Bytes: newTestCA(nil).certificate.Raw})
		}, `contains a "TRUSTED CERTIFICATE" block`),
		Entry("when a certificate has PEM headers", func() []byte {
			return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Headers: map[string]string{"Comment": "client CA"}, Bytes: newTestCA(nil).certificate.Raw})
		}, "has PEM headers"),
		Entry("when it contains a certificate that is not a CA", func() []byte {
			return certificatePEM(newTestCA(nil).issue(nil).Leaf)
		}, "is not a CA certificate"),
		Entry("when the CA certificate has expired", func() []byte {
			return certificatePEM(newTestCA(func(ca *x509.Certificate) {
				ca.NotBefore, ca.NotAfter = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)
			}).certificate)
		}, "is only valid from"),
		Entry("when the CA certificate is not yet valid", func() []byte {
			return certificatePEM(newTestCA(func(ca *x509.Certificate) {
				ca.NotBefore, ca.NotAfter = time.Now().Add(time.Hour), time.Now().Add(2*time.Hour)
			}).certificate)
		}, "is only valid from"),
	)

	// Each entry returns the valid certificates before the offending content,
	// the offending content and the valid certificates after it. pem.Decode
	// skips such content, so the valid certificates alone would be trusted.
	DescribeTable("is refused at the line where malformed PEM data or other content starts",
		func(content func(ca func() []byte) (valid, invalid, rest []byte)) {
			valid, invalid, rest := content(func() []byte { return certificatePEM(newTestCA(nil).certificate) })
			path := filepath.Join(GinkgoT().TempDir(), "ca.crt")
			Expect(os.WriteFile(path, slices.Concat(valid, invalid, rest), 0o600)).To(Succeed())

			clientCAs, err := loadClientCAs(path)

			line := bytes.Count(valid, []byte("\n")) + 1
			Expect(err).To(MatchError(ContainSubstring("contains malformed PEM data or content other than certificates starting at line %d", line)))
			Expect(clientCAs).To(BeNil())
		},
		Entry("when text precedes the certificates", func(ca func() []byte) ([]byte, []byte, []byte) {
			return nil, []byte("# client CA\n"), ca()
		}),
		Entry("when text separates the certificates", func(ca func() []byte) ([]byte, []byte, []byte) {
			return ca(), []byte("not a certificate\n"), ca()
		}),
		Entry("when text follows the certificates", func(ca func() []byte) ([]byte, []byte, []byte) {
			return ca(), []byte("not a certificate\n"), nil
		}),
		Entry("when the last certificate is truncated", func(ca func() []byte) ([]byte, []byte, []byte) {
			return ca(), truncatedPEM(ca()), nil
		}),
		Entry("when a truncated certificate precedes another one", func(ca func() []byte) ([]byte, []byte, []byte) {
			return ca(), truncatedPEM(ca()), ca()
		}),
		Entry("when the base64 data of a certificate is damaged", func(ca func() []byte) ([]byte, []byte, []byte) {
			return ca(), bytes.Replace(ca(), []byte("\n"), []byte("\n!"), 1), ca()
		}),
		Entry("when the END line of a certificate does not match its BEGIN line", func(ca func() []byte) ([]byte, []byte, []byte) {
			return ca(), bytes.Replace(ca(), []byte("END CERTIFICATE"), []byte("END X509 CRL"), 1), ca()
		}),
		Entry("when text follows the END line of a certificate", func(ca func() []byte) ([]byte, []byte, []byte) {
			return ca(), bytes.Replace(ca(), []byte("END CERTIFICATE-----"), []byte("END CERTIFICATE----- CA 2"), 1), nil
		}),
		Entry("when the END line of a certificate runs into the next certificate", func(ca func() []byte) ([]byte, []byte, []byte) {
			return ca(), bytes.TrimSuffix(ca(), []byte("CERTIFICATE-----\n")), ca()
		}),
		Entry("when a certificate is indented", func(ca func() []byte) ([]byte, []byte, []byte) {
			return ca(), slices.Concat([]byte("  "), bytes.ReplaceAll(ca(), []byte("\n"), []byte("\n  "))), nil
		}),
		Entry("when it starts with a byte order mark", func(ca func() []byte) ([]byte, []byte, []byte) {
			return nil, slices.Concat([]byte("\xef\xbb\xbf"), ca()), ca()
		}),
		Entry("when it ends with a truncated private key", func(ca func() []byte) ([]byte, []byte, []byte) {
			key, err := x509.MarshalECPrivateKey(newTestKey())
			Expect(err).NotTo(HaveOccurred())
			return ca(), truncatedPEM(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: key})), nil
		}),
	)

	DescribeTable("trusts every CA certificate",
		func(bundle func(first, second []byte) []byte) {
			first, second := newTestCA(nil), newTestCA(nil)
			path := filepath.Join(GinkgoT().TempDir(), "ca.crt")
			Expect(os.WriteFile(path, bundle(certificatePEM(first.certificate), certificatePEM(second.certificate)), 0o600)).To(Succeed())

			clientCAs, err := loadClientCAs(path)

			Expect(err).NotTo(HaveOccurred())
			verify := func(ca testCA) error {
				_, err := ca.issue(nil).Leaf.Verify(x509.VerifyOptions{Roots: clientCAs, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
				return err
			}
			Expect(verify(first)).To(Succeed())
			Expect(verify(second)).To(Succeed())
			Expect(verify(newTestCA(nil))).To(MatchError(ContainSubstring("certificate signed by unknown authority")))
		},
		Entry("when it holds several certificates", func(first, second []byte) []byte {
			return slices.Concat(first, second)
		}),
		Entry("when blank lines and CRLF line endings surround the certificates", func(first, second []byte) []byte {
			return bytes.ReplaceAll(slices.Concat([]byte("\n"), first, []byte("\n \t\n"), second, []byte("\n")), []byte("\n"), []byte("\r\n"))
		}),
		Entry("when its last line has no line break", func(first, second []byte) []byte {
			return bytes.TrimSuffix(slices.Concat(first, second), []byte("\n"))
		}),
	)

	It("is refused when it is missing", func() {
		clientCAs, err := loadClientCAs(filepath.Join(GinkgoT().TempDir(), "ca.crt"))

		Expect(err).To(MatchError(os.ErrNotExist))
		Expect(clientCAs).To(BeNil())
	})

	It("is required to create the admission server", func() {
		server, err := newAdmissionServer("", &WebhookHandler{}, tls.Certificate{}, nil)

		Expect(err).To(MatchError(ContainSubstring("client CA pool is required")))
		Expect(server).To(BeNil())
	})
})

var _ = Describe("admission server", func() {
	var fixture *admissionFixture

	BeforeEach(func() {
		fixture = newAdmissionFixture()
	})

	DescribeTable("rejects a caller that is not the kube-apiserver before a handler runs",
		func(client, alert string) {
			config := fixture.clientConfig(client)

			Expect(fixture.handshake(config)).To(MatchError(ContainSubstring("remote error: tls: " + alert)))
			for endpoint, review := range admissionRequests() {
				_, err := fixture.post(config, endpoint, review)
				Expect(err).To(HaveOccurred(), "%s answered a caller without a valid client certificate", endpoint)
			}

			Expect(fixture.clientset.Actions()).To(BeEmpty())
			Expect(fixture.passes()).To(BeZero())
			Expect(fixture.reservations()).To(BeEmpty())
			// A rejected caller does not prove that the kube-apiserver reaches the admission server.
			Expect(fixture.handler.reconciler.reached()).To(BeFalse())
		},
		Entry("without a client certificate", noClientCertificate, "certificate required"),
		Entry("with a certificate of an untrusted CA", untrustedClient, "unknown certificate authority"),
		Entry("with an expired certificate", expiredClient, "expired certificate"),
		Entry("with a certificate that is not yet valid", notYetValidClient, "expired certificate"),
		Entry("with a certificate for server authentication only", serverAuthOnlyClient, "bad certificate"),
		Entry("with the serving certificate of the webhook", servingCertificate, "unknown certificate authority"),
		Entry("with a client certificate of the webhook serving CA", servingCAClient, "unknown certificate authority"),
	)

	It("requires the client certificate from TLS 1.2 clients as well", func() {
		config := fixture.clientConfig(noClientCertificate)
		config.MaxVersion = tls.VersionTLS12

		Expect(fixture.handshake(config)).To(MatchError(ContainSubstring("remote error: tls: handshake failure")))
		Expect(fixture.clientset.Actions()).To(BeEmpty())
	})

	It("serves both admission endpoints to the client certificate of the kube-apiserver without changing Services", func() {
		config := fixture.clientConfig(apiServerClient)
		Expect(fixture.handler.reconciler.reached()).To(BeFalse())

		service, err := fixture.post(config, "/mutate", serviceReview(false))
		Expect(err).NotTo(HaveOccurred())
		Expect(assignedClusterIP(service)).To(Equal("172.21.0.50"))
		Expect(fixture.reservations()).To(HaveKey("172.21.0.50"))
		// The request of the kube-apiserver lets the reconciler start its passes.
		Expect(fixture.handler.reconciler.reached()).To(BeTrue())

		workload, err := fixture.post(config, "/mutate-workload", workloadReview(false))
		Expect(err).NotTo(HaveOccurred())
		Expect(workload.Response.Allowed).To(BeTrue())
		Expect(workload.Response.Patch).To(BeEmpty())
		// The workload request only schedules a pass, which reads the persisted state.
		Expect(fixture.passes()).To(Equal(1))
		Expect(fixture.changes()).To(BeEmpty())
	})

	It("assigns an address to a dry-run Service without a marker and without changing Services, passes or the reservations", func() {
		fixture.reserve("172.21.0.50", time.Minute)
		fixture.reserve("172.21.0.51", -time.Minute)
		reservations := fixture.reservations()
		config := fixture.clientConfig(apiServerClient)

		for range 2 {
			service, err := fixture.post(config, "/mutate", serviceReview(true))
			Expect(err).NotTo(HaveOccurred())
			Expect(assignedClusterIP(service)).To(Equal("172.21.0.52"))
			Expect(patchPaths(service.Response)).To(Equal([]string{"/spec/clusterIP"}))

			workload, err := fixture.post(config, "/mutate-workload", workloadReview(true))
			Expect(err).NotTo(HaveOccurred())
			Expect(workload.Response.Allowed).To(BeTrue())
		}

		Expect(fixture.changes()).To(BeEmpty())
		Expect(fixture.passes()).To(BeZero())
		Expect(fixture.reservations()).To(Equal(reservations))
		// A dry-run create, as the readiness probe of the reconciler sends,
		// proves that the kube-apiserver reaches the admission server.
		Expect(fixture.handler.reconciler.reached()).To(BeTrue())
	})

	// The rotation settlement of clusterip-webhook-auth.sh waits K2S_WA_IDLE_WAIT
	// before its first dry-run, so that no connection that the kube-apiserver
	// opened with the previous client certificate is still open.
	It("sets every timeout explicitly, with an idle timeout that ends before the idle wait of the rotation settlement", func() {
		server, err := newAdmissionServer("", &WebhookHandler{}, tls.Certificate{}, x509.NewCertPool())
		Expect(err).NotTo(HaveOccurred())

		expectExplicitTimeouts(server)
		Expect(server.IdleTimeout).To(BeNumerically("<=", rotationIdleWait-idleCloseMargin))
	})

	// The specs shorten the idle timeout, so that they need not wait as long as
	// the rotation settlement.
	DescribeTable("closes an idle connection of the kube-apiserver after the idle timeout",
		func(useHTTP2 bool, proto string) {
			const idleTimeout = 2 * time.Second
			fixture = newAdmissionFixture(func(server *http.Server) { server.IdleTimeout = idleTimeout })
			client := fixture.keepAliveClient(apiServerClient, useHTTP2)

			Expect(fixture.request(client)).To(Equal(connectionUse{proto: proto, reused: false}))
			Expect(fixture.request(client)).To(Equal(connectionUse{proto: proto, reused: true}), "the connection is not kept alive")

			time.Sleep(idleTimeout + idleCloseMargin)

			Expect(fixture.request(client)).To(Equal(connectionUse{proto: proto, reused: false}), "the idle connection is still open")
		},
		Entry("over HTTP/2", true, "HTTP/2.0"),
		Entry("over HTTP/1.1", false, "HTTP/1.1"),
	)
})

var _ = Describe("health server", func() {
	It("sets every timeout explicitly", func() {
		expectExplicitTimeouts(newHealthServer(""))
	})

	It("answers probes over plain HTTP and serves no admission endpoint", func() {
		server := newHealthServer("")
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		go func() { _ = server.Serve(listener) }()
		DeferCleanup(server.Close)
		client := &http.Client{Timeout: 10 * time.Second}
		url := "http://" + listener.Addr().String()

		response, err := client.Get(url + "/healthz")
		Expect(err).NotTo(HaveOccurred())
		body, err := io.ReadAll(response.Body)
		Expect(err).NotTo(HaveOccurred())
		Expect(response.Body.Close()).To(Succeed())
		Expect(response.StatusCode).To(Equal(http.StatusOK))
		Expect(string(body)).To(Equal("ok"))

		for endpoint := range admissionRequests() {
			response, err := client.Post(url+endpoint, "application/json", strings.NewReader("{}"))
			Expect(err).NotTo(HaveOccurred())
			Expect(response.Body.Close()).To(Succeed())
			Expect(response.StatusCode).To(Equal(http.StatusNotFound), endpoint)
		}
	})
})

var _ = Describe("webhook start-up", func() {
	// Outside a cluster the webhook cannot get further than the creation of the
	// Kubernetes client, which is the step after the client CA is loaded.
	const nextStep = "Failed to create in-cluster config"

	It("fails when the client CA file is missing", func() {
		exitCode, output := runWebhook("--client-ca-file=" + filepath.Join(GinkgoT().TempDir(), "ca.crt"))

		Expect(exitCode).To(Equal(1), output)
		Expect(output).To(ContainSubstring("Failed to load client CA"))
		Expect(output).NotTo(ContainSubstring(nextStep))
	})

	It("fails when the client CA file holds no CA certificate", func() {
		path := filepath.Join(GinkgoT().TempDir(), "ca.crt")
		Expect(os.WriteFile(path, certificatePEM(newTestCA(nil).issue(nil).Leaf), 0o600)).To(Succeed())

		exitCode, output := runWebhook("--client-ca-file=" + path)

		Expect(exitCode).To(Equal(1), output)
		Expect(output).To(ContainSubstring("is not a CA certificate"))
		Expect(output).NotTo(ContainSubstring(nextStep))
	})

	It("fails when malformed PEM data follows the CA certificate", func() {
		path := filepath.Join(GinkgoT().TempDir(), "ca.crt")
		content := slices.Concat(certificatePEM(newTestCA(nil).certificate), truncatedPEM(certificatePEM(newTestCA(nil).certificate)))
		Expect(os.WriteFile(path, content, 0o600)).To(Succeed())

		exitCode, output := runWebhook("--client-ca-file=" + path)

		Expect(exitCode).To(Equal(1), output)
		Expect(output).To(ContainSubstring("Failed to load client CA"))
		Expect(output).To(ContainSubstring("malformed PEM data"))
		Expect(output).NotTo(ContainSubstring(nextStep))
	})

	It("continues with a valid client CA file", func() {
		path := filepath.Join(GinkgoT().TempDir(), "ca.crt")
		Expect(os.WriteFile(path, certificatePEM(newTestCA(nil).certificate), 0o600)).To(Succeed())

		exitCode, output := runWebhook("--client-ca-file=" + path)

		Expect(exitCode).To(Equal(1), output)
		Expect(output).NotTo(ContainSubstring("Failed to load client CA"))
		Expect(output).To(ContainSubstring(nextStep))
	})

	It("fails when the reconcile window is negative", func() {
		exitCode, output := runWebhook("--reconcile-window=-1s")

		Expect(exitCode).To(Equal(1), output)
		Expect(output).To(ContainSubstring("Invalid reconcile window"))
		Expect(output).NotTo(ContainSubstring("Failed to load client CA"))
		Expect(output).NotTo(ContainSubstring(nextStep))
	})
})

// expectExplicitTimeouts asserts that a server sets every timeout itself, as
// net/http uses ReadTimeout for an unset ReadHeaderTimeout or IdleTimeout.
func expectExplicitTimeouts(server *http.Server) {
	GinkgoHelper()

	Expect(server.ReadHeaderTimeout).To(BeNumerically(">", 0), "ReadHeaderTimeout")
	Expect(server.ReadTimeout).To(BeNumerically(">", 0), "ReadTimeout")
	Expect(server.WriteTimeout).To(BeNumerically(">", 0), "WriteTimeout")
	Expect(server.IdleTimeout).To(BeNumerically(">", 0), "IdleTimeout")
}

// admissionFixture runs the admission server as main() creates it, in front of
// a fake cluster with a Service that a forged workload request would recreate.
type admissionFixture struct {
	addr      string
	handler   *WebhookHandler
	clientset *fake.Clientset
	serverCAs *x509.CertPool
	clients   map[string]*tls.Certificate
}

// newAdmissionFixture starts the admission server after configure has adapted it.
func newAdmissionFixture(configure ...func(*http.Server)) *admissionFixture {
	GinkgoHelper()

	servingCAKey, servingCAPEM, err := generateCA("clusterip-webhook")
	Expect(err).NotTo(HaveOccurred())
	servingCA, err := x509.ParseCertificate(servingCAKey.caCertDER)
	Expect(err).NotTo(HaveOccurred())
	servingCertPEM, servingKeyPEM, err := generateServerCert(servingCA, servingCAKey.key, "clusterip-webhook", "k2s-webhook")
	Expect(err).NotTo(HaveOccurred())
	servingCert, err := tls.X509KeyPair(servingCertPEM, servingKeyPEM)
	Expect(err).NotTo(HaveOccurred())

	clientCA := newTestCA(nil)
	fixture := &admissionFixture{
		serverCAs: x509.NewCertPool(),
		clients: map[string]*tls.Certificate{
			apiServerClient: clientCA.issue(nil),
			untrustedClient: newTestCA(nil).issue(nil),
			expiredClient: clientCA.issue(func(client *x509.Certificate) {
				client.NotBefore, client.NotAfter = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)
			}),
			notYetValidClient: clientCA.issue(func(client *x509.Certificate) {
				client.NotBefore, client.NotAfter = time.Now().Add(time.Hour), time.Now().Add(2*time.Hour)
			}),
			serverAuthOnlyClient: clientCA.issue(func(client *x509.Certificate) {
				client.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
			}),
			servingCertificate: &servingCert,
			servingCAClient:    testCA{certificate: servingCA, key: servingCAKey.key}.issue(nil),
		},
	}
	Expect(fixture.serverCAs.AppendCertsFromPEM(servingCAPEM)).To(BeTrue())

	clientCAFile := filepath.Join(GinkgoT().TempDir(), "ca.crt")
	Expect(os.WriteFile(clientCAFile, certificatePEM(clientCA.certificate), 0o600)).To(Succeed())
	clientCAs, err := loadClientCAs(clientCAFile)
	Expect(err).NotTo(HaveOccurred())

	allocator, err := NewIPAllocator(defaultLinuxSubnet, defaultWindowsSubnet, defaultReservedIPs)
	Expect(err).NotTo(HaveOccurred())
	fixture.clientset = fake.NewSimpleClientset(&corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "existing", Namespace: "default"},
		Spec: corev1.ServiceSpec{
			Selector:  map[string]string{"app": "existing"},
			ClusterIP: "172.21.0.55",
			Ports:     []corev1.ServicePort{{Port: 80, Protocol: corev1.ProtocolTCP}},
		},
	})
	fixture.handler = &WebhookHandler{clientset: fixture.clientset, allocator: allocator}
	signer, err := newMarkerSigner()
	Expect(err).NotTo(HaveOccurred())
	fixture.handler.markers = newMarkerKeys(signer, fixture.clientset, "k2s-webhook")
	fixture.handler.markers.setPublished(true)
	// The worker is not started and every trigger schedules one immediate pass,
	// so that the specs observe the passes that requests schedule.
	fixture.handler.reconciler = newReconciler(fixture.clientset, allocator, fixture.handler.markers, defaultReconcileWindow)
	fixture.handler.reconciler.passDelays = []time.Duration{0}
	DeferCleanup(fixture.handler.reconciler.shutdown, time.Duration(0))

	server, err := newAdmissionServer("", fixture.handler, servingCert, clientCAs)
	Expect(err).NotTo(HaveOccurred())
	server.ErrorLog = log.New(GinkgoWriter, "", 0)
	for _, adapt := range configure {
		adapt(server)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	fixture.addr = listener.Addr().String()
	go func() { _ = server.ServeTLS(listener, "", "") }()
	DeferCleanup(server.Close)

	return fixture
}

// clientConfig returns the TLS configuration of a client that verifies the
// webhook like the kube-apiserver does. It presents its certificate regardless
// of the CAs the server announces, as an attacker would.
func (f *admissionFixture) clientConfig(client string) *tls.Config {
	config := &tls.Config{RootCAs: f.serverCAs, ServerName: webhookHost, MinVersion: tls.VersionTLS12}
	if certificate := f.clients[client]; certificate != nil {
		config.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return certificate, nil
		}
	}
	return config
}

// handshake connects without sending a request and returns the error with which
// the server ends the connection. A TLS 1.3 client learns that its certificate
// was rejected only when it reads.
func (f *admissionFixture) handshake(config *tls.Config) error {
	GinkgoHelper()

	connection, err := tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", f.addr, config)
	if err != nil {
		return err
	}
	defer connection.Close()

	Expect(connection.SetReadDeadline(time.Now().Add(10 * time.Second))).To(Succeed())
	_, err = connection.Read(make([]byte, 1))
	return err
}

// post sends an admission request and returns the answer of the handler.
func (f *admissionFixture) post(config *tls.Config, endpoint string, review *admissionv1.AdmissionReview) (*admissionv1.AdmissionReview, error) {
	GinkgoHelper()

	body, err := json.Marshal(review)
	Expect(err).NotTo(HaveOccurred())
	client := &http.Client{
		Transport: &http.Transport{TLSClientConfig: config, DisableKeepAlives: true},
		Timeout:   10 * time.Second,
	}

	response, err := client.Post("https://"+f.addr+endpoint, "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	Expect(response.StatusCode).To(Equal(http.StatusOK), endpoint)

	answer := &admissionv1.AdmissionReview{}
	Expect(json.NewDecoder(response.Body).Decode(answer)).To(Succeed())
	Expect(answer.Response).NotTo(BeNil())
	return answer, nil
}

// connectionUse describes the connection that served a request.
type connectionUse struct {
	proto  string
	reused bool
}

// keepAliveClient returns a client that keeps its connection to the webhook
// open between requests, as the kube-apiserver does.
func (f *admissionFixture) keepAliveClient(client string, useHTTP2 bool) *http.Client {
	GinkgoHelper()

	transport := &http.Transport{TLSClientConfig: f.clientConfig(client), ForceAttemptHTTP2: useHTTP2}
	if !useHTTP2 {
		transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	}
	DeferCleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 10 * time.Second}
}

// request sends a request that no admission handler serves and returns the
// connection that served it.
func (f *admissionFixture) request(client *http.Client) connectionUse {
	GinkgoHelper()

	use := connectionUse{}
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { use.reused = info.Reused }}
	request, err := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace), http.MethodGet, "https://"+f.addr+"/", nil)
	Expect(err).NotTo(HaveOccurred())

	response, err := client.Do(request)
	Expect(err).NotTo(HaveOccurred())
	defer response.Body.Close()
	_, err = io.Copy(io.Discard, response.Body)
	Expect(err).NotTo(HaveOccurred())
	Expect(response.StatusCode).To(Equal(http.StatusNotFound))
	use.proto = response.Proto
	return use
}

// reserve records an address as assigned to a Service that is being created.
func (f *admissionFixture) reserve(ip string, ttl time.Duration) {
	f.handler.allocator.mu.Lock()
	defer f.handler.allocator.mu.Unlock()
	f.handler.allocator.inFlight[ip] = time.Now().Add(ttl)
}

func (f *admissionFixture) reservations() map[string]time.Time {
	f.handler.allocator.mu.Lock()
	defer f.handler.allocator.mu.Unlock()
	return maps.Clone(f.handler.allocator.inFlight)
}

// passes returns the number of reconciliation passes that requests scheduled.
func (f *admissionFixture) passes() int {
	return f.handler.reconciler.queue.Len()
}

// changes returns the requests with which the handlers changed the cluster.
func (f *admissionFixture) changes() []string {
	var changes []string
	for _, action := range f.clientset.Actions() {
		if verb := action.GetVerb(); verb != "get" && verb != "list" && verb != "watch" {
			changes = append(changes, verb+" "+action.GetResource().Resource)
		}
	}
	return changes
}

// admissionRequests returns, for each admission endpoint, a request that
// changes state as soon as it reaches the handler.
func admissionRequests() map[string]*admissionv1.AdmissionReview {
	return map[string]*admissionv1.AdmissionReview{
		"/mutate":          serviceReview(false),
		"/mutate-workload": workloadReview(false),
	}
}

// serviceReview is the admission request for a Service without a ClusterIP.
func serviceReview(dryRun bool) *admissionv1.AdmissionReview {
	return newReview(dryRun, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "new", Namespace: "default"},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "new"},
			Ports:    []corev1.ServicePort{{Port: 80, Protocol: corev1.ProtocolTCP}},
		},
	})
}

// workloadReview is the request that a forged call used to send: a Windows
// workload whose pod labels match the selector of an existing Service, which
// made the handler delete and recreate that Service.
func workloadReview(dryRun bool) *admissionv1.AdmissionReview {
	return newReview(dryRun, &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "forged", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "existing"}},
				Spec:       corev1.PodSpec{NodeSelector: map[string]string{nodeOSKey: "windows"}},
			},
		},
	})
}

// newReview returns the AdmissionReview with which the kube-apiserver admits
// the CREATE of object.
func newReview(dryRun bool, object admittedObject) *admissionv1.AdmissionReview {
	GinkgoHelper()

	var kind metav1.GroupVersionKind
	var resource metav1.GroupVersionResource
	switch object.(type) {
	case *corev1.Service:
		kind, resource = serviceKind, serviceResource
	case *appsv1.Deployment:
		kind = metav1.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	case *appsv1.StatefulSet:
		kind = metav1.GroupVersionKind{Group: "apps", Version: "v1", Kind: "StatefulSet"}
	case *appsv1.DaemonSet:
		kind = metav1.GroupVersionKind{Group: "apps", Version: "v1", Kind: "DaemonSet"}
	default:
		Fail(fmt.Sprintf("unexpected object %T", object))
	}
	if workload, ok := workloadTypes[kind]; ok {
		resource = workload.resource
	}
	object.GetObjectKind().SetGroupVersionKind(schema.GroupVersionKind{Group: kind.Group, Version: kind.Version, Kind: kind.Kind})

	raw, err := json.Marshal(object)
	Expect(err).NotTo(HaveOccurred())
	return &admissionv1.AdmissionReview{
		TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"},
		Request: &admissionv1.AdmissionRequest{
			UID:       "test",
			Kind:      kind,
			Resource:  resource,
			Name:      object.GetName(),
			Namespace: object.GetNamespace(),
			Operation: admissionv1.Create,
			DryRun:    &dryRun,
			Object:    runtime.RawExtension{Raw: raw},
		},
	}
}

// assignedClusterIP returns the address that the answer to a Service request assigns.
func assignedClusterIP(review *admissionv1.AdmissionReview) string {
	GinkgoHelper()

	Expect(review.Response.Allowed).To(BeTrue())
	for _, operation := range patchOperations(review.Response) {
		if operation.Path == "/spec/clusterIP" {
			Expect(operation.Op).To(Equal("add"))
			Expect(operation.Value).To(BeAssignableToTypeOf(""))
			return operation.Value.(string)
		}
	}
	Fail("the answer assigns no clusterIP")
	return ""
}

// patchOperations decodes the JSON patch of an answer.
func patchOperations(response *admissionv1.AdmissionResponse) []jsonPatchOperation {
	GinkgoHelper()

	if len(response.Patch) == 0 {
		Expect(response.PatchType).To(BeNil())
		return nil
	}
	Expect(response.PatchType).To(HaveValue(Equal(admissionv1.PatchTypeJSONPatch)))
	var operations []jsonPatchOperation
	Expect(json.Unmarshal(response.Patch, &operations)).To(Succeed())
	return operations
}

// patchPaths returns the paths that the JSON patch of an answer changes.
func patchPaths(response *admissionv1.AdmissionResponse) []string {
	GinkgoHelper()

	var paths []string
	for _, operation := range patchOperations(response) {
		paths = append(paths, operation.Path)
	}
	return paths
}

// testCA is a certificate authority that issues the certificates of the specs.
type testCA struct {
	certificate *x509.Certificate
	key         *ecdsa.PrivateKey
}

// newTestCA creates a self-signed CA certificate; modify adjusts it before signing.
func newTestCA(modify func(*x509.Certificate)) testCA {
	GinkgoHelper()

	template := &x509.Certificate{
		Subject:               pkix.Name{CommonName: "test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	if modify != nil {
		modify(template)
	}
	key := newTestKey()
	return testCA{certificate: signCertificate(template, template, key, key), key: key}
}

// issue creates a client certificate of the CA; modify adjusts it before signing.
func (ca testCA) issue(modify func(*x509.Certificate)) *tls.Certificate {
	GinkgoHelper()

	template := &x509.Certificate{
		Subject:     pkix.Name{CommonName: "test client"},
		NotBefore:   time.Now().Add(-time.Hour),
		NotAfter:    time.Now().Add(time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	if modify != nil {
		modify(template)
	}
	key := newTestKey()
	certificate := signCertificate(template, ca.certificate, key, ca.key)
	return &tls.Certificate{Certificate: [][]byte{certificate.Raw}, PrivateKey: key, Leaf: certificate}
}

func newTestKey() *ecdsa.PrivateKey {
	GinkgoHelper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	return key
}

func signCertificate(template, issuer *x509.Certificate, key, issuerKey *ecdsa.PrivateKey) *x509.Certificate {
	GinkgoHelper()

	serial, err := cryptoRandSerial()
	Expect(err).NotTo(HaveOccurred())
	template.SerialNumber = serial
	der, err := x509.CreateCertificate(rand.Reader, template, issuer, &key.PublicKey, issuerKey)
	Expect(err).NotTo(HaveOccurred())
	certificate, err := x509.ParseCertificate(der)
	Expect(err).NotTo(HaveOccurred())
	return certificate
}

func certificatePEM(certificate *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Raw})
}

// truncatedPEM returns the BEGIN line and the next two lines of a PEM block, as
// if the file had been cut off.
func truncatedPEM(block []byte) []byte {
	return bytes.Join(bytes.SplitAfter(block, []byte("\n"))[:3], nil)
}

// runWebhook starts main() with the given arguments in a child process and
// returns its exit code and output.
func runWebhook(args ...string) (int, string) {
	GinkgoHelper()

	encoded, err := json.Marshal(args)
	Expect(err).NotTo(HaveOccurred())
	executable, err := os.Executable()
	Expect(err).NotTo(HaveOccurred())
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	command := exec.CommandContext(ctx, executable, "-test.run=^TestWebhookProcess$")
	// Without the service host the webhook cannot mistake the test host for a cluster.
	command.Env = append(os.Environ(), webhookArgsEnv+"="+string(encoded), "KUBERNETES_SERVICE_HOST=")
	output, err := command.CombinedOutput()
	if exitError, isExit := errors.AsType[*exec.ExitError](err); isExit {
		return exitError.ExitCode(), string(output)
	}
	Expect(err).NotTo(HaveOccurred(), string(output))
	return 0, string(output)
}

// TestWebhookProcess is not a test. The start-up specs run this test binary
// again with the arguments of the webhook, and this function then enters main()
// so that the specs observe how the real process starts and exits.
func TestWebhookProcess(t *testing.T) {
	encoded, isChild := os.LookupEnv(webhookArgsEnv)
	if !isChild {
		t.Skip("runs only as the child process of the start-up specs")
	}

	var args []string
	if err := json.Unmarshal([]byte(encoded), &args); err != nil {
		t.Fatal(err)
	}
	os.Args = append([]string{cliName}, args...)
	flag.CommandLine = flag.NewFlagSet(cliName, flag.ExitOnError)
	main()
}
