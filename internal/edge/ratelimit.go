package edge

import (
	"regexp"
	"strings"
	"time"
)

// rateLimitRetryAfter matches the retry time an ACME rate limit error
// names, as Let's Encrypt words it: "retry after 2026-12-04 05:24:12 UTC".
var rateLimitRetryAfter = regexp.MustCompile(`retry after (\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}:\d{2})(?: UTC|Z)`)

// RateLimited reports whether a certificate's failure message is the CA
// refusing issuance under its rate limits, and the time the CA names for a
// retry (zero when it names none). cert-manager passes the ACME problem
// through as text, so this reads its type and the CA's wording.
func RateLimited(message string) (bool, time.Time) {
	if !strings.Contains(message, "urn:ietf:params:acme:error:rateLimited") {
		return false, time.Time{}
	}
	match := rateLimitRetryAfter.FindStringSubmatch(message)
	if match == nil {
		return true, time.Time{}
	}
	retry, err := time.Parse("2006-01-02 15:04:05", strings.Replace(match[1], "T", " ", 1))
	if err != nil {
		return true, time.Time{}
	}
	return true, retry.UTC()
}
