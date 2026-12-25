package bundle

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"

	"github.com/Hinkolas/skali/internal/layout"
	"github.com/Hinkolas/skali/internal/registrytoken"
)

func localProfile() Profile {
	return Profile{
		SkalidImage:   "skalid:dev",
		SkalidImageID: "sha256:0123456789abcdef",
		AuthSecret:    strings.Repeat("a", 32),
		AdminEmail:    "dev@skali.localhost",
		AdminPassword: "generated-password",
		RegistryHost:  "localhost:5510",
		Local:         localCA(),
	}
}

func localCA() *Local {
	return &Local{
		CACertPEM: "-----BEGIN CERTIFICATE-----\nfake-ca\n-----END CERTIFICATE-----\n",
		CAKeyPEM:  "-----BEGIN PRIVATE KEY-----\nfake-ca-key\n-----END PRIVATE KEY-----\n",
	}
}

// testTokenKeyPEM and testTokenCertPEM are a registry token keypair
// generated once per test run: production rendering needs a parseable
// certificate for the registry's JWKS, and no key belongs in the tree.
var testTokenKeyPEM, testTokenCertPEM = func() (string, string) {
	key, cert, err := registrytoken.GenerateSigningKeypair()
	if err != nil {
		panic(err)
	}
	return string(key), string(cert)
}()

func productionProfile() Profile {
	return Profile{
		SkalidImage:  "ghcr.io/hinkolas/skalid:v2.0.0",
		AuthSecret:   strings.Repeat("a", 32),
		RegistryHost: RegistryInternalHost,
		Production: &Production{
			ClusterName:        "acme",
			IngressHost:        "skali.example.com",
			RegistryDomain:     "registry.example.com",
			TokenKeyPEM:        testTokenKeyPEM,
			TokenCertPEM:       testTokenCertPEM,
			NodePullSecret:     "node-pull-secret",
			ACMEEmail:          "ops@example.com",
			Capabilities:       layout.Capabilities,
			DatabaseTier:       layout.TierSynchronous,
			DatabaseStorage:    "10Gi",
			RegistryStorage:    "20Gi",
			InstallationRecord: "version: \"1\"\ninstallationId: 0f0f\ncluster: production\n",
		},
	}
}

func TestConvergeRejectsLegacyRegistryBeforeApplying(t *testing.T) {
	for _, backend := range []string{"", layout.RegistryFilesystem} {
		profile := productionProfile()
		profile.Production.RegistryBackend = backend
		require.ErrorContains(t, Converge(t.Context(), nil, profile, nil), "requires migration to S3")
	}
}

// TestLocalRenderFrozen pins the local render byte-for-byte against
// goldens captured before the production profile existed. Any drift here
// forces a converge on every dev machine and defeats the warm fast path.
func TestLocalRenderFrozen(t *testing.T) {
	t.Parallel()
	profile := localProfile()
	sources := stageSources(profile)
	require.Len(t, sources, 11)

	frozen := map[string]int{
		"local-ownership.yaml":    1,
		"local-namespace.yaml":    0,
		"local-priority.yaml":     2,
		"local-issuer.yaml":       3,
		"local-edge.yaml":         4,
		"local-database.yaml":     5,
		"local-registry.yaml":     6,
		"local-skalid.yaml":       7,
		"local-edge-metrics.yaml": 9,
		"local-bootstrap.yaml":    10,
	}
	for name, index := range frozen {
		path := filepath.Join("testdata", name)
		// Refresh deliberately with UPDATE_GOLDEN=1 go test ./internal/bundle;
		// remember the refreshed bundle rolls a converge on every dev machine.
		if os.Getenv("UPDATE_GOLDEN") != "" {
			require.NoError(t, os.WriteFile(path, []byte(sources[index]), 0o644))
		}
		golden, err := os.ReadFile(path)
		require.NoError(t, err, name)
		require.Equal(t, string(golden), sources[index], name)
	}
	// Production-only stages contribute zero bytes locally.
	require.Empty(t, sources[8], "record stage must be empty locally")

	// The full hash including the vendored operator manifests (CNPG and
	// cert-manager, both applied locally) is frozen too.
	hashPath := filepath.Join("testdata", "local-hash.txt")
	if os.Getenv("UPDATE_GOLDEN") != "" {
		require.NoError(t, os.WriteFile(hashPath, []byte(Hash(profile)+"\n"), 0o644))
	}
	hashGolden, err := os.ReadFile(hashPath)
	require.NoError(t, err)
	require.Equal(t, strings.TrimSpace(string(hashGolden)), Hash(profile))
}

