package security

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	utiltest "github.com/hanzoai/cd/util/test"
)

func Test_UnverifiedHasAudClaim(t *testing.T) {
	t.Parallel()

	tokenForAud := func(t *testing.T, aud jwt.ClaimStrings) string {
		t.Helper()
		claims := jwt.RegisteredClaims{Audience: aud, Subject: "admin", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour * 24))}
		tokenString, err := utiltest.SignIDToken(claims)
		require.NoError(t, err)
		return tokenString
	}

	testCases := []struct {
		name           string
		aud            jwt.ClaimStrings
		expectedHasAud bool
	}{
		{
			name:           "no audience",
			aud:            jwt.ClaimStrings{},
			expectedHasAud: false,
		},
		{
			name:           "one empty audience",
			aud:            jwt.ClaimStrings{""},
			expectedHasAud: true,
		},
		{
			name:           "one non-empty audience",
			aud:            jwt.ClaimStrings{"test"},
			expectedHasAud: true,
		},
	}

	for _, testCase := range testCases {
		testCaseCopy := testCase
		t.Run(testCaseCopy.name, func(t *testing.T) {
			t.Parallel()
			out, err := UnverifiedHasAudClaim(tokenForAud(t, testCaseCopy.aud))
			require.NoError(t, err)
			assert.Equal(t, testCaseCopy.expectedHasAud, out)
		})
	}
}
