package oidc

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hanzo.ai/authz"
)

var b64 = base64.RawURLEncoding

// iamServer is an OIDC issuer publishing a mutable JWKS.
type iamServer struct {
	*httptest.Server
	mu   sync.Mutex
	keys []any
}

func newIAMServer(t *testing.T, keys ...any) *iamServer {
	t.Helper()
	s := &iamServer{keys: keys}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_, _ = fmt.Fprintf(w, `{"issuer":%q,"authorization_endpoint":%q,"token_endpoint":%q,"jwks_uri":%q,"response_types_supported":["code"],"subject_types_supported":["public"],"id_token_signing_alg_values_supported":["ML-DSA-65"]}`,
				s.URL, s.URL+"/auth", s.URL+"/token", s.URL+"/keys")
		case "/keys":
			s.mu.Lock()
			defer s.mu.Unlock()
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"keys": s.keys}))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *iamServer) publish(keys ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys = append(s.keys, keys...)
}

func (s *iamServer) provider() *providerImpl {
	return NewOIDCProvider(s.URL, s.Client()).(*providerImpl)
}

func newMLDSAKey(t *testing.T) *mldsa.PrivateKey {
	t.Helper()
	sk, err := authz.GenerateKey()
	require.NoError(t, err)
	return sk
}

func idClaims(issuer string) jwt.MapClaims {
	return jwt.MapClaims{
		"iss": issuer, "sub": "alice", "aud": "hanzo-cd",
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	}
}

func signMLDSA(t *testing.T, sk *mldsa.PrivateKey, kid string, claims jwt.Claims) string {
	t.Helper()
	tok := jwt.NewWithClaims(authz.SigningMethodMLDSA65, claims)
	tok.Header["kid"] = kid
	s, err := tok.SignedString(sk)
	require.NoError(t, err)
	return s
}

func forgedToken(t *testing.T, header map[string]any, claims jwt.MapClaims, sig []byte) string {
	t.Helper()
	h, err := json.Marshal(header)
	require.NoError(t, err)
	c, err := json.Marshal(claims)
	require.NoError(t, err)
	return b64.EncodeToString(h) + "." + b64.EncodeToString(c) + "." + b64.EncodeToString(sig)
}

func TestVerifyMLDSA65ThroughPublishedAKPKey(t *testing.T) {
	sk, other := newMLDSAKey(t), newMLDSAKey(t)
	srv := newIAMServer(t, authz.PublicJWK("pq1", sk.PublicKey()), authz.PublicJWK("pq2", other.PublicKey()))
	p := srv.provider()
	verify := func(token string) error {
		_, err := p.verify(context.Background(), "hanzo-cd", token, false)
		return err
	}

	require.NoError(t, verify(signMLDSA(t, sk, "pq1", idClaims(srv.URL))))

	t.Run("a signature by another key under the kid is refused", func(t *testing.T) {
		assert.Error(t, verify(signMLDSA(t, other, "pq1", idClaims(srv.URL))))
	})

	t.Run("a tampered payload is refused", func(t *testing.T) {
		parts := strings.Split(signMLDSA(t, sk, "pq1", idClaims(srv.URL)), ".")
		forged := idClaims(srv.URL)
		forged["sub"] = "root"
		body, err := json.Marshal(forged)
		require.NoError(t, err)
		assert.Error(t, verify(parts[0]+"."+b64.EncodeToString(body)+"."+parts[2]))
	})

	t.Run("a signature of the wrong length is refused", func(t *testing.T) {
		parts := strings.Split(signMLDSA(t, sk, "pq1", idClaims(srv.URL)), ".")
		sig, err := b64.DecodeString(parts[2])
		require.NoError(t, err)
		require.Len(t, sig, mldsa.MLDSA65SignatureSize)
		assert.Error(t, verify(parts[0]+"."+parts[1]+"."+b64.EncodeToString(sig[:len(sig)-1])))
		assert.Error(t, verify(parts[0]+"."+parts[1]+"."+b64.EncodeToString(append(append([]byte{}, sig...), 0))))
	})

	t.Run("a signature made under a context is refused", func(t *testing.T) {
		parts := strings.Split(signMLDSA(t, sk, "pq1", idClaims(srv.URL)), ".")
		sig, err := sk.Sign(nil, []byte(parts[0]+"."+parts[1]), &mldsa.Options{Context: "x"})
		require.NoError(t, err)
		assert.Error(t, verify(parts[0]+"."+parts[1]+"."+b64.EncodeToString(sig)))
	})

	t.Run("the retired MLDSA65 name, none, HS256 and a missing kid are refused", func(t *testing.T) {
		sig := make([]byte, mldsa.MLDSA65SignatureSize)
		for _, alg := range []string{"MLDSA65", "none", "HS256"} {
			assert.Error(t, verify(forgedToken(t, map[string]any{"alg": alg, "kid": "pq1", "typ": "JWT"}, idClaims(srv.URL), sig)), alg)
		}
		nokid := jwt.NewWithClaims(authz.SigningMethodMLDSA65, idClaims(srv.URL))
		s, err := nokid.SignedString(sk)
		require.NoError(t, err)
		assert.Error(t, verify(s))
	})

	t.Run("a token from another issuer is refused", func(t *testing.T) {
		assert.Error(t, verify(signMLDSA(t, sk, "pq1", idClaims("https://elsewhere.example"))))
	})

	t.Run("a key published after the first fetch is found by its kid", func(t *testing.T) {
		late := newMLDSAKey(t)
		srv.publish(authz.PublicJWK("late", late.PublicKey()))
		p.keys.tried = time.Time{}
		require.NoError(t, verify(signMLDSA(t, late, "late", idClaims(srv.URL))))
	})
}