func TestProductionDatabaseTiers(t *testing.T) {
	t.Parallel()
	for tier, golden := range map[layout.Tier]string{
		layout.TierSingle:       "database-single.yaml",
		layout.TierAsynchronous: "database-asynchronous.yaml",
		layout.TierSynchronous:  "database-synchronous.yaml",
	} {
		profile := productionProfile()
		profile.Production.DatabaseTier = tier
		source := databaseYAML(profile)
		path := filepath.Join("testdata", golden)
		if os.Getenv("UPDATE_GOLDEN") != "" {
			require.NoError(t, os.WriteFile(path, []byte(source), 0o644))
		}
		expected, err := os.ReadFile(path)
		require.NoError(t, err, golden)
		require.Equal(t, string(expected), source, golden)
	}
}

// The PriorityClasses are API once pods name them: names, order, and the
// immutable values are pinned; none is the global default.
func TestPriorityClasses(t *testing.T) {
	t.Parallel()
	objects, err := Render(localProfile())
	require.NoError(t, err)
	require.Len(t, objects.Priority, 3)
	values := map[string]int64{}
	for _, object := range objects.Priority {
		require.Equal(t, "PriorityClass", object.GetKind())
		require.Equal(t, "scheduling.k8s.io/v1", object.GetAPIVersion())
		require.Empty(t, object.GetNamespace(), "cluster-scoped")
		// sigs.k8s.io/yaml decodes numbers as float64; the apply marshals
		// them back as plain integers.
		value, found := object.Object["value"].(float64)
		require.True(t, found, object.GetName())
		values[object.GetName()] = int64(value)
		globalDefault, _, _ := unstructured.NestedBool(object.Object, "globalDefault")
		require.False(t, globalDefault, object.GetName())
	}
	require.Equal(t, map[string]int64{
		layout.PriorityClassCritical: layout.PriorityClassCriticalValue,
		layout.PriorityClassHigh:     layout.PriorityClassHighValue,
		layout.PriorityClassNormal:   layout.PriorityClassNormalValue,
	}, values)
	// Every bundle pod template names the critical class.
	for _, stage := range [][]unstructured.Unstructured{objects.Database, objects.Registry, objects.Skalid} {
		for _, object := range stage {
			var class string
			switch object.GetKind() {
			case "Cluster":
				class, _, _ = unstructured.NestedString(object.Object, "spec", "priorityClassName")
			case "Deployment":
				class, _, _ = unstructured.NestedString(object.Object, "spec", "template", "spec", "priorityClassName")
			default:
				continue
			}
			require.Equal(t, layout.PriorityClassCritical, class, object.GetKind()+"/"+object.GetName())
		}
	}
}

