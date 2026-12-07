package edge

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRateLimited(t *testing.T) {
	t.Parallel()
	// The wording cert-manager relays from Let's Encrypt.
	limited, until := RateLimited(`The certificate request has failed to complete and will be retried: Failed to wait for order resource "tls-x-1" to become ready: order is in "errored" state: Failed to create Order: 429 urn:ietf:params:acme:error:rateLimited: too many certificates (5) already issued for this exact set of identifiers in the last 168h0m0s, retry after 2026-12-04 05:24:12 UTC: see https://letsencrypt.org/docs/rate-limits/#new-certificates-per-exact-set-of-identifiers`)
	require.True(t, limited)
	require.Equal(t, time.Date(2026, 12, 4, 5, 24, 12, 0, time.UTC), until)

	limited, until = RateLimited("429 urn:ietf:params:acme:error:rateLimited: too many new orders recently")
	require.True(t, limited, "a rate limit without a retry time is still one")
	require.True(t, until.IsZero())

	limited, _ = RateLimited("ACME order invalid: DNS points at the wrong IP")
	require.False(t, limited)
	limited, _ = RateLimited("")
	require.False(t, limited)
}
