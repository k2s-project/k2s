// SPDX-FileCopyrightText: © 2026 The K2s Authors
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
)

var _ = Describe("marker", func() {
	const clusterIP = "172.21.0.50"
	selector := map[string]string{"app": "web", "tier": "frontend"}
	var signer *markerSigner
	var keys map[string]ed25519.PublicKey

	BeforeEach(func() {
		signer = newSigner()
		keys = map[string]ed25519.PublicKey{signer.id: signer.pub}
	})

	It("binds the namespace, the name, the clusterIP and the selector of one Service", func() {
		marker := signMarker(signer, "team-a", "web", clusterIP, selector, fixtureStart)

		Expect(marker).To(MatchRegexp(`^v1\.[A-Za-z0-9_-]{11}\.[1-9][0-9]*\.[A-Za-z0-9_-]{86}$`))
		Expect(len(marker)).To(BeNumerically("<=", maxMarkerLength))
		Expect(strings.Split(marker, ".")[1]).To(Equal(signer.id))
		issuedAt, err := verifyMarker(marker, keys, "team-a", "web", clusterIP, map[string]string{"tier": "frontend", "app": "web"})
		Expect(err).NotTo(HaveOccurred())
		Expect(issuedAt).To(BeTemporally("==", fixtureStart))
	})

	It("is deterministic and independent of the order of the selector", func() {
		first := signMarker(signer, "team-a", "web", clusterIP, map[string]string{"a": "1", "b": "2", "c": "3"}, fixtureStart)

		for range 20 {
			Expect(signMarker(signer, "team-a", "web", clusterIP, map[string]string{"c": "3", "a": "1", "b": "2"}, fixtureStart)).To(Equal(first))
		}
	})

	DescribeTable("does not verify for another Service",
		func(namespace, name, ip string, serviceSelector map[string]string) {
			marker := signMarker(signer, "team-a", "web", clusterIP, selector, fixtureStart)

			_, err := verifyMarker(marker, keys, namespace, name, ip, serviceSelector)

			Expect(err).To(MatchError(errInvalidMarker))
		},
		Entry("in another namespace", "team-b", "web", clusterIP, map[string]string{"app": "web", "tier": "frontend"}),
		Entry("of another name", "team-a", "api", clusterIP, map[string]string{"app": "web", "tier": "frontend"}),
		Entry("with another clusterIP", "team-a", "web", "172.21.0.51", map[string]string{"app": "web", "tier": "frontend"}),
		Entry("with an added selector label", "team-a", "web", clusterIP, map[string]string{"app": "web", "tier": "frontend", "track": "canary"}),
		Entry("with a changed selector label", "team-a", "web", clusterIP, map[string]string{"app": "web", "tier": "backend"}),
		Entry("with a removed selector label", "team-a", "web", clusterIP, map[string]string{"app": "web"}),
		Entry("without selector", "team-a", "web", clusterIP, nil),
		Entry("with a selector that is not UTF-8", "team-a", "web", clusterIP, map[string]string{"app": "web", "tier": "frontend\xff"}),
	)

	It("is not trusted with the key of an instance that is not published", func() {
		marker := signMarker(newSigner(), "team-a", "web", clusterIP, selector, fixtureStart)

		_, err := verifyMarker(marker, keys, "team-a", "web", clusterIP, selector)

		Expect(err).To(MatchError(errInvalidMarker))
		Expect(err).To(MatchError(ContainSubstring("is not trusted")))
	})

	DescribeTable("refuses a forged marker",
		func(forge func(marker string) string) {
			marker := forge(signMarker(signer, "team-a", "web", clusterIP, selector, fixtureStart))

			_, err := verifyMarker(marker, keys, "team-a", "web", clusterIP, selector)

			Expect(err).To(MatchError(errInvalidMarker))
			Expect(err).To(MatchError(ContainSubstring("signature does not match")))
		},
		Entry("with a random signature", forgeSignature),
		Entry("signed with another key under the trusted key ID", func(marker string) string {
			parts := strings.Split(signMarker(newSigner(), "team-a", "web", clusterIP, selector, fixtureStart), ".")
			parts[1] = strings.Split(marker, ".")[1]
			return strings.Join(parts, ".")
		}),
		Entry("with another issue time", func(marker string) string {
			parts := strings.Split(marker, ".")
			parts[2] = strconv.FormatInt(fixtureStart.Unix()+1, 10)
			return strings.Join(parts, ".")
		}),
	)

	DescribeTable("refuses a malformed marker",
		func(malform func(parts []string) []string, reason string) {
			parts := strings.Split(signMarker(signer, "team-a", "web", clusterIP, selector, fixtureStart), ".")
			value := strings.Join(malform(parts), ".")

			_, err := parseMarker(value)
			Expect(err).To(MatchError(errInvalidMarker))
			Expect(err).To(MatchError(ContainSubstring(reason)))

			_, err = verifyMarker(value, keys, "team-a", "web", clusterIP, selector)
			Expect(err).To(MatchError(errInvalidMarker))
			Expect(err).To(MatchError(ContainSubstring(reason)))
		},
		Entry("that is empty", func([]string) []string { return nil }, "unknown format"),
		Entry("of another version", func(p []string) []string { p[0] = "v2"; return p }, "unknown format"),
		Entry("with three parts", func(p []string) []string { return p[:3] }, "unknown format"),
		Entry("with five parts", func(p []string) []string { return append(p, p[3]) }, "unknown format"),
		Entry("with a short key ID", func(p []string) []string { p[1] = p[1][:10]; return p }, "malformed key ID"),
		Entry("with a long key ID", func(p []string) []string { p[1] += "A"; return p }, "malformed key ID"),
		Entry("with a key ID that is not base64url", func(p []string) []string { p[1] = "+" + p[1][1:]; return p }, "malformed key ID"),
		Entry("with a non-canonical key ID", func(p []string) []string { p[1] = nonCanonical(p[1]); return p }, "malformed key ID"),
		Entry("with an issue time with a leading zero", func(p []string) []string { p[2] = "0" + p[2]; return p }, "malformed issue time"),
		Entry("with an issue time with a sign", func(p []string) []string { p[2] = "+" + p[2]; return p }, "malformed issue time"),
		Entry("with a negative issue time", func(p []string) []string { p[2] = "-" + p[2]; return p }, "malformed issue time"),
		Entry("with an issue time that is not a number", func(p []string) []string { p[2] = "12a"; return p }, "malformed issue time"),
		Entry("with an issue time of zero", func(p []string) []string { p[2] = "0"; return p }, "malformed issue time"),
		Entry("without issue time", func(p []string) []string { p[2] = ""; return p }, "malformed issue time"),
		Entry("with an issue time of 19 digits", func(p []string) []string { p[2] = strings.Repeat("1", 19); return p }, "malformed issue time"),
		Entry("with a short signature", func(p []string) []string {
			p[3] = base64.RawURLEncoding.EncodeToString(make([]byte, ed25519.SignatureSize-1))
			return p
		}, "malformed signature"),
		Entry("with a padded signature", func(p []string) []string { p[3] += "=="; return p }, "malformed signature"),
		Entry("with a non-canonical signature", func(p []string) []string { p[3] = nonCanonical(p[3]); return p }, "malformed signature"),
		Entry("with a line break in the signature", func(p []string) []string { p[3] = p[3][:43] + "\n" + p[3][43:]; return p }, "malformed signature"),
		Entry("with a standard base64 signature", func(p []string) []string { p[3] = "+" + p[3][1:]; return p }, "malformed signature"),
		Entry("that is too long", func(p []string) []string { p[3] += strings.Repeat("A", maxMarkerLength); return p }, "too long"),
	)

	It("accepts an issue time of 18 digits", func() {
		parts := strings.Split(signMarker(signer, "team-a", "web", clusterIP, selector, fixtureStart), ".")
		parts[2] = strings.Repeat("9", 18)

		marker, err := parseMarker(strings.Join(parts, "."))

		Expect(err).NotTo(HaveOccurred())
		Expect(marker.issuedAt).To(Equal(int64(999999999999999999)))
	})

	DescribeTable("refuses to sign or verify incomplete claims or claims that are not UTF-8",
		func(namespace, name, ip string, serviceSelector map[string]string, issuedAt time.Time, reason string) {
			_, err := signer.sign(namespace, name, ip, serviceSelector, issuedAt)
			Expect(err).To(MatchError(errInvalidMarker))
			Expect(err).To(MatchError(ContainSubstring(reason)))

			parts := strings.Split(signMarker(signer, "team-a", "web", clusterIP, selector, fixtureStart), ".")
			parts[2] = strconv.FormatInt(issuedAt.Unix(), 10)
			_, err = verifyMarker(strings.Join(parts, "."), keys, namespace, name, ip, serviceSelector)
			Expect(err).To(MatchError(errInvalidMarker))
		},
		Entry("without namespace", "", "web", clusterIP, map[string]string{"app": "web"}, fixtureStart, "incomplete claims"),
		Entry("without name", "team-a", "", clusterIP, map[string]string{"app": "web"}, fixtureStart, "incomplete claims"),
		Entry("without clusterIP", "team-a", "web", "", map[string]string{"app": "web"}, fixtureStart, "incomplete claims"),
		Entry("without selector", "team-a", "web", clusterIP, nil, fixtureStart, "incomplete claims"),
		Entry("with an empty selector", "team-a", "web", clusterIP, map[string]string{}, fixtureStart, "incomplete claims"),
		Entry("issued at the epoch", "team-a", "web", clusterIP, map[string]string{"app": "web"}, time.Unix(0, 0), "incomplete claims"),
		Entry("issued before the epoch", "team-a", "web", clusterIP, map[string]string{"app": "web"}, time.Unix(-1, 0), "incomplete claims"),
		Entry("with a namespace that is not UTF-8", "team-\xff", "web", clusterIP, map[string]string{"app": "web"}, fixtureStart, "not valid UTF-8"),
		Entry("with a name that is not UTF-8", "team-a", "web\xff", clusterIP, map[string]string{"app": "web"}, fixtureStart, "not valid UTF-8"),
		Entry("with a clusterIP that is not UTF-8", "team-a", "web", "172.21.0.\xff", map[string]string{"app": "web"}, fixtureStart, "not valid UTF-8"),
		Entry("with a selector key that is not UTF-8", "team-a", "web", clusterIP, map[string]string{"app\xff": "web"}, fixtureStart, "not valid UTF-8"),
		Entry("with a selector value that is not UTF-8", "team-a", "web", clusterIP, map[string]string{"app": "web\xff"}, fixtureStart, "not valid UTF-8"),
	)
})