func TestRenderProductionObjects(t *testing.T) {
	t.Parallel()
	profile := productionProfile()
	objects, err := Render(profile)
	require.NoError(t, err)

	// Issuer: one ClusterIssuer named skali on the production ACME
	// directory with the traefik http01 solver.
	require.Len(t, objects.Issuer, 1)
	issuer := objects.Issuer[0]
	require.Equal(t, "ClusterIssuer", issuer.GetKind())
	require.Equal(t, IssuerName, issuer.GetName())
	server, _, _ := unstructured.NestedString(issuer.Object, "spec", "acme", "server")
	require.Equal(t, ACMEProductionServer, server)
	email, _, _ := unstructured.NestedString(issuer.Object, "spec", "acme", "email")
	require.Equal(t, "ops@example.com", email)
	solvers, _, _ := unstructured.NestedSlice(issuer.Object, "spec", "acme", "solvers")
	require.Len(t, solvers, 1)

	// The staging override surfaces verbatim.
	staged := productionProfile()
	staged.Production.ACMEServer = "https://acme-staging-v02.api.letsencrypt.org/directory"
	require.Contains(t, issuerYAML(staged), "acme-staging-v02")

	// Edge: the default TLSOption enforces strict SNI so unknown hosts get
	// a refused handshake, not the self-signed default certificate.
	require.Len(t, objects.Edge, 1)
	edge := objects.Edge[0]
	require.Equal(t, "TLSOption", edge.GetKind())
	require.Equal(t, "default", edge.GetName())
	require.Equal(t, Namespace, edge.GetNamespace())
	strict, _, _ := unstructured.NestedBool(edge.Object, "spec", "sniStrict")
	require.True(t, strict)

	// Skalid: capabilities env, TLS ingress on the api domain.
	deployment := objects.Skalid[4]
	require.Equal(t, "Deployment", deployment.GetKind())
	raw, err := deployment.MarshalJSON()
	require.NoError(t, err)
	require.Contains(t, string(raw), `"SKALI_CAPABILITIES"`)
	require.Contains(t, string(raw), "application;database;object-storage;registry;edge")
	// The recorded cluster name is the installation's display name.
	require.Contains(t, string(raw), `"SKALI_INSTANCE_NAME"`)
	require.Contains(t, string(raw), `"value":"acme"`)

	// The platform edge: an explicit Certificate for the api domain and a
	// websecure IngressRoute splitting the platform domain by path, /api to
	// the daemon and everything else to the Studio (Traefik prioritizes
	// the longer match), plus the plain-HTTP redirect router.
	compress := objects.Skalid[6]
	require.Equal(t, "Middleware", compress.GetKind())
	require.Equal(t, "compress", compress.GetName())
	certificate := objects.Skalid[7]
	require.Equal(t, "Certificate", certificate.GetKind())
	require.Equal(t, "skalid-tls", certificate.GetName())
	certSecret, _, _ := unstructured.NestedString(certificate.Object, "spec", "secretName")
	require.Equal(t, "skalid-tls", certSecret)
	certIssuer, _, _ := unstructured.NestedString(certificate.Object, "spec", "issuerRef", "name")
	require.Equal(t, IssuerName, certIssuer)
	certNames, _, _ := unstructured.NestedStringSlice(certificate.Object, "spec", "dnsNames")
	require.Equal(t, []string{"skali.example.com"}, certNames)

	route := objects.Skalid[8]
	require.Equal(t, "IngressRoute", route.GetKind())
	require.Equal(t, "skalid", route.GetName())
	routeJSON, err := route.MarshalJSON()
	require.NoError(t, err)
	require.Contains(t, string(routeJSON), `"middlewares":[{"name":"compress"}]`,
		"the Studio compresses like every application route")
	points, _, _ := unstructured.NestedStringSlice(route.Object, "spec", "entryPoints")
	require.Equal(t, []string{"websecure"}, points)
	routeSecret, _, _ := unstructured.NestedString(route.Object, "spec", "tls", "secretName")
	require.Equal(t, "skalid-tls", routeSecret)
	skalidRoutes, _, _ := unstructured.NestedSlice(route.Object, "spec", "routes")
	require.Len(t, skalidRoutes, 1)
	rule := skalidRoutes[0].(map[string]any)
	require.Equal(t, "Host(`skali.example.com`) && PathPrefix(`/`)", rule["match"])
	require.Equal(t, "skalid", rule["services"].([]any)[0].(map[string]any)["name"])

	redirect := objects.Skalid[9]
	require.Equal(t, "IngressRoute", redirect.GetKind())
	require.Equal(t, "skalid-http", redirect.GetName())
	consoleRules, _, _ := unstructured.NestedSlice(redirect.Object, "spec", "routes")
	require.Contains(t, consoleRules[0].(map[string]any)["match"], "!PathPrefix(`/.well-known/acme-challenge/`)")
	redirectPoints, _, _ := unstructured.NestedStringSlice(redirect.Object, "spec", "entryPoints")
	require.Equal(t, []string{"web"}, redirectPoints)
	redirectJSON, err := redirect.MarshalJSON()
	require.NoError(t, err)
	require.Contains(t, string(redirectJSON), `"middlewares":[{"name":"redirect-https"}]`)

	// The edge identity route outranks the Host-scoped redirect router on
	// the plain entrypoint, so the kernel's probe through a tenant domain
	// reaches the daemon instead of a redirect to HTTPS.
	probe := objects.Skalid[10]
	require.Equal(t, "IngressRoute", probe.GetKind())
	require.Equal(t, "skalid-edge-probe", probe.GetName())
	probePoints, _, _ := unstructured.NestedStringSlice(probe.Object, "spec", "entryPoints")
	require.Equal(t, []string{"web"}, probePoints)
	probeRoutes, _, _ := unstructured.NestedSlice(probe.Object, "spec", "routes")
	require.EqualValues(t, 10000, probeRoutes[0].(map[string]any)["priority"])
	_, probeTLS, _ := unstructured.NestedMap(probe.Object, "spec", "tls")
	require.False(t, probeTLS)

	// Registry: token secret first, then the four base objects, the public
	// edge objects (shared redirect Middleware, Certificate, both routers)
	// last.
	require.Len(t, objects.Registry, 9)
	var pvc, registryDeployment, tokenSecret, registryConfig *unstructured.Unstructured
	var registryCertificate, registryRoute, registryRedirect, middleware *unstructured.Unstructured
	for index := range objects.Registry {
		switch objects.Registry[index].GetKind() {
		case "PersistentVolumeClaim":
			pvc = &objects.Registry[index]
		case "Deployment":
			registryDeployment = &objects.Registry[index]
		case "Secret":
			tokenSecret = &objects.Registry[index]
		case "ConfigMap":
			registryConfig = &objects.Registry[index]
		case "Certificate":
			registryCertificate = &objects.Registry[index]
		case "Middleware":
			middleware = &objects.Registry[index]
		case "IngressRoute":
			if objects.Registry[index].GetName() == "skali-registry-http" {
				registryRedirect = &objects.Registry[index]
			} else {
				registryRoute = &objects.Registry[index]
			}
		}
	}
	require.NotNil(t, pvc)
	require.NotNil(t, registryDeployment)
	size, _, _ := unstructured.NestedString(pvc.Object, "spec", "resources", "requests", "storage")
	require.Equal(t, "20Gi", size)
	selector, _, _ := unstructured.NestedStringMap(registryDeployment.Object,
		"spec", "template", "spec", "nodeSelector")
	require.Equal(t, map[string]string{"skali.dev/capability-registry": "true"}, selector)

	// Token auth: the registry config names the realm on the registry
	// domain and trusts the certificate the token secret carries; the
	// deployment mounts exactly that certificate.
	require.NotNil(t, registryConfig)
	configYML, _, _ := unstructured.NestedString(registryConfig.Object, "data", "config.yml")
	require.Contains(t, configYML, "realm: https://registry.example.com/token")
	require.Contains(t, configYML, "service: skali-registry")
	require.Contains(t, configYML, "issuer: skalid")
	require.Contains(t, configYML, "rootcertbundle: /etc/skali/registry-token/cert.pem")
	require.Contains(t, configYML, "jwks: /etc/skali/registry-token/jwks.json")
	require.NotNil(t, tokenSecret)
	require.Equal(t, "skali-registry-token", tokenSecret.GetName())
	// The JWKS trusts the signing key under the kid skalid's tokens carry.
	encodedJWKS, _, _ := unstructured.NestedString(tokenSecret.Object, "data", "jwks.json")
	jwks, err := base64.StdEncoding.DecodeString(encodedJWKS)
	require.NoError(t, err)
	signer, err := registrytoken.LoadSigner([]byte(testTokenKeyPEM))
	require.NoError(t, err)
	require.Contains(t, string(jwks), `"kid":"`+signer.KeyID()+`"`)
	require.Equal(t, "Secret", objects.Registry[0].GetKind(),
		"the token secret must precede the deployment that mounts it")
	deploymentJSON, err := registryDeployment.MarshalJSON()
	require.NoError(t, err)
	require.Contains(t, string(deploymentJSON), "/etc/skali/registry-token")
	require.Contains(t, string(deploymentJSON), `"path":"jwks.json"`)
	require.Contains(t, string(deploymentJSON), `"mountPath":"/etc/distribution"`)
	require.Contains(t, string(deploymentJSON), "skali-registry-token")

	// The registry edge binds the registry domain with its own explicit
	// certificate and routes the token realm to skalid; the shared redirect
	// Middleware rides this stage because it converges before skalid's.
	require.NotNil(t, registryCertificate)
	require.Equal(t, "skali-registry-tls", registryCertificate.GetName())
	registryCertNames, _, _ := unstructured.NestedStringSlice(registryCertificate.Object, "spec", "dnsNames")
	require.Equal(t, []string{"registry.example.com"}, registryCertNames)
	require.NotNil(t, registryRoute)
	registrySecret, _, _ := unstructured.NestedString(registryRoute.Object, "spec", "tls", "secretName")
	require.Equal(t, "skali-registry-tls", registrySecret)
	registryRoutes, _, _ := unstructured.NestedSlice(registryRoute.Object, "spec", "routes")
	require.Len(t, registryRoutes, 2)
	tokenRule := registryRoutes[0].(map[string]any)
	require.Equal(t, "Host(`registry.example.com`) && PathPrefix(`/token`)", tokenRule["match"])
	require.Equal(t, "skalid", tokenRule["services"].([]any)[0].(map[string]any)["name"])
	require.NotNil(t, registryRedirect)
	redirectRules, _, _ := unstructured.NestedSlice(registryRedirect.Object, "spec", "routes")
	require.Contains(t, redirectRules[0].(map[string]any)["match"], "!PathPrefix(`/.well-known/acme-challenge/`)")
	require.NotNil(t, middleware)
	require.Equal(t, "redirect-https", middleware.GetName())

	// Skalid learns the signing key and node secret from the token secret,
	// and hands build clients push refs on the public registry domain.
	require.Contains(t, string(raw), "SKALI_REGISTRY_TOKEN_KEY")
	require.Contains(t, string(raw), "SKALI_REGISTRY_NODE_SECRET")
	require.Contains(t, string(raw), `"SKALI_REGISTRY_PUSH_HOST"`)
	require.Contains(t, string(raw), `"value":"registry.example.com"`)

	// Record: the ConfigMap round-trips the canonical text exactly.
	require.Len(t, objects.Record, 1)
	record := objects.Record[0]
	require.Equal(t, "ConfigMap", record.GetKind())
	require.Equal(t, RecordName, record.GetName())
	text, _, _ := unstructured.NestedString(record.Object, "data", RecordKey)
	require.Equal(t, profile.Production.InstallationRecord, text)

	// The Studio shares the daemon and its HTTPS cookie policy.
	require.Contains(t, string(raw), `"SKALI_COOKIE_SECURE"`)
	require.NotContains(t, strings.Join(stageSources(profile), "\n"), "skali-web")

	// The vendored cert-manager manifest parses.
	certManager, err := ParseManifest(CertManagerManifest())
	require.NoError(t, err)
	require.NotEmpty(t, certManager)
}

