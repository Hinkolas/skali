package main

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// The two failures of #299: no DNS record for the registry domain, then a
// record but no certificate yet.
func TestExplainRegistryFailure(t *testing.T) {
	t.Parallel()
	lookup := fmt.Errorf("build: push image to cr.skali.example.com/skali/app/web:1: %w", &url.Error{
		Op: "Get", URL: "https://cr.skali.example.com/v2/",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{
			Err: "no such host", Name: "cr.skali.example.com", IsNotFound: true,
		}},
	})
	explained := explainRegistryFailure("cr.skali.example.com", lookup)
	require.ErrorIs(t, explained, lookup)
	require.Contains(t, explained.Error(), ". cr.skali.example.com does not resolve: create a DNS record for it")

	handshake := errors.New(`build: push image to cr.skali.example.com/skali/app/web:1: Get "https://cr.skali.example.com/v2/": remote error: tls: unrecognized name`)
	require.Contains(t, explainRegistryFailure("cr.skali.example.com", handshake).Error(),
		". The edge has no certificate for cr.skali.example.com yet")

	// Another host's failures (an import's upstream) and other errors stay
	// as they are.
	upstream := fmt.Errorf("build: read upstream: %w", &net.DNSError{Err: "no such host", Name: "ghcr.example", IsNotFound: true})
	require.Equal(t, upstream, explainRegistryFailure("cr.skali.example.com", upstream))
	refused := errors.New(`Get "https://cr.skali.example.com/v2/": dial tcp 203.0.113.7:443: connect: connection refused`)
	require.Equal(t, refused, explainRegistryFailure("cr.skali.example.com", refused))
}
