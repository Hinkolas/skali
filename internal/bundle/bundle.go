// Package bundle defines the installer-owned skali-system bundle: the
// blessed operators (CNPG; Traefik ships with k3s itself), the bootstrap
// Postgres cluster, the managed registry, and skalid, plus
// the ordered apply engine over server-side apply under the installer
// field manager. The local `skali dev` installation and the production
// installer share these definitions. For an S3 registry, skalid publishes
// the storage credentials and rolls the registry via one pod annotation.
package bundle

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/Hinkolas/skali/internal/edge"
	"github.com/Hinkolas/skali/internal/kube"
	"github.com/Hinkolas/skali/internal/layout"
	"github.com/Hinkolas/skali/internal/manifest"
	"github.com/Hinkolas/skali/internal/platform"
	"github.com/Hinkolas/skali/internal/registrys3"
	"github.com/Hinkolas/skali/internal/registrytoken"
)

// Pinned component versions of this bundle release. cert-manager ships in
// the bundle and applies under both profiles: production issues route
// certificates through ACME, the local platform through a private CA the
// CLI generated, so `tls: automatic` behaves the same on both.
const (
	Namespace   = "skali-system"
	CNPGVersion = "1.30.1"
	// CNPGOperatorImage is the operator image the vendored manifest
	// deploys, exported so local dev can pre-pull it into the cluster.
	CNPGOperatorImage = "ghcr.io/cloudnative-pg/cloudnative-pg:" + CNPGVersion
	// BootstrapPostgresImage pins skali-db's postgres image to the
	// substrate catalog's PostgreSQL 18 image, frozen against operator
	// default drift and pre-pullable. An upgrade's bundle converge rolls
	// skali-db onto a new pin, so a change takes the same review as a pool
	// patch (docs/postgres-patch-updates.md). Never pin below a previously
	// running major: CNPG refuses downgrades.
	BootstrapPostgresImage = "ghcr.io/cloudnative-pg/postgresql:18.7-system-trixie"
	// CertManagerVersion pins the vendored cert-manager release.
	CertManagerVersion = "1.21.2"
	// CertManagerNamespace is the namespace the vendored manifest creates;
	// cert-manager reads cluster-scoped issuer secrets from it.
	CertManagerNamespace = "cert-manager"
	// CAIssuerSecretName names the kubernetes.io/tls Secret holding the
	// local platform's private CA, which the skali ClusterIssuer signs
	// with under the local profile.
	CAIssuerSecretName = "skali-ca"
	// RegistryImage is CNCF Distribution 3, which reads its config from
	// /etc/distribution and trusts token keys from the rendered JWKS (see
	// registrytoken.TrustedKeySet).
	RegistryImage = "registry:3.1.2"
	// RegistryNodePort is the stable node port the host maps its loopback
	// registry port onto.
	RegistryNodePort = 30500
	// PoolNodePortMin..Max bound the loopback NodePort range the local
	// platform assigns to postgres pools; S3NodePort sits just above it
	// for the dev object store gateway. skali dev maps the identical
	// numbers on 127.0.0.1 at cluster create, so allocation caps at nine
	// live pools with host access. Managed clusters never allocate any of
	// these. Defined here (not in substrate) because the CLI's localdev
	// package must share them without importing the substrate.
	PoolNodePortMin = 30501
	PoolNodePortMax = 30509
	S3NodePort      = 30510
	// RegistryInternalHost names the managed registry in production
	// artifact references. It never resolves in DNS (.internal is reserved
	// for private use): every node's containerd maps it onto the local
	// registry NodePort through registries.yaml, exactly like
	// localhost:5510 locally.
	RegistryInternalHost = "registry.skali.internal"
	// IssuerName is the ClusterIssuer every issued route certificate binds
	// to; the edge package owns the name, re-exported here for the bundle's
	// callers.
	IssuerName = edge.IssuerName
	// ACMEProductionServer is the default ACME directory.
	ACMEProductionServer = "https://acme-v02.api.letsencrypt.org/directory"
	// RecordName and RecordKey locate the in-cluster installation record
	// that skalid imports on first boot (observation only; mutation
	// authority over bootstrap resources stays with the installer).
	RecordName = "skali-installation"
	RecordKey  = "installation.yaml"
	// HashAnnotation carries Hash() of the last fully converged bundle on
	// the skali-system namespace. It is stamped only after a converge
	// proved out end to end, and the plain namespace apply at the start of
	// the next converge clears it, so a half-applied bundle never looks
	// current.
	HashAnnotation = "skali.dev/bundle-hash"
)

// OperatorNamespaces are the namespaces the vendored operator manifests
// create; scoped uninstall removes them last.
var OperatorNamespaces = []string{"cnpg-system", "cert-manager"}

//go:embed assets/cnpg-1.30.1.yaml
var cnpgManifest []byte

// CNPGManifest is the pinned operator install manifest. The upstream
// operator Deployment ships imagePullPolicy Always; the bundle rewrites it
// to IfNotPresent so a pre-pulled, version-pinned operator image never
// re-contacts the registry on pod start (the same image also runs as the
// bootstrap-controller initContainer in every CNPG postgres pod).
func CNPGManifest() []byte {
	return bytes.Replace(cnpgManifest,
		[]byte("imagePullPolicy: Always"),
		[]byte("imagePullPolicy: IfNotPresent"), 1)
}

//go:embed assets/cert-manager-1.21.2.yaml
var certManagerManifest []byte

// CertManagerManifest is the pinned cert-manager install manifest; both
// profiles apply it. Its Deployments already pull IfNotPresent.
func CertManagerManifest() []byte { return certManagerManifest }

// CertManagerImages lists the images the vendored manifest deploys,
// exported so local dev can pre-pull them into the cluster.
func CertManagerImages() []string {
	return []string{
		"quay.io/jetstack/cert-manager-controller:v" + CertManagerVersion,
		"quay.io/jetstack/cert-manager-webhook:v" + CertManagerVersion,
		"quay.io/jetstack/cert-manager-cainjector:v" + CertManagerVersion,
	}
}

// Profile parameterizes one installation of the bundle.
type Profile struct {
	// SkalidImage is the control-plane image reference; local dev imports
	// a working-tree build, production installs published bootstrap
	// images.
	SkalidImage string
	// SkalidImageID is the content identity behind SkalidImage, stamped
	// as a pod-template annotation so a rebuilt image rolls the skalid
	// deployment even under an unchanged mutable tag. Empty omits the
	// annotation (immutable production tags roll by reference alone).
	SkalidImageID string
	// AuthSecret keys skalid's at-rest encryption.
	AuthSecret string
	// AdminEmail and AdminPassword bootstrap the first operator user.
	AdminEmail    string
	AdminPassword string
	// RegistryHost names the registry in artifact references as seen by
	// build clients and nodes (localhost:5510 in the local profile,
	// RegistryInternalHost in production).
	RegistryHost string
	// Production selects the production shape of the bundle: the ACME
	// skali issuer, a tier-sized database, capability-pinned placement,
	// the public registry ingress, and the in-cluster installation record.
	// Nil renders the local development shape, which requires Local.
	Production *Production
	// Local parameterizes the local development shape: the private CA the
	// skali ClusterIssuer signs route certificates with. Required when
	// Production is nil; ignored otherwise.
	Local *Local
}

