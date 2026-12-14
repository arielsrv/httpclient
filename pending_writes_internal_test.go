package httpclient

import (
	"bytes"
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gatedCache blocks each Set until the gate registered for its value is opened,
// so a test can decide the order in which queued writes finish.
type gatedCache struct {
	gates map[string]chan struct{}
}

func (r gatedCache) Set(_ context.Context, _ string, value []byte, _ ...time.Duration) error {
	for marker, gate := range r.gates {
		if bytes.Contains(value, []byte(marker)) {
			<-gate
		}
	}
	return nil
}

func (gatedCache) Get(context.Context, string) ([]byte, bool, error) {
	return nil, false, nil
}

// marked builds an entry the gated cache recognizes. Headers serialize as plain
// JSON strings, unlike the base64-encoded body.
func marked(marker string) cachedResponse {
	return cachedResponse{Headers: http.Header{"X-Marker": {marker}}}
}

// TestCacheAsync_EarlierWriteDoesNotUnregisterLaterOne covers two queued writes
// to the same key: when the first lands, the second must still be registered, or
// a read issued meanwhile would skip waiting for it.
func TestCacheAsync_EarlierWriteDoesNotUnregisterLaterOne(t *testing.T) {
	t.Parallel()
	first, second := make(chan struct{}), make(chan struct{})
	cache := gatedCache{gates: map[string]chan struct{}{"write-one": first, "write-two": second}}

	client := NewHTTPClient(WithCache(cache, 2))
	t.Cleanup(client.Close)
	// Registered after Close so it runs first: an aborted test must not leave a
	// write blocked and Close waiting on it forever.
	t.Cleanup(func() {
		for _, gate := range []chan struct{}{first, second} {
			select {
			case <-gate:
			default:
				close(gate)
			}
		}
	})
	ctx := context.Background()
	const key = "same-key"

	client.cacheAsync(ctx, key, marked("write-one"), time.Minute)
	value, found := client.pendingWrites.Load(key)
	require.True(t, found)
	firstDone, ok := value.(chan struct{})
	require.True(t, ok)

	client.cacheAsync(ctx, key, marked("write-two"), time.Minute)

	close(first)
	<-firstDone // the first write has landed and run its cleanup

	_, stillPending := client.pendingWrites.Load(key)
	assert.True(t, stillPending, "the second write is still in flight and must stay registered")
}
