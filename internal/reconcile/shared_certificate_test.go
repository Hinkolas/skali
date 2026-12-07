package reconcile

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Hinkolas/skali/internal/compiler"
	rendering "github.com/Hinkolas/skali/internal/kubernetes"
	"github.com/Hinkolas/skali/internal/manifest"
	"github.com/Hinkolas/skali/internal/module"
	"github.com/Hinkolas/skali/internal/revision"
)

// sharedHostManifest serves two routes of one application on one hostname
// by path.
const sharedHostManifest = `name: demo
applications:
  web:
    image: ghcr.io/example/web:1.0.0
    ports:
      http:
        port: 8080
        protocol: http
    routes:
      public:
        domain: "${APP_DOMAIN}"
        port: http
      api:
        domain: "${APP_DOMAIN}"
        path: /api
        port: http
    environment:
      APP_DOMAIN: "${APP_DOMAIN}"
      SESSION_SECRET: "${SESSION_SECRET}"
`

// apiCertName is the api route's own name, which the hostname's first
// route (api sorts before public) gives the shared Certificate.
var apiCertName = rendering.RouteTLSName("demo", "web", "api")

// Routes on one hostname ask the CA once: the pass renders and gates on one
// Certificate, journals one checkpoint naming the hostname, and activates
// once it is issued.
func TestCertificateSharedByHostname(t *testing.T) {
	t.Parallel()
	f := certFixture(t, Config{RolloutDeadline: time.Hour})
	ctx := context.Background()

	result := f.executeDeploymentManifest(t, sharedHostManifest)
	f.fake.SetFresh()
	_, err := f.kernel.reconcileEnvironment(ctx, f.environmentID)
	require.NoError(t, err)
	recorded := f.cluster.recorded()
	require.Contains(t, recorded, "apply Certificate/"+f.namespace+"/"+apiCertName)
	require.NotContains(t, recorded, "apply Certificate/"+f.namespace+"/"+certName, "one Certificate per hostname")

	f.markHealthy(t)
	f.fake.SetCertificate(f.environmentID, f.namespace, apiCertName, "web",
		module.CertificateStatus{Issuing: true, DNSNames: []string{"demo.example.com"}})
	_, err = f.kernel.reconcileEnvironment(ctx, f.environmentID)
	require.NoError(t, err)
	require.Nil(t, f.target(t).ActiveRevisionID, "the shared certificate gates every route on the hostname")
	step, found, err := f.kernel.deps.Journal.FindStep(ctx, result.RunID, "tls:"+apiCertName)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "Issue TLS certificate for demo.example.com", step.Title)
	_, found, err = f.kernel.deps.Journal.FindStep(ctx, result.RunID, "tls:"+certName)
	require.NoError(t, err)
	require.False(t, found)

	f.fake.SetCertificate(f.environmentID, f.namespace, apiCertName, "web",
		module.CertificateStatus{Ready: true, NotAfter: time.Now().Add(60 * 24 * time.Hour), DNSNames: []string{"demo.example.com"}})
	_, err = f.kernel.reconcileEnvironment(ctx, f.environmentID)
	require.NoError(t, err)
	require.NotNil(t, f.target(t).ActiveRevisionID)
	require.Equal(t, result.RevisionID, *f.target(t).ActiveRevisionID)
}

// An environment that has one Certificate per route keeps the issued one
// for the hostname and prunes the rest: the switch asks the CA for nothing,
// and a sibling stuck in the CA's rate limit no longer holds the rollout.
func TestCertificateSharingKeepsIssuedCertificate(t *testing.T) {
	t.Parallel()
	f := certFixture(t, Config{RolloutDeadline: time.Hour})
	ctx := context.Background()

	result := f.executeDeploymentManifest(t, sharedHostManifest)
	f.fake.SetFresh()
	f.fake.SetCertificate(f.environmentID, f.namespace, apiCertName, "web",
		module.CertificateStatus{FailedAttempts: 3, LastFailureTime: time.Now().Add(-time.Minute), Reason: "Failed",
			Message: "429 urn:ietf:params:acme:error:rateLimited: too many certificates", DNSNames: []string{"demo.example.com"}})
	f.fake.SetCertificate(f.environmentID, f.namespace, certName, "web",
		module.CertificateStatus{Ready: true, NotAfter: time.Now().Add(60 * 24 * time.Hour), DNSNames: []string{"demo.example.com"}})
	f.markHealthy(t)

	_, err := f.kernel.reconcileEnvironment(ctx, f.environmentID)
	require.NoError(t, err)
	recorded := f.cluster.recorded()
	require.Contains(t, recorded, "apply Certificate/"+f.namespace+"/"+certName)
	require.NotContains(t, recorded, "apply Certificate/"+f.namespace+"/"+apiCertName)
	require.Contains(t, recorded, "delete Certificate/"+f.namespace+"/"+apiCertName)
	require.NotNil(t, f.target(t).ActiveRevisionID, "the issued certificate serves both routes")
	require.Equal(t, result.RevisionID, *f.target(t).ActiveRevisionID)
}

