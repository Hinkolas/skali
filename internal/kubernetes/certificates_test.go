package kubernetes

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Hinkolas/skali/internal/compiler"
	"github.com/Hinkolas/skali/internal/manifest"
)

// sharedHostManifest serves three applications on one hostname by path,
// with an alias and a route of its own on another hostname, and a route
// that opts out of TLS.
const sharedHostManifest = `
name: shop
applications:
  web:
    image: example.invalid/web:1
    ports:
      http:
        port: 8080
    routes:
      public:
        domain: ${APP_DOMAIN}
        port: http
        aliases: [www.example.com]
  api:
    image: example.invalid/api:1
    ports:
      http:
        port: 8080
    routes:
      api:
        domain: ${APP_DOMAIN}
        path: /api
        port: http
      admin:
        domain: admin.example.com
        port: http
  collab:
    image: example.invalid/collab:1
    ports:
      http:
        port: 8080
    routes:
      collab:
        domain: ${APP_DOMAIN}
        path: /collab
        port: http
      plain:
        domain: ${APP_DOMAIN}
        path: /plain
        port: http
        tls: disabled
`

var sharedHostValues = map[string]string{"APP_DOMAIN": "App.Example.com"}

func compileSharedHost(t *testing.T) *compiler.Result {
	t.Helper()
	document, err := manifest.Parse([]byte(sharedHostManifest), "skali.yml")
	require.NoError(t, err)
	result, err := compiler.Compile(document)
	require.NoError(t, err)
	return result
}

func secretOf(t *testing.T, ingress *unstructured.Unstructured) string {
	t.Helper()
	require.NotNil(t, ingress)
	secret, _, err := unstructured.NestedString(ingress.Object, "spec", "tls", "secretName")
	require.NoError(t, err)
	return secret
}

func certificatesOf(byName map[string]*unstructured.Unstructured) map[string]*unstructured.Unstructured {
	certificates := map[string]*unstructured.Unstructured{}
	for _, object := range byName {
		if object.GetKind() == "Certificate" {
			certificates[object.GetName()] = object
		}
	}
	return certificates
}

// Routes on one hostname render one Certificate, named by the hostname's
// first route and labelled for its service, and every route's websecure
// router serves it. A hostname served by one route keeps its own name;
// aliases keep theirs.
func TestRenderSharesCertificatePerHostname(t *testing.T) {
	t.Parallel()
	result := compileSharedHost(t)
	byName := renderedByName(t, result, Options{Namespace: "skali-shop", Certificates: true, Variables: sharedHostValues})

	shared := RouteTLSName("shop", "api", "api")
	for _, route := range [][2]string{{"api", "api"}, {"collab", "collab"}, {"web", "public"}} {
		require.Equal(t, shared, secretOf(t, byName["IngressRoute/"+RouteName("shop", route[0], route[1], "primary")]),
			"%s/%s serves the hostname's Certificate", route[0], route[1])
	}
	require.Equal(t, RouteTLSName("shop", "api", "admin"),
		secretOf(t, byName["IngressRoute/"+RouteName("shop", "api", "admin", "primary")]))
	alias := compiler.Expression{}
	for _, expression := range result.Definition.Applications["web"].Routes["public"].Aliases {
		alias = expression
	}
	aliasName := AliasTLSName("shop", "web", "public", alias)
	require.Equal(t, aliasName, secretOf(t, byName["IngressRoute/"+AliasRouteName("shop", "web", "public", alias, "primary")]))

	certificates := certificatesOf(byName)
	require.Len(t, certificates, 3, "one per hostname: the shared one, admin's, and the alias's")
	require.Contains(t, certificates, shared)
	require.Contains(t, certificates, RouteTLSName("shop", "api", "admin"))
	require.Contains(t, certificates, aliasName)
	names, _, err := unstructured.NestedStringSlice(certificates[shared].Object, "spec", "dnsNames")
	require.NoError(t, err)
	require.Equal(t, []string{"app.example.com"}, names)
	require.Equal(t, "api", certificates[shared].GetLabels()[LabelService])
}

