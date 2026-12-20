package oidc

import (
	"context"
	"crypto"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	"hanzo.ai/authz"
	"hanzo.ai/authz/edge"
)

const (
	// keyTTL is how long a fetched JWKS is served before it is fetched again.
	keyTTL = 15 * time.Minute
	// keyRefreshFloor is the least time between two fetches of the JWKS, whether the first succeeded or not: a
	// token naming an unknown kid, or an issuer that is down, is asked about once per floor, not once per request.
	keyRefreshFloor = 10 * time.Second
	// keyMaxStale is the oldest a held set may be and still be served after the issuer stops answering: four
	// TTLs, never under an hour (a token lives an hour). Past it the set holds nothing, so a key the issuer
	// removed does not verify for as long as the issuer stays down.
	keyMaxStale = max(4*keyTTL, time.Hour)
	// maxJWKSBytes caps the JWKS document read from the issuer.
	maxJWKSBytes = 1 << 20
)

// signingAlgs are the JOSE algs a provider's tokens may carry: ML-DSA-65, the signature Hanzo IAM issues, and
// the classical algorithms of tokens signed before issuance moved to it.
var signingAlgs = []string{authz.AlgMLDSA65, "RS256", "RS512", "ES256", "ES384", "ES512"}

// keySet is the go-oidc KeySet of one issuer: it holds the keys the issuer publishes at its jwks_uri and
// checks a token's signature, kid, algorithm and issuer with hanzo.ai/authz.
type keySet struct {
	url    string
	issuer string
	client *http.Client

	mu      sync.Mutex
	byKid   map[string][]crypto.PublicKey
	fetched time.Time
	tried   time.Time
}

func newKeySet(url, issuer string, client *http.Client) *keySet {
	return &keySet{url: url, issuer: issuer, client: client}
}

// VerifySignature implements go-oidc's KeySet. It returns the payload of a token signed by a key the issuer
// publishes under the token's kid.
func (k *keySet) VerifySignature(ctx context.Context, raw string) ([]byte, error) {
	// Classical tokens are still read until IAM issues ML-DSA-65 everywhere (step b2); stage 2 deletes the option.
	if _, err := authz.Verify(raw, func(kid string) []crypto.PublicKey { return k.resolve(ctx, kid) }, []string{k.issuer}, authz.WithLegacyClassicalCrypto()); err != nil {
		return nil, err
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, errors.New("token is not a compact JWS")
	}
	return base64.RawURLEncoding.DecodeString(parts[1])
}

// resolve returns the published keys for kid. A kid that is not held, or a set past keyTTL, fetches the set
// again, at most once per keyRefreshFloor and one fetch at a time (a concurrent caller waits for it). A failed
// fetch keeps serving the set already held until it is older than keyMaxStale.
func (k *keySet) resolve(ctx context.Context, kid string) []crypto.PublicKey {
	k.mu.Lock()
	defer k.mu.Unlock()
	if found := k.byKid[kid]; len(found) > 0 && time.Since(k.fetched) < keyTTL {
		return found
	}
	if time.Since(k.tried) >= keyRefreshFloor {
		k.tried = time.Now()
		set, err := k.fetch(ctx)
		if err != nil {
			log.Warnf("failed to fetch OIDC signing keys from %s: %v", k.url, err)
		} else {
			k.byKid, k.fetched = set, time.Now()
		}
	}
	if k.byKid == nil || time.Since(k.fetched) >= keyMaxStale {
		return nil
	}
	return k.byKid[kid]
}

func (k *keySet) fetch(ctx context.Context) (map[string][]crypto.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := k.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKSBytes))
	if err != nil {
		return nil, err
	}
	return edge.ParseJWKS(body)
}
