package installer

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"

	"github.com/Hinkolas/skali/internal/bundle"
	"github.com/Hinkolas/skali/internal/installer/host"
	"github.com/Hinkolas/skali/internal/kube"
)

func platformCertificate(name, domain string, created time.Time, status map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cert-manager.io/v1",
		"kind":       "Certificate",
		"metadata": map[string]any{
			"name": name, "namespace": bundle.Namespace, "uid": name + "-uid",
			"creationTimestamp": created.UTC().Format(time.RFC3339),
		},
		"spec":   map[string]any{"secretName": name, "dnsNames": []any{domain}},
		"status": status,
	}}
}

// acmeChain is the request, order and challenge cert-manager creates for
// the certificate's next revision, each owned by the one before.
func acmeChain(certificate, domain, state, reason string) []runtime.Object {
	owned := func(apiVersion, kind, name, owner string, annotations map[string]any, status map[string]any, spec map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": apiVersion, "kind": kind,
			"metadata": map[string]any{
				"name": name, "namespace": bundle.Namespace, "uid": name + "-uid", "annotations": annotations,
				"ownerReferences": []any{map[string]any{"apiVersion": "v1", "kind": "Owner", "name": owner, "uid": owner + "-uid", "controller": true}},
			},
			"spec": spec, "status": status,
		}}
	}
	return []runtime.Object{
		owned("cert-manager.io/v1", "CertificateRequest", certificate+"-1", certificate,
			map[string]any{"cert-manager.io/certificate-revision": "1"}, map[string]any{}, map[string]any{}),
		owned("acme.cert-manager.io/v1", "Order", certificate+"-1-order", certificate+"-1",
			nil, map[string]any{"state": "pending"}, map[string]any{}),
		owned("acme.cert-manager.io/v1", "Challenge", certificate+"-1-challenge", certificate+"-1-order",
			nil, map[string]any{"state": state, "reason": reason, "presented": true, "processing": true},
			map[string]any{"dnsName": domain}),
	}
}

func certificateClient(objects ...runtime.Object) *kube.Client {
	dynamic := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			{Group: "cert-manager.io", Version: "v1", Resource: "certificates"}:        "CertificateList",
			{Group: "cert-manager.io", Version: "v1", Resource: "certificaterequests"}: "CertificateRequestList",
			{Group: "acme.cert-manager.io", Version: "v1", Resource: "orders"}:         "OrderList",
			{Group: "acme.cert-manager.io", Version: "v1", Resource: "challenges"}:     "ChallengeList",
		}, objects...)
	return &kube.Client{Clientset: k8sfake.NewSimpleClientset(), Dynamic: dynamic}
}

// resolvingHost answers getent for the names in known and exits 2 (no
// records) for every other name.
func resolvingHost(known ...string) *host.Fake {
	return &host.Fake{Handlers: map[string]func(host.Command) (host.Result, error){
		"getent": func(cmd host.Command) (host.Result, error) {
			for _, name := range known {
				if cmd.Args[len(cmd.Args)-1] == name {
					return host.Result{Stdout: "203.0.113.7 STREAM " + name + "\n"}, nil
				}
			}
			return host.Result{ExitCode: 2}, nil
		},
	}}
}

// The registry certificate of #299: pods healthy, the domain without DNS,
// the HTTP-01 self-check failing. Diagnose says so instead of "healthy".
func TestDiagnosePendingRegistryCertificate(t *testing.T) {
	t.Parallel()
	reason := "Waiting for HTTP-01 challenge propagation: failed to perform self check GET request: dial tcp: lookup cr.skali.example.com: no such host"
	objects := append([]runtime.Object{
		platformCertificate("skali-registry-tls", "cr.skali.example.com", time.Now().Add(-131*time.Minute), map[string]any{
			"conditions": []any{
				map[string]any{"type": "Ready", "status": "False", "reason": "DoesNotExist", "message": "Issuing certificate as Secret does not exist"},
				map[string]any{"type": "Issuing", "status": "True", "reason": "DoesNotExist", "message": "Issuing certificate as Secret does not exist"},
			},
		}),
		platformCertificate("skalid-tls", "skali.example.com", time.Now().Add(-130*time.Minute), map[string]any{
			"notAfter":   time.Now().Add(60 * 24 * time.Hour).UTC().Format(time.RFC3339),
			"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
		}),
	}, acmeChain("skali-registry-tls", "cr.skali.example.com", "pending", reason)...)
	diagnosis := &Diagnosis{}
	suggest := func(action string) { diagnosis.Suggestions = append(diagnosis.Suggestions, action) }

	diagnoseCertificates(context.Background(), resolvingHost("skali.example.com"), certificateClient(objects...), diagnosis, suggest)

	registry := findCheck(t, diagnosis, "registry certificate")
	require.Equal(t, SeverityWarn, registry.Severity)
	require.Equal(t, "not issued yet for cr.skali.example.com (requested 2h11m ago)", registry.Detail)
	require.Len(t, registry.Sub, 2)
	require.Contains(t, registry.Sub[0], "ACME challenge cr.skali.example.com")
	require.Contains(t, registry.Sub[0], reason)
	require.Equal(t, "cr.skali.example.com does not resolve from this host", registry.Sub[1])
	require.Equal(t, []string{"create a DNS record for cr.skali.example.com that points at this installation; " +
		"the certificate is issued once Let's Encrypt can reach it"}, diagnosis.Suggestions)

	platform := findCheck(t, diagnosis, "platform domain certificate")
	require.Equal(t, SeverityOK, platform.Severity)
	require.Contains(t, platform.Detail, "issued for skali.example.com, valid until ")
	require.Zero(t, diagnosis.Fails())
}