var _ = Describe("marker key set", func() {
	It("round-trips the published keys in their order", func() {
		first, second := newSigner(), newSigner()

		entries, err := parseMarkerKeySet(keySetValue(keyEntry(first, fixtureStart), keyEntry(second, fixtureStart.Add(time.Minute))))

		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(Equal([]markerKeyEntry{
			{ID: first.id, Pub: base64.RawURLEncoding.EncodeToString(first.pub), Since: "2026-01-02T03:04:05Z", key: first.pub},
			{ID: second.id, Pub: base64.RawURLEncoding.EncodeToString(second.pub), Since: "2026-01-02T03:05:05Z", key: second.pub},
		}))
	})

	It("is empty while no key is published", func() {
		entries, err := parseMarkerKeySet("")

		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(BeEmpty())
	})

	It("keeps the first of duplicate entries", func() {
		first, second := newSigner(), newSigner()

		entries, err := parseMarkerKeySet(keySetValue(
			keyEntry(first, fixtureStart), keyEntry(second, fixtureStart), keyEntry(first, fixtureStart.Add(time.Hour))))

		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(HaveLen(2))
		Expect(entries[0].ID).To(Equal(first.id))
		Expect(entries[0].Since).To(Equal(fixtureStart.Format(time.RFC3339)))
		Expect(entries[1].ID).To(Equal(second.id))
	})

	DescribeTable("is refused as a whole, so that none of its keys is trusted",
		func(value func(valid markerKeyEntry) string, reason string) {
			entries, err := parseMarkerKeySet(value(keyEntry(newSigner(), fixtureStart)))

			Expect(err).To(MatchError(ContainSubstring(reason)))
			Expect(entries).To(BeNil())
		},
		Entry("when it exceeds 4 KiB", func(valid markerKeyEntry) string {
			return strings.Repeat(" ", maxMarkerKeySetSize) + keySetValue(valid)
		}, "exceeds 4096 bytes"),
		Entry("when it is not JSON", func(markerKeyEntry) string { return "not JSON" }, "decode marker key set"),
		Entry("when it is a JSON array", func(markerKeyEntry) string { return "[]" }, "decode marker key set"),
		Entry("when it is null", func(markerKeyEntry) string { return "null" }, "unsupported marker key set version 0"),
		Entry("when it has an unknown field", func(valid markerKeyEntry) string {
			return encodeJSON(map[string]any{"v": 1, "keys": []markerKeyEntry{valid}, "trusted": true})
		}, "unknown field"),
		Entry("when an entry has an unknown field", func(valid markerKeyEntry) string {
			return encodeJSON(map[string]any{"v": 1, "keys": []map[string]string{
				{"id": valid.ID, "pub": valid.Pub, "since": valid.Since, "trusted": "true"},
			}})
		}, "unknown field"),
		Entry("when it has trailing data", func(valid markerKeyEntry) string { return keySetValue(valid) + "{}" }, "trailing data"),
		Entry("when it has another version", func(valid markerKeyEntry) string {
			return encodeJSON(map[string]any{"v": 2, "keys": []markerKeyEntry{valid}})
		}, "unsupported marker key set version 2"),
		Entry("when it has no version", func(valid markerKeyEntry) string {
			return encodeJSON(map[string]any{"keys": []markerKeyEntry{valid}})
		}, "unsupported marker key set version 0"),
		Entry("when it has more than 8 keys", func(valid markerKeyEntry) string {
			entries := []markerKeyEntry{valid}
			for range maxPublishedKeys {
				entries = append(entries, keyEntry(newSigner(), fixtureStart))
			}
			return keySetValue(entries...)
		}, "more than 8 keys"),
		Entry("when a public key is not base64url", func(valid markerKeyEntry) string {
			valid.Pub = "+" + valid.Pub[1:]
			return keySetValue(valid)
		}, "malformed public key"),
		Entry("when a public key is short", func(valid markerKeyEntry) string {
			valid.Pub = base64.RawURLEncoding.EncodeToString(make([]byte, ed25519.PublicKeySize-1))
			return keySetValue(valid)
		}, "malformed public key"),
		Entry("when a public key is not canonical", func(valid markerKeyEntry) string {
			valid.Pub = nonCanonical(valid.Pub)
			return keySetValue(valid)
		}, "malformed public key"),
		Entry("when an entry has the ID of another key", func(valid markerKeyEntry) string {
			valid.ID = newSigner().id
			return keySetValue(valid)
		}, "does not match its public key"),
		Entry("when a publication time is malformed", func(valid markerKeyEntry) string {
			valid.Since = "yesterday"
			return keySetValue(valid)
		}, "malformed publication time"),
	)
})

