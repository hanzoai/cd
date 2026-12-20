package session

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hanzo.ai/authz"

	"github.com/hanzoai/cd/common"
	httputil "github.com/hanzoai/cd/util/http"
)

// bigToken is an ML-DSA-65 signed id token of at least size bytes: the 3309-byte signature alone is 4412
// base64url characters, so a token IAM issues does not fit one cookie.
func bigToken(t *testing.T, size int) string {
	t.Helper()
	sk, err := authz.GenerateKey()
	require.NoError(t, err)
	sign := func(pad int) string {
		tok := jwt.NewWithClaims(authz.SigningMethodMLDSA65, jwt.MapClaims{
			"iss": "https://hanzo.id", "sub": "u-7", "aud": "cd", "exp": 4102444800, "pad": strings.Repeat("x", pad),
		})
		tok.Header["kid"] = "k1"
		s, err := tok.SignedString(sk)
		require.NoError(t, err)
		return s
	}
	pad := 0
	token := sign(pad)
	for len(token) < size {
		pad += (size-len(token))*3/4 + 4
		token = sign(pad)
	}
	return token
}

type recordingVerifier struct{ got string }

func (v *recordingVerifier) VerifyToken(_ context.Context, token string) (jwt.Claims, string, error) {
	v.got = token
	return jwt.MapClaims{"sub": "u-7"}, "", nil
}

// A token of about 5300 bytes goes out through the real writer as cookies each under the 4096 bytes a browser
// stores, comes back as the Cookie header a browser sends, and is read whole by the real reader.
func TestAnMLDSA65TokenSurvivesTheAuthCookie(t *testing.T) {
	token := bigToken(t, 5300)
	require.GreaterOrEqual(t, len(token), 5300)

	for _, baseHRef := range []string{"", "/cd"} {
		w := httptest.NewRecorder()
		require.NoError(t, httputil.SetTokenCookie(token, baseHRef, true, w))
		res := w.Result()
		setCookies := res.Header.Values("Set-Cookie")
		require.Len(t, setCookies, 2)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/applications", http.NoBody)
		for i, line := range setCookies {
			assert.Less(t, len(line), 4096, "Set-Cookie %d, name, value and attributes", i)
			c := res.Cookies()[i]
			assert.Less(t, len(c.Name)+1+len(c.Value), 4096, "cookie %d, name and value", i)
			t.Logf("baseHRef %q: Set-Cookie %d is %d bytes, name+value %d bytes", baseHRef, i, len(line), len(c.Name)+1+len(c.Value))
			req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
		}

		joined, err := httputil.JoinCookies(common.AuthCookieName, req.Cookies())
		require.NoError(t, err)
		assert.Equal(t, token, joined)

		verifier := &recordingVerifier{}
		rec := httptest.NewRecorder()
		next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		WithAuthMiddleware(false, false, nil, verifier, next).ServeHTTP(rec, req)
		assert.Equal(t, http.StatusNoContent, rec.Code)
		assert.Equal(t, token, verifier.got, "the middleware hands the verifier the whole token")
	}
}
