package main

import (
	"errors"
	"fmt"
	"net"
	"strings"
)

// explainRegistryFailure adds what a failed push to the managed registry
// usually means on a new installation: its domain has no DNS record yet,
// or it has one but the edge has no certificate for it yet. The edge
// refuses unknown SNI names, so the second reads as nothing more than
// "tls: unrecognized name". Other failures pass through unchanged.
func explainRegistryFailure(registry string, err error) error {
	if err == nil || registry == "" {
		return err
	}
	domain := registry
	if host, _, splitErr := net.SplitHostPort(registry); splitErr == nil {
		domain = host
	}
	var dnsErr *net.DNSError
	switch {
	case errors.As(err, &dnsErr) && dnsErr.IsNotFound && strings.EqualFold(strings.TrimSuffix(dnsErr.Name, "."), domain):
		return fmt.Errorf("%w. %s does not resolve: create a DNS record for it that points at the installation, "+
			"like the platform domain's. The registry certificate is issued once it resolves; "+
			"skali cluster diagnose on a server shows its state", err, domain)
	case strings.Contains(err.Error(), "tls: unrecognized name") && strings.Contains(err.Error(), "//"+registry+"/"):
		return fmt.Errorf("%w. The edge has no certificate for %s yet. Let's Encrypt issues it once %s "+
			"resolves to the installation, which can take a few minutes after the DNS record appears; "+
			"skali cluster diagnose on a server shows the certificate's state", err, domain, domain)
	}
	return err
}