var _ = Describe("marker keys", func() {
	var f *clusterFixture

	BeforeEach(func() {
		f = newClusterFixture()
	})

	It("adds the key of another replica and changes nothing else of the webhook configuration", func() {
		before := f.currentConfig()
		f.clock.Advance(time.Minute)

		second := f.newInstance(true)

		Expect(second.markers.canIssue()).To(BeTrue())
		Expect(f.publishedKeyIDs()).To(Equal([]string{f.signer.id, second.signer.id}))
		updates := f.configUpdates()
		Expect(updates).To(HaveLen(1))
		Expect(updates[0].fieldManager).To(Equal(webhookFieldManager))
		after := f.currentConfig()
		Expect(after.Webhooks).To(Equal(before.Webhooks))
		Expect(after.Labels).To(Equal(before.Labels))
		Expect(after.Annotations).To(HaveLen(2))
		Expect(after.Annotations).To(HaveKeyWithValue("example.com/owner", "k2s"))
		entries, err := parseMarkerKeySet(after.Annotations[markerKeysAnnotation])
		Expect(err).NotTo(HaveOccurred())
		Expect(entries[0].Since).To(Equal(fixtureStart.Format(time.RFC3339)))
		Expect(entries[1].Pub).To(Equal(base64.RawURLEncoding.EncodeToString(second.signer.pub)))
		Expect(entries[1].Since).To(Equal(fixtureStart.Add(time.Minute).Format(time.RFC3339)))
	})

	It("creates the annotations of a webhook configuration that has none", func() {
		config := f.currentConfig()
		config.Annotations = nil
		config.ResourceVersion = nextResourceVersion(config.ResourceVersion)
		Expect(f.clientset.Tracker().Update(webhookConfigurationsResource, config, "")).To(Succeed())

		second := f.newInstance(true)

		Expect(f.publishedKeyIDs()).To(Equal([]string{second.signer.id}))
		Expect(f.currentConfig().Annotations).To(HaveLen(1))
	})

	It("keeps only the newest keys", func() {
		ids := []string{f.signer.id}
		for range maxPublishedKeys {
			f.clock.Advance(time.Second)
			ids = append(ids, f.newInstance(true).signer.id)
		}

		Expect(f.publishedKeyIDs()).To(Equal(ids[1:]))
		Expect(f.configUpdates()).To(HaveLen(maxPublishedKeys))
	})

	It("replaces an invalid key set instead of keeping any of its keys", func() {
		logs := captureLogs()
		f.setKeySet(`{"v":1,"keys":[` + encodeJSON(keyEntry(newSigner(), fixtureStart)) + `,{"id":"forged"}]}`)

		second := f.newInstance(true)

		Expect(f.publishedKeyIDs()).To(Equal([]string{second.signer.id}))
		Expect(logs.String()).To(ContainSubstring("Replacing invalid marker key set"))
	})

	It("does not write the webhook configuration when its key is published already", func() {
		Expect(f.markers.publish(context.Background())).To(Succeed())

		Expect(f.actions("get", "mutatingwebhookconfigurations")).To(Equal(1))
		Expect(f.writes()).To(BeEmpty())
		Expect(f.markers.canIssue()).To(BeTrue())
	})

	It("retries after a conflict and keeps the change that caused it", func() {
		second := f.newInstance(false)
		var raced atomic.Bool
		f.clientset.PrependReactor("get", "mutatingwebhookconfigurations", func(k8stesting.Action) (bool, runtime.Object, error) {
			if raced.Swap(true) {
				return false, nil, nil
			}
			current, err := f.clientset.Tracker().Get(webhookConfigurationsResource, "", defaultWebhookName)
			if err != nil {
				return true, nil, err
			}
			stale := current.(*admissionregistrationv1.MutatingWebhookConfiguration).DeepCopy()
			renewed := stale.DeepCopy()
			for i := range renewed.Webhooks {
				renewed.Webhooks[i].ClientConfig.CABundle = []byte("renewed serving CA")
			}
			renewed.ResourceVersion = nextResourceVersion(renewed.ResourceVersion)
			return true, stale, f.clientset.Tracker().Update(webhookConfigurationsResource, renewed, "")
		})

		Expect(second.markers.publish(context.Background())).To(Succeed())

		Expect(f.actions("update", "mutatingwebhookconfigurations")).To(Equal(2))
		Expect(f.configUpdates()).To(HaveLen(1))
		for _, webhook := range f.currentConfig().Webhooks {
			Expect(webhook.ClientConfig.CABundle).To(Equal([]byte("renewed serving CA")))
		}
		Expect(f.publishedKeyIDs()).To(Equal([]string{f.signer.id, second.signer.id}))
		Expect(second.markers.canIssue()).To(BeTrue())
	})

	It("issues no marker while its key cannot be published", func() {
		f.clientset.PrependReactor("update", "mutatingwebhookconfigurations", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, k8serrors.NewForbidden(webhookConfigurationsResource.GroupResource(), defaultWebhookName, errors.New("denied"))
		})
		second := f.newInstance(false)

		err := second.markers.publish(context.Background())

		Expect(k8serrors.IsForbidden(err)).To(BeTrue(), "%v", err)
		Expect(second.markers.canIssue()).To(BeFalse())
		Expect(patchPaths(second.admit(newService("team-a", "web", map[string]string{"app": "web"})))).To(Equal([]string{"/spec/clusterIP"}))
		Expect(f.publishedKeyIDs()).To(Equal([]string{f.signer.id}))
	})

	It("publishes its key again after it was removed", func() {
		keepPublished(f.markers)

		f.setKeySet(keySetValue())

		Eventually(f.publishedKeyIDs).Should(Equal([]string{f.signer.id}))
		Eventually(f.markers.canIssue).Should(BeTrue())
	})

	It("retries to publish its key until it succeeds", func() {
		failures := 2
		f.clientset.PrependReactor("update", "mutatingwebhookconfigurations", func(k8stesting.Action) (bool, runtime.Object, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if failures == 0 {
				return false, nil, nil
			}
			failures--
			return true, nil, k8serrors.NewServiceUnavailable("the kube-apiserver is shutting down")
		})
		second := f.newInstance(false)

		keepPublished(second.markers)

		Eventually(second.markers.canIssue).Should(BeTrue())
		Expect(f.publishedKeyIDs()).To(Equal([]string{f.signer.id, second.signer.id}))
		Expect(f.actions("update", "mutatingwebhookconfigurations")).To(Equal(3))
	})

	It("trusts every published key", func() {
		second, third := f.newInstance(true), f.newInstance(true)

		Expect(f.markers.verificationKeys(context.Background())).To(Equal(map[string]ed25519.PublicKey{
			f.signer.id: f.signer.pub, second.signer.id: second.signer.pub, third.signer.id: third.signer.pub,
		}))
	})

	It("trusts only its own key and issues no marker while the key set is invalid", func() {
		second := f.newInstance(true)
		f.setKeySet(`{"v":2,"keys":[]}`)

		Expect(second.markers.verificationKeys(context.Background())).To(Equal(map[string]ed25519.PublicKey{second.signer.id: second.signer.pub}))
		Expect(second.markers.canIssue()).To(BeFalse())
	})

	It("trusts only its own key but keeps issuing markers while the key set cannot be read", func() {
		second := f.newInstance(true)
		f.clientset.PrependReactor("get", "mutatingwebhookconfigurations", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, k8serrors.NewServiceUnavailable("the kube-apiserver is shutting down")
		})

		Expect(second.markers.verificationKeys(context.Background())).To(Equal(map[string]ed25519.PublicKey{second.signer.id: second.signer.pub}))
		Expect(second.markers.canIssue()).To(BeTrue())
	})

	Describe("of the admission path", func() {
		It("are read at most once per cache period", func() {
			f.markers.admissionKeys(context.Background())
			f.clock.Advance(markerKeysCacheTTL - time.Nanosecond)
			f.markers.admissionKeys(context.Background())
			Expect(f.actions("get", "mutatingwebhookconfigurations")).To(Equal(1))

			f.clock.Advance(time.Nanosecond)
			f.markers.admissionKeys(context.Background())
			Expect(f.actions("get", "mutatingwebhookconfigurations")).To(Equal(2))
		})

		It("are read again after a failed read", func() {
			second := f.newInstance(true)
			f.clientset.ClearActions()
			var failed atomic.Bool
			f.clientset.PrependReactor("get", "mutatingwebhookconfigurations", func(k8stesting.Action) (bool, runtime.Object, error) {
				if failed.Swap(true) {
					return false, nil, nil
				}
				return true, nil, k8serrors.NewServiceUnavailable("the kube-apiserver is shutting down")
			})

			Expect(f.markers.admissionKeys(context.Background())).To(Equal(map[string]ed25519.PublicKey{f.signer.id: f.signer.pub}))
			Expect(f.markers.admissionKeys(context.Background())).To(HaveKey(second.signer.id))
			Expect(f.actions("get", "mutatingwebhookconfigurations")).To(Equal(2))
		})

		It("are read again when the clock goes backwards", func() {
			f.markers.admissionKeys(context.Background())
			f.clock.Advance(-time.Second)
			f.markers.admissionKeys(context.Background())

			Expect(f.actions("get", "mutatingwebhookconfigurations")).To(Equal(2))
		})

		It("are a copy of the cached keys", func() {
			keys := f.markers.admissionKeys(context.Background())
			delete(keys, f.signer.id)
			keys["forged"] = newSigner().pub

			Expect(f.markers.admissionKeys(context.Background())).To(Equal(map[string]ed25519.PublicKey{f.signer.id: f.signer.pub}))
			Expect(f.actions("get", "mutatingwebhookconfigurations")).To(Equal(1))
		})
	})
})