// Local parameterizes the local-only parts of the bundle.
type Local struct {
	// CACertPEM and CAKeyPEM are the CLI-generated development CA. The
	// certificate is what the developer's trust store holds; the key
	// reaches cert-manager as the issuer secret and never leaves the
	// machine otherwise.
	CACertPEM string
	CAKeyPEM  string
}

func (l *Local) validate() error {
	if l == nil {
		return errors.New("bundle: local profile: the development CA is required")
	}
	if l.CACertPEM == "" || l.CAKeyPEM == "" {
		return errors.New("bundle: local profile: the development CA certificate and key are required")
	}
	return nil
}

// Production parameterizes the production-only parts of the bundle. Every
// field except ACMEServer is required; Render validates before rendering.
type Production struct {
	// ClusterName is the operator-chosen name recorded at init (cluster in
	// init.yaml, "production" by default). skalid reports it as the
	// installation's display name.
	ClusterName string
	// IngressHost is the public api/ui domain (endpoints.api in
	// init.yaml); it becomes the skalid ingress host and certificate
	// subject.
	IngressHost string
	// RegistryDomain is the public managed-registry domain
	// (endpoints.registry in init.yaml): the registry ingress host, its
	// certificate subject, and the host of the token realm the registry
	// advertises in its 401 challenge.
	RegistryDomain string
	// TokenKeyPEM and TokenCertPEM are the registry token signing keypair
	// the installer generated (or reused) at init: skalid signs with the
	// key, the registry trusts the certificate offline.
	TokenKeyPEM  string
	TokenCertPEM string
	// NodePullSecret is the shared credential containerd presents from
	// registries.yaml; skalid grants it pull-only tokens.
	NodePullSecret string
	// ACMEEmail registers the ACME account behind the skali cluster
	// issuer.
	ACMEEmail string
	// ACMEServer overrides the ACME directory URL; empty selects the
	// Let's Encrypt production endpoint. Test installations whose port 80
	// is not publicly reachable point it at the staging endpoint so
	// pending issuance never burns production rate limits.
	ACMEServer string
	// Capabilities is the union of node capabilities in the layout, in
	// display order; rendered semicolon-delimited into SKALI_CAPABILITIES.
	Capabilities []string
	// DatabaseTier sizes the bootstrap CNPG cluster: one instance for
	// single, two for asynchronous, three with quorum replication for
	// synchronous.
	DatabaseTier layout.Tier
	// DatabaseStorage and RegistryStorage size the installer-owned
	// volumes (Kubernetes quantities, for example 10Gi).
	DatabaseStorage     string
	RegistryStorage     string
	RegistryBackend     string
	RegistryMigrationID string
	// RegistryHosts carries sorted eligible host names for S3 rollout and sizing.
	RegistryHosts []string
	// RegistryNode pins the installer-owned local-path volume after the
	// first reconciled initialization. Empty retains legacy
	// capability-only placement.
	RegistryNode string
	// ProxyProtocolTrustedIPs lists the addresses (IPs or CIDRs) of the
	// operator's TCP load balancer in front of the edge nodes. Traefik reads
	// a PROXY protocol header from connections they open, and only from
	// them, so the visitor's address survives the balancer. Empty disables
	// PROXY protocol: every peer is the client itself.
	ProxyProtocolTrustedIPs []string
	// PlatformPreference is the cluster's ordered build platform
	// preference for mixed-architecture clusters, read from the
	// installation record. It reaches skalid as the
	// SKALI_PLATFORM_PREFERENCE environment variable; order carries
	// meaning and must never be sorted. Empty omits the variable and
	// keeps multi-arch builds.
	PlatformPreference []string
	// InstallationRecord is the canonical YAML of the root-owned
	// installation record; it is published as the skali-installation
	// ConfigMap. The record must never carry credentials, and its
	// canonical form must omit volatile fields: the text is a bundle-hash
	// input, so anything that changes on every write would defeat the
	// unchanged-bundle fast path.
	InstallationRecord string
}

func (p *Production) validate() error {
	if p.RegistryMigrationID != "" && (p.RegistryBackend != layout.RegistryS3 || uuid.Validate(p.RegistryMigrationID) != nil) {
		return errors.New("invalid registry migration ID")
	}
	if err := layout.ValidateRegistryBackend(p.RegistryBackend); err != nil {
		return err
	}
	switch {
	case p.IngressHost == "":
		return errors.New("bundle: production profile: ingress host is required")
	case p.RegistryDomain == "":
		return errors.New("bundle: production profile: registry domain is required")
	case p.TokenKeyPEM == "" || p.TokenCertPEM == "":
		return errors.New("bundle: production profile: registry token keypair is required")
	case !validTokenCert(p.TokenCertPEM):
		return errors.New("bundle: production profile: registry token certificate is not an ECDSA P-256 certificate")
	case p.NodePullSecret == "":
		return errors.New("bundle: production profile: node pull secret is required")
	case p.ACMEEmail == "":
		return errors.New("bundle: production profile: acme email is required")
	case len(p.Capabilities) == 0:
		return errors.New("bundle: production profile: capabilities are required")
	case p.DatabaseTier == "":
		return errors.New("bundle: production profile: database tier is required")
	case p.DatabaseStorage == "":
		return errors.New("bundle: production profile: database storage size is required")
	case p.RegistryBackend == layout.RegistryS3 && (!slices.Contains(p.Capabilities, layout.CapabilityObjectStorage) || !slices.Contains(p.Capabilities, layout.CapabilityRegistry)):
		return errors.New("bundle: S3 registry requires object-storage and registry capabilities")
	case p.RegistryBackend == layout.RegistryS3 && p.RegistryNode != "":
		return errors.New("bundle: S3 registry cannot have a local data node")
	case p.RegistryBackend != layout.RegistryS3 && p.RegistryStorage == "":
		return errors.New("bundle: production profile: registry storage size is required")
	case p.InstallationRecord == "":
		return errors.New("bundle: production profile: installation record is required")
	}
	for _, trusted := range p.ProxyProtocolTrustedIPs {
		if _, err := netip.ParsePrefix(trusted); err != nil {
			return fmt.Errorf("bundle: production profile: proxy protocol trusted address %q is not a CIDR", trusted)
		}
	}
	for _, platform := range p.PlatformPreference {
		if platform != manifest.PlatformAMD64 && platform != manifest.PlatformARM64 {
			return fmt.Errorf("bundle: production profile: unknown platform preference %q", platform)
		}
	}
	return nil
}

