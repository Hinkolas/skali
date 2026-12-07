package reconcile

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Hinkolas/skali/internal/compiler"
	rendering "github.com/Hinkolas/skali/internal/kubernetes"
	"github.com/Hinkolas/skali/internal/module"
	"github.com/Hinkolas/skali/internal/observe"
	"github.com/Hinkolas/skali/internal/revision"
	"github.com/Hinkolas/skali/internal/store"
	"github.com/Hinkolas/skali/internal/utils"
)

// Status is one environment's topology and health projection, assembled
// from the database pointers and the in-memory observed store: never from a
// request-time Kubernetes call.
type Status struct {
	EnvironmentID uuid.UUID
	State         string // environment_targets.state: active, down, or releasing
	Target        *RevisionRef
	Active        *RevisionRef
	Observation   module.SourceStatus
	Platforms     []string // observed application-node platforms, empty until observation syncs
	// PlatformPreference is the cluster's ordered build platform
	// preference from the kernel config; empty means multi-arch builds.
	PlatformPreference []string
	Services           []ServiceStatus
	// IncompleteRestore is the restore holding the environment, nil when
	// none does: it stopped the environment and did not complete, so its
	// data may be partial and deployments are refused until a restore
	// completes or the data is accepted.
	IncompleteRestore *IncompleteRestore
}

// IncompleteRestore describes the restore holding an environment: its row,
// the run that journals it, the snapshot it restores, and the components
// it set out to rewrite. Status is the row's: running while the restore
// still runs, else failed or cancelled.
type IncompleteRestore struct {
	ID         uuid.UUID
	RunID      *uuid.UUID
	Snapshot   string
	Status     string
	Error      string
	StartedAt  time.Time
	FinishedAt *time.Time
	Components []string
}

type RevisionRef struct {
	ID       uuid.UUID
	Checksum string
}

type ServiceStatus struct {
	Key         string
	Type        string
	Health      module.Health
	Diagnostics []module.Diagnostic
	Pods        []PodInfo
	// Routes projects the application's public routes with their edge
	// policies and, on TLS-capable installations, the observed certificate.
	Routes []RouteStatus
	// Intercepted marks an application served by a local dev process on
	// the host instead of a Deployment; its health is synthesized healthy
	// so activation and batch gating never wait on a workload that
	// deliberately does not exist.
	Intercepted bool
	// Advisory carries the module's advisory flag: the health below
	// healthy reports on shared capacity or monitoring, and activation
	// does not wait on it.
	Advisory bool
}

// blocksActivation reports whether the service keeps the target revision
// from activating: anything below healthy that is not advisory.
func (s ServiceStatus) blocksActivation() bool {
	return s.Health != module.HealthHealthy && !s.Advisory
}

// RouteStatus is one public route of an application. Certificate is nil
// where no certificate exists by design: tls disabled, or an installation
// without cert-manager.
type RouteStatus struct {
	Key      string
	Domain   string
	Path     string
	TLS      string
	Strategy string
	// Compress is false only where the manifest opted the route out of
	// edge compression.
	Compress bool

	Certificate *CertificateInfo
	// Edge is the kernel's cached verdict on whether the route's domain
	// reaches this installation; nil until a pass probed it, and always nil
	// where no certificate is expected.
	Edge *EdgeStatus
	// Aliases are the hostnames redirecting to Domain, in manifest order.
	Aliases []RouteAliasStatus
}

// RouteAliasStatus is one route alias: its hostname, and like a route its
// own certificate and edge verdict under the route's TLS policy.
type RouteAliasStatus struct {
	Domain      string
	Certificate *CertificateInfo
	Edge        *EdgeStatus
}

// EdgeStatus projects one edge probe (see internal/edge/edgeprobe). State
// is one of reachable, partial, unreachable, unresolved, unknown; Addresses
// carry one line per resolved address with its verdict. Deferred is the
// pass's conclusion: the domain does not reach this installation and no
// certificate usable for it is on hand, so TLS waits for the DNS move.
type EdgeStatus struct {
	Domain    string
	State     string
	Message   string
	CheckedAt time.Time
	Addresses []string
	Deferred  bool
}