func TestProductionHashProperties(t *testing.T) {
	t.Parallel()
	base := productionProfile()
	require.Equal(t, Hash(base), Hash(base))
	require.NotEqual(t, Hash(base), Hash(localProfile()))

	// Every production input moves the hash.
	for name, mutate := range map[string]func(*Production){
		"tier":            func(p *Production) { p.DatabaseTier = layout.TierSingle },
		"ingress":         func(p *Production) { p.IngressHost = "other.example.com" },
		"acme":            func(p *Production) { p.ACMEServer = "https://acme-staging-v02.api.letsencrypt.org/directory" },
		"record":          func(p *Production) { p.InstallationRecord = "version: \"1\"\ninstallationId: ffff\n" },
		"registry domain": func(p *Production) { p.RegistryDomain = "other-registry.example.com" },
		"token key":       func(p *Production) { p.TokenKeyPEM = "rotated" },
		"node secret":     func(p *Production) { p.NodePullSecret = "rotated" },
	} {
		changed := productionProfile()
		mutate(changed.Production)
		require.NotEqual(t, Hash(base), Hash(changed), name)
	}

	// The admin credentials must NOT move the production hash: they are
	// never persisted host-side, so a repeat run could not reproduce them.
	credentialed := productionProfile()
	credentialed.AdminEmail = "ops@example.com"
	credentialed.AdminPassword = "secret"
	require.Equal(t, Hash(base), Hash(credentialed))

	// Locally they stay part of the fingerprint (the state file records
	// them and the local converge applies the stage).
	localChanged := localProfile()
	localChanged.AdminPassword = "different"
	require.NotEqual(t, Hash(localProfile()), Hash(localChanged))
}

