package reconcile

import (
	"time"

	"github.com/Hinkolas/skali/internal/compiler"
	rendering "github.com/Hinkolas/skali/internal/kubernetes"
	"github.com/Hinkolas/skali/internal/module"
	"github.com/Hinkolas/skali/internal/observe"
	"github.com/Hinkolas/skali/internal/utils"
)

// liveCertificates projects the environment's observed Certificates for
// binding: the hostname each asks for, and whether it holds a usable
// certificate for it.
func liveCertificates(snapshot observe.Snapshot, now time.Time) []rendering.LiveCertificate {
	var live []rendering.LiveCertificate
	for index := range snapshot.Objects {
		obj := &snapshot.Objects[index]
		if obj.Kind != module.KindCertificate || obj.Certificate == nil || len(obj.Certificate.DNSNames) == 0 {
			continue
		}
		live = append(live, rendering.LiveCertificate{
			Name:   obj.Ref.Name,
			Domain: obj.Certificate.DNSNames[0],
			Issued: obj.Certificate.Ready && obj.Certificate.NotAfter.After(now),
		})
	}
	return live
}

// bindCertificates binds the definition's TLS endpoints to the Certificates
// serving their hostnames, the way the pass renders them. Values that do
// not resolve leave every endpoint bound to its own name.
func bindCertificates(definition compiler.ProjectDefinition, variables map[string]string, snapshot observe.Snapshot) rendering.CertificateBindings {
	bindings, err := rendering.BindCertificates(definition, variables, liveCertificates(snapshot, time.Now()))
	if err != nil {
		return rendering.CertificateBindings{}
	}
	return bindings
}

// applicationCertificateKeys names the endpoint keys an application's
// certificate gate judges: each TLS route and each of its aliases.
func applicationCertificateKeys(definition compiler.ProjectDefinition, key string) []string {
	application, ok := definition.Applications[key]
	if !ok {
		return nil
	}
	var keys []string
	for _, routeKey := range utils.SortedKeys(application.Routes) {
		route := application.Routes[routeKey]
		if route.TLS == "disabled" {
			continue
		}
		keys = append(keys, rendering.RouteTLSName(definition.Name, key, routeKey))
		for _, alias := range route.Aliases {
			keys = append(keys, rendering.AliasTLSName(definition.Name, key, routeKey, alias))
		}
	}
	return keys
}

// bucketCertificateKeys names a bucket route's endpoint key, if it has one
// with TLS.
func bucketCertificateKeys(definition compiler.ProjectDefinition, key string) []string {
	bucket, ok := definition.Buckets[key]
	if !ok || bucket.Route == nil || bucket.Route.TLS == "disabled" {
		return nil
	}
	return []string{rendering.BucketRouteTLSName(definition.Name, key)}
}

// bindObservedCertificates hands a service's certificate gate the
// Certificate serving each of its endpoints, under the endpoint's key.
// Routes sharing a hostname share one Certificate, which carries the
// labels of only one of them, so the service's own snapshot may not hold
// it; and while a hostname's other Certificates wait to be pruned, the
// one under the endpoint's own name is not the one the edge serves.
func bindObservedCertificates(observed []module.ObservedResource, snapshot observe.Snapshot, keys []string,
	bindings rendering.CertificateBindings) []module.ObservedResource {
	if len(keys) == 0 {
		return observed
	}
	endpoint := make(map[string]bool, len(keys))
	for _, key := range keys {
		endpoint[key] = true
	}
	bound := make([]module.ObservedResource, 0, len(observed)+len(keys))
	for _, resource := range observed {
		if resource.Kind == module.KindCertificate && endpoint[resource.Name] {
			continue
		}
		bound = append(bound, resource)
	}
	for _, key := range keys {
		name := bindings.Certificate(key)
		for index := range snapshot.Objects {
			obj := &snapshot.Objects[index]
			if obj.Kind == module.KindCertificate && obj.Ref.Name == name && obj.Certificate != nil {
				bound = append(bound, module.ObservedResource{Kind: module.KindCertificate, Name: key,
					Revision: obj.Revision, Certificate: obj.Certificate})
				break
			}
		}
	}
	return bound
}
