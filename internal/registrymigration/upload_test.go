package registrymigration

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Hinkolas/skali/internal/registrys3"
)

// Consume the entire signed body before failing the first PUT. The SDK
// must replay the same bytes without advancing or rehashing the tar entry.
func TestMigrationReplaysSinglePut(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	payload := bytes.Repeat([]byte("x"), 7_300_498)
	sum, err := digest(bytes.NewReader(payload))
	require.NoError(t, err)
	var puts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			got, err := digest(httputil.NewChunkedReader(r.Body))
			if !assert.NoError(t, err) || !assert.Equal(t, sum, got) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if puts.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprint(w, "<Error><Code>SlowDown</Code></Error>")
				return
			}
			w.Header().Set("ETag", "\"uploaded\"")
		case http.MethodGet:
			w.Header().Set("ETag", "\"uploaded\"")
			w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
			w.Write(payload)
		default:
			t.Errorf("unexpected method %s", r.Method)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	client, err := registrys3.OpenWithTransport(strings.TrimPrefix(server.URL, "http://"), "registry-test", "example", server.Client().Transport)
	require.NoError(t, err)
	inv := inventory{hashes: map[string]string{}}
	key := tree + "blobs/sha256/" + sum[7:9] + "/" + sum[7:] + "/data"
	size := int64(len(payload))
	guard := capacityGuard{destination: bucket{client, "migrations/test/"}, remaining: size, last: time.Now()}
	err = inv.copyFile(ctx, &guard, nil, key, bytes.NewReader(payload), size)
	require.NoError(t, err)
	require.EqualValues(t, 2, puts.Load())
	require.Equal(t, sum, inv.hashes[key])
	require.Equal(t, size, inv.bytes)
	require.Equal(t, size, guard.written)
	require.Zero(t, guard.remaining)
}

func TestMigrationRejectsShortOrCanceledPutBeforeSending(t *testing.T) {
	var dst bucket
	err := dst.put(t.Context(), "data", strings.NewReader("abc"), 4)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	src := strings.NewReader("abc")
	require.ErrorIs(t, dst.put(ctx, "data", src, 3), context.Canceled)
	require.Equal(t, 3, src.Len())
}
