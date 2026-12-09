// SPDX-FileCopyrightText: © 2026 The K2s Authors
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	mathrand "math/rand"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	// markerAnnotation is set by the webhook on a Service whose ClusterIP it
	// defaulted to the Linux subnet because no backend revealed the target OS.
	// The reconciler only ever recreates a Service whose marker verifies.
	markerAnnotation = "clusterip.k2s.io/defaulted-ip"

	// markerKeysAnnotation on the MutatingWebhookConfiguration of the webhook
	// holds the public keys that markers are verified with.
	markerKeysAnnotation = "clusterip.k2s.io/marker-keys"

	// webhookFieldManager is the field manager of every write of the webhook.
	webhookFieldManager = "clusterip-webhook"

	markerVersion       = "v1"
	markerSigningDomain = "k2s.clusterip-webhook.marker.v1\x00"
	markerKeyIDLength   = 11
	maxMarkerLength     = 256
	maxPublishedKeys    = 8
	maxMarkerKeySetSize = 4096

	// markerIssueBinding bounds the distance between the time a marker was
	// issued and the creation of the Service that carries it.
	markerIssueBinding = 60 * time.Second

	// markerReinvocationAge bounds the age of a marker that is kept when the
	// kube-apiserver reinvokes the webhook for a Service it already defaulted.
	markerReinvocationAge = 30 * time.Second

	markerKeysCacheTTL         = 10 * time.Second
	markerKeysReadTimeout      = 2 * time.Second
	markerKeysPublishTimeout   = 15 * time.Second
	markerKeysRefreshInterval  = 60 * time.Second
	markerKeysRetryInterval    = 30 * time.Second
	markerKeysMaxRetryInterval = 5 * time.Minute
)

var errInvalidMarker = errors.New("invalid marker")

// markerSigner holds the Ed25519 key pair of this webhook instance. The private
// key exists only in memory: it is never logged, persisted or exported. Only the
// signing function captures it, because fmt and other reflection based printers
// bypass the methods below for unexported fields and would print a key field.
type markerSigner struct {
	id       string
	pub      ed25519.PublicKey
	signWith func(message []byte) []byte
}

func newMarkerSigner() (*markerSigner, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate marker key: %w", err)
	}
	return markerSignerFromKey(priv), nil
}

// markerSignerFromKey returns the signer that signs with the private key priv.
func markerSignerFromKey(priv ed25519.PrivateKey) *markerSigner {
	pub := priv.Public().(ed25519.PublicKey)
	return &markerSigner{
		id:       markerKeyID(pub),
		pub:      pub,
		signWith: func(message []byte) []byte { return ed25519.Sign(priv, message) },
	}
}

// markerKeyID derives the 11 character ID of a public key.
func markerKeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return base64.RawURLEncoding.EncodeToString(sum[:8])
}

// LogValue keeps the private key out of structured logs.
func (s markerSigner) LogValue() slog.Value {
	return slog.StringValue("markerSigner(" + s.id + ")")
}

// Format keeps the private key out of formatted output.
func (s markerSigner) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "markerSigner(%s)", s.id)
}

// sign returns the marker of a Service that got clusterIP defaulted at issuedAt.
func (s *markerSigner) sign(namespace, name, clusterIP string, selector map[string]string, issuedAt time.Time) (string, error) {
	claims := markerClaims{
		V:         1,
		KeyID:     s.id,
		Namespace: namespace,
		Name:      name,
		ClusterIP: clusterIP,
		IssuedAt:  issuedAt.Unix(),
		Selector:  selector,
	}
	message, err := claims.message()
	if err != nil {
		return "", err
	}
	signature := s.signWith(message)
	return markerVersion + "." + s.id + "." + strconv.FormatInt(claims.IssuedAt, 10) + "." +
		base64.RawURLEncoding.EncodeToString(signature), nil
}

// markerClaims is the signed content of a marker. It binds the marker to the
// identity, the ClusterIP and the selector of exactly one Service.
type markerClaims struct {
	V         int               `json:"v"`
	KeyID     string            `json:"kid"`
	Namespace string            `json:"ns"`
	Name      string            `json:"name"`
	ClusterIP string            `json:"ip"`
	IssuedAt  int64             `json:"iat"`
	Selector  map[string]string `json:"sel"`
}

// message returns the signed bytes of the claims. encoding/json sorts map keys,
// so the encoding is deterministic. Invalid UTF-8 would be replaced during the
// encoding, so it is rejected to keep the encoding injective.
func (c markerClaims) message() ([]byte, error) {
	if c.Namespace == "" || c.Name == "" || c.ClusterIP == "" || len(c.Selector) == 0 || c.IssuedAt <= 0 {
		return nil, fmt.Errorf("%w: incomplete claims", errInvalidMarker)
	}
	valid := utf8.ValidString(c.Namespace) && utf8.ValidString(c.Name) && utf8.ValidString(c.ClusterIP)
	for key, value := range c.Selector {
		valid = valid && utf8.ValidString(key) && utf8.ValidString(value)
	}
	if !valid {
		return nil, fmt.Errorf("%w: claims are not valid UTF-8", errInvalidMarker)
	}
	payload, err := json.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("encode marker claims: %w", err)
	}
	return append([]byte(markerSigningDomain), payload...), nil
}