// ingressClassName is the class every bundle route uses: the managed k3s
// edge is always traefik.
func (p *Production) ingressClassName() string {
	return "traefik"
}

// Objects renders the skalid-independent and skalid parts of the bundle
// as ordered stages; every stage must be applied and healthy before the
// next starts.
type Objects struct {
	// Namespace precedes everything.
	Namespace []unstructured.Unstructured
	// Ownership installs the identity admission contract before the daemon.
	Ownership []unstructured.Unstructured
	// Priority is the three PriorityClasses (skali-critical, skali-high,
	// skali-normal); it precedes every pod that references one, which is
	// every pod the bundle and skalid render.
	Priority []unstructured.Unstructured
	// Issuer is the ClusterIssuer named skali (requires cert-manager):
	// ACME under production, the development CA (preceded by its Secret)
	// under the local profile.
	Issuer []unstructured.Unstructured
	// Edge is the strict-SNI TLS policy on the Traefik edge. Both profiles.
	Edge []unstructured.Unstructured
	// Database is the CNPG cluster (requires the operator).
	Database []unstructured.Unstructured
	// Registry is the managed OCI registry.
	Registry []unstructured.Unstructured
	// Skalid is the control plane with its RBAC, service, and edge route.
	Skalid []unstructured.Unstructured
	// Record is the in-cluster installation record; empty under the local
	// profile.
	Record []unstructured.Unstructured
	// EdgeTraefik configures the k3s Traefik chart: per-router Prometheus
	// series and the exposed metrics port for the skalid edge-traffic
	// sampler, and cross-namespace backends so an environment's bucket
	// routes can reach the platform's S3 gateway. Both profiles.
	EdgeTraefik []unstructured.Unstructured
	// BootstrapUser creates the first operator user.
	BootstrapUser []unstructured.Unstructured
}

// stageSources renders the ordered stage manifests; Render parses them and
// Hash fingerprints them, so the two always agree on the bundle's content.
// Local-only and production-only stages render empty for the other
// profile, contributing zero bytes to the hash.
func stageSources(profile Profile) []string {
	return []string{
		namespaceYAML(),
		ownershipYAML(),
		priorityYAML(),
		issuerYAML(profile),
		edgeYAML(profile),
		databaseYAML(profile),
		registryYAML(profile),
		skalidYAML(profile),
		recordYAML(profile),
		edgeTraefikYAML(profile),
		// Bootstrap must stay last: Hash blanks the final source under
		// production because the generated password never reproduces.
		bootstrapYAML(profile),
	}
}

// ValidateBootstrapImage rejects a circular dependency on the registry
// whose storage skalid must provision, including explicit registry ports.
func ValidateBootstrapImage(image, registryDomain string) error {
	host, _, qualified := strings.Cut(image, "/")
	if qualified {
		host, _, _ = strings.Cut(host, ":")
		if strings.EqualFold(host, RegistryInternalHost) || strings.EqualFold(host, registryDomain) {
			return errors.New("bundle: skalid must be pullable before the managed registry starts")
		}
	}
	return nil
}

// Render produces every skali-owned bundle object for the profile.
func Render(profile Profile) (*Objects, error) {
	if profile.Production != nil {
		if profile.Production.RegistryBackend == layout.RegistryS3 {
			if err := ValidateBootstrapImage(profile.SkalidImage, profile.Production.RegistryDomain); err != nil {
				return nil, err
			}
		}
		if err := profile.Production.validate(); err != nil {
			return nil, err
		}
	} else if err := profile.Local.validate(); err != nil {
		return nil, err
	}
	objects := &Objects{}
	targets := []*[]unstructured.Unstructured{
		&objects.Namespace,
		&objects.Ownership,
		&objects.Priority,
		&objects.Issuer,
		&objects.Edge,
		&objects.Database,
		&objects.Registry,
		&objects.Skalid,
		&objects.Record,
		&objects.EdgeTraefik,
		&objects.BootstrapUser,
	}
	for index, source := range stageSources(profile) {
		parsed, err := ParseManifest([]byte(source))
		if err != nil {
			return nil, err
		}
		*targets[index] = parsed
	}
	return objects, nil
}