// A failed issuance waits out cert-manager's backoff (up to 32 hours): a
// failure repair can cut short.
func TestDiagnoseFailedRegistryCertificate(t *testing.T) {
	t.Parallel()
	failedAt := time.Now().Add(-10 * time.Minute).UTC().Truncate(time.Second)
	client := certificateClient(platformCertificate("skali-registry-tls", "cr.skali.example.com", failedAt.Add(-time.Hour), map[string]any{
		"lastFailureTime":        failedAt.Format(time.RFC3339),
		"failedIssuanceAttempts": int64(2),
		"conditions": []any{
			map[string]any{"type": "Ready", "status": "False", "reason": "Failed", "message": "The certificate request has failed to complete and will be retried: challenge invalid"},
			map[string]any{"type": "Issuing", "status": "False", "reason": "Failed", "message": "The certificate request has failed to complete and will be retried: challenge invalid"},
		},
	}))
	diagnosis := &Diagnosis{}
	suggest := func(action string) { diagnosis.Suggestions = append(diagnosis.Suggestions, action) }

	diagnoseCertificates(context.Background(), resolvingHost("cr.skali.example.com"), client, diagnosis, suggest)

	registry := findCheck(t, diagnosis, "registry certificate")
	require.Equal(t, SeverityFail, registry.Severity)
	require.Equal(t, "issuance for cr.skali.example.com failed (attempt 2); cert-manager retries around "+
		failedAt.Add(2*time.Hour).Format("2006-01-02 15:04 MST"), registry.Detail)
	require.Equal(t, []string{"The certificate request has failed to complete and will be retried: challenge invalid"}, registry.Sub)
	require.Contains(t, diagnosis.Suggestions[0], "skali cluster repair retries")

	actions, _ := PlanRepairs(&Diagnosis{Host: &Host{State: StateServer,
		Record: &Record{Node: NodeRecord{Name: "cp-1", Role: "server"}}}, Checks: diagnosis.Checks},
		RepairDeps{Runner: &host.Fake{}, Record: &Record{Node: NodeRecord{Name: "cp-1", Role: "server"}}})
	require.Equal(t, []string{"retry-certificates"}, actionIDs(actions))
}

func TestRetryPlatformCertificatesRestartsFailedIssuance(t *testing.T) {
	t.Parallel()
	failedAt := time.Now().Add(-10 * time.Minute).UTC().Truncate(time.Second)
	client := certificateClient(
		platformCertificate("skali-registry-tls", "cr.skali.example.com", failedAt.Add(-time.Hour), map[string]any{
			"lastFailureTime": failedAt.Format(time.RFC3339),
			"conditions": []any{
				map[string]any{"type": "Ready", "status": "False", "reason": "Failed"},
				map[string]any{"type": "Issuing", "status": "False", "reason": "Failed"},
			},
		}),
		platformCertificate("skalid-tls", "skali.example.com", failedAt.Add(-time.Hour), map[string]any{
			"notAfter":   time.Now().Add(60 * 24 * time.Hour).UTC().Format(time.RFC3339),
			"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
		}),
	)

	require.NoError(t, retryPlatformCertificates(context.Background(), client, silentProgress{}))

	resource := client.Dynamic.Resource(schema.GroupVersionResource{Group: "cert-manager.io", Version: "v1", Resource: "certificates"}).
		Namespace(bundle.Namespace)
	retried, err := resource.Get(context.Background(), "skali-registry-tls", metav1.GetOptions{})
	require.NoError(t, err)
	issuing := condition(t, retried, "Issuing")
	require.Equal(t, "True", issuing["status"])
	require.Equal(t, "ManuallyTriggered", issuing["reason"])
	untouched, err := resource.Get(context.Background(), "skalid-tls", metav1.GetOptions{})
	require.NoError(t, err)
	require.Nil(t, condition(t, untouched, "Issuing"), "an issued certificate is left alone")
}

func condition(t *testing.T, object *unstructured.Unstructured, kind string) map[string]any {
	t.Helper()
	conditions, _, _ := unstructured.NestedSlice(object.Object, "status", "conditions")
	for _, raw := range conditions {
		if entry, ok := raw.(map[string]any); ok && entry["type"] == kind {
			return entry
		}
	}
	return nil
}

func TestUnresolvedDomains(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	require.Equal(t, []string{"cr.skali.example.com"},
		unresolvedDomains(ctx, resolvingHost("skali.example.com"), "skali.example.com", "cr.skali.example.com", "cr.skali.example.com", ""))
	require.Empty(t, unresolvedDomains(ctx, &host.Fake{}, "cr.skali.example.com"), "a lookup that cannot run warns about nothing")
}