// The platform preference reaches skalid as an ordered semicolon-joined
// env var, and only when set: an unset preference must not move the
// rendered bytes or the bundle hash.
func TestProductionPlatformPreference(t *testing.T) {
	t.Parallel()
	plain := productionProfile()
	preferred := productionProfile()
	preferred.Production.PlatformPreference = []string{"linux/arm64", "linux/amd64"}

	plainSources := strings.Join(stageSources(plain), "\n")
	require.NotContains(t, plainSources, "SKALI_PLATFORM_PREFERENCE")

	preferredSources := strings.Join(stageSources(preferred), "\n")
	require.Contains(t, preferredSources, "SKALI_PLATFORM_PREFERENCE")
	require.Contains(t, preferredSources, "linux/arm64;linux/amd64",
		"the preference order must survive the env render")

	require.NotEqual(t, Hash(plain), Hash(preferred),
		"setting a preference must roll the bundle so skalid restarts with the env var")
}

// The production edge runs Traefik on every edge node and nowhere else,
// and reads PROXY protocol headers only from the operator's declared
// balancer addresses, on both entrypoints a balancer forwards.
func TestProductionEdgeTraefik(t *testing.T) {
	t.Parallel()
	chartValues := func(profile Profile) (string, map[string]any) {
		objects, err := Render(profile)
		require.NoError(t, err)
		require.Len(t, objects.EdgeTraefik, 1)
		text, _, _ := unstructured.NestedString(objects.EdgeTraefik[0].Object, "spec", "valuesContent")
		var values map[string]any
		require.NoError(t, yaml.Unmarshal([]byte(text), &values))
		return text, values
	}

	plain := productionProfile()
	text, values := chartValues(plain)
	requireEdgeHostPorts(t, values)
	selector, _, _ := unstructured.NestedStringMap(values, "nodeSelector")
	require.Equal(t, map[string]string{"skali.dev/capability-edge": "true"}, selector)
	require.NotContains(t, text, "proxyProtocol", "no balancer declared, no header honoured")

	balanced := productionProfile()
	balanced.Production.ProxyProtocolTrustedIPs = []string{"10.0.0.2/32", "2001:db8::/64"}
	_, values = chartValues(balanced)
	for _, entryPoint := range []string{"web", "websecure"} {
		trusted, _, _ := unstructured.NestedStringSlice(values, "ports", entryPoint, "proxyProtocol", "trustedIPs")
		require.Equal(t, []string{"10.0.0.2/32", "2001:db8::/64"}, trusted, entryPoint)
	}
	requireEdgeHostPorts(t, values)
	readTimeout, _, _ := unstructured.NestedString(values,
		"ports", "websecure", "transport", "respondingTimeouts", "readTimeout")
	require.Equal(t, EdgeReadTimeout, readTimeout, "the overlay keeps the websecure transport beside proxyProtocol")
	require.NotEqual(t, Hash(plain), Hash(balanced),
		"declaring a balancer must roll the edge so Traefik starts honouring it")
}