// CertificateInfo projects one route certificate's lifecycle for status
// surfaces. State is one of pending, issuing, active, failing, expired.
type CertificateInfo struct {
	FailedAttempts           int32
	LastFailureTime          time.Time
	NextRetryTime            time.Time
	NextPrivateKeySecretName string
	Name                     string
	SecretName               string
	State                    string
	Reason                   string
	Message                  string
	NotAfter                 time.Time
	RenewalTime              time.Time
}

type PodInfo struct {
	Name     string
	Node     string
	Phase    string
	Ready    bool
	Restarts int32
	Reason   string
	Started  time.Time
	// Color is the pod's blue-green color, empty for uncolored workloads;
	// Serving reports whether the application's Service selects it.
	Color   string
	Serving bool
}

// Status projects one environment. The single database read resolves the
// pointers; everything else comes from the observed store.
func (k *Kernel) Status(ctx context.Context, environmentID uuid.UUID) (*Status, error) {
	state, err := k.deps.Store.GetEnvironmentPass(ctx, environmentID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrEnvironmentNotFound
		}
		return nil, fmt.Errorf("reconcile: get target: %w", err)
	}
	target := state.EnvironmentTarget
	status := &Status{
		EnvironmentID:      environmentID,
		State:              target.State,
		Observation:        k.deps.Observed.Source(),
		Platforms:          k.deps.Observed.NodePlatforms(),
		PlatformPreference: k.cfg.PlatformPreference,
	}
	if target.IncompleteRestoreID != nil {
		row, err := k.deps.Store.GetBackup(ctx, *target.IncompleteRestoreID)
		if err != nil {
			return nil, fmt.Errorf("reconcile: get incomplete restore: %w", err)
		}
		status.IncompleteRestore = &IncompleteRestore{
			ID:         row.ID,
			RunID:      row.RunID,
			Snapshot:   strings.TrimSuffix(path.Base(row.SnapshotKey), ".json"),
			Status:     row.Status,
			StartedAt:  row.CreatedAt,
			FinishedAt: row.FinishedAt,
			Components: target.IncompleteRestoreComponents,
		}
		if row.Error != nil {
			status.IncompleteRestore.Error = *row.Error
		}
	}
	var targetRevision *revision.Revision
	if target.TargetRevisionID != nil {
		row, err := k.deps.Store.GetRevisionByID(ctx, *target.TargetRevisionID)
		if err != nil {
			return nil, fmt.Errorf("reconcile: get target revision: %w", err)
		}
		status.Target = &RevisionRef{ID: row.ID, Checksum: row.Checksum}
		targetRevision, err = revision.Decode(row.Document)
		if err != nil {
			return nil, err
		}
	}
	if target.ActiveRevisionID != nil {
		if status.Target != nil && *target.ActiveRevisionID == status.Target.ID {
			status.Active = status.Target
		} else {
			row, err := k.deps.Store.GetRevisionByID(ctx, *target.ActiveRevisionID)
			if err != nil {
				return nil, fmt.Errorf("reconcile: get active revision: %w", err)
			}
			status.Active = &RevisionRef{ID: row.ID, Checksum: row.Checksum}
		}
	}
	if targetRevision != nil {
		intercepts, err := passIntercepts(state)
		if err != nil {
			return nil, err
		}
		variables, err := k.routeVariables(ctx, environmentID, targetRevision)
		if err != nil {
			return nil, err
		}
		colors, err := k.desiredColors(ctx, state, targetRevision, intercepts)
		if err != nil {
			return nil, err
		}
		snapshot := k.deps.Observed.Snapshot(environmentID)
		status.Services = k.evaluateServices(environmentID, targetRevision, snapshot,
			intercepts, variables, colors, bindCertificates(targetRevision.Definition, variables, snapshot))
	}
	return status, nil
}

