// SPDX-FileCopyrightText: © 2026 The K2s Authors
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"
)

const (
	defaultHealthAddr   = ":8080"
	defaultClientCAFile = "/client-ca/ca.crt"
)

// loadClientCAs reads the CA certificates that the client certificate of the
// kube-apiserver must chain to. The file must contain nothing but currently
// valid CA certificates, separated by whitespace at most, so that the
// admission listener never starts with a missing, empty, incomplete or
// unintended trust anchor. Errors name the line of the offending content.
func loadClientCAs(path string) (*x509.CertPool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read client CA file: %w", err)
	}

	pemBegin := []byte("-----BEGIN ")
	if !bytes.Contains(data, pemBegin) {
		return nil, fmt.Errorf("client CA file %q contains no certificate", path)
	}

	// pem.Decode silently skips text and blocks that it cannot decode, and
	// returns the next block that it can. A block is therefore only accepted
	// if the data consumed by pem.Decode starts with its BEGIN line and holds
	// no other one. Only RFC 7468 whitespace may surround the blocks. As data
	// holds a BEGIN line, the loop adds a certificate or fails, so the
	// returned pool is never empty.
	const whitespace = "\t\n\v\f\r "
	pool := x509.NewCertPool()
	now := time.Now()
	rest := bytes.TrimLeft(data, whitespace)
	for len(rest) > 0 {
		line := bytes.Count(data[:len(data)-len(rest)], []byte("\n")) + 1
		block, next := pem.Decode(rest)
		consumed := rest[:len(rest)-len(next)]
		if block == nil || !bytes.HasPrefix(consumed, pemBegin) || bytes.Count(consumed, pemBegin) != 1 {
			return nil, fmt.Errorf("client CA file %q contains malformed PEM data or content other than certificates starting at line %d", path, line)
		}
		if block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("client CA file %q contains a %q block at line %d, only certificates are allowed", path, block.Type, line)
		}
		if len(block.Headers) != 0 {
			return nil, fmt.Errorf("certificate at line %d in client CA file %q has PEM headers, which are not allowed", line, path)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse certificate at line %d in client CA file %q: %w", line, path, err)
		}
		if !cert.BasicConstraintsValid || !cert.IsCA {
			return nil, fmt.Errorf("certificate %q at line %d in client CA file %q is not a CA certificate", cert.Subject, line, path)
		}
		if now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
			return nil, fmt.Errorf("CA certificate %q at line %d in client CA file %q is only valid from %s to %s",
				cert.Subject, line, path, cert.NotBefore.Format(time.RFC3339), cert.NotAfter.Format(time.RFC3339))
		}
		pool.AddCert(cert)
		rest = bytes.TrimLeft(next, whitespace)
	}

	return pool, nil
}

// newAdmissionServer returns the server for the admission endpoints. Every
// connection must present a client certificate that chains to clientCAs, which
// only the kube-apiserver holds. The TLS handshake fails otherwise, so no
// request of an unauthenticated caller reaches a handler.
func newAdmissionServer(addr string, handler *WebhookHandler, serverCert tls.Certificate, clientCAs *x509.CertPool) (*http.Server, error) {
	// Without a pool crypto/tls verifies client certificates against the system
	// roots, which would accept certificates issued by any public CA.
	if clientCAs == nil {
		return nil, errors.New("client CA pool is required")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/mutate", handler.handleMutate)
	mux.HandleFunc("/mutate-workload", handler.handleMutateWorkload)

	// net/http uses ReadTimeout for an unset ReadHeaderTimeout or IdleTimeout,
	// so every timeout is set explicitly. The kube-apiserver waits at most
	// timeoutSeconds (10 s) for an answer.
	return &http.Server{
		Addr:    addr,
		Handler: mux,
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{serverCert},
			MinVersion:   tls.VersionTLS12,
			ClientAuth:   tls.RequireAndVerifyClientCert,
			ClientCAs:    clientCAs,
		},
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		// The rotation settlement of clusterip-webhook-auth.sh waits
		// K2S_WA_IDLE_WAIT (15 s) after the client certificate of the
		// kube-apiserver changed, so that no connection opened with the previous
		// certificate remains. The idle timeout of HTTP/1.1 and HTTP/2 must stay
		// below that wait.
		IdleTimeout: 10 * time.Second,
	}, nil
}

// newHealthServer returns the plain HTTP server for the kubelet probes, which
// cannot present a client certificate. It must never serve an admission endpoint.
func newHealthServer(addr string) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "ok")
	})

	return &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       10 * time.Second,
	}
}