func TestProductionProfileValidation(t *testing.T) {
	t.Parallel()
	for field, mutate := range map[string]func(*Production){
		"ingress host":          func(p *Production) { p.IngressHost = "" },
		"registry domain":       func(p *Production) { p.RegistryDomain = "" },
		"registry token":        func(p *Production) { p.TokenKeyPEM = "" },
		"node pull secret":      func(p *Production) { p.NodePullSecret = "" },
		"acme email":            func(p *Production) { p.ACMEEmail = "" },
		"capabilities":          func(p *Production) { p.Capabilities = nil },
		"database tier":         func(p *Production) { p.DatabaseTier = "" },
		"database storage size": func(p *Production) { p.DatabaseStorage = "" },
		"registry storage size": func(p *Production) { p.RegistryStorage = "" },
		"installation record":   func(p *Production) { p.InstallationRecord = "" },
		"platform preference":   func(p *Production) { p.PlatformPreference = []string{"linux/riscv64"} },
		"proxy protocol":        func(p *Production) { p.ProxyProtocolTrustedIPs = []string{"10.0.0.2"} },
	} {
		profile := productionProfile()
		mutate(profile.Production)
		_, err := Render(profile)
		require.ErrorContains(t, err, field, field)
	}
}

func TestRegistryStorageStages(t *testing.T) {
	t.Parallel()
	profile := productionProfile()
	filesystem := Hash(profile)
	objects, err := Render(profile)
	require.NoError(t, err)
	before, after := registryStages(objects.Registry, false)
	require.Equal(t, objects.Registry, before)
	require.Empty(t, after)
	profile.Production.RegistryBackend = layout.RegistryS3
	profile.Production.RegistryStorage = ""
	objects, err = Render(profile)
	require.NoError(t, err)
	require.NotEqual(t, filesystem, Hash(profile))
	before, after = registryStages(objects.Registry, true)
	require.Len(t, after, 1)
	require.Equal(t, "Deployment", after[0].GetKind())
	var kinds []string
	for _, o := range before {
		kinds = append(kinds, o.GetKind())
	}
	require.Contains(t, kinds, "Service")
	require.Contains(t, kinds, "Secret")
	require.Contains(t, kinds, "Middleware")
	require.NotContains(t, kinds, "PersistentVolumeClaim")
	require.NotContains(t, kinds, "Deployment")
	registry := registryYAML(profile)
	for _, want := range []string{"forcepathstyle: true", "disable: true", "bucket: skali-registry", "skali-registry-s3", "RollingUpdate", "skali.dev/capability-registry"} {
		require.Contains(t, registry, want)
	}
	for _, absent := range []string{"filesystem:", "/var/lib/registry", "kubernetes.io/hostname", "skali-registry-data", "seaweed-platform"} {
		require.NotContains(t, registry, absent)
	}
	require.Contains(t, skalidYAML(profile), "SKALI_REGISTRY_S3")
	profile.Production.RegistryNode = "cp-1"
	_, err = Render(profile)
	require.ErrorContains(t, err, "local data node")
	profile.Production.RegistryNode = ""
	profile.Production.Capabilities = []string{layout.CapabilityApplication, layout.CapabilityDatabase, layout.CapabilityRegistry, layout.CapabilityEdge}
	_, err = Render(profile)
	require.ErrorContains(t, err, "object-storage")
	profile.Production.Capabilities = layout.Capabilities
	for _, host := range []string{RegistryInternalHost, profile.Production.RegistryDomain, profile.Production.RegistryDomain + ":443"} {
		profile.SkalidImage = host + "/skali/skalid:v1"
		_, err = Render(profile)
		require.ErrorContains(t, err, "before the managed registry")
	}
}