// desiredColors names the blue-green color the target revision renders per
// application, from the same inputs the reconcile pass uses, so the status
// projection judges the same Deployment the kernel is switching to.
func (k *Kernel) desiredColors(ctx context.Context, state store.GetEnvironmentPassRow,
	rev *revision.Revision, intercepts map[string]map[string]int32) (map[string]string, error) {
	environmentID := state.Environment.ID
	appRestarts, err := passRestarts(state)
	if err != nil {
		return nil, err
	}
	outputs, err := k.claimOutputs(ctx, environmentID)
	if err != nil {
		return nil, err
	}
	options, err := k.renderInputs(environmentID, rev, state.EnvironmentTarget.RestartedAt, appRestarts,
		outputs.Generations, intercepts, state.Environment.Priority)
	if err != nil {
		return nil, err
	}
	return rendering.ApplicationColors(&compiler.Result{Hash: rev.DefinitionHash, Definition: rev.Definition}, options)
}

// routeVariables loads the plaintexts of exactly the project variables the
// revision's route domains and aliases reference, so the status projection
// and the route probe can show each resolved public hostname instead of
// its ${NAME} placeholder.
// A hostname is public by construction, so nothing beyond what the edge
// already serves leaves the store; every other value stays untouched.
func (k *Kernel) routeVariables(ctx context.Context, environmentID uuid.UUID,
	rev *revision.Revision) (map[string]string, error) {
	refs := map[string]int{}
	for _, domain := range routeDomainExpressions(rev.Definition) {
		for _, part := range domain.Parts {
			if part.Kind != "project_variable" {
				continue
			}
			if secret, ok := rev.Secrets[part.Name]; ok {
				refs[part.Name] = secret.Version
			}
		}
	}
	if len(refs) == 0 {
		return nil, nil
	}
	variables, err := k.deps.Values.Plaintexts(ctx, environmentID, refs)
	if err != nil {
		return nil, fmt.Errorf("reconcile: resolve route variables: %w", err)
	}
	return variables, nil
}

// SubscribeStatus delivers invalidation nudges for one environment; the
// subscriber re-reads Status on every tick.
func (k *Kernel) SubscribeStatus(environmentID uuid.UUID) (<-chan observe.Invalidation, func()) {
	return k.deps.Observed.Subscribe(environmentID)
}

