package registrymigration

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type memoryBucket struct {
	data map[string][]byte
	puts int
}

func (b *memoryBucket) list(context.Context) (map[string]int64, error) {
	sizes := map[string]int64{}
	for k, v := range b.data {
		sizes[k] = int64(len(v))
	}
	return sizes, nil
}

func (b *memoryBucket) put(_ context.Context, key string, r io.Reader, size int64) error {
	v, err := io.ReadAll(r)
	if err == nil {
		b.data[key] = v
		b.puts++
	}
	return err
}

func (b *memoryBucket) get(_ context.Context, key string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(b.data[key])), nil
}

func archive(t *testing.T, files map[string]string) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for k, v := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: "./" + k, Size: int64(len(v)), Mode: 0600}))
		_, err := tw.Write([]byte(v))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return &buf
}

func copyExisting(ctx context.Context, archive io.Reader, dst destination, verified func(int, int64) error) (inventory, error) {
	existing, err := dst.list(ctx)
	if err != nil {
		return inventory{}, err
	}
	return copyTree(ctx, archive, dst, existing, verified)
}

func TestCopyTree(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo := "cache/docker.io/team/app"
	prefix := tree + "repositories/" + repo + "/"
	blob := "payload"
	d, _ := digest(strings.NewReader(blob))
	key := tree + "blobs/sha256/" + d[7:9] + "/" + d[7:] + "/data"
	files := map[string]string{
		key:                         blob,
		prefix + "_uploads/id/data": "interrupted",
		prefix + "_layers/sha256/" + d[7:] + "/link":                      d,
		prefix + "_manifests/revisions/sha256/" + d[7:] + "/link":         d,
		prefix + "_manifests/tags/latest/current/link":                    d,
		prefix + "_manifests/tags/latest/index/sha256/" + d[7:] + "/link": d,
	}
	dst := &memoryBucket{data: map[string][]byte{key: []byte(blob)}}
	var counts []int
	inv, err := copyExisting(ctx, archive(t, files), dst, func(n int, size int64) error {
		counts = append(counts, n)
		require.Positive(t, size)
		return nil
	})
	require.Equal(t, []int{1, 2, 3, 4, 5}, counts)
	require.NoError(t, err)
	require.Equal(t, 4, dst.puts)
	require.Len(t, dst.data, 5)
	require.NotContains(t, dst.data, prefix+"_uploads/id/data")
	require.ElementsMatch(t, []pull{{repo, "manifests", "latest", d}, {repo, "manifests", d, d}, {repo, "blobs", d, d}}, inv.pulls)
	_, err = copyExisting(ctx, archive(t, files), dst, nil)
	require.NoError(t, err)
	require.Equal(t, 4, dst.puts)
	dst.data["foreign"] = nil
	_, err = copyExisting(ctx, archive(t, files), dst, nil)
	require.ErrorContains(t, err, "inventory mismatch")
	delete(dst.data, "foreign")
	dst.data[key] = []byte("corrupt")
	_, err = copyExisting(ctx, archive(t, files), dst, nil)
	require.ErrorContains(t, err, "SHA-256 mismatch")
	files[key] = "corrupt"
	_, err = copyExisting(ctx, archive(t, files), dst, nil)
	require.ErrorContains(t, err, "source blob digest mismatch")
	_, err = copyExisting(ctx, archive(t, map[string]string{tree + "../escape": "x"}), dst, nil)
	require.ErrorContains(t, err, "unexpected registry path")
}