// A live Certificate keeps serving its hostname: an issued one wins over
// the hostname's first route's name, so an environment that had one
// Certificate per route keeps the one it can serve and asks the CA for
// nothing. The others are no longer rendered, which prunes them.
func TestRenderKeepsLiveCertificate(t *testing.T) {
	t.Parallel()
	result := compileSharedHost(t)
	web := RouteTLSName("shop", "web", "public")
	byName := renderedByName(t, result, Options{Namespace: "skali-shop", Certificates: true, Variables: sharedHostValues,
		LiveCertificates: []LiveCertificate{
			{Name: RouteTLSName("shop", "api", "api"), Domain: "app.example.com"},
			{Name: RouteTLSName("shop", "collab", "collab"), Domain: "app.example.com", Issued: true},
			{Name: web, Domain: "app.example.com", Issued: true},
		}})

	collab := RouteTLSName("shop", "collab", "collab")
	for _, route := range [][2]string{{"api", "api"}, {"collab", "collab"}, {"web", "public"}} {
		require.Equal(t, collab, secretOf(t, byName["IngressRoute/"+RouteName("shop", route[0], route[1], "primary")]))
	}
	certificates := certificatesOf(byName)
	require.Contains(t, certificates, collab)
	require.NotContains(t, certificates, RouteTLSName("shop", "api", "api"))
	require.NotContains(t, certificates, web)
	require.Equal(t, "api", certificates[collab].GetLabels()[LabelService],
		"the hostname's first route carries it, whatever its name")
}

func TestBindCertificates(t *testing.T) {
	t.Parallel()
	definition := compileSharedHost(t).Definition
	api := RouteTLSName("shop", "api", "api")
	collab := RouteTLSName("shop", "collab", "collab")
	web := RouteTLSName("shop", "web", "public")
	admin := RouteTLSName("shop", "api", "admin")

	t.Run("first route names the hostname", func(t *testing.T) {
		bindings, err := BindCertificates(definition, sharedHostValues, nil)
		require.NoError(t, err)
		require.Equal(t, api, bindings.Certificate(web))
		require.Equal(t, api, bindings.Certificate(collab))
		require.Equal(t, admin, bindings.Certificate(admin))
		require.Equal(t, "unknown", bindings.Certificate("unknown"), "an unbound key serves itself")
		require.NotContains(t, endpointKeys(bindings.Endpoints()), RouteTLSName("shop", "collab", "plain"),
			"a route without TLS has no certificate")
		served := bindings.Served(api)
		require.Equal(t, []string{"api", "collab", "web"}, []string{served[0].Application, served[1].Application, served[2].Application})
		require.Equal(t, "applications.api", served[0].Service())
	})

	t.Run("issued live certificate wins", func(t *testing.T) {
		bindings, err := BindCertificates(definition, sharedHostValues, []LiveCertificate{
			{Name: api, Domain: "app.example.com"},
			{Name: web, Domain: "app.example.com", Issued: true},
		})
		require.NoError(t, err)
		require.Equal(t, web, bindings.Certificate(api))
		require.Equal(t, web, bindings.Certificate(collab))
	})

	t.Run("first route's name breaks a tie, then the lowest name", func(t *testing.T) {
		bindings, err := BindCertificates(definition, sharedHostValues, []LiveCertificate{
			{Name: web, Domain: "app.example.com"},
			{Name: api, Domain: "app.example.com"},
		})
		require.NoError(t, err)
		require.Equal(t, api, bindings.Certificate(web))
		bindings, err = BindCertificates(definition, sharedHostValues, []LiveCertificate{
			{Name: web, Domain: "app.example.com"},
			{Name: collab, Domain: "app.example.com"},
		})
		require.NoError(t, err)
		require.Equal(t, collab, bindings.Certificate(web))
	})

	t.Run("certificates for other hostnames are ignored", func(t *testing.T) {
		bindings, err := BindCertificates(definition, sharedHostValues, []LiveCertificate{
			{Name: web, Domain: "old.example.com", Issued: true},
		})
		require.NoError(t, err)
		require.Equal(t, api, bindings.Certificate(web))
	})

	t.Run("a name kept by another hostname is not reused", func(t *testing.T) {
		// The live Certificate named for api/api asks for admin.example.com
		// (the routes swapped hostnames). It keeps serving admin's hostname,
		// so the shared hostname, whose first route is api/api, gets a name
		// of its own.
		bindings, err := BindCertificates(definition, sharedHostValues, []LiveCertificate{
			{Name: api, Domain: "admin.example.com", Issued: true},
		})
		require.NoError(t, err)
		require.Equal(t, api, bindings.Certificate(admin))
		require.Equal(t, HostTLSName("shop", "app.example.com"), bindings.Certificate(web))
		require.Equal(t, HostTLSName("shop", "app.example.com"), bindings.Certificate(api))
	})

	t.Run("unresolved values fail", func(t *testing.T) {
		_, err := BindCertificates(definition, nil, nil)
		require.Error(t, err)
	})
}

func endpointKeys(endpoints []CertificateEndpoint) []string {
	keys := make([]string, 0, len(endpoints))
	for _, endpoint := range endpoints {
		keys = append(keys, endpoint.Key)
	}
	return keys
}