// evaluateServices projects per-service health through the registered
// modules, dispatching by service type; a missing module reports unknown
// with a diagnostic rather than guessing. Application objects index the
// observed store by bare key (the immutable label contract); database
// projections use the dotted form so keys can never collide across
// collections.
func (k *Kernel) evaluateServices(environmentID uuid.UUID, rev *revision.Revision, snapshot observe.Snapshot,
	intercepts map[string]map[string]int32, variables map[string]string, colors map[string]string,
	bindings rendering.CertificateBindings) []ServiceStatus {
	edgeFor := func(certName string) *EdgeStatus { return k.edgeStatus(environmentID, certName) }
	type entry struct {
		key         string
		serviceType string
		observedKey string
		withPods    bool
	}
	entries := make([]entry, 0,
		len(rev.Definition.Applications)+len(rev.Definition.Databases)+len(rev.Definition.Buckets))
	for key := range rev.Definition.Applications {
		entries = append(entries, entry{key: key, serviceType: "application", observedKey: key, withPods: true})
	}
	for key := range rev.Definition.Databases {
		entries = append(entries, entry{key: key, serviceType: "database", observedKey: "databases." + key})
	}
	for key := range rev.Definition.Buckets {
		entries = append(entries, entry{key: key, serviceType: "bucket", observedKey: "buckets." + key})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].serviceType != entries[j].serviceType {
			return entries[i].serviceType < entries[j].serviceType
		}
		return entries[i].key < entries[j].key
	})

	statuses := make([]ServiceStatus, 0, len(entries))
	for _, item := range entries {
		status := ServiceStatus{Key: item.key, Type: item.serviceType}
		if item.withPods {
			status.Pods = podsFor(snapshot, item.key)
			status.Routes = routesFor(rev.Definition, snapshot, item.key, variables, bindings, edgeFor)
		} else if item.serviceType == "bucket" {
			status.Routes = bucketRoutesFor(rev.Definition, snapshot, item.key, variables, bindings, edgeFor)
		}
		if _, ok := intercepts[item.key]; ok && item.serviceType == "application" {
			// Synthesized at the kernel, not in the app module: the module
			// stays free of store state, and its missing-workload verdict
			// would otherwise block activation and trip rollout fallback
			// for a Deployment that deliberately does not exist.
			status.Intercepted = true
			status.Health, status.Diagnostics = k.interceptHealth(rev.Definition, snapshot, item.key)
			statuses = append(statuses, status)
			continue
		}
		mod, registered := k.deps.Registry.Get(item.serviceType)
		if !registered {
			status.Health = module.HealthUnknown
			status.Diagnostics = []module.Diagnostic{{
				Severity: "warning", Code: "module-unavailable",
				Message: "no module registered for service type " + item.serviceType,
			}}
			statuses = append(statuses, status)
			continue
		}
		service, err := mod.Decode(rev.Definition, item.key)
		if err != nil {
			status.Health = module.HealthUnknown
			status.Diagnostics = []module.Diagnostic{{
				Severity: "error", Code: "decode-failed",
				Message: "decoding the service failed: " + err.Error(),
			}}
			statuses = append(statuses, status)
			continue
		}
		observed := snapshot.ForService(item.observedKey)
		var certificateKeys []string
		switch item.serviceType {
		case "application":
			certificateKeys = applicationCertificateKeys(rev.Definition, item.key)
		case "bucket":
			certificateKeys = bucketCertificateKeys(rev.Definition, item.key)
		}
		// Each endpoint is judged by the Certificate serving its hostname,
		// which routes on that hostname share. The edge verdicts ride along
		// the same way: a route domain that does not reach this edge yet
		// relaxes the certificate gate in the module instead of parking
		// the rollout.
		observed = bindObservedCertificates(observed, snapshot, certificateKeys, bindings)
		observed = append(observed, k.edgeResources(environmentID, certificateKeys, bindings)...)
		if desiredColor, blueGreen := colors[item.key]; blueGreen && item.serviceType == "application" {
			// The kernel's intent rides along: the module judges the desired
			// color's workload and members against the color the live
			// Service selects, so a switch is only healthy once it landed.
			observed = append(observed, module.ObservedResource{
				Kind: module.KindRollout, Name: item.key,
				Rollout: &module.RolloutStatus{DesiredColor: desiredColor, ServingColor: servingColor(snapshot, item.key, desiredColor)},
			})
		}
		evaluation := service.Evaluate(observed)
		status.Health = evaluation.Health
		status.Diagnostics = evaluation.Diagnostics
		status.Advisory = evaluation.Advisory
		statuses = append(statuses, status)
	}
	return statuses
}

// interceptHealth judges an application served by a local dev process on
// the host. The process is the developer's and is not probed, but the
// routing that reaches it is the platform's: the selectorless Service, the
// EndpointSlice pointing it at the host, and every route's IngressRoutes.
// Without one of them requests never reach the process (the edge answers
// 404 for a hostname it has no router for), so a route's hostname and
// certificate alone never make the application healthy.
func (k *Kernel) interceptHealth(definition compiler.ProjectDefinition, snapshot observe.Snapshot,
	key string) (module.Health, []module.Diagnostic) {
	intercepted := module.Diagnostic{Severity: "info", Code: "intercepted",
		Message: "served by a local dev process on the host"}
	if source := module.StaleSource(snapshot.ForService(key)); source != nil {
		message := "observation source state is " + source.State
		if !source.StaleSince.IsZero() {
			message = "observation is stale since " + source.StaleSince.UTC().Format(time.RFC3339)
		}
		return module.HealthUnknown, []module.Diagnostic{{
			Severity: "warning", Code: "observation_stale_since", Message: message,
		}, intercepted}
	}
	application := definition.Applications[key]
	var missing []string
	if len(rendering.InterceptPortNames(application)) > 0 {
		if name := rendering.ApplicationName(definition.Name, key); !observedObject(snapshot, key, module.KindService, name) {
			missing = append(missing, "Service "+name)
		}
		if name := rendering.InterceptSliceName(definition.Name, key); !observedObject(snapshot, key, module.KindEndpointSlice, name) {
			missing = append(missing, "EndpointSlice "+name)
		}
	}
	for _, routeKey := range utils.SortedKeys(application.Routes) {
		variants := []string{"primary"}
		if k.cfg.Certificates && application.Routes[routeKey].TLS != "disabled" {
			variants = append(variants, "http")
		}
		for _, variant := range variants {
			if name := rendering.RouteName(definition.Name, key, routeKey, variant); !observedObject(snapshot, key, module.KindIngress, name) {
				missing = append(missing, "IngressRoute "+name)
			}
		}
	}
	if len(missing) > 0 {
		return module.HealthProgressing, []module.Diagnostic{{
			Severity: "warning", Code: "intercept-routing-missing",
			Message: "requests cannot reach the dev process: no " + strings.Join(missing, ", ") + " observed",
		}, intercepted}
	}
	return module.HealthHealthy, []module.Diagnostic{intercepted}
}

