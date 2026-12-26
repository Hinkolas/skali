package registrymigration

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Hinkolas/skali/internal/platform"
	"github.com/Hinkolas/skali/internal/registrys3"
)

// The first forward still accepts TCP but resets every stream. A retry
// against the same local listener will never succeed.
func TestMigrationReconnectsStalledForward(t *testing.T) {
	for _, method := range []string{"GET", "POST"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			host := strings.TrimPrefix(platform.InternalS3Endpoint(), "http://")
			var resets, opened, stopped atomic.Int32
			stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, method, r.Method)
				resets.Add(1)
				conn, _, err := w.(http.Hijacker).Hijack()
				if assert.NoError(t, err) {
					defer conn.Close()
					assert.NoError(t, conn.(*net.TCPConn).SetLinger(0))
				}
			}))
			defer stalled.Close()
			ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, host, r.Host)
				assert.Contains(t, r.Header.Get("Authorization"), "Credential=registry-test/")
				assert.Equal(t, "/skali-registry/migrations/test/data", r.URL.Path)
				if r.Method == "POST" {
					assert.True(t, r.URL.Query().Has("uploads"))
					fmt.Fprint(w, "<InitiateMultipartUploadResult><UploadId>new-id</UploadId></InitiateMultipartUploadResult>")
					return
				}
				assert.Equal(t, "GET", r.Method)
				w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
				w.Header().Set("ETag", "\"example\"")
				fmt.Fprint(w, "abc")
			}))
			defer ok.Close()
			tr := forwardTransport(ctx, host, func(context.Context) (string, func(), error) {
				srv := ok
				if opened.Add(1) == 1 {
					srv = stalled
				}
				return srv.Listener.Addr().String(), func() { stopped.Add(1) }, nil
			})
			defer tr.CloseIdleConnections()
			client, err := registrys3.OpenWithTransport(host, "registry-test", "example", tr)
			require.NoError(t, err)
			if method == "POST" {
				id, err := (minio.Core{Client: client}).NewMultipartUpload(ctx, registrys3.Bucket, "migrations/test/data", minio.PutObjectOptions{})
				require.NoError(t, err)
				require.Equal(t, "new-id", id)
			}
			dst := bucket{client, "migrations/test/"}
			want, _ := digest(strings.NewReader("abc"))
			for range 2 {
				sum, err := objectDigest(ctx, dst, "data")
				require.NoError(t, err)
				require.Equal(t, want, sum)
			}
			require.EqualValues(t, 1, resets.Load())
			require.EqualValues(t, 2, opened.Load(), "healthy connections should stay reusable")
			tr.CloseIdleConnections()
			require.Eventually(t, func() bool { return stopped.Load() == opened.Load() }, time.Second, time.Millisecond)
		})
	}
}

func TestMigrationForwardFencesDial(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const host = "registry:5000"
	var opened, stopped atomic.Int32
	tr := forwardTransport(ctx, host, func(context.Context) (string, func(), error) {
		opened.Add(1)
		return "invalid", func() { stopped.Add(1) }, nil
	})
	_, err := tr.DialContext(ctx, "tcp", "other:5000")
	require.ErrorContains(t, err, "unexpected registry migration destination")
	require.Zero(t, opened.Load())
	_, err = tr.DialContext(ctx, "tcp", host)
	require.Error(t, err)
	require.EqualValues(t, 1, stopped.Load())
	cancel()
	_, err = tr.DialContext(t.Context(), "tcp", host)
	require.ErrorIs(t, err, context.Canceled)
	require.EqualValues(t, 1, opened.Load())
}