var _ = Describe("marker signer", func() {
	It("never exposes the private key in logs or formatted output", func() {
		f := newClusterFixture()
		_, privateKey, err := ed25519.GenerateKey(nil)
		Expect(err).NotTo(HaveOccurred())
		// The instance signs with a key that the spec knows.
		*f.signer = *markerSignerFromKey(privateKey)
		Expect(f.markers.publish(context.Background())).To(Succeed())
		Expect(f.markers.admissionKeys(context.Background())).To(HaveKey(f.signer.id))
		Expect(signMarker(f.signer, "team-a", "api", "172.21.0.50", map[string]string{"app": "api"}, fixtureStart)).NotTo(BeEmpty())
		logs := captureLogs()

		var output strings.Builder
		for _, subject := range []any{*f.signer, f.signer, f.handler, f.markers} {
			slog.Info("[Test] Logging a subject", "subject", subject)
			for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d"} {
				fmt.Fprintf(&output, verb+"\n", subject)
			}
		}
		output.WriteString(logs.String())

		Expect(output.String()).To(ContainSubstring("markerSigner(" + f.signer.id + ")"))
		for _, secret := range [][]byte{privateKey.Seed(), privateKey} {
			for _, encoded := range []string{
				string(secret),
				strings.Trim(strconv.Quote(string(secret)), `"`),
				base64.StdEncoding.EncodeToString(secret),
				base64.URLEncoding.EncodeToString(secret),
				base64.RawStdEncoding.EncodeToString(secret),
				base64.RawURLEncoding.EncodeToString(secret),
				hex.EncodeToString(secret),
				strings.ToUpper(hex.EncodeToString(secret)),
				strings.Trim(fmt.Sprint(secret), "[]"),
			} {
				Expect(output.String()).NotTo(ContainSubstring(encoded))
			}
		}
	})
})