type parsedMarker struct {
	keyID     string
	issuedAt  int64
	signature []byte
}

// parseMarker strictly parses v1.<keyID>.<issuedAt>.<signature>.
func parseMarker(value string) (parsedMarker, error) {
	if len(value) > maxMarkerLength {
		return parsedMarker{}, fmt.Errorf("%w: too long", errInvalidMarker)
	}
	parts := strings.Split(value, ".")
	if len(parts) != 4 || parts[0] != markerVersion {
		return parsedMarker{}, fmt.Errorf("%w: unknown format", errInvalidMarker)
	}
	if len(parts[1]) != markerKeyIDLength {
		return parsedMarker{}, fmt.Errorf("%w: malformed key ID", errInvalidMarker)
	}
	if _, ok := decodeCanonicalBase64(parts[1], 8); !ok {
		return parsedMarker{}, fmt.Errorf("%w: malformed key ID", errInvalidMarker)
	}
	issuedAt, ok := parseUnixSeconds(parts[2])
	if !ok {
		return parsedMarker{}, fmt.Errorf("%w: malformed issue time", errInvalidMarker)
	}
	signature, ok := decodeCanonicalBase64(parts[3], ed25519.SignatureSize)
	if !ok {
		return parsedMarker{}, fmt.Errorf("%w: malformed signature", errInvalidMarker)
	}
	return parsedMarker{keyID: parts[1], issuedAt: issuedAt, signature: signature}, nil
}

// decodeCanonicalBase64 decodes unpadded base64url of exactly size bytes. Only
// the canonical encoding is accepted: the decoder skips line breaks and
// tolerates non-zero trailing bits, so every value is encoded again and compared.
func decodeCanonicalBase64(value string, size int) ([]byte, bool) {
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(decoded) != size || base64.RawURLEncoding.EncodeToString(decoded) != value {
		return nil, false
	}
	return decoded, true
}

