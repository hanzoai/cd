package oidc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hanzo.ai/authz"
)

// jwksServer publishes a mutable key set, counts fetches and can be made to fail.
type jwksServer struct {
	*httptest.Server
	hits atomic.Int32
	mu   sync.Mutex
	keys []any
	down bool
}

func newJWKSServer(t *testing.T, keys ...any) *jwksServer {
	t.Helper()
	s := &jwksServer{keys: keys}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": s.keys})
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *jwksServer) set(down bool, keys ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = down
	if keys != nil {
		s.keys = keys
	}
}

func TestKeySetUnknownKidRefetchesAtMostOncePerFloor(t *testing.T) {
	first, late := newMLDSAKey(t), newMLDSAKey(t)
	srv := newJWKSServer(t, authz.PublicJWK("first", first.PublicKey()))
	ks := newKeySet(srv.URL, "https://issuer.example", srv.Client())
	ctx := context.Background()

	require.Len(t, ks.resolve(ctx, "first"), 1)
	require.EqualValues(t, 1, srv.hits.Load())

	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.Empty(t, ks.resolve(ctx, "nobody"))
		}()
	}
	wg.Wait()
	assert.EqualValues(t, 1, srv.hits.Load(), "unknown kids inside the floor must not fetch")

	srv.set(false, authz.PublicJWK("first", first.PublicKey()), authz.PublicJWK("late", late.PublicKey()))
	assert.Empty(t, ks.resolve(ctx, "late"), "a kid published inside the floor is found after it")
	ks.mu.Lock()
	ks.tried = time.Now().Add(-keyRefreshFloor)
	ks.mu.Unlock()
	assert.Len(t, ks.resolve(ctx, "late"), 1)
	assert.EqualValues(t, 2, srv.hits.Load())
}

func TestKeySetFailedFetchStartsTheFloorToo(t *testing.T) {
	srv := newJWKSServer(t)
	srv.set(true)
	ks := newKeySet(srv.URL, "https://issuer.example", srv.Client())
	for range 20 {
		assert.Empty(t, ks.resolve(context.Background(), "k"))
	}
	assert.EqualValues(t, 1, srv.hits.Load())
}

func TestKeySetOlderThanTheBoundIsNotServed(t *testing.T) {
	sk := newMLDSAKey(t)
	srv := newJWKSServer(t, authz.PublicJWK("k", sk.PublicKey()))
	ks := newKeySet(srv.URL, "https://issuer.example", srv.Client())
	ctx := context.Background()
	require.Len(t, ks.resolve(ctx, "k"), 1)

	srv.set(true) // the issuer stops answering and the key it held is gone from the set
	age := func(d time.Duration) {
		ks.mu.Lock()
		ks.fetched = time.Now().Add(-d)
		ks.tried = time.Time{}
		ks.mu.Unlock()
	}

	age(2 * keyTTL)
	assert.Len(t, ks.resolve(ctx, "k"), 1, "past the TTL but inside the bound the held set is served")

	age(keyMaxStale + time.Second)
	assert.Empty(t, ks.resolve(ctx, "k"), "a set older than the bound is refused")

	srv.set(false, authz.PublicJWK("k", sk.PublicKey()))
	age(keyMaxStale + time.Second)
	assert.Len(t, ks.resolve(ctx, "k"), 1, "a successful fetch serves again")
}

func TestKeySetBoundIsFourTTLsAndAtLeastAnHour(t *testing.T) {
	assert.Equal(t, time.Hour, keyMaxStale)
	assert.GreaterOrEqual(t, keyMaxStale, 4*keyTTL)
}
