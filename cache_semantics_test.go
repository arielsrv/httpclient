package httpclient_test

// Regression tests for HTTP caching semantics (RFC 9111) that a passing round
// trip alone does not prove: which variant is served, what counts as a full
// response, and how long an entry really stays fresh.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arielsrv/httpclient"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCache_HonorsVaryOnCustomHeaders verifies that a response the origin marks
// as varying on a header outside the default key (here a tenant header) is not
// served to a request carrying a different value for it.
func TestCache_HonorsVaryOnCustomHeaders(t *testing.T) {
	t.Parallel()
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Cache-Control", "max-age=60")
		w.Header().Set("Vary", "X-Tenant")
		w.Header().Set("Content-Type", "application/json")
		user := testUser{ID: 1, Name: "tenant-" + r.Header.Get("X-Tenant")}
		if err := json.NewEncoder(w).Encode(user); err != nil {
			panic(err)
		}
	}))
	defer server.Close()

	client := cachingClient(t)
	ctx := context.Background()
	tenant := func(name string) http.Header { return http.Header{"X-Tenant": {name}} }

	first, err := client.Get[testUser](ctx, server.URL, tenant("a"))
	require.NoError(t, err)
	require.Equal(t, "tenant-a", first.Data().Name)

	other, err := client.Get[testUser](ctx, server.URL, tenant("b"))
	require.NoError(t, err)
	assert.Equal(t, "tenant-b", other.Data().Name, "tenant b must not get tenant a's response")
	assert.Equal(t, int64(2), hits.Load())

	again, err := client.Get[testUser](ctx, server.URL, tenant("b"))
	require.NoError(t, err)
	assert.Equal(t, "tenant-b", again.Data().Name)
	assert.Equal(t, int64(2), hits.Load(), "the same variant is still served from cache")
}

// TestCache_PartialContentIsNotCached verifies a 206 answer to a Range request is
// never handed to a later request for the whole resource.
func TestCache_PartialContentIsNotCached(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=60")
		if r.Header.Get("Range") != "" {
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("PART"))
			return
		}
		_, _ = w.Write([]byte("FULL-BODY"))
	}))
	defer server.Close()

	client := cachingClient(t)
	ctx := context.Background()

	partial, err := client.Get[[]byte](ctx, server.URL,
		httpclient.AcceptBinary(), http.Header{"Range": {"bytes=0-3"}})
	require.NoError(t, err)
	require.Equal(t, http.StatusPartialContent, partial.StatusCode())

	full, err := client.Get[[]byte](ctx, server.URL, httpclient.AcceptBinary())
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, full.StatusCode())
	assert.Equal(t, "FULL-BODY", string(full.Data()))
}

// TestCache_NotModifiedCanRevokeFreshness verifies that when the origin answers
// a revalidation with a 304 that forbids reuse, the entry does not regain its
// old lifetime: the next request goes back to the origin.
func TestCache_NotModifiedCanRevokeFreshness(t *testing.T) {
	t.Parallel()
	for _, directive := range []string{"no-store", "max-age=0"} {
		t.Run(directive, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int64
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					w.Header().Set("ETag", `"v1"`)
					if r.Header.Get("If-None-Match") == `"v1"` {
						w.Header().Set("Cache-Control", directive)
						w.WriteHeader(http.StatusNotModified)
						return
					}
					w.Header().Set("Cache-Control", "max-age=1")
					w.Header().Set("Content-Type", "application/json")
					if err := json.NewEncoder(w).Encode(testUser{ID: 4, Name: "Rita"}); err != nil {
						panic(err)
					}
				}),
			)
			defer server.Close()

			client := cachingClient(t)
			ctx := context.Background()

			_, err := client.Get[testUser](ctx, server.URL)
			require.NoError(t, err)
			time.Sleep(1100 * time.Millisecond)

			revalidated, err := client.Get[testUser](ctx, server.URL)
			require.NoError(t, err)
			require.Equal(
				t,
				"Rita",
				revalidated.Data().Name,
				"the 304 still yields the stored body",
			)
			require.Equal(t, int64(2), requests.Load())

			_, err = client.Get[testUser](ctx, server.URL)
			require.NoError(t, err)
			assert.Equal(t, int64(3), requests.Load(),
				"a 304 carrying %s must not make the entry fresh again", directive)
		})
	}
}

// TestCache_AgeShortensFreshness verifies the Age an upstream cache reports is
// subtracted from the lifetime: a response as old as its max-age is stale on
// arrival, and a partly aged one expires early.
func TestCache_AgeShortensFreshness(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		age      int
		wantHits int64
	}{
		{name: "younger than max-age is cached", age: 10, wantHits: 1},
		{name: "as old as max-age is stale on arrival", age: 60, wantHits: 2},
		{name: "older than max-age is stale on arrival", age: 120, wantHits: 2},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var hits atomic.Int64
			server := countingServer(&hits, testUser{ID: 5, Name: "Abe"}, map[string]string{
				"Cache-Control": "max-age=60",
				"Age":           strconv.Itoa(tc.age),
			})
			defer server.Close()

			client := cachingClient(t)
			for range 2 {
				_, err := client.Get[testUser](context.Background(), server.URL)
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantHits, hits.Load())
		})
	}
}

// TestMemcachedClientCache_LongLifetimes verifies lifetimes beyond Memcached's
// 30-day relative-expiration limit still produce cache hits instead of entries
// that expire on arrival.
func TestMemcachedClientCache_LongLifetimes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping container-backed test in short mode")
	}
	t.Parallel()
	ctx := context.Background()
	host, port := startMemcached(ctx, t)

	cache := httpclient.NewMemcachedClientCache(httpclient.MemcachedConfig{Host: host, Port: port})
	t.Cleanup(func() { require.NoError(t, cache.Close()) })

	require.NoError(t, cache.Set(ctx, "one-year", []byte("kept"), 365*24*time.Hour))
	value, found, err := cache.Get(ctx, "one-year")
	require.NoError(t, err)
	require.True(t, found, "a one-year TTL must not expire immediately")
	assert.Equal(t, "kept", string(value))

	var hits atomic.Int64
	server := countingServer(&hits, testUser{ID: 6, Name: "Ivy"}, map[string]string{
		"Cache-Control": "max-age=31536000",
	})
	defer server.Close()

	client := httpclient.NewHTTPClient(httpclient.WithCache(cache, 2))
	defer client.Close()
	for range 2 {
		_, getErr := client.Get[testUser](ctx, server.URL)
		require.NoError(t, getErr)
	}
	assert.Equal(t, int64(1), hits.Load(), "a one-year max-age must be served from cache")
}
