package registrys3

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testGateway string

func (g testGateway) ServiceAddress(context.Context, string, string, int) (string, error) {
	return string(g), nil
}

func TestRegistryProbeUsesScopedSignedListing(t *testing.T) {
	t.Parallel()
	for _, denied := range []bool{false, true} {
		t.Run(fmt.Sprintf("denied=%t", denied), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/"+Bucket+"/", r.URL.Path)
				assert.Equal(t, "1", r.URL.Query().Get("max-keys"))
				assert.Contains(t, r.Header.Get("Authorization"), "Credential=registry-test/")
				if denied {
					w.WriteHeader(http.StatusForbidden)
					fmt.Fprint(w, "<Error><Code>AccessDenied</Code><Message>access denied</Message></Error>")
					return
				}
				fmt.Fprint(w, "<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>")
			}))
			defer server.Close()
			gateway := testGateway(strings.TrimPrefix(server.URL, "http://"))
			err := Check(t.Context(), gateway, "registry-test", "example")
			if denied {
				require.ErrorContains(t, err, "access denied")
			} else {
				require.NoError(t, err)
			}
		})
	}
}
