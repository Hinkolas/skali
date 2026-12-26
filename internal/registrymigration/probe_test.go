package registrymigration

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProbeRegistry(t *testing.T) {
	for _, tc := range []string{"success", "foreign upload", "wrong root", "corrupt read", "delete ignored"} {
		t.Run(tc, func(t *testing.T) {
			const root = "/v2/test/"
			dst := &memoryBucket{data: map[string][]byte{}}
			objects := map[string][]byte{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer scoped" || !strings.HasPrefix(r.URL.Path, root) {
					t.Error("unscoped request")
					w.WriteHeader(401)
					return
				}
				path := strings.TrimPrefix(r.URL.Path, root)
				switch r.Method {
				case "POST":
					location := root + "blobs/uploads/id?_state=signed"
					if tc == "foreign upload" {
						location = "https://elsewhere.invalid" + location
					}
					w.Header().Set("Location", location)
					w.WriteHeader(202)
				case "PUT":
					data, _ := io.ReadAll(r.Body)
					hash, _ := digest(bytes.NewReader(data))
					if path == "blobs/uploads/id" {
						if r.URL.Query().Get("_state") != "signed" || r.URL.Query().Get("digest") != hash {
							t.Error("lost upload state or digest")
						}
						path = "blobs/" + hash
						if tc != "wrong root" {
							dst.data[tree+"blobs/sha256/"+hash[7:9]+"/"+hash[7:]+"/data"] = data
						}
					} else if path != "manifests/"+hash {
						t.Error("wrong manifest reference")
					}
					objects[path] = data
					w.WriteHeader(201)
				case "GET":
					data, ok := objects[path]
					if !ok {
						w.WriteHeader(404)
						return
					}
					if tc == "corrupt read" {
						data = []byte("wrong")
					}
					_, _ = w.Write(data)
				case "DELETE":
					if tc != "delete ignored" {
						delete(objects, path)
					}
					w.WriteHeader(202)
				}
			}))
			err := probeRegistry(t.Context(), server.URL, "test", "scoped", dst)
			server.Close()
			if tc == "success" {
				require.NoError(t, err)
				require.Empty(t, objects)
			} else {
				require.Error(t, err)
			}
		})
	}
}