// A route whose hostname another service's route also serves is judged by
// the one Certificate both share, though only the other service's labels
// carry it, and its status names that Certificate.
func TestSharedCertificateGatesEveryService(t *testing.T) {
	t.Parallel()
	f := certFixture(t, Config{RolloutDeadline: time.Hour})
	document, err := manifest.Parse([]byte(`name: demo
applications:
  api:
    image: ghcr.io/example/api:1.0.0
    ports:
      http:
        port: 8080
    routes:
      api:
        domain: "${APP_DOMAIN}"
        path: /api
        port: http
  web:
    image: ghcr.io/example/web:1.0.0
    ports:
      http:
        port: 8080
    routes:
      public:
        domain: "${APP_DOMAIN}"
        port: http
`), "skali.yml")
	require.NoError(t, err)
	compiled, err := compiler.Compile(document)
	require.NoError(t, err)
	rev := &revision.Revision{Project: "demo", Environment: "production", Definition: compiled.Definition}
	variables := map[string]string{"APP_DOMAIN": "demo.example.com"}
	shared := rendering.RouteTLSName("demo", "api", "api")
	f.fake.SetFresh()
	f.fake.SetCertificate(f.environmentID, f.namespace, shared, "api",
		module.CertificateStatus{Ready: true, NotAfter: time.Now().Add(60 * 24 * time.Hour), DNSNames: []string{"demo.example.com"}})
	for _, key := range []string{"api", "web"} {
		f.fake.SetWorkload(f.environmentID, f.namespace, rendering.ApplicationName("demo", key), key, "",
			module.WorkloadStatus{Desired: 1, Ready: 1, Updated: 1})
		f.fake.SetPod(f.environmentID, f.namespace, key, key+"-1", "node-a", module.PodStatus{Phase: "Running", Ready: true})
	}
	snapshot := f.fake.Snapshot(f.environmentID)

	web := func(statuses []ServiceStatus) ServiceStatus {
		for _, status := range statuses {
			if status.Type == "application" && status.Key == "web" {
				return status
			}
		}
		t.Fatal("no web status")
		return ServiceStatus{}
	}
	codes := func(status ServiceStatus) []string {
		var codes []string
		for _, diagnostic := range status.Diagnostics {
			codes = append(codes, diagnostic.Code)
		}
		return codes
	}

	bound := web(f.kernel.evaluateServices(f.environmentID, rev, snapshot, nil, variables, nil,
		bindCertificates(rev.Definition, variables, snapshot)))
	require.Equal(t, module.HealthHealthy, bound.Health, "%v", bound.Diagnostics)
	require.Len(t, bound.Routes, 1)
	require.NotNil(t, bound.Routes[0].Certificate)
	require.Equal(t, shared, bound.Routes[0].Certificate.Name)

	// Without the binding web would look for a Certificate of its own.
	unbound := web(f.kernel.evaluateServices(f.environmentID, rev, snapshot, nil, variables, nil, rendering.CertificateBindings{}))
	require.Contains(t, codes(unbound), "certificate-unobserved")
}

// A failed issuance the CA refused under its rate limits fails the rollout
// saying so, with the CA's retry time, instead of only that the next
// automatic retry is after the deadline.
func TestCertificateRateLimitFailsSayingSo(t *testing.T) {
	f := certFixture(t, Config{RolloutDeadline: 10 * time.Minute})
	ctx := context.Background()
	result := f.executeDeploymentManifest(t, certManifest)
	f.fake.SetFresh()
	f.markHealthy(t)
	failure := f.target(t).UpdatedAt.Add(time.Second)
	f.fake.SetCertificate(f.environmentID, f.namespace, certName, "web", module.CertificateStatus{
		FailedAttempts: 1, LastFailureTime: failure, NextRetryTime: failure.Add(2 * time.Hour), Reason: "Failed",
		Message:  "Failed to create Order: 429 urn:ietf:params:acme:error:rateLimited: too many certificates (5) already issued for this exact set of identifiers in the last 168h0m0s, retry after 2026-12-04 05:24:12 UTC: see https://letsencrypt.org/docs/rate-limits/",
		DNSNames: []string{"demo.example.com"},
	})
	_, err := f.kernel.reconcileEnvironment(ctx, f.environmentID)
	require.NoError(t, err)
	run, err := f.st.GetRunByID(ctx, result.RunID)
	require.NoError(t, err)
	require.Equal(t, "failed", run.Status)
	step, found, err := f.kernel.deps.Journal.FindStep(ctx, result.RunID, "tls:"+certName)
	require.NoError(t, err)
	require.True(t, found)
	message, err := f.kernel.deps.Journal.LatestStepMessage(ctx, step.ID)
	require.NoError(t, err)
	require.Contains(t, message, "TLS issuance failed · attempt 1 · the CA is rate-limiting this hostname until 2026-12-04T05:24:12Z")
	require.Contains(t, message, "rate limited until: 2026-12-04T05:24:12Z")
	require.Contains(t, message, "failure: The CA is rate-limiting certificates")
	require.NotNil(t, run.Failure)
	require.Contains(t, *run.Failure, "The CA is rate-limiting certificates for demo.example.com until 2026-12-04T05:24:12Z")
}