// parseUnixSeconds accepts positive decimal numbers without sign or leading zero.
func parseUnixSeconds(value string) (int64, bool) {
	if value == "" || len(value) > 18 || value[0] == '0' {
		return 0, false
	}
	for _, c := range value {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil || seconds <= 0 {
		return 0, false
	}
	return seconds, true
}

// verifyMarker checks a marker against the persisted identity of a Service and
// returns the time the marker was issued at. keys maps key IDs to the public
// keys that are trusted.
func verifyMarker(value string, keys map[string]ed25519.PublicKey, namespace, name, clusterIP string, selector map[string]string) (time.Time, error) {
	marker, err := parseMarker(value)
	if err != nil {
		return time.Time{}, err
	}
	pub, ok := keys[marker.keyID]
	if !ok {
		return time.Time{}, fmt.Errorf("%w: key %q is not trusted", errInvalidMarker, marker.keyID)
	}
	message, err := markerClaims{
		V:         1,
		KeyID:     marker.keyID,
		Namespace: namespace,
		Name:      name,
		ClusterIP: clusterIP,
		IssuedAt:  marker.issuedAt,
		Selector:  selector,
	}.message()
	if err != nil {
		return time.Time{}, err
	}
	if !ed25519.Verify(pub, message, marker.signature) {
		return time.Time{}, fmt.Errorf("%w: signature does not match the Service", errInvalidMarker)
	}
	return time.Unix(marker.issuedAt, 0), nil
}

// markerKeySet is the value of markerKeysAnnotation; the newest key is last.
type markerKeySet struct {
	V    int              `json:"v"`
	Keys []markerKeyEntry `json:"keys"`
}

type markerKeyEntry struct {
	ID    string `json:"id"`
	Pub   string `json:"pub"`
	Since string `json:"since"`

	key ed25519.PublicKey
}

// parseMarkerKeySet strictly decodes a published key set. An empty value is an
// empty set. Any violation invalidates the whole set, so that no foreign key is
// trusted; of duplicate IDs only the first entry is kept.
func parseMarkerKeySet(value string) ([]markerKeyEntry, error) {
	if value == "" {
		return nil, nil
	}
	if len(value) > maxMarkerKeySetSize {
		return nil, fmt.Errorf("marker key set exceeds %d bytes", maxMarkerKeySetSize)
	}
	decoder := json.NewDecoder(strings.NewReader(value))
	decoder.DisallowUnknownFields()
	var set markerKeySet
	if err := decoder.Decode(&set); err != nil {
		return nil, fmt.Errorf("decode marker key set: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("marker key set has trailing data")
	}
	if set.V != 1 {
		return nil, fmt.Errorf("unsupported marker key set version %d", set.V)
	}
	if len(set.Keys) > maxPublishedKeys {
		return nil, fmt.Errorf("marker key set has more than %d keys", maxPublishedKeys)
	}
	entries := make([]markerKeyEntry, 0, len(set.Keys))
	for _, entry := range set.Keys {
		pub, ok := decodeCanonicalBase64(entry.Pub, ed25519.PublicKeySize)
		if !ok {
			return nil, fmt.Errorf("marker key %q has a malformed public key", entry.ID)
		}
		if entry.ID != markerKeyID(pub) {
			return nil, fmt.Errorf("marker key %q does not match its public key", entry.ID)
		}
		if _, err := time.Parse(time.RFC3339, entry.Since); err != nil {
			return nil, fmt.Errorf("marker key %q has a malformed publication time", entry.ID)
		}
		if containsMarkerKey(entries, entry.ID) {
			continue
		}
		entry.key = pub
		entries = append(entries, entry)
	}
	return entries, nil
}

func formatMarkerKeySet(entries []markerKeyEntry) (string, error) {
	data, err := json.Marshal(markerKeySet{V: 1, Keys: entries})
	if err != nil {
		return "", fmt.Errorf("encode marker key set: %w", err)
	}
	if len(data) > maxMarkerKeySetSize {
		return "", fmt.Errorf("marker key set exceeds %d bytes", maxMarkerKeySetSize)
	}
	return string(data), nil
}

func containsMarkerKey(entries []markerKeyEntry, id string) bool {
	return slices.ContainsFunc(entries, func(entry markerKeyEntry) bool { return entry.ID == id })
}

// markerKeys manages the trust anchor of markers. It publishes the public key
// of this instance on the MutatingWebhookConfiguration, so that markers stay
// verifiable across restarts and rollouts, and provides the verification keys.
// Only principals that can update that MutatingWebhookConfiguration, and can
// therefore already redirect or disable the webhook, can add a key.
type markerKeys struct {
	signer      *markerSigner
	clientset   kubernetes.Interface
	webhookName string
	now         func() time.Time

	cacheTTL         time.Duration
	refreshInterval  time.Duration
	retryInterval    time.Duration
	maxRetryInterval time.Duration

	mu        sync.Mutex
	published bool
	cached    map[string]ed25519.PublicKey
	cachedAt  time.Time

	kick chan struct{}
}

func newMarkerKeys(signer *markerSigner, clientset kubernetes.Interface, webhookName string) *markerKeys {
	return &markerKeys{
		signer:           signer,
		clientset:        clientset,
		webhookName:      webhookName,
		now:              time.Now,
		cacheTTL:         markerKeysCacheTTL,
		refreshInterval:  markerKeysRefreshInterval,
		retryInterval:    markerKeysRetryInterval,
		maxRetryInterval: markerKeysMaxRetryInterval,
		kick:             make(chan struct{}, 1),
	}
}

// canIssue reports whether the own key is known to be published. Markers that
// other instances could not verify are never issued.
func (k *markerKeys) canIssue() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.published
}

func (k *markerKeys) setPublished(published bool) {
	k.mu.Lock()
	wasPublished := k.published
	k.published = published
	k.mu.Unlock()

	if wasPublished && !published {
		slog.Warn("[Marker] Own marker key is no longer published, pausing marker issuance",
			"keyID", k.signer.id, "webhookName", k.webhookName)
		select {
		case k.kick <- struct{}{}:
		default:
		}
	}
}

// publish adds the public key of this instance to the key set on the
// MutatingWebhookConfiguration and prunes the set to the newest keys. Only that
// annotation is changed and the update is guarded by the resourceVersion that
// was read, so concurrent changes, e.g. of the caBundle, are never overwritten.
func (k *markerKeys) publish(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, markerKeysPublishTimeout)
	defer cancel()

	configs := k.clientset.AdmissionregistrationV1().MutatingWebhookConfigurations()
	for attempt := range maxConflictRetries {
		config, err := configs.Get(ctx, k.webhookName, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("get MutatingWebhookConfiguration %q: %w", k.webhookName, err)
		}

		entries, err := parseMarkerKeySet(config.Annotations[markerKeysAnnotation])
		if err != nil {
			slog.Warn("[Marker] Replacing invalid marker key set", "error", err, "webhookName", k.webhookName)
			entries = nil
		}
		if containsMarkerKey(entries, k.signer.id) {
			k.setPublished(true)
			return nil
		}

		entries = append(entries, markerKeyEntry{
			ID:    k.signer.id,
			Pub:   base64.RawURLEncoding.EncodeToString(k.signer.pub),
			Since: k.now().UTC().Format(time.RFC3339),
		})
		if len(entries) > maxPublishedKeys {
			entries = entries[len(entries)-maxPublishedKeys:]
		}
		value, err := formatMarkerKeySet(entries)
		if err != nil {
			return err
		}
		if config.Annotations == nil {
			config.Annotations = map[string]string{}
		}
		config.Annotations[markerKeysAnnotation] = value

		_, err = configs.Update(ctx, config, metav1.UpdateOptions{FieldManager: webhookFieldManager})
		if err == nil {
			slog.Info("[Marker] Published marker key", "keyID", k.signer.id, "webhookName", k.webhookName, "keys", len(entries))
			k.setPublished(true)
			return nil
		}
		if !k8serrors.IsConflict(err) {
			return fmt.Errorf("update MutatingWebhookConfiguration %q: %w", k.webhookName, err)
		}

		slog.Info("[Marker] Conflict publishing marker key, retrying", "attempt", attempt+1)
		backoff := time.Duration(attempt+1)*100*time.Millisecond + time.Duration(mathrand.Int63n(50))*time.Millisecond
		select {
		case <-ctx.Done():
			return fmt.Errorf("update MutatingWebhookConfiguration %q: %w", k.webhookName, ctx.Err())
		case <-time.After(backoff):
		}
	}

	return fmt.Errorf("update MutatingWebhookConfiguration %q: exceeded %d conflict retries", k.webhookName, maxConflictRetries)
}

