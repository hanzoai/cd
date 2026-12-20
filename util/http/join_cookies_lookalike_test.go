package http

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lookalikes are spaces and separators a Unicode-aware trim would strip; the cookie parser trims only ASCII
// space and tab, so a sibling-set cookie named with one of them in front is a different, invalid name.
var lookalikes = []string{"\u0085", "\u00a0", "\u2000", "\u3000", "\u205f", "\u1680", "\u2028"}

func cookiesOf(t *testing.T, jar string) []*http.Cookie {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Cookie", jar)
	return req.Cookies()
}

func TestJoinCookiesIgnoresALookalikeOfTheName(t *testing.T) {
	for _, fake := range lookalikes {
		_, err := JoinCookies("cd.token", cookiesOf(t, fake+"cd.token=evil"))
		require.Error(t, err, "%q alone reads as no cookie", fake)

		got, err := JoinCookies("cd.token", cookiesOf(t, "cd.token=real; "+fake+"cd.token=evil"))
		require.NoError(t, err)
		assert.Equal(t, "real", got, "%q after the real cookie", fake)

		got, err = JoinCookies("cd.token", cookiesOf(t, fake+"cd.token=evil; cd.token=real"))
		require.NoError(t, err)
		assert.Equal(t, "real", got, "%q before the real cookie", fake)
	}
}

func TestJoinCookiesDoesNotSpliceALookalikePiece(t *testing.T) {
	for _, fake := range lookalikes {
		got, err := JoinCookies("cd.token", cookiesOf(t, "cd.token=3:AAA; cd.token-1=BBB; "+fake+"cd.token-2=evil"))
		require.NoError(t, err)
		assert.Equal(t, "AAABBB", got, "%q piece", fake)
	}
}

func TestJoinCookiesTrimsASCIISpaceAndTab(t *testing.T) {
	got, err := JoinCookies("cd.token", cookiesOf(t, "x=1;  cd.token=real\t; y=2"))
	require.NoError(t, err)
	assert.Equal(t, "real", got)
}