// observedObject reports whether the snapshot holds the service's object
// of the given kind and name.
func observedObject(snapshot observe.Snapshot, service, kind, name string) bool {
	for index := range snapshot.Objects {
		obj := &snapshot.Objects[index]
		if obj.Service == service && obj.Kind == kind && obj.Name == name {
			return true
		}
	}
	return false
}

// routesFor joins the application's declared routes with the observed
// certificates, each route with the Certificate bound to its hostname
// (routes on one hostname share it). The domain prefers
// the certificate's dnsNames (the value the edge actually serves), then
// the expression resolved against the revision's pinned variables; only
// when neither resolves does it fall back to the manifest expression.
func routesFor(definition compiler.ProjectDefinition, snapshot observe.Snapshot, key string,
	variables map[string]string, bindings rendering.CertificateBindings, edgeFor func(certName string) *EdgeStatus) []RouteStatus {
	application, ok := definition.Applications[key]
	if !ok || len(application.Routes) == 0 {
		return nil
	}
	certificates := observedCertificates(snapshot)
	routes := make([]RouteStatus, 0, len(application.Routes))
	for _, routeKey := range utils.SortedKeys(application.Routes) {
		route := application.Routes[routeKey]
		status := RouteStatus{
			Key:      routeKey,
			Domain:   routeDomain(route.Domain, variables),
			Path:     route.Path,
			TLS:      route.TLS,
			Strategy: route.Strategy,
			Compress: route.Compress != compiler.RouteCompressDisabled,
		}
		attachCertificate(&status, bindings.Certificate(rendering.RouteTLSName(definition.Name, key, routeKey)), certificates, edgeFor)
		for _, expression := range route.Aliases {
			alias := RouteStatus{Domain: routeDomain(expression, variables), TLS: route.TLS}
			attachCertificate(&alias, bindings.Certificate(rendering.AliasTLSName(definition.Name, key, routeKey, expression)), certificates, edgeFor)
			status.Aliases = append(status.Aliases, RouteAliasStatus{Domain: alias.Domain, Certificate: alias.Certificate, Edge: alias.Edge})
		}
		routes = append(routes, status)
	}
	return routes
}

// bucketRoutesFor projects a routed bucket's single route the way
// routesFor projects an application's; a bucket without a route has none.
func bucketRoutesFor(definition compiler.ProjectDefinition, snapshot observe.Snapshot, key string,
	variables map[string]string, bindings rendering.CertificateBindings, edgeFor func(certName string) *EdgeStatus) []RouteStatus {
	bucket, ok := definition.Buckets[key]
	if !ok || bucket.Route == nil {
		return nil
	}
	status := RouteStatus{
		Key:    "route",
		Domain: routeDomain(bucket.Route.Domain, variables),
		Path:   "/",
		TLS:    bucket.Route.TLS,
	}
	attachCertificate(&status, bindings.Certificate(rendering.BucketRouteTLSName(definition.Name, key)),
		observedCertificates(snapshot), edgeFor)
	return []RouteStatus{status}
}