// readKeys returns the keys of a valid published key set plus the own key and
// records whether the own key is published. On error only the own key is
// returned.
func (k *markerKeys) readKeys(ctx context.Context) (map[string]ed25519.PublicKey, error) {
	own := map[string]ed25519.PublicKey{k.signer.id: k.signer.pub}

	config, err := k.clientset.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(ctx, k.webhookName, metav1.GetOptions{})
	if err != nil {
		return own, fmt.Errorf("get MutatingWebhookConfiguration %q: %w", k.webhookName, err)
	}
	entries, err := parseMarkerKeySet(config.Annotations[markerKeysAnnotation])
	if err != nil {
		k.setPublished(false)
		return own, fmt.Errorf("invalid marker key set: %w", err)
	}

	keys := make(map[string]ed25519.PublicKey, len(entries)+1)
	for _, entry := range entries {
		keys[entry.ID] = entry.key
	}
	// The own key is set last, so that no published entry can replace it.
	keys[k.signer.id] = k.signer.pub
	k.setPublished(containsMarkerKey(entries, k.signer.id))
	return keys, nil
}

// verificationKeys reads the published keys; the reconciler calls it once per
// pass. If the key set cannot be read, only the own key is trusted.
func (k *markerKeys) verificationKeys(ctx context.Context) map[string]ed25519.PublicKey {
	keys, err := k.readKeys(ctx)
	if err != nil {
		slog.Warn("[Marker] Failed to read the published marker keys, trusting the own key only", "error", err)
		return keys
	}
	k.storeCache(keys)
	return keys
}

// admissionKeys returns the verification keys for the admission path, reading
// them at most every cacheTTL. Failed reads are not cached.
func (k *markerKeys) admissionKeys(ctx context.Context) map[string]ed25519.PublicKey {
	k.mu.Lock()
	age := k.now().Sub(k.cachedAt)
	if k.cached != nil && age >= 0 && age < k.cacheTTL {
		keys := maps.Clone(k.cached)
		k.mu.Unlock()
		return keys
	}
	k.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, markerKeysReadTimeout)
	defer cancel()
	return k.verificationKeys(ctx)
}

func (k *markerKeys) storeCache(keys map[string]ed25519.PublicKey) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.cached = maps.Clone(keys)
	k.cachedAt = k.now()
}

// run keeps the own key published until ctx is cancelled: it refreshes the key
// set while the key is published and retries the publication with backoff
// while it is not.
func (k *markerKeys) run(ctx context.Context) {
	retry := k.retryInterval
	for {
		wait := k.refreshInterval
		if !k.canIssue() {
			wait = retry
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-k.kick:
		case <-timer.C:
		}
		timer.Stop()

		if k.canIssue() {
			readCtx, cancel := context.WithTimeout(ctx, markerKeysReadTimeout)
			k.verificationKeys(readCtx)
			cancel()
			if k.canIssue() {
				retry = k.retryInterval
				continue
			}
		}

		select {
		case <-k.kick:
		default:
		}
		if err := k.publish(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			retry = min(2*retry, k.maxRetryInterval)
			slog.Warn("[Marker] Failed to publish marker key, marker issuance stays disabled",
				"error", err, "keyID", k.signer.id, "retryIn", retry.String())
			continue
		}
		retry = k.retryInterval
	}
}