func TestColdPullTraversesIndex(t *testing.T) {
	t.Parallel()
	data := map[string]string{}
	add := func(kind, body string) string {
		d, _ := digest(strings.NewReader(body))
		data["/v2/team/app/"+kind+"/"+d] = body
		return d
	}
	cfg := add("blobs", "configuration")
	layer := add("blobs", "layer")
	child := add("manifests", fmt.Sprintf(`{"config":{"digest":%q},"layers":[{"digest":%q}]}`, cfg, layer))
	index := fmt.Sprintf(`{"manifests":[{"digest":%q}]}`, child)
	d := add("manifests", index)
	data["/v2/team/app/manifests/latest"] = index
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" {
			w.WriteHeader(401)
			return
		}
		v, ok := data[r.URL.Path]
		if !ok {
			w.WriteHeader(404)
			return
		}
		io.WriteString(w, v)
	}))
	defer srv.Close()
	inv := inventory{pulls: []pull{{"team/app", "manifests", "latest", d}}}
	check := func() error {
		return inv.verify(t.Context(), web, srv.URL, func(string) (string, error) { return "test", nil }, false)
	}
	require.NoError(t, check())
	data["/v2/team/app/blobs/"+cfg] = "tampered"
	require.ErrorContains(t, check(), "digest mismatch")
	data["/v2/team/app/blobs/"+cfg] = "configuration"
	delete(data, "/v2/team/app/blobs/"+layer)
	require.ErrorContains(t, check(), "404")
}

func TestRetryRepairsOnlyUnverifiedObjects(t *testing.T) {
	ctx := t.Context()
	files := map[string]string{}
	dst := &memoryBucket{data: map[string][]byte{}}
	add := func(payload, existing string) string {
		sum, _ := digest(strings.NewReader(payload))
		k := tree + "blobs/sha256/" + sum[7:9] + "/" + sum[7:] + "/data"
		files[k] = payload
		if existing != "" {
			dst.data[k] = []byte(existing)
		}
		return k
	}
	verified := strings.Repeat("x", 1<<20)
	good := add(verified, verified)
	bad := add("payload", "corrupt")
	add("longer", "a")
	add("new", "")
	check := func() (copyPlan, error) {
		existing, err := dst.list(ctx)
		require.NoError(t, err)
		return planRetry(ctx, archive(t, files), dst, existing, nil)
	}
	plan, err := check()
	require.NoError(t, err)
	require.Equal(t, map[string]int64{good: 1 << 20}, plan.reuse)
	require.EqualValues(t, len("payloadlongernew"), plan.remaining)
	require.Zero(t, dst.puts)
	_, err = copyTree(ctx, archive(t, files), dst, plan.reuse, nil)
	require.NoError(t, err)
	require.Equal(t, 3, dst.puts)
	for key, payload := range files {
		require.Equal(t, payload, string(dst.data[key]))
	}
	plan, err = check()
	require.NoError(t, err)
	require.Zero(t, plan.remaining)
	require.Len(t, plan.reuse, len(files))
	dst.data["foreign"] = []byte("foreign")
	_, err = check()
	require.ErrorContains(t, err, "unexpected objects")
	delete(dst.data, "foreign")
	files[bad] = "corrupt"
	_, err = check()
	require.ErrorContains(t, err, "source blob digest mismatch")
	require.Equal(t, 3, dst.puts)
}

type unavailableBucket struct{ *memoryBucket }

func (unavailableBucket) get(context.Context, string) (io.ReadCloser, error) {
	return nil, io.ErrUnexpectedEOF
}

func TestRetryReadErrorDoesNotAuthorizeOverwrite(t *testing.T) {
	ctx := t.Context()
	key := tree + "metadata"
	dst := unavailableBucket{&memoryBucket{data: map[string][]byte{key: []byte("v")}}}
	existing, err := dst.list(ctx)
	require.NoError(t, err)
	_, err = planRetry(ctx, archive(t, map[string]string{key: "x"}), dst, existing, nil)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Zero(t, dst.puts)
}

func TestRetryReportsSourceBytesBeforeReuse(t *testing.T) {
	key := tree + "repositories/team/test/link"
	files := map[string]string{key: "already copied"}
	dst := &memoryBucket{data: map[string][]byte{key: []byte(files[key])}}
	existing, err := dst.list(t.Context())
	require.NoError(t, err)
	var calls int
	_, err = planRetry(t.Context(), archive(t, files), dst, existing, func(count int, n int64) error {
		calls++
		require.Equal(t, 1, count)
		require.EqualValues(t, len(files[key]), n)
		return context.Canceled
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, calls)
	require.Contains(t, existing, key)
	require.Zero(t, dst.puts)
}