func TestUnusableAKPEntriesDoNotDenyTheSet(t *testing.T) {
	sk := newMLDSAKey(t)
	pub := b64.EncodeToString(sk.PublicKey().Bytes())
	srv := newIAMServer(t,
		map[string]any{"kty": "AKP", "alg": "ML-DSA-65", "kid": "short", "pub": b64.EncodeToString([]byte("raw"))},
		map[string]any{"kty": "AKP", "alg": "ML-DSA-44", "kid": "wrong-alg", "pub": pub},
		map[string]any{"kty": "AKP", "kid": "no-alg", "pub": pub},
		map[string]any{"kty": "MLDSA", "alg": "ML-DSA-65", "kid": "retired-wrong-alg", "x": pub},
		authz.PublicJWK("good", sk.PublicKey()),
	)
	p := srv.provider()

	_, err := p.verify(context.Background(), "hanzo-cd", signMLDSA(t, sk, "good", idClaims(srv.URL)), false)
	require.NoError(t, err)
	for _, kid := range []string{"short", "wrong-alg", "no-alg", "retired-wrong-alg"} {
		_, err := p.verify(context.Background(), "hanzo-cd", signMLDSA(t, sk, kid, idClaims(srv.URL)), false)
		assert.Error(t, err, kid)
	}
}

func TestClassicalTokensBesideAKPKey(t *testing.T) {
	sk := newMLDSAKey(t)
	rk, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	srv := newIAMServer(t,
		map[string]any{"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "rs1", "n": b64.EncodeToString(rk.N.Bytes()), "e": "AQAB"},
		authz.PublicJWK("pq1", sk.PublicKey()),
	)
	p := srv.provider()

	rs := jwt.NewWithClaims(jwt.SigningMethodRS256, idClaims(srv.URL))
	rs.Header["kid"] = "rs1"
	signed, err := rs.SignedString(rk)
	require.NoError(t, err)

	_, err = p.verify(context.Background(), "hanzo-cd", signed, false)
	require.NoError(t, err)
	_, err = p.verify(context.Background(), "hanzo-cd", signMLDSA(t, sk, "pq1", idClaims(srv.URL)), false)
	require.NoError(t, err)

	confused := jwt.NewWithClaims(jwt.SigningMethodRS256, idClaims(srv.URL))
	confused.Header["kid"] = "pq1"
	cs, err := confused.SignedString(rk)
	require.NoError(t, err)
	_, err = p.verify(context.Background(), "hanzo-cd", cs, false)
	assert.Error(t, err)
}