// observedCertificates indexes the environment's observed certificates by
// object name. A Certificate shared by routes on one hostname carries one
// service's labels, so routes look it up across the environment.
func observedCertificates(snapshot observe.Snapshot) map[string]*module.CertificateStatus {
	certificates := map[string]*module.CertificateStatus{}
	for index := range snapshot.Objects {
		obj := &snapshot.Objects[index]
		if obj.Kind == module.KindCertificate && obj.Certificate != nil {
			certificates[obj.Name] = obj.Certificate
		}
	}
	return certificates
}

// attachCertificate fills a route status with the edge verdict and the
// observed certificate of its certificate name, when either exists.
func attachCertificate(status *RouteStatus, name string, certificates map[string]*module.CertificateStatus,
	edgeFor func(certName string) *EdgeStatus) {
	if edgeFor != nil && status.TLS != "disabled" {
		status.Edge = edgeFor(name)
	}
	certificate := certificates[name]
	if certificate == nil {
		return
	}
	if len(certificate.DNSNames) > 0 {
		status.Domain = certificate.DNSNames[0]
	}
	status.Certificate = &CertificateInfo{
		FailedAttempts:           certificate.FailedAttempts,
		LastFailureTime:          certificate.LastFailureTime,
		NextRetryTime:            certificate.NextRetryTime,
		NextPrivateKeySecretName: certificate.NextPrivateKeySecretName,
		Name:                     name,
		SecretName:               certificate.SecretName,
		State:                    certificateState(certificate, time.Now()),
		Reason:                   certificate.Reason,
		Message:                  certificate.Message,
		NotAfter:                 certificate.NotAfter,
		RenewalTime:              certificate.RenewalTime,
	}
}

// certificateState derives the display state of one certificate.
func certificateState(certificate *module.CertificateStatus, now time.Time) string {
	switch {
	case !certificate.NotAfter.IsZero() && now.After(certificate.NotAfter):
		return "expired"
	case certificate.Ready:
		return "active"
	case certificate.Issuing:
		return "issuing"
	case certificate.FailedAttempts > 0:
		return "failing"
	case !certificate.NotAfter.IsZero():
		// Not ready with a valid certificate on hand: a renewal that is
		// not succeeding, which failing describes better than pending.
		return "failing"
	default:
		return "pending"
	}
}

// routeDomain resolves a route domain against the pinned variables and
// falls back to the placeholder rendering when a variable is missing.
func routeDomain(expression compiler.Expression, variables map[string]string) string {
	if domain, err := compiler.ResolveExpression(expression, variables); err == nil {
		return domain
	}
	return expressionDisplay(expression)
}

// expressionDisplay renders a compiled expression for status output:
// literals verbatim, everything else as its ${NAME} placeholder.
func expressionDisplay(expression compiler.Expression) string {
	var builder strings.Builder
	for _, part := range expression.Parts {
		if part.Kind == "literal" {
			builder.WriteString(part.Value)
			continue
		}
		builder.WriteString("${" + part.Name + "}")
	}
	return builder.String()
}

// servingColor is the blue-green color the application's live Service
// selects; without a Service the desired color stands in (nothing to switch).
func servingColor(snapshot observe.Snapshot, service, desired string) string {
	if svc := liveObject(snapshot, service, module.KindService); svc != nil && svc.Selector != nil {
		return svc.Color
	}
	return desired
}

func podsFor(snapshot observe.Snapshot, service string) []PodInfo {
	var pods []PodInfo
	serving := ""
	hasService := false
	if svc := liveObject(snapshot, service, module.KindService); svc != nil && svc.Selector != nil {
		serving, hasService = svc.Color, true
	}
	for _, obj := range snapshot.Objects {
		if obj.Kind != module.KindPod || obj.Service != service || obj.Pod == nil {
			continue
		}
		pods = append(pods, PodInfo{
			Name:     obj.Name,
			Node:     obj.Pod.Node,
			Phase:    obj.Pod.Phase,
			Ready:    obj.Pod.Ready,
			Restarts: obj.Pod.Restarts,
			Reason:   obj.Pod.Reason,
			Started:  obj.Pod.Started,
			Color:    obj.Color,
			Serving:  !hasService || obj.Color == serving,
		})
	}
	return pods
}