// Hash fingerprints everything a profile's converge would apply, the
// vendored operator manifests included: it changes exactly when a full
// converge could change the cluster. Production excludes the
// bootstrap-user stage: the admin password is never persisted host-side,
// so a repeat run could not reproduce it, and the account is created by a
// separate one-shot step outside the converge anyway. The local profile
// keeps it (localdev records the credentials, and its converge applies the
// stage).
func Hash(profile Profile) string {
	digest := sha256.New()
	// The patched manifest, exactly what ApplyManifest applies: a rewrite
	// there must move the hash and yield a converge.
	digest.Write(CNPGManifest())
	digest.Write(certManagerManifest)
	sources := stageSources(profile)
	if profile.Production != nil {
		sources[len(sources)-1] = ""
	}
	for _, source := range sources {
		digest.Write([]byte(source))
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// ParseManifest splits one multi-document YAML manifest into unstructured
// objects, dropping empty documents.
func ParseManifest(manifest []byte) ([]unstructured.Unstructured, error) {
	var objects []unstructured.Unstructured
	for document := range strings.SplitSeq(string(manifest), "\n---") {
		document = strings.TrimSpace(document)
		if document == "" || strings.HasPrefix(document, "#") && !strings.Contains(document, "\n") {
			continue
		}
		var object map[string]any
		if err := yaml.Unmarshal([]byte(document), &object); err != nil {
			return nil, fmt.Errorf("bundle: parse manifest document: %w", err)
		}
		if len(object) == 0 {
			continue
		}
		objects = append(objects, unstructured.Unstructured{Object: object})
	}
	return objects, nil
}

func namespaceYAML() string {
	return `apiVersion: v1
kind: Namespace
metadata:
  name: ` + Namespace + `
  labels:
    skali.dev/system: "true"
`
}

// priorityYAML renders the PriorityClasses. Values are immutable once the
// classes exist (a change means delete and recreate during converge), so
// they are final; none is the global default, every skali-rendered pod
// names its class explicitly.
func priorityYAML() string {
	return fmt.Sprintf(`apiVersion: scheduling.k8s.io/v1
kind: PriorityClass
metadata:
  name: %[1]s
value: %[2]d
globalDefault: false
description: Skali itself (skalid, registry, studio, object storage, managed databases); preempts application pods.
---
apiVersion: scheduling.k8s.io/v1
kind: PriorityClass
metadata:
  name: %[3]s
value: %[4]d
globalDefault: false
description: Applications of high priority environments; preempt normal ones when resources are tight.
---
apiVersion: scheduling.k8s.io/v1
kind: PriorityClass
metadata:
  name: %[5]s
value: %[6]d
globalDefault: false
description: Applications of normal priority environments; yield to high priority ones.
`, layout.PriorityClassCritical, layout.PriorityClassCriticalValue,
		layout.PriorityClassHigh, layout.PriorityClassHighValue,
		layout.PriorityClassNormal, layout.PriorityClassNormalValue)
}

// issuerYAML renders the ClusterIssuer every `tls: automatic` route binds
// to. Production issues through ACME; the local platform issues from the
// development CA, whose material precedes the issuer as a kubernetes.io/tls
// Secret in the cert-manager namespace (the vendored manifest creates the
// namespace, and cert-manager reads cluster-scoped issuer secrets there).
func issuerYAML(profile Profile) string {
	if profile.Production == nil {
		local := profile.Local
		if local == nil {
			return ""
		}
		return fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata:
  name: %[1]s
  namespace: %[2]s
type: kubernetes.io/tls
data:
  tls.crt: %[3]s
  tls.key: %[4]s
---
apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata:
  name: %[5]s
spec:
  ca:
    secretName: %[1]s
`, CAIssuerSecretName, CertManagerNamespace,
			base64.StdEncoding.EncodeToString([]byte(local.CACertPEM)),
			base64.StdEncoding.EncodeToString([]byte(local.CAKeyPEM)),
			IssuerName)
	}
	server := profile.Production.ACMEServer
	if server == "" {
		server = ACMEProductionServer
	}
	return fmt.Sprintf(`apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata:
  name: %[1]s
spec:
  acme:
    email: %[2]s
    server: %[3]s
    privateKeySecretRef:
      name: skali-acme-account
    solvers:
      - http01:
          ingress:
            ingressClassName: %[4]s
`, IssuerName, profile.Production.ACMEEmail, server, profile.Production.ingressClassName())
}

// edgeYAML renders the edge-wide TLS policy: with strict SNI, Traefik
// refuses the TLS handshake for any hostname it holds no certificate for
// (wildcard DNS pointing spare subdomains at the cluster gets a closed
// connection, not the self-signed default certificate, which HSTS-preloaded
// TLDs like .dev escalate into a non-bypassable browser error). The object
// must be named "default" to bind as the entrypoint default, and Traefik
// tolerates only one such object cluster-wide; it lives in skali-system so
// uninstall removes it with the namespace. Both profiles: locally a host
// without an issued certificate gets the same closed handshake as on a
// cluster instead of Traefik's self-signed default.
func edgeYAML(profile Profile) string {
	return `apiVersion: traefik.io/v1alpha1
kind: TLSOption
metadata:
  name: default
  namespace: ` + Namespace + `
spec:
  sniStrict: true
`
}

// EdgeReadTimeout bounds how long the HTTPS edge reads one request,
// body included. Traefik's 60-second default cut off registry pushes from
// slow connections: a layer goes up as a single PATCH, so the limit caps
// layer size by bandwidth, not inactivity. Thirty minutes carries a
// 790 MB layer at 440 KB/s, the rate it was observed failing at. Traefik
// sets this per entrypoint, not per route, so every HTTPS route shares it:
// a client dripping a request holds its connection open this long.
const EdgeReadTimeout = "30m"

// edgeTraefikYAML overlays the k3s Traefik chart (helm-controller merges a
// HelmChartConfig's values into the chart it ships). Metrics: per-router
// Prometheus series and the metrics port exposed, for the skalid edge
// sampler. Cross-namespace backends: an environment's bucket routes point
// at the S3 gateway Service in the platform namespace, which the
// Kubernetes CRD provider refuses by default. Only skalid renders
// IngressRoutes (tenants hold no cluster access), so the global toggle
// widens nothing a manifest can reach. skali owns this object;
// operator-authored traefik HelmChartConfigs are unsupported. Both
// profiles: the local k3d edge is the same Traefik. Request read time:
// see EdgeReadTimeout.
//
// Client addresses: Traefik binds ports 80 and 443 on every edge node
// itself (a DaemonSet with host ports; production pins it there by
// capability label, a local node carries none), and its Service is a
// plain ClusterIP, so k3s's ServiceLB stays out of the path. ServiceLB
// masqueraded every connection it forwarded, and even with the Local
// traffic policy kube-proxy only bypassed it for the node addresses
// ServiceLB published (the public ones when a node declares any), so a
// load balancer reaching the nodes over a private network still delivered
// an internal 10.42.x.x address. A host port keeps the visitor's address
// whichever node address a connection arrives at. Nodes without the edge
// capability no longer answer on 80 and 443. A host port cannot be held
// twice on one node, so the DaemonSet rolls one node at a time without
// surge: an update restarts each edge node's Traefik in place, about a
// second each. With an operator's TCP load balancer in front, the peer
// is the balancer; ProxyProtocolTrustedIPs makes Traefik read the
// visitor's address from the balancer's PROXY protocol header, honoured
// from those peers only and optional from them, so the balancer can
// start sending it after the upgrade without a cutover window.
func edgeTraefikYAML(profile Profile) string {
	placement := ""
	proxyProtocol := ""
	if production := profile.Production; production != nil {
		placement = fmt.Sprintf(`
    nodeSelector:
      %s: "%s"`, layout.CapabilityLabel(layout.CapabilityEdge), layout.CapabilityLabelValue)
		if len(production.ProxyProtocolTrustedIPs) > 0 {
			quoted := make([]string, len(production.ProxyProtocolTrustedIPs))
			for i, trusted := range production.ProxyProtocolTrustedIPs {
				quoted[i] = fmt.Sprintf("%q", trusted)
			}
			proxyProtocol = fmt.Sprintf(`
        proxyProtocol:
          trustedIPs: [%s]`, strings.Join(quoted, ", "))
		}
	}

	return fmt.Sprintf(`apiVersion: helm.cattle.io/v1
kind: HelmChartConfig
metadata:
  name: traefik
  namespace: kube-system
spec:
  valuesContent: |-
    deployment:
      kind: DaemonSet%s
    updateStrategy:
      type: RollingUpdate
      rollingUpdate:
        maxUnavailable: 1
        maxSurge: 0
    service:
      spec:
        type: ClusterIP
    metrics:
      prometheus:
        addRoutersLabels: true
    ports:
      metrics:
        expose:
          default: true
      web:
        hostPort: 80%s
      websecure:
        hostPort: 443
        transport:
          respondingTimeouts:
            readTimeout: %s%s
    providers:
      kubernetesCRD:
        allowCrossNamespace: true
`, placement, proxyProtocol, EdgeReadTimeout, proxyProtocol)
}

func databaseYAML(profile Profile) string {
	instances := 1
	storage := "1Gi"
	affinity := ""
	synchronous := ""
	if production := profile.Production; production != nil {
		instances = layout.TierInstances(production.DatabaseTier)
		storage = production.DatabaseStorage
		// The affinity block renders only in production: local k3d nodes
		// carry no capability labels and would strand the pod Pending.
		affinity = "\n  affinity:\n    nodeSelector:\n      " +
			layout.CapabilityLabel(layout.CapabilityDatabase) + `: "true"`
		if production.DatabaseTier == layout.TierSynchronous {
			// Three instances leave two standbys; transactions wait for
			// any one of them (quorum "any 1 of 2").
			synchronous = "\n  postgresql:\n    synchronous:\n      method: any\n      number: 1"
		}
	}
	return fmt.Sprintf(`apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: skali-db
  namespace: %[1]s
spec:
  imageName: %[6]s
  instances: %[2]d
  priorityClassName: %[7]s
  storage:
    size: %[3]s%[4]s%[5]s
  bootstrap:
    initdb:
      database: skali
      owner: skali
`, Namespace, instances, storage, affinity, synchronous, BootstrapPostgresImage, layout.PriorityClassCritical)
}

// recordYAML publishes the canonical installation record for skalid to
// import on first boot. Production only.
func recordYAML(profile Profile) string {
	if profile.Production == nil {
		return ""
	}
	object := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      RecordName,
			"namespace": Namespace,
			"labels":    map[string]any{"skali.dev/system": "true"},
		},
		"data": map[string]any{RecordKey: profile.Production.InstallationRecord},
	}
	// Marshal (via JSON) sorts keys, so the output is deterministic; a
	// map of strings cannot fail to encode.
	data, _ := yaml.Marshal(object)
	return string(data)
}

func registryYAML(profile Profile) string {
	storage := "5Gi"
	placement := ""
	serverConfig := ""
	tokenPrefix := ""
	ingressSuffix := ""
	certMount := ""
	certVolume := ""
	if production := profile.Production; production != nil {
		storage = production.RegistryStorage
		// Only nodes with the registry capability can serve images.
		placement = "\n      nodeSelector:\n        " +
			layout.CapabilityLabel(layout.CapabilityRegistry) + `: "true"`
		if production.RegistryNode != "" {
			// The local-path volume provisions on first
			// consumption and pins to its node forever, so pod and volume
			// must agree on the node up front.
			placement += "\n        kubernetes.io/hostname: " + production.RegistryNode
		}
		// Production requires the registry token protocol: the 401
		// challenge points clients at the token realm on the registry
		// domain, and the registry verifies minted tokens offline against
		// the signing certificate.
		serverConfig = "\n    auth:\n      token:\n        realm: https://" +
			production.RegistryDomain + "/token" +
			"\n        service: " + registrytoken.Service +
			"\n        issuer: " + registrytoken.Issuer +
			"\n        rootcertbundle: /etc/skali/registry-token/cert.pem" +
			"\n        jwks: /etc/skali/registry-token/jwks.json"
		certMount = "\n            - name: token-cert\n              mountPath: /etc/skali/registry-token"
		certVolume = "\n        - name: token-cert\n          secret:\n            secretName: skali-registry-token" +
			"\n            items:\n              - key: cert.pem\n                path: cert.pem" +
			"\n              - key: jwks.json\n                path: jwks.json"
		tokenPrefix = registryTokenSecretYAML(production)
		ingressSuffix = registryIngressYAML(production)
	}
	claim := fmt.Sprintf(`---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: skali-registry-data
  namespace: %s
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: %s
`, Namespace, storage)
	backend := `      filesystem:
        rootdirectory: /var/lib/registry`
	mount := `            - name: data
              mountPath: /var/lib/registry
`
	volume := `        - name: data
          persistentVolumeClaim:
            claimName: skali-registry-data
`
	replicas := 1
	annotations, budget := "", ""
	strategy := "Recreate"
	extra := ""
	if profile.Production != nil && profile.Production.RegistryBackend == layout.RegistryS3 {
		claim, mount, volume = "", "", ""
		// Isolate revisions for anti-affinity: a surge pod can share an
		// old pod's host, but its own peer must run on another node.
		strategy = `RollingUpdate
    rollingUpdate:
      maxSurge: 1
      maxUnavailable: 0`
		hosts := profile.Production.RegistryHosts
		// A nodeSelector change on the node does not move a running pod.
		// Roll on host changes even if the replica count stays the same.
		hostHash := sha256.Sum256([]byte(strings.Join(hosts, ",")))
		annotations = fmt.Sprintf("\n      annotations:\n        skali.dev/registry-placement: \"%x\"", hostHash)
		if len(hosts) > 1 {
			replicas = 2
			placement += `
      affinity:
        podAntiAffinity:
          requiredDuringSchedulingIgnoredDuringExecution:
            - topologyKey: kubernetes.io/hostname
              matchLabelKeys: [pod-template-hash]
              labelSelector:
                matchLabels:
                  app.kubernetes.io/name: skali-registry`
		}
		// Keep the budget reconciled across scale-down. Allowing one
		// disruption protects the pair without blocking singleton drains.
		budget = `---
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: skali-registry
  namespace: ` + Namespace + `
spec:
  maxUnavailable: 1
  selector:
    matchLabels:
      app.kubernetes.io/name: skali-registry
`
		serverConfig = `
      relativeurls: true
      draintimeout: 20s
    health:
      storagedriver:
        enabled: true
        interval: 3s
        threshold: 1` + serverConfig
		root := ""
		if id := profile.Production.RegistryMigrationID; id != "" {
			root = "\n        rootdirectory: /" + registrys3.MigrationRoot(id)
		}
		backend = fmt.Sprintf(`      s3:
        region: %s
        regionendpoint: %s
        forcepathstyle: true
        secure: false
        bucket: %s%s
      redirect:
        disable: true`, registrys3.Region, platform.InternalS3Endpoint(), registrys3.Bucket, root)
		// Distribution's storage health middleware wraps the unauthenticated
		// root endpoint. Keep liveness independent of a gateway outage.
		// Give endpoint removal a head start before SIGTERM. Distribution
		// then has 20s to finish requests inside the default 30s grace period.
		extra = `          lifecycle:
            preStop:
              sleep:
                seconds: 3
          readinessProbe:
            httpGet:
              path: /
              port: 5000
            initialDelaySeconds: 5
            periodSeconds: 2
            failureThreshold: 2
          livenessProbe:
            tcpSocket:
              port: 5000
            periodSeconds: 10
          envFrom:
            - secretRef:
                name: ` + registrys3.Secret + "\n"
	}
	return tokenPrefix + fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: skali-registry-config
  namespace: %[1]s
data:
  config.yml: |
    version: 0.1
    storage:
%[10]s
      delete:
        enabled: true
    http:
      addr: :5000%[6]s
%[4]s---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: skali-registry
  namespace: %[1]s
spec:
  replicas: %[15]d
  strategy:
    type: %[11]s
  selector:
    matchLabels:
      app.kubernetes.io/name: skali-registry
  template:
    metadata:%[16]s
      labels:
        app.kubernetes.io/name: skali-registry
    spec:%[5]s
      priorityClassName: %[9]s
      containers:
        - name: registry
          image: %[2]s
          ports:
            - containerPort: 5000
%[12]s          volumeMounts:
%[13]s            - name: config
              mountPath: /etc/distribution%[7]s
      volumes:
%[14]s        - name: config
          configMap:
            name: skali-registry-config%[8]s
---
apiVersion: v1
kind: Service
metadata:
  name: skali-registry
  namespace: %[1]s
spec:
  type: NodePort
  selector:
    app.kubernetes.io/name: skali-registry
  ports:
    - port: 5000
      targetPort: 5000
      nodePort: %[3]d
`, Namespace, RegistryImage, RegistryNodePort, claim, placement,
		serverConfig, certMount, certVolume, layout.PriorityClassCritical, backend, strategy, extra, mount, volume, replicas, annotations) + budget + ingressSuffix
}

// registryTokenSecretYAML renders the token trust material: skalid reads
// the signing key and the node pull secret, the registry mounts only the
// certificate and the JWKS derived from it. It precedes the registry
// Deployment in the stage so the pod never waits on a missing mount.
func registryTokenSecretYAML(production *Production) string {
	// validate rejected a certificate the JWKS cannot be built from.
	jwks, _ := registrytoken.TrustedKeySet([]byte(production.TokenCertPEM))
	return fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata:
  name: skali-registry-token
  namespace: %[1]s
type: Opaque
data:
  key.pem: %[2]s
  cert.pem: %[3]s
  jwks.json: %[5]s
  node-secret: %[4]s
---
`, Namespace,
		base64.StdEncoding.EncodeToString([]byte(production.TokenKeyPEM)),
		base64.StdEncoding.EncodeToString([]byte(production.TokenCertPEM)),
		base64.StdEncoding.EncodeToString([]byte(production.NodePullSecret)),
		base64.StdEncoding.EncodeToString(jwks))
}

// validTokenCert reports whether the registry can be given a JWKS for the
// token signing certificate.
func validTokenCert(certPEM string) bool {
	_, err := registrytoken.TrustedKeySet([]byte(certPEM))
	return err == nil
}

// redirectMiddlewareYAML renders the shared skali-system redirectScheme
// Middleware every platform -http router references. Production renders it
// in the registry stage (which converges first), the local profile in the
// skalid stage; either way it precedes the routers that name it.
func redirectMiddlewareYAML() string {
	return fmt.Sprintf(`---
apiVersion: traefik.io/v1alpha1
kind: Middleware
metadata:
  name: %[2]s
  namespace: %[1]s
spec:
  redirectScheme:
    scheme: https
    permanent: true
`, Namespace, edge.RedirectMiddlewareName)
}

// registryIngressYAML publishes the registry on its own domain through the
// Traefik edge. The /token route targets skalid (the realm must be
// reachable by exactly the clients that can reach the registry); Traefik
// prioritizes the longer match. Plain HTTP redirects through the shared
// skali-system Middleware this stage renders ahead of it, and the
// certificate is explicit like every managed route's.
func registryIngressYAML(production *Production) string {
	return redirectMiddlewareYAML() + fmt.Sprintf(`---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: skali-registry-tls
  namespace: %[1]s
spec:
  secretName: skali-registry-tls
  dnsNames:
    - %[3]s
  issuerRef:
    kind: ClusterIssuer
    name: %[2]s
    group: cert-manager.io
---
apiVersion: traefik.io/v1alpha1
kind: IngressRoute
metadata:
  name: skali-registry
  namespace: %[1]s
spec:
  entryPoints:
    - websecure
  routes:
    - match: Host(`+"`%[3]s`"+`) && PathPrefix(`+"`/token`"+`)
      kind: Rule
      services:
        - name: skalid
          port: 80
    - match: Host(`+"`%[3]s`"+`) && PathPrefix(`+"`/`"+`)
      kind: Rule
      services:
        - name: skali-registry
          port: 5000
  tls:
    secretName: skali-registry-tls
---
apiVersion: traefik.io/v1alpha1
kind: IngressRoute
metadata:
  name: skali-registry-http
  namespace: %[1]s
spec:
  entryPoints:
    - web
  routes:
    - match: Host(`+"`%[3]s`"+`) && PathPrefix(`+"`/`"+`) && !PathPrefix(`+"`/.well-known/acme-challenge/`"+`)
      kind: Rule
      middlewares:
        - name: redirect-https
      services:
        - name: skali-registry
          port: 5000
`, Namespace, IssuerName, production.RegistryDomain)
}

// compressMiddlewareYAML renders the platform namespace's compress
// Middleware, the same object the renderer emits per environment: the
// Studio and API compress like every application route. Registry and S3
// routers never reference it (blobs and objects are already compressed).
func compressMiddlewareYAML() string {
	var excluded strings.Builder
	for _, contentType := range edge.CompressExcludedContentTypes {
		excluded.WriteString("\n      - " + contentType)
	}
	return `---
apiVersion: traefik.io/v1alpha1
kind: Middleware
metadata:
  name: ` + edge.CompressMiddlewareName + `
  namespace: ` + Namespace + `
spec:
  compress:
    excludedContentTypes:` + excluded.String() + "\n"
}

// LocalPlatformHost is the platform domain of the local development
// installation: the dashboard, the API, and the CLI's local remote.
const LocalPlatformHost = "skali.localhost"

// platformEdgeYAML renders the platform domain's edge: an explicit
// Certificate from the skali issuer, the websecure router to skalid (which
// serves both the API and the Studio), and the plain-HTTP router that
// redirects through the shared redirect Middleware, leaving the ACME
// challenge prefix to cert-manager's solver.
func platformEdgeYAML(host string) string {
	return fmt.Sprintf(`---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: skalid-tls
  namespace: %[1]s
spec:
  secretName: skalid-tls
  dnsNames:
    - %[2]s
  issuerRef:
    kind: ClusterIssuer
    name: %[3]s
    group: cert-manager.io
---
apiVersion: traefik.io/v1alpha1
kind: IngressRoute
metadata:
  name: skalid
  namespace: %[1]s
spec:
  entryPoints:
    - websecure
  routes:
    - match: Host(`+"`%[2]s`"+`) && PathPrefix(`+"`/`"+`)
      kind: Rule
      middlewares:
        - name: %[4]s
      services:
        - name: skalid
          port: 80
  tls:
    secretName: skalid-tls
---
apiVersion: traefik.io/v1alpha1
kind: IngressRoute
metadata:
  name: skalid-http
  namespace: %[1]s
spec:
  entryPoints:
    - web
  routes:
    - match: Host(`+"`%[2]s`"+`) && PathPrefix(`+"`/`"+`) && !PathPrefix(`+"`/.well-known/acme-challenge/`"+`)
      kind: Rule
      middlewares:
        - name: %[5]s
      services:
        - name: skalid
          port: 80
`, Namespace, host, IssuerName, edge.CompressMiddlewareName, edge.RedirectMiddlewareName)
}

// SkalidTerminationGrace is how long Kubernetes lets a stopping skalid
// drain before it kills the process, in seconds. skalid's own shutdown is
// bounded well inside it (cmd/skalid). The Deployment recreates rather
// than rolls: skalid has no leader election, so the next daemon must not
// boot, recover, and reconcile while this one still drains. An upgrade
// costs the API those seconds of downtime.
const SkalidTerminationGrace = 45

func skalidYAML(profile Profile) string {
	// Pod-template annotations force a roll on changes the spec cannot
	// see: a re-imported image under the same tag, and the secret-backed
	// env (secretKeyRef values resolve at container start, so a rotated
	// token key or node pull secret would otherwise stay stale in the
	// running pod). The checksum is a truncated one-way hash; it reveals
	// nothing about the material.
	var annotationLines []string
	if profile.SkalidImageID != "" {
		annotationLines = append(annotationLines, "skali.dev/image-id: "+profile.SkalidImageID)
	}
	if production := profile.Production; production != nil {
		sum := sha256.Sum256([]byte(production.TokenKeyPEM + "\x00" + production.NodePullSecret))
		annotationLines = append(annotationLines,
			"skali.dev/registry-token-checksum: "+hex.EncodeToString(sum[:8]))
	}
	podAnnotations := ""
	if len(annotationLines) > 0 {
		podAnnotations = "\n      annotations:"
		for _, line := range annotationLines {
			podAnnotations += "\n        " + line
		}
	}
	// Both profiles terminate TLS at the edge, so the session cookie is
	// always Secure; X-Forwarded-Proto from the trusted Traefik pods
	// carries the scheme.
	cookieSecure := "true"
	// Both profiles state the installation's capabilities explicitly. Local
	// dev is one node carrying every service capability: the substrate
	// collapses every database claim onto the single dev pool and every
	// bucket onto the single all-in-one dev object store, so the
	// capabilities are always present.
	capabilitiesEnv := "\n            - name: SKALI_CAPABILITIES\n              value: application;edge;database;object-storage"
	// Both profiles serve the platform domain on websecure with an
	// explicit Certificate and a plain-HTTP router that redirects through
	// the shared redirect Middleware, and compress the Studio through the
	// shared compress Middleware this stage renders ahead of its routers.
	// Locally the redirect Middleware rides this stage too (production
	// renders it in the registry stage, which converges first), and skalid
	// runs cert-manager against the development CA without the in-cluster
	// edge probe (*.localhost cannot resolve to the edge from a pod).
	edgeSuffix := compressMiddlewareYAML() + redirectMiddlewareYAML() + platformEdgeYAML(LocalPlatformHost)
	if production := profile.Production; production != nil {
		// Production states the installation's capability union. The token
		// signing key and node pull secret ride the same production block:
		// with them set, skalid serves the registry token realm. The push
		// host is the public registry domain: build clients push through the
		// edge while artifact references stay on the internal name.
		capabilitiesEnv = "\n            - name: SKALI_RESERVED_HOSTS\n              value: " + strings.Join([]string{production.IngressHost, production.RegistryDomain}, ";") + "\n            - name: SKALI_CAPABILITIES\n              value: " +
			strings.Join(production.Capabilities, ";") +
			// The recorded cluster name is the installation's display name
			// (the Studio's breadcrumb root).
			"\n            - name: SKALI_INSTANCE_NAME\n              value: " + production.ClusterName +
			"\n            - name: SKALI_REGISTRY_PUSH_HOST\n              value: " + production.RegistryDomain +
			"\n            - name: SKALI_REGISTRY_TOKEN_KEY\n              valueFrom:\n                secretKeyRef:\n                  name: skali-registry-token\n                  key: key.pem" +
			"\n            - name: SKALI_REGISTRY_NODE_SECRET\n              valueFrom:\n                secretKeyRef:\n                  name: skali-registry-token\n                  key: node-secret"
		capabilitiesEnv += "\n            - name: SKALI_MANAGED_CLUSTER\n              value: \"true\"" +
			"\n            - name: SKALI_CERT_MANAGER\n              value: \"true\""
		if production.RegistryBackend == layout.RegistryS3 {
			capabilitiesEnv += "\n            - name: SKALI_REGISTRY_S3\n              value: \"true\""
		}
		if len(production.PlatformPreference) > 0 {
			// Ordered on purpose: the first preferred platform an
			// application supports wins its single-arch build.
			capabilitiesEnv += "\n            - name: SKALI_PLATFORM_PREFERENCE\n              value: " +
				strings.Join(production.PlatformPreference, ";")
		}
		// The shared redirect-https Middleware rides the registry stage,
		// which converges first; both platform -http routers reference it.
		// The compress Middleware is this stage's own: only the Studio
		// router references it.
		edgeSuffix = compressMiddlewareYAML() + platformEdgeYAML(production.IngressHost)
	} else {
		capabilitiesEnv += "\n            - name: SKALI_CERT_MANAGER\n              value: \"true\"" +
			"\n            - name: SKALI_EDGE_PROBE\n              value: \"false\""
		if local := profile.Local; local != nil {
			// The development CA's certificate, never its key: skalid
			// serves it to skali dev proxy and skali dev trust on another
			// machine, which check it against a copied fingerprint.
			capabilitiesEnv += "\n            - name: SKALI_DEV_CA_CERT\n              value: " + yamlQuoted(local.CACertPEM)
		}
	}
	// The edge identity route answers on every hostname, on purpose: the
	// kernel probes a tenant domain with that domain's own Host header to
	// learn whether it reaches this edge (internal/edge/edgeprobe). Traefik
	// ranks routers by rule length by default, and tenant and platform web
	// rules stay well under 1000 characters, so the explicit priority wins
	// on any host while cert-manager's /.well-known/acme-challenge/ solver
	// Ingresses keep their own, disjoint prefix.
	edgeSuffix += fmt.Sprintf(`---
apiVersion: traefik.io/v1alpha1
kind: IngressRoute
metadata:
  name: skalid-edge-probe
  namespace: %[1]s
spec:
  entryPoints:
    - web
  routes:
    - match: PathPrefix(`+"`%[2]s`"+`)
      kind: Rule
      priority: 10000
      services:
        - name: skalid
          port: 80
`, Namespace, edge.ProbePath)
	capabilitiesEnv += "\n            - name: SKALI_COOKIE_SECURE\n              value: \"" + cookieSecure + "\""

	return fmt.Sprintf(`apiVersion: v1
kind: ServiceAccount
metadata:
  name: skalid
  namespace: %[1]s
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: skalid
rules:
  - apiGroups: [admissionregistration.k8s.io]
    resources: [validatingadmissionpolicies, validatingadmissionpolicybindings]
    resourceNames: [skali-environment-ownership-v1]
    verbs: [get, list, watch]
  - apiGroups: [""]
    resources: [namespaces, secrets, configmaps, services, services/proxy, pods, pods/proxy, pods/log, pods/exec, events, persistentvolumeclaims, nodes]
    verbs: ["*"]
  # The storage sampler reads each kubelet's /stats/summary through the
  # API server's node proxy.
  - apiGroups: [""]
    resources: [nodes/proxy]
    verbs: [get]
  - apiGroups: [apps]
    resources: [deployments, statefulsets, daemonsets]
    verbs: ["*"]
  # Replicated object storage applies disruption budgets before creating
  # its platform identity; teardown removes them again.
  - apiGroups: [policy]
    resources: [poddisruptionbudgets]
    verbs: [get, create, patch, delete]
  - apiGroups: [networking.k8s.io]
    resources: [ingresses, networkpolicies]
    verbs: ["*"]
  - apiGroups: [traefik.io]
    resources: [ingressroutes, middlewares]
    verbs: ["*"]
  - apiGroups: [cert-manager.io]
    resources: [certificates]
    verbs: ["*"]
  - apiGroups: [cert-manager.io]
    resources: [certificates/status]
    verbs: [get, update]
  - apiGroups: [cert-manager.io]
    resources: [certificaterequests]
    verbs: [get, list]
  - apiGroups: [acme.cert-manager.io]
    resources: [orders, challenges]
    verbs: [get, list]
  - apiGroups: [discovery.k8s.io]
    resources: [endpointslices]
    verbs: ["*"]
  - apiGroups: [autoscaling]
    resources: [horizontalpodautoscalers]
    verbs: ["*"]
  - apiGroups: [batch]
    resources: [jobs]
    verbs: ["*"]
  - apiGroups: [postgresql.cnpg.io]
    resources: [clusters, databases]
    verbs: ["*"]
  - apiGroups: [metrics.k8s.io]
    resources: [nodes, pods]
    verbs: [get, list]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: skalid
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: skalid
subjects:
  - kind: ServiceAccount
    name: skalid
    namespace: %[1]s
---
apiVersion: v1
kind: Secret
metadata:
  name: skali-auth
  namespace: %[1]s
type: Opaque
data:
  AUTH_SECRET: %[3]s
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: skalid
  namespace: %[1]s
spec:
  replicas: 1
  strategy:
    type: Recreate
  selector:
    matchLabels:
      app.kubernetes.io/name: skalid
  template:
    metadata:
      labels:
        app.kubernetes.io/name: skalid%[5]s
    spec:
      serviceAccountName: skalid
      terminationGracePeriodSeconds: %[7]d
      priorityClassName: `+layout.PriorityClassCritical+`
      topologySpreadConstraints:
        - maxSkew: 1
          topologyKey: kubernetes.io/hostname
          whenUnsatisfiable: ScheduleAnyway
          labelSelector:
            matchLabels:
              app.kubernetes.io/name: skalid
      initContainers:
        - name: migrate
          image: %[2]s
          imagePullPolicy: IfNotPresent
          args: [migrate, up]
          env:
            - name: DATABASE_URL
              valueFrom:
                secretKeyRef:
                  name: skali-db-app
                  key: uri
      containers:
        - name: skalid
          image: %[2]s
          imagePullPolicy: IfNotPresent
          ports:
            - containerPort: 7070
          env:
            - name: DATABASE_URL
              valueFrom:
                secretKeyRef:
                  name: skali-db-app
                  key: uri
            - name: AUTH_SECRET
              valueFrom:
                secretKeyRef:
                  name: skali-auth
                  key: AUTH_SECRET
            - name: SKALI_REGISTRY_HOST
              value: %[4]s
            - name: SKALI_REGISTRY_ENDPOINT
              value: skali-registry.%[1]s.svc:5000
            - name: SKALI_REGISTRY_INSECURE
              value: "true"%[6]s
          readinessProbe:
            httpGet:
              path: /healthz
              port: 7070
            initialDelaySeconds: 2
            periodSeconds: 3
---
apiVersion: v1
kind: Service
metadata:
  name: skalid
  namespace: %[1]s
spec:
  selector:
    app.kubernetes.io/name: skalid
  ports:
    - port: 80
      targetPort: 7070
`, Namespace, profile.SkalidImage, base64.StdEncoding.EncodeToString([]byte(profile.AuthSecret)), profile.RegistryHost,
		podAnnotations, capabilitiesEnv, SkalidTerminationGrace) + edgeSuffix
}

func bootstrapYAML(profile Profile) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata:
  name: skali-bootstrap
  namespace: %[1]s
type: Opaque
data:
  ADMIN_EMAIL: %[3]s
  ADMIN_PASSWORD: %[4]s
---
apiVersion: batch/v1
kind: Job
metadata:
  name: skali-bootstrap-user
  namespace: %[1]s
spec:
  backoffLimit: 4
  template:
    spec:
      restartPolicy: OnFailure
      containers:
        - name: bootstrap
          image: %[2]s
          imagePullPolicy: IfNotPresent
          command:
            - sh
            - -c
            - >
              skalid user list 2>/dev/null | grep -q "$ADMIN_EMAIL" && exit 0;
              printf '%%s' "$ADMIN_PASSWORD" |
              skalid user create --email "$ADMIN_EMAIL" --role admin --password-stdin
          env:
            - name: DATABASE_URL
              valueFrom:
                secretKeyRef:
                  name: skali-db-app
                  key: uri
            - name: ADMIN_EMAIL
              valueFrom:
                secretKeyRef:
                  name: skali-bootstrap
                  key: ADMIN_EMAIL
            - name: ADMIN_PASSWORD
              valueFrom:
                secretKeyRef:
                  name: skali-bootstrap
                  key: ADMIN_PASSWORD
`, Namespace, profile.SkalidImage,
		base64.StdEncoding.EncodeToString([]byte(profile.AdminEmail)),
		base64.StdEncoding.EncodeToString([]byte(profile.AdminPassword)))
}

// Typed definitions are shared with the client verifier so installer and daemon
// cannot silently disagree about the policy contract. These fixed values always
// serialize; marshal errors are programming errors, not profile input errors.
func ownershipYAML() string {
	var documents []string
	for _, object := range []any{kube.OwnershipPolicy(), kube.OwnershipPolicyBinding(), kube.OwnershipProbe()} {
		data, err := yaml.Marshal(object)
		if err != nil {
			panic(err)
		}
		documents = append(documents, string(data))
	}
	return strings.Join(documents, "---\n")
}

// yamlQuoted renders value as a double-quoted YAML scalar. JSON string
// syntax is a subset of YAML's double-quoted style, so multi-line material
// like a PEM certificate stays on one line of the rendered manifest.
func yamlQuoted(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}
