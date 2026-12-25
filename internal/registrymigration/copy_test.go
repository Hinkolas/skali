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
	inv, err := copyTree(ctx, archive(t, files), dst, func(n int, size int64) error {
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
	_, err = copyTree(ctx, archive(t, files), dst, nil)
	require.NoError(t, err)
	require.Equal(t, 4, dst.puts)
	dst.data["foreign"] = nil
	_, err = copyTree(ctx, archive(t, files), dst, nil)
	require.ErrorContains(t, err, "inventory mismatch")
	delete(dst.data, "foreign")
	dst.data[key] = []byte("corrupt")
	_, err = copyTree(ctx, archive(t, files), dst, nil)
	require.ErrorContains(t, err, "SHA-256 mismatch")
	files[key] = "corrupt"
	_, err = copyTree(ctx, archive(t, files), dst, nil)
	require.ErrorContains(t, err, "source blob digest mismatch")
	_, err = copyTree(ctx, archive(t, map[string]string{tree + "../escape": "x"}), dst, nil)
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
		return inv.verify(t.Context(), srv.URL, func(string) (string, error) { return "test", nil }, false)
	}
	require.NoError(t, check())
	data["/v2/team/app/blobs/"+cfg] = "tampered"
	require.ErrorContains(t, check(), "digest mismatch")
	data["/v2/team/app/blobs/"+cfg] = "configuration"
	delete(data, "/v2/team/app/blobs/"+layer)
	require.ErrorContains(t, check(), "404")
}