func newSigner() *markerSigner {
	GinkgoHelper()

	signer, err := newMarkerSigner()
	Expect(err).NotTo(HaveOccurred())
	return signer
}

func signMarker(signer *markerSigner, namespace, name, clusterIP string, selector map[string]string, issuedAt time.Time) string {
	GinkgoHelper()

	marker, err := signer.sign(namespace, name, clusterIP, selector, issuedAt)
	Expect(err).NotTo(HaveOccurred())
	return marker
}

// keyEntry is the entry that publishes the key of signer since since.
func keyEntry(signer *markerSigner, since time.Time) markerKeyEntry {
	return markerKeyEntry{ID: signer.id, Pub: base64.RawURLEncoding.EncodeToString(signer.pub), Since: since.UTC().Format(time.RFC3339)}
}

func keySetValue(entries ...markerKeyEntry) string {
	GinkgoHelper()

	value, err := formatMarkerKeySet(entries)
	Expect(err).NotTo(HaveOccurred())
	return value
}

func encodeJSON(value any) string {
	GinkgoHelper()

	data, err := json.Marshal(value)
	Expect(err).NotTo(HaveOccurred())
	return string(data)
}

// nonCanonical sets an unused trailing bit of unpadded base64url, so that the
// result decodes to the same bytes as s but is not their canonical encoding.
func nonCanonical(s string) string {
	GinkgoHelper()

	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	index := strings.IndexByte(alphabet, s[len(s)-1])
	Expect(index).To(BeNumerically(">=", 0))
	Expect(index&1).To(BeZero(), "%q has no unused trailing bit", s)
	return s[:len(s)-1] + string(alphabet[index|1])
}

// keepPublished runs the publication loop of markers with short intervals for
// the rest of the spec.
func keepPublished(markers *markerKeys) {
	markers.refreshInterval = 10 * time.Millisecond
	markers.retryInterval = 10 * time.Millisecond
	markers.maxRetryInterval = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer GinkgoRecover()
		defer close(done)
		markers.run(ctx)
	}()
	DeferCleanup(func() {
		cancel()
		Eventually(done).WithTimeout(5 * time.Second).Should(BeClosed())
	})
}
