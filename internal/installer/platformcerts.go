package installer

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Hinkolas/skali/internal/bundle"
	"github.com/Hinkolas/skali/internal/edge"
	"github.com/Hinkolas/skali/internal/edge/edgeobserve"
	"github.com/Hinkolas/skali/internal/installer/host"
	"github.com/Hinkolas/skali/internal/kube"
)

// platformCertificateChecks names the checks for the certificates the
// bundle issues for the platform's own domains. Deploys push to the
// registry's domain and the CLI and Studio talk to skalid's, so either one
// missing breaks the platform for its users while every pod is healthy.
var platformCertificateChecks = map[string]string{
	"skali-registry-tls": "registry certificate",
	"skalid-tls":         "platform domain certificate",
}

// platformCertificateCheck names the diagnose check of one skali-system
// certificate.
func platformCertificateCheck(name string) string {
	if check, ok := platformCertificateChecks[name]; ok {
		return check
	}
	return "certificate " + name
}

// diagnoseCertificates reports every certificate in skali-system: issued,
// still issuing (a warning, with the ACME challenge's own words and whether
// the domain resolves from this host), or failed (a failure that repair can
// retry without waiting out cert-manager's backoff).
func diagnoseCertificates(ctx context.Context, runner host.Runner, client *kube.Client,
	diagnosis *Diagnosis, suggest func(string)) {
	resource := client.Dynamic.Resource(edge.CertificateGVR).Namespace(bundle.Namespace)
	certificates, err := resource.List(ctx, metav1.ListOptions{})
	if err != nil {
		return
	}
	now := time.Now()
	for i := range certificates.Items {
		object := &certificates.Items[i]
		projected, ok := edgeobserve.ConvertCertificate(object)
		if !ok || projected.Certificate == nil {
			continue
		}
		status := projected.Certificate
		domain := strings.Join(status.DNSNames, ", ")
		check := Check{Name: platformCertificateCheck(object.GetName())}
		if status.Ready && status.NotAfter.After(now) {
			check.Detail = "issued for " + domain + ", valid until " + status.NotAfter.UTC().Format("2006-01-02")
			diagnosis.Checks = append(diagnosis.Checks, check)
			continue
		}

		failed := !status.Issuing && !status.LastFailureTime.IsZero()
		switch {
		case failed:
			check.Severity = SeverityFail
			check.Detail = fmt.Sprintf("issuance for %s failed (attempt %d)", domain, max(status.FailedAttempts, 1))
			if retry := status.NextRetryTime; !retry.IsZero() {
				check.Detail += "; cert-manager retries around " + retry.UTC().Format("2006-01-02 15:04 MST")
			}
		case !status.NotAfter.IsZero() && !status.NotAfter.After(now):
			check.Severity = SeverityWarn
			check.Detail = domain + " expired on " + status.NotAfter.UTC().Format("2006-01-02") + "; renewing"
		default:
			check.Severity = SeverityWarn
			check.Detail = "not issued yet for " + domain
			if created := object.GetCreationTimestamp(); !created.IsZero() {
				check.Detail += " (requested " + humanDuration(now.Sub(created.Time)) + " ago)"
			}
		}
		if limited, until := edge.RateLimited(status.Message); limited {
			check.Sub = append(check.Sub, "the CA is rate-limiting this hostname until "+until.UTC().Format("2006-01-02 15:04 MST"))
		} else if status.Message != "" && status.Reason != "DoesNotExist" {
			check.Sub = append(check.Sub, status.Message)
		}
		if _, details, err := edgeobserve.InspectCertificate(ctx, client.Dynamic, kube.ObjectRef{
			Namespace: bundle.Namespace, Name: object.GetName(),
		}); err == nil && details["challenges"] != "" {
			check.Sub = append(check.Sub, "ACME challenge "+details["challenges"])
		}
		unresolved := []string{}
		for _, name := range status.DNSNames {
			if resolves(ctx, runner, name) == resolveMissing {
				unresolved = append(unresolved, name)
			}
		}
		if len(unresolved) > 0 {
			check.Sub = append(check.Sub, strings.Join(unresolved, ", ")+" does not resolve from this host")
		}
		diagnosis.Checks = append(diagnosis.Checks, check)

		for _, name := range unresolved {
			suggest("create a DNS record for " + name + " that points at this installation; " +
				"the certificate is issued once Let's Encrypt can reach it")
		}
		if failed {
			suggest("skali cluster repair retries a failed platform certificate now instead of after cert-manager's backoff")
		}
	}
}

// humanDuration renders an age in its largest whole units: 45s, 12m, 2h11m,
// 3d4h.
func humanDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd%dh", int(d.Hours())/24, int(d.Hours())%24)
	}
}

type resolution int

const (
	resolveUnknown resolution = iota
	resolveFound
	resolveMissing
)

// resolves asks the host's resolver, not this process's: diagnose may run
// against a remote host, and what matters is the DNS that host (and the
// CA, broadly) sees. getent exits 2 when the name has no records.
func resolves(ctx context.Context, runner host.Runner, name string) resolution {
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	result, err := runner.Run(lookupCtx, host.Command{Name: "getent", Args: []string{"ahosts", name}})
	switch {
	case err != nil:
		return resolveUnknown
	case result.ExitCode == 0:
		return resolveFound
	case result.ExitCode == 2:
		return resolveMissing
	default:
		return resolveUnknown
	}
}

// unresolvedDomains lists the names among domains that have no DNS record
// from the host; a lookup that cannot run lists nothing.
func unresolvedDomains(ctx context.Context, runner host.Runner, domains ...string) []string {
	var unresolved []string
	for _, domain := range domains {
		if domain != "" && !slices.Contains(unresolved, domain) && resolves(ctx, runner, domain) == resolveMissing {
			unresolved = append(unresolved, domain)
		}
	}
	return unresolved
}

// retryPlatformCertificates re-triggers every failed skali-system
// certificate, as cmctl renew does, so issuance runs now instead of after
// cert-manager's backoff of up to 32 hours.
func retryPlatformCertificates(ctx context.Context, client *kube.Client, progress Progress) error {
	resource := client.Dynamic.Resource(edge.CertificateGVR).Namespace(bundle.Namespace)
	certificates, err := resource.List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	for i := range certificates.Items {
		object := &certificates.Items[i]
		projected, ok := edgeobserve.ConvertCertificate(object)
		if !ok || projected.Certificate == nil || projected.Certificate.Issuing || projected.Certificate.LastFailureTime.IsZero() {
			continue
		}
		progress.Start("Retry " + object.GetName())
		retried, err := edgeobserve.RetryFailedCertificate(ctx, client.Dynamic, client.Metadata, kube.ObjectRef{
			Namespace: bundle.Namespace, Name: object.GetName(), UID: object.GetUID(),
		}, time.Now())
		if err != nil {
			return fmt.Errorf("retry certificate %s: %w", object.GetName(), err)
		}
		if retried {
			progress.Done("issuance restarted")
		} else {
			progress.Done("nothing to retry")
		}
	}
	return nil
}