func TestRegistryRolloutByHostCount(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, backend string
		hosts         []string
		replicas      int32
	}{
		{"legacy", "", nil, 1},
		{"filesystem", layout.RegistryFilesystem, nil, 1},
		{"singleton", layout.RegistryS3, []string{"cp"}, 1},
		{"pair", layout.RegistryS3, []string{"cp", "worker"}, 2},
		{"spare host", layout.RegistryS3, []string{"a", "b", "c"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := productionProfile()
			p.Production.RegistryBackend = tc.backend
			p.Production.RegistryHosts = tc.hosts
			objects, err := Render(p)
			require.NoError(t, err)
			var dep appsv1.Deployment
			var pdb policyv1.PodDisruptionBudget
			for _, obj := range objects.Registry {
				switch obj.GetKind() {
				case "Deployment":
					require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &dep))
				case "PodDisruptionBudget":
					require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &pdb))
				}
			}
			require.Equal(t, tc.replicas, *dep.Spec.Replicas)
			pod := dep.Spec.Template.Spec
			if tc.backend != layout.RegistryS3 {
				require.Empty(t, pdb.Name)
				require.Equal(t, appsv1.RecreateDeploymentStrategyType, dep.Spec.Strategy.Type)
				return
			}
			require.Equal(t, "skali-registry", pdb.Name)
			require.Equal(t, dep.Spec.Selector, pdb.Spec.Selector)
			require.Equal(t, 1, pdb.Spec.MaxUnavailable.IntValue())
			require.Equal(t, 0, dep.Spec.Strategy.RollingUpdate.MaxUnavailable.IntValue())
			require.Equal(t, 1, dep.Spec.Strategy.RollingUpdate.MaxSurge.IntValue())
			require.Equal(t, "/", pod.Containers[0].ReadinessProbe.HTTPGet.Path)
			require.NotNil(t, pod.Containers[0].Lifecycle.PreStop.Sleep)
			require.Contains(t, registryYAML(p), "draintimeout: 20s")
			require.NotNil(t, pod.Containers[0].LivenessProbe.TCPSocket)
			require.Equal(t, map[string]string{layout.CapabilityLabel(layout.CapabilityRegistry): "true"}, pod.NodeSelector)
			if tc.replicas == 2 {
				terms := pod.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution
				require.Len(t, terms, 1)
				require.Equal(t, "kubernetes.io/hostname", terms[0].TopologyKey)
				require.Equal(t, []string{"pod-template-hash"}, terms[0].MatchLabelKeys)
				require.Equal(t, dep.Spec.Selector, terms[0].LabelSelector)
			}
		})
	}
}
