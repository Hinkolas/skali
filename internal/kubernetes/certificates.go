package kubernetes

import (
	"fmt"
	"sort"

	"github.com/Hinkolas/skali/internal/compiler"
	"github.com/Hinkolas/skali/internal/edge"
	"github.com/Hinkolas/skali/internal/utils"
)

// LiveCertificate is what binding needs to know about one Certificate
// already in the environment's namespace: the hostname it asks for and
// whether it holds a certificate for that hostname right now.
type LiveCertificate struct {
	Name string
	// Domain is spec.dnsNames[0].
	Domain string
	// Issued is Ready and unexpired: usable for Domain without a new
	// issuance.
	Issued bool
}

// CertificateEndpoint is one TLS hostname a project serves: an application
// route, one of its aliases, or a bucket route.
type CertificateEndpoint struct {
	// Key names the endpoint: RouteTLSName, AliasTLSName or
	// BucketRouteTLSName. Modules gate on it; it is a Certificate's name
	// only when Certificate says so.
	Key string
	// Application or Bucket is the endpoint's owner key; exactly one is set.
	Application string
	Bucket      string
	// Route is the route key ("route" for a bucket route).
	Route  string
	Alias  bool
	Domain string
	// Certificate names the Certificate that serves Domain.
	Certificate string
}

// Service is the endpoint owner's dotted service name.
func (e CertificateEndpoint) Service() string {
	if e.Bucket != "" {
		return "buckets." + e.Bucket
	}
	return "applications." + e.Application
}

// CertificateBindings binds every TLS endpoint of a project to the
// Certificate that serves its hostname. Endpoints sharing a hostname share
// one Certificate: the edge picks a certificate by SNI before the path is
// known, so one per hostname serves every route on it, and a Certificate
// per route would ask the CA for the same names once per route.
type CertificateBindings struct {
	endpoints []CertificateEndpoint
	byKey     map[string]int
}

// Certificate names the Certificate serving the endpoint key. An unbound
// key (the values did not resolve) is served by a Certificate of its own
// name, as before hostnames were shared.
func (b CertificateBindings) Certificate(key string) string {
	if index, ok := b.byKey[key]; ok {
		return b.endpoints[index].Certificate
	}
	return key
}

// Endpoints lists the bound endpoints in binding order: applications by
// key, their routes by key, each route followed by its aliases, then
// buckets by key.
func (b CertificateBindings) Endpoints() []CertificateEndpoint {
	return b.endpoints
}

// Served lists the endpoints a Certificate serves, in binding order.
func (b CertificateBindings) Served(certificate string) []CertificateEndpoint {
	var served []CertificateEndpoint
	for _, endpoint := range b.endpoints {
		if endpoint.Certificate == certificate {
			served = append(served, endpoint)
		}
	}
	return served
}

// HostTLSName names a hostname's Certificate when its first endpoint's
// name is held by a live Certificate that keeps another hostname.
func HostTLSName(projectName, domain string) string {
	return objectName("host-tls", projectName, domain)
}

// BindCertificates resolves every TLS endpoint's hostname against
// variables and binds each hostname to one Certificate.
//
// The name is sticky: a live Certificate already asking for the hostname
// keeps serving it, preferring one that is issued, then the hostname's
// first endpoint's own name, then the lowest name. cert-manager reissues a
// certificate whose Secret was written for a Certificate of another name,
// so keeping a live one is what makes sharing free for an environment that
// already has certificates, and what keeps a hostname's certificate when
// the route that first asked for it goes away. Without a live one the
// hostname's first endpoint names it, which for a hostname served by one
// route is the name it always had.
func BindCertificates(project compiler.ProjectDefinition, variables map[string]string, live []LiveCertificate) (CertificateBindings, error) {
	var endpoints []CertificateEndpoint
	resolve := func(expression compiler.Expression) (string, error) {
		domain, err := compiler.ResolveExpression(expression, variables)
		if err != nil {
			return "", err
		}
		return edge.CanonicalDomain(domain)
	}
	for _, appKey := range utils.SortedKeys(project.Applications) {
		application := project.Applications[appKey]
		for _, routeKey := range utils.SortedKeys(application.Routes) {
			route := application.Routes[routeKey]
			if route.TLS == "disabled" {
				continue
			}
			domain, err := resolve(route.Domain)
			if err != nil {
				return CertificateBindings{}, fmt.Errorf("route %s/%s domain: %w", appKey, routeKey, err)
			}
			endpoints = append(endpoints, CertificateEndpoint{Key: RouteTLSName(project.Name, appKey, routeKey),
				Application: appKey, Route: routeKey, Domain: domain})
			for index, alias := range route.Aliases {
				host, err := resolve(alias)
				if err != nil {
					return CertificateBindings{}, fmt.Errorf("route %s/%s alias %d: %w", appKey, routeKey, index, err)
				}
				endpoints = append(endpoints, CertificateEndpoint{Key: AliasTLSName(project.Name, appKey, routeKey, alias),
					Application: appKey, Route: routeKey, Alias: true, Domain: host})
			}
		}
	}
	for _, bucketKey := range utils.SortedKeys(project.Buckets) {
		route := project.Buckets[bucketKey].Route
		if route == nil || route.TLS == "disabled" {
			continue
		}
		domain, err := resolve(route.Domain)
		if err != nil {
			return CertificateBindings{}, fmt.Errorf("bucket %s route domain: %w", bucketKey, err)
		}
		endpoints = append(endpoints, CertificateEndpoint{Key: BucketRouteTLSName(project.Name, bucketKey),
			Bucket: bucketKey, Route: "route", Domain: domain})
	}

	// The first endpoint on each hostname names its default Certificate.
	var domains []string
	defaults := map[string]string{}
	for _, endpoint := range endpoints {
		if _, ok := defaults[endpoint.Domain]; !ok {
			domains = append(domains, endpoint.Domain)
			defaults[endpoint.Domain] = endpoint.Key
		}
	}
	candidates := map[string][]LiveCertificate{}
	for _, certificate := range live {
		if _, wanted := defaults[certificate.Domain]; wanted && certificate.Name != "" {
			candidates[certificate.Domain] = append(candidates[certificate.Domain], certificate)
		}
	}
	chosen := make(map[string]string, len(defaults))
	taken := map[string]bool{}
	for _, domain := range domains {
		options := candidates[domain]
		if len(options) == 0 {
			continue
		}
		fallback := defaults[domain]
		sort.Slice(options, func(i, j int) bool {
			if options[i].Issued != options[j].Issued {
				return options[i].Issued
			}
			if (options[i].Name == fallback) != (options[j].Name == fallback) {
				return options[i].Name == fallback
			}
			return options[i].Name < options[j].Name
		})
		chosen[domain] = options[0].Name
		taken[options[0].Name] = true
	}
	for _, domain := range domains {
		if _, ok := chosen[domain]; ok {
			continue
		}
		// A live Certificate keeping another hostname can carry this
		// hostname's default name (a route moved to a new domain while
		// another route keeps its old one); the hostname then gets a name
		// of its own.
		name := defaults[domain]
		if taken[name] {
			name = HostTLSName(project.Name, domain)
		}
		chosen[domain] = name
		taken[name] = true
	}

	bindings := CertificateBindings{endpoints: endpoints, byKey: make(map[string]int, len(endpoints))}
	for index := range bindings.endpoints {
		bindings.endpoints[index].Certificate = chosen[bindings.endpoints[index].Domain]
		bindings.byKey[bindings.endpoints[index].Key] = index
	}
	return bindings, nil
}
