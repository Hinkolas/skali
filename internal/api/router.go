// Package api is the HTTP layer of cmd/skalid: routing, middleware, request
// decoding, and the error envelope. Business logic stays in internal/auth
// (and later feature packages); handlers only translate between HTTP and
// those services.
package api

import (
	"context"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"

	apispec "github.com/Hinkolas/skali/api"
	"github.com/Hinkolas/skali/internal/artifactstore"
	"github.com/Hinkolas/skali/internal/auth"
	"github.com/Hinkolas/skali/internal/backup"
	"github.com/Hinkolas/skali/internal/buildstore"
	"github.com/Hinkolas/skali/internal/dbstore"
	"github.com/Hinkolas/skali/internal/deploy"
	"github.com/Hinkolas/skali/internal/edge"
	"github.com/Hinkolas/skali/internal/feed"
	"github.com/Hinkolas/skali/internal/journal"
	"github.com/Hinkolas/skali/internal/metrics"
	"github.com/Hinkolas/skali/internal/project"
	"github.com/Hinkolas/skali/internal/reconcile"
	"github.com/Hinkolas/skali/internal/registry"
	"github.com/Hinkolas/skali/internal/registrytoken"
	"github.com/Hinkolas/skali/internal/rotation"
	"github.com/Hinkolas/skali/internal/runtimelogs"
	"github.com/Hinkolas/skali/internal/store"
	"github.com/Hinkolas/skali/internal/updates"
	"github.com/Hinkolas/skali/internal/valuestore"
)

type Deps struct {
	CookieSecure bool
	// TrustProxy identifies reverse proxies allowed to supply client addresses.
	// Nil trusts no forwarded headers.
	TrustProxy func(netip.Addr) bool
	Auth       *auth.Service
	Store      *store.Store
	DB         *pgxpool.Pool
	Projects   *project.Service
	Values     *valuestore.Service
	Deploy     *deploy.Service
	Artifacts  *artifactstore.Service
	Builds     *buildstore.Service
	Journal    *journal.Service
	Reconcile  *reconcile.Kernel
	// Feed carries the project change signals behind the project stream.
	Feed *feed.Projects
	// Health serves the project list's cached health rollup; nil defaults
	// to Reconcile. Tests inject a stub because no kernel pass runs there.
	Health environmentHealthReader
	// Registry is the managed-registry client; a zero-host client means
	// the build and import surfaces answer registry_disabled.
	Registry *registry.Client
	// RegistryToken signs registry auth tokens; nil (the anonymous local
	// registry) leaves the token realm unregistered.
	RegistryToken *registrytoken.Signer
	// RegistryNodeSecret is the shared node pull credential the token
	// realm accepts for the skali-node user; empty rejects that user.
	RegistryNodeSecret string
	// RuntimeLogs streams live application logs; nil-clientset streams
	// answer node_unreachable.
	RuntimeLogs *runtimelogs.Streamer
	// Exec runs interactive commands in app pods over a WebSocket; nil
	// hides the route (tests without a fake). Production always wires
	// *podexec.Service, which answers node_unreachable itself in API-only
	// mode.
	Exec ExecService
	// SQL runs SQL sessions against database services over the exec
	// protocol; nil hides the route. Production always wires
	// *sqlsession.Service, which answers node_unreachable itself in
	// API-only mode.
	SQL SQLService
	// Capabilities is the installation's declared capability set for the
	// deployment gate.
	Capabilities []string
	// DevCACert is the local platform's development CA certificate (PEM),
	// served publicly for skali dev proxy and skali dev trust on another
	// machine; empty leaves the route unregistered.
	DevCACert string
	// ManagedCluster mirrors the installation mode: managed clusters reject
	// local-application intercepts and the local resolution audience, both
	// of which exist only on the local dev platform.
	ManagedCluster bool
	// Databases serves database connection projections; nil hides the
	// routes (no substrate wired).
	Databases *dbstore.Service
	// Pools sizes database pools and wakes the substrate after a settings
	// change; nil (API-only mode) reports budgets as unknown and leaves
	// changes for the next resync. The pool routes need Databases.
	Pools PoolTuner
	// ObjectStorage reads the object store's capacity and wakes the
	// substrate after a settings change; nil (API-only mode) reports the
	// capacity as unknown. The object storage routes need Databases.
	ObjectStorage ObjectStorage
	// SecretReader is the sanctioned request-time Secret read behind
	// credential reveal; nil (API-only mode) disables reveal.
	SecretReader func(ctx context.Context, namespace, name string) (map[string][]byte, error)
	// Version is the daemon build version reported on /v1/system/meta and
	// stamped onto every response as the Skali-Version header. When it is a
	// tagged release, every /v1 route refuses a released CLI of any other
	// version (requireClientVersion); only the root /healthz and the edge
	// identity route are exempt.
	Version string
	// InstanceName is the operator-chosen installation name reported on
	// /v1/system/meta; empty leaves naming to the client.
	InstanceName string
	// InstanceID is the installation identity stamped onto every response
	// as the Skali-Instance header (and reported on /v1/system/meta) so
	// clients can detect a reinstalled cluster; empty disables the header.
	InstanceID string
	// BackupTargets manages the external S3 backup locations; nil hides the
	// backup target routes.
	BackupTargets *backup.TargetStore
	// Backups executes backup and restore operations; nil (API-only mode,
	// no cluster) hides the backup routes.
	Backups *backup.Controller
	// Rotation executes credential rotations; nil (API-only mode, no
	// cluster) hides the rotate route. Needs Databases.
	Rotation *rotation.Controller
	// Metrics serves usage series from stored samples; nil hides the
	// routes (tests without a store).
	Metrics *metrics.Service
	// Updates owns platform update status, scans, and settings; nil hides
	// the routes and the meta indicator.
	Updates *updates.Service
}

// StripAPIPrefix serves the router both at the root and under /api: the
// embedded Studio uses /api and in-cluster clients keep root paths.
// Only a whole /api path segment is stripped, so lookalike
// paths like /apifoo pass through untouched.
func StripAPIPrefix(next http.Handler) http.Handler {
	stripped := http.StripPrefix("/api", next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api":
			// http.StripPrefix would leave an empty path here.
			clone := r.Clone(r.Context())
			clone.URL.Path = "/"
			clone.URL.RawPath = ""
			next.ServeHTTP(w, clone)
		case strings.HasPrefix(r.URL.Path, "/api/"):
			stripped.ServeHTTP(w, r)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

func NewRouter(d Deps) http.Handler {
	r, _ := newRouter(d)
	return r
}

// newRouter builds the router and returns the access layer with it so tests
// can read the route classification back.
func newRouter(d Deps) (*chi.Mux, *access) {
	if d.Health == nil && d.Reconcile != nil {
		d.Health = d.Reconcile
	}
	r := chi.NewRouter()

	r.Use(middleware.RequestID)
	r.Use(browserRequests(d.CookieSecure, d.TrustProxy))
	// realIP must precede everything that reads RemoteAddr (rate-limit keys,
	// session metadata).
	r.Use(realIP(d.TrustProxy))
	r.Use(requestLogger)
	r.Use(middleware.Recoverer)
	r.Use(platformHeaders(d.InstanceID, d.Version))
	// The request timeout is applied per group below, not globally: SSE
	// streams must outlive it.

	// Every route is registered through ac with one access class; the
	// classes drive the scope middleware and the router-walk test.
	ac := newAccess(d.Store)

	ac.root(r, "GET", "/healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := d.DB.Ping(r.Context()); err != nil {
			writeError(w, http.StatusServiceUnavailable, codeInternal, "database unreachable")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})

	ac.root(r, "GET", "/openapi.yaml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write(apispec.OpenAPI)
	})

	// The edge identity: the bundle routes this path to skalid on every
	// hostname ahead of tenant rules, so the kernel can request it through
	// a route's domain and recognise its own edge by the instance header
	// (the body repeats it for humans). Public and version-free like
	// /healthz; it reveals nothing the header does not already carry.
	ac.root(r, "GET", edge.ProbePath, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"instance_id": d.InstanceID})
	})

	// The development CA certificate of a local platform. Another machine
	// fetches it through its own transport before it trusts anything here,
	// and accepts it only when it matches the fingerprint the developer
	// copied, so the route needs no session; the material is public. Like
	// /healthz it is version-free: the CLI on the other machine may run a
	// different release than this platform.
	if d.DevCACert != "" {
		ac.root(r, "GET", DevCAPath, devCAHandler(d.DevCACert))
	}

	// The registry token realm: the registry-domain ingress routes /token
	// here. Registered only when a signing key is configured (production);
	// the endpoint authenticates per request via Basic, never RequireAuth.
	if d.RegistryToken != nil {
		rt := &registryTokenHandlers{
			auth: d.Auth, policy: registryPolicy{resolver: ac.resolver, projects: d.Store},
			signer: d.RegistryToken, nodeSecret: d.RegistryNodeSecret, now: time.Now,
		}
		ac.root(r, "GET", "/token", rt.issue)
	}

	h := &authHandlers{auth: d.Auth}
	jh := &runsHandlers{journal: d.Journal, builds: d.Builds}
	psh := &projectStreamHandlers{feed: d.Feed, journal: d.Journal, resolver: ac.resolver}
	sh := &statusHandlers{reconcile: d.Reconcile, feeds: newStatusFeeds(d.Reconcile)}
	lh := &logsHandlers{logs: d.RuntimeLogs}
	dh := &deploymentsHandlers{
		st: d.Store, deploy: d.Deploy, artifacts: d.Artifacts, builds: d.Builds,
		journal: d.Journal, registry: d.Registry, reconcile: d.Reconcile,
		backups: d.Backups, capabilities: d.Capabilities, managed: d.ManagedCluster,
		auth: d.Auth,
	}
	ch := &clientStepsHandlers{st: d.Store, journal: d.Journal, values: d.Values, builds: d.Builds}
	r.Route("/v1", func(r chi.Router) {
		// Streaming: authenticated but deliberately outside the request
		// timeout, which would cut every SSE connection at 30 seconds.
		r.Group(func(r chi.Router) {
			r.Use(requireClientVersion(d.Version))
			r.Use(RequireAuth(d.Auth))

			ac.route(r, "GET", "/steps/{id}/logs/stream", classStepRead, jh.streamLogs)
			ac.route(r, "GET", "/runs/{id}/stream", classRunRead, jh.streamRun)
			ac.route(r, "GET", "/projects/{id}/stream", classProjectRead, psh.stream)
			ac.route(r, "GET", "/environments/{id}/runs/stream", classEnvRead, jh.streamRuns)
			ac.route(r, "GET", "/environments/{id}/status/stream", classEnvRead, sh.stream)
			ac.route(r, "GET", "/environments/{id}/logs/stream", classEnvRead, lh.stream)

			// Exec sits with the streams (a session must outlive the
			// request timeout). The sudo gate lives in the handler: only a
			// promote-only environment demands a fresh session for a shell
			// (see docs/permissions.md).
			if d.Exec != nil {
				xh := newExecHandlers(d.Exec, d.Auth)
				ac.route(r, "GET", "/environments/{id}/exec", classEnvMaintain, xh.open)
			}
			// SQL sessions are exec into a database client: the same
			// class and the same promote-only sudo gate.
			if d.SQL != nil {
				qh := newSQLHandlers(d.SQL, d.Auth)
				ac.route(r, "GET", "/environments/{id}/databases/{key}/sql", classEnvMaintain, qh.open)
			}
		})

		// Everything else runs under the request timeout.
		r.Group(func(r chi.Router) {
			r.Use(middleware.Timeout(30 * time.Second))

			// Public: everything a client can reach without a session. The
			// CLI version gate still applies: a stale CLI dispatches to the
			// cluster's release before it logs in (docs/versioning.md,
			// decision 3), so only /healthz and the edge identity route at
			// the root stay reachable from any CLI version. Browsers send no
			// client version and pass.
			r.Group(func(r chi.Router) {
				r.Use(requireClientVersion(d.Version))

				ac.route(r, "POST", "/auth/login", classPublic, h.login)
				ac.route(r, "POST", "/auth/2fa/verify", classPublic, h.verifyTwoFactor)
				// Browser device authorization, CLI side: open a login
				// request and poll it. The poll answer carries the CLI
				// bearer token.
				ac.route(r, "POST", "/auth/device/requests", classPublic, h.startDeviceLogin)
				ac.route(r, "POST", "/auth/device/token", classPublic, h.pollDevice)
			})

			// Bearer-protected. RequireAuth stays on this group only.
			r.Group(func(r chi.Router) {
				r.Use(requireClientVersion(d.Version))
				r.Use(RequireAuth(d.Auth))

				// Never behind the reauth gate: logout and session revocation are
				// defensive, /auth/reauth is the gate's escape hatch, and
				// 2fa/confirm carries its own proof (a code from the pending
				// enrollment).
				ac.route(r, "POST", "/auth/logout", classSelf, h.logout)
				ac.route(r, "POST", "/auth/reauth", classSelf, h.reauthenticate)
				ac.route(r, "GET", "/auth/session", classSelf, h.currentSession)
				ac.route(r, "GET", "/auth/sessions", classSelf, h.listSessions)
				ac.route(r, "DELETE", "/auth/sessions/{id}", classSelf, h.revokeSession)
				ac.route(r, "POST", "/auth/2fa/confirm", classSelf, h.confirmTwoFactor)
				// Device authorization: a reauth request is bound to the
				// calling (stale) session, so it cannot sit behind the gate;
				// the Studio looks requests up and denies them freely.
				ac.route(r, "POST", "/auth/device/requests/reauth", classSelf, h.startDeviceReauth)
				ac.route(r, "GET", "/auth/device/codes/{user_code}", classSelf, h.lookupDevice)
				ac.route(r, "POST", "/auth/device/codes/{user_code}/deny", classSelf, h.denyDevice)

				// Sensitive self-service: sudo mode.
				r.Group(func(r chi.Router) {
					r.Use(RequireFresh(d.Auth))

					// Approving hands a terminal a session or a fresh sudo
					// window; the browser proves identity first (the Studio
					// answers the gate with its reauth checkpoint).
					ac.route(r, "POST", "/auth/device/codes/{user_code}/approve", classSelf, h.approveDevice)
					ac.route(r, "POST", "/auth/password", classSelf, h.changePassword)
					ac.route(r, "POST", "/auth/2fa/enable", classSelf, h.enableTwoFactor)
					ac.route(r, "POST", "/auth/2fa/disable", classSelf, h.disableTwoFactor)
					ac.route(r, "POST", "/auth/2fa/backup-codes", classSelf, h.regenerateBackupCodes)
				})

				// Product surface: projects, environments, drafts. Access is
				// per project and per environment (docs/permissions.md);
				// destructive deletes and access management need sudo mode.
				ph := &projectsHandlers{projects: d.Projects, deploy: d.Deploy, journal: d.Journal, feed: d.Feed, health: d.Health, resolver: ac.resolver}
				eh := &environmentsHandlers{projects: d.Projects, deploy: d.Deploy, journal: d.Journal, reconcile: d.Reconcile, health: d.Health}
				ah := &accessHandlers{projects: d.Projects, feed: d.Feed}
				ac.route(r, "POST", "/projects", classProjectCreate, ph.create)
				ac.route(r, "GET", "/projects", classProjectList, ph.list)
				ac.route(r, "GET", "/projects/{id}", classProjectRead, ph.get)
				ac.route(r, "PATCH", "/projects/{id}", classProjectAdmin, ph.update)
				ac.route(r, "GET", "/projects/{id}/draft", classProjectRead, ph.getDraft)
				ac.route(r, "PUT", "/projects/{id}/draft", classDeployer, ph.putDraft)
				ac.route(r, "POST", "/projects/{id}/environments", classProjectMaintain, eh.create)
				ac.route(r, "GET", "/projects/{id}/environments", classProjectRead, eh.list)
				ac.route(r, "GET", "/projects/{id}/members", classProjectRead, ah.listMembers)
				ac.route(r, "GET", "/environments/{id}", classEnvNone, eh.get)
				ac.route(r, "GET", "/environments/{id}/access", classEnvRead, ah.listEnvironmentAccess)

				ac.route(r, "POST", "/projects/{id}/definitions", classDeployer, ph.submitDefinition)

				vh := &valuesHandlers{projects: d.Projects, values: d.Values, st: d.Store, feed: d.Feed}
				ac.route(r, "GET", "/environments/{id}/values", classEnvRead, vh.get)
				ac.route(r, "PUT", "/environments/{id}/values", classEnvMaintain, vh.put)
				ac.route(r, "DELETE", "/environments/{id}/values/{name}", classEnvMaintain, vh.del)

				rh := &revisionsHandlers{deploy: d.Deploy, journal: d.Journal}
				ac.route(r, "GET", "/environments/{id}/revisions", classEnvRead, rh.list)
				ac.route(r, "GET", "/revisions/{id}", classRevisionRead, rh.get)
				ac.route(r, "GET", "/environments/{id}/target", classEnvRead, rh.getTarget)
				ac.route(r, "PUT", "/environments/{id}/target", classEnvDeploy, rh.putTarget)

				// The deployment coordination surface: plan, the artifact
				// window, verification, and cancellation. Plan and open
				// refine deploy to maintain when the definition changes.
				ac.route(r, "POST", "/environments/{id}/plan", classEnvDeploy, dh.plan)
				// The commit the environment runs, which a deploying client
				// compares with its checkout before it plans.
				ac.route(r, "GET", "/environments/{id}/source", classEnvRead, dh.source)
				ac.route(r, "POST", "/environments/{id}/deployments", classEnvDeploy, dh.open)
				ac.route(r, "POST", "/environments/{id}/restart", classEnvDeploy, dh.restart)
				ac.route(r, "POST", "/environments/{id}/applications/{key}/restart", classEnvDeploy, dh.restart)
				// A manual edge probe of the environment's route domains,
				// ahead of the reconciler's cadence; deploy, because a
				// reachable domain triggers a fresh certificate issuance.
				ac.route(r, "POST", "/environments/{id}/routes/probe", classEnvDeploy, sh.probeRoutes)
				ac.route(r, "GET", "/deployments/{id}", classDeploymentRead, dh.get)
				ac.route(r, "POST", "/deployments/{id}/complete", classDeploymentDeploy, dh.complete)
				ac.route(r, "POST", "/deployments/{id}/fail", classDeploymentDeploy, dh.fail)
				ac.route(r, "POST", "/artifacts/{id}/verify", classArtifactDeployer, dh.verifyArtifact)
				ac.route(r, "POST", "/builds/{id}/heartbeat", classBuildDeployer, dh.heartbeatBuild)
				ac.route(r, "POST", "/runs/{id}/cancel", classRunDeploy, dh.cancelRun)

				// Scoped client step writes (artifacts subtree only, the
				// run's own actor).
				ac.route(r, "POST", "/runs/{id}/steps", classRunDeploy, ch.ensureStep)
				ac.route(r, "PATCH", "/steps/{id}", classStepDeploy, ch.setStepStatus)
				ac.route(r, "PUT", "/steps/{id}/build-insights", classStepDeploy, ch.putBuildInsights)

				// Observation projections: served from the observed store and
				// database pointers, never a request-time cluster call. The
				// instance-wide views are admin-only.
				ac.route(r, "GET", "/environments/{id}/status", classEnvRead, sh.get)
				ac.route(r, "GET", "/system/observation", classInstanceAdmin, sh.system)
				ac.route(r, "GET", "/nodes", classInstanceAdmin, sh.nodes)

				// Usage series from stored samples; database reads only.
				if d.Metrics != nil {
					mrh := &metricsHandlers{metrics: d.Metrics}
					ac.route(r, "GET", "/environments/{id}/metrics", classEnvRead, mrh.environment)
					ac.route(r, "GET", "/nodes/metrics", classInstanceAdmin, mrh.nodes)
					// Current storage pictures, same database-only reads.
					ac.route(r, "GET", "/nodes/storage", classInstanceAdmin, mrh.nodesStorage)
					ac.route(r, "GET", "/projects/{id}/storage", classProjectRead, mrh.projectStorage)
				}

				// Instance facts: version, name, and identity.
				mh := &systemHandlers{
					version: d.Version, instanceName: d.InstanceName, instanceID: d.InstanceID,
					updates: d.Updates,
				}
				ac.route(r, "GET", "/system/meta", classSelf, mh.meta)

				// Database and bucket connection projections; credential
				// reveal is the one sanctioned request-time read and needs
				// sudo mode.
				if d.Databases != nil {
					dbh := &databasesHandlers{db: d.Databases, secrets: d.SecretReader}
					bh := &bucketsHandlers{db: d.Databases, secrets: d.SecretReader}
					ac.route(r, "GET", "/environments/{id}/databases/{key}/connection", classEnvRead, dbh.connection)
					ac.route(r, "GET", "/environments/{id}/buckets/{key}/connection", classEnvRead, bh.connection)
					r.Group(func(r chi.Router) {
						r.Use(RequireFresh(d.Auth))
						ac.route(r, "POST", "/environments/{id}/databases/{key}/credentials/reveal", classEnvMaintain, dbh.reveal)
						ac.route(r, "POST", "/environments/{id}/buckets/{key}/credentials/reveal", classEnvMaintain, bh.reveal)
					})
				}

				// Environment snapshots: create is 202-async like teardown,
				// listing reads the S3 manifests.
				if d.Backups != nil {
					bkh := &backupsHandlers{backups: d.Backups, st: d.Store}
					ac.route(r, "POST", "/environments/{id}/backups", classEnvDeploy, bkh.create)
					ac.route(r, "GET", "/environments/{id}/backups", classEnvRead, bkh.list)
					ac.route(r, "GET", "/projects/{id}/backups", classProjectRead, bkh.listProject)
				}

				// Run journal reads; the SSE stream lives outside this group.
				ac.route(r, "GET", "/environments/{id}/runs", classEnvRead, jh.list)
				ac.route(r, "GET", "/runs/{id}", classRunRead, jh.get)
				ac.route(r, "GET", "/steps/{id}/logs", classStepRead, jh.stepLogs)
				ac.route(r, "GET", "/steps/{id}/build-insights", classStepRead, jh.buildInsights)
				r.Group(func(r chi.Router) {
					r.Use(RequireFresh(d.Auth))

					// One application's fully resolved environment (skali
					// dev host runs); returns secret values, so it shares
					// reveal's sudo gate. Registered unconditionally and
					// answering 503 in API-only mode so the route set stays
					// deployment-independent.
					aeh := &appEnvHandlers{
						deploy: d.Deploy, values: d.Values, db: d.Databases,
						secrets: d.SecretReader, managed: d.ManagedCluster,
					}
					ac.route(r, "GET", "/environments/{id}/applications/{key}/environment", classEnvMaintain, aeh.resolved)

					ac.route(r, "DELETE", "/projects/{id}", classProjectAdmin, ph.delete)
					ac.route(r, "DELETE", "/environments/{id}", classEnvAdmin, eh.delete)
					ac.route(r, "POST", "/environments/{id}/teardown", classEnvAdmin, eh.teardown)
					ac.route(r, "PATCH", "/environments/{id}", classEnvAdmin, eh.update)

					// Access management: members of a project, cells of an
					// environment.
					ac.route(r, "PUT", "/projects/{id}/members/{user}", classProjectAdmin, ah.putMember)
					ac.route(r, "DELETE", "/projects/{id}/members/{user}", classProjectAdmin, ah.deleteMember)
					ac.route(r, "PUT", "/environments/{id}/access/{user}", classEnvAdmin, ah.putEnvironmentAccess)
					ac.route(r, "DELETE", "/environments/{id}/access/{user}", classEnvAdmin, ah.deleteEnvironmentAccess)

					// Rotating a bucket's keypair or a database's login role
					// retires the current one; like reveal it needs sudo mode.
					if d.Rotation != nil && d.Databases != nil {
						dbh := &databasesHandlers{db: d.Databases, secrets: d.SecretReader, rotation: d.Rotation}
						bh := &bucketsHandlers{db: d.Databases, secrets: d.SecretReader, rotation: d.Rotation}
						ac.route(r, "POST", "/environments/{id}/databases/{key}/credentials/rotate", classEnvMaintain, dbh.rotate)
						ac.route(r, "POST", "/environments/{id}/buckets/{key}/credentials/rotate", classEnvMaintain, bh.rotate)
					}

					// Restore replaces the environment's data; like
					// teardown it needs sudo mode.
					if d.Backups != nil {
						bkh := &backupsHandlers{backups: d.Backups, st: d.Store}
						ac.route(r, "POST", "/environments/{id}/restore", classEnvMaintain, bkh.restore)
						// Accepting an incomplete restore's data lets a
						// deployment resume the environment on it.
						ac.route(r, "POST", "/environments/{id}/restore/accept", classEnvMaintain, bkh.accept)
						// Deleting a snapshot is one-way; the scope floor is
						// project read (ids are project-wide) and the handler
						// requires maintain on the holding environment.
						ac.route(r, "DELETE", "/projects/{id}/backups/{snapshot}", classProjectRead, bkh.deleteSnapshot)
					}
				})

				// The user directory: any authenticated user may read it (it
				// backs the Studio's add-member picker); the handler trims
				// the payload to id, email, name, and role for non-admins.
				uh := &usersHandlers{st: d.Store}
				ac.route(r, "GET", "/users", classSelf, uh.list)

				// Instance management, admins only.
				r.Group(func(r chi.Router) {
					r.Use(RequireAdmin)

					// Platform updates: the status document and a manual
					// scan are plain admin reads; every change is below.
					var uph *updatesHandlers
					if d.Updates != nil {
						uph = &updatesHandlers{updates: d.Updates}
						ac.route(r, "GET", "/system/updates", classInstanceAdmin, uph.get)
						ac.route(r, "POST", "/system/updates/scan", classInstanceAdmin, uph.scan)
					}

					// The backup target read returns no secret, so it is a
					// plain admin read; writes stay behind sudo mode below.
					var bth *backupTargetHandlers
					if d.BackupTargets != nil {
						bth = &backupTargetHandlers{targets: d.BackupTargets, backups: d.Backups}
						ac.route(r, "GET", "/system/backup-target", classInstanceAdmin, bth.get)
						// The overview reads the bucket, so it needs the backup
						// engine; API-only mode has none.
						if d.Backups != nil {
							ac.route(r, "GET", "/system/backup-target/summary", classInstanceAdmin, bth.summary)
						}
					}

					// Database pools: budgets and effective parameters are a
					// plain admin read; retuning is a write below.
					var plh *poolsHandlers
					if d.Databases != nil {
						plh = &poolsHandlers{db: d.Databases, pools: d.Pools, reconcile: d.Reconcile, metrics: d.Metrics, managed: d.ManagedCluster}
						ac.route(r, "GET", "/system/database-pools", classInstanceAdmin, plh.list)
						ac.route(r, "GET", "/system/database-pools/{name}", classInstanceAdmin, plh.get)
						if d.Metrics != nil {
							ac.route(r, "GET", "/system/database-pools/{name}/metrics", classInstanceAdmin, plh.poolMetrics)
						}
					}

					// The object store: its volume size setting, live slot
					// capacity and bucket inventory are plain admin reads;
					// changing the setting is a write below.
					var osh *objectStorageHandlers
					if d.Databases != nil {
						osh = &objectStorageHandlers{db: d.Databases, storage: d.ObjectStorage, reconcile: d.Reconcile, metrics: d.Metrics, managed: d.ManagedCluster}
						ac.route(r, "GET", "/system/object-storage", classInstanceAdmin, osh.get)
						ac.route(r, "GET", "/system/object-storage/buckets", classInstanceAdmin, osh.buckets)
					}

					// Writes additionally need sudo mode. RequireAdmin sits
					// outside RequireFresh so non-admins get "forbidden", never a
					// reauth prompt that would not help them.
					r.Group(func(r chi.Router) {
						r.Use(RequireFresh(d.Auth))

						ac.route(r, "POST", "/users", classInstanceAdmin, uh.create)
						ac.route(r, "PATCH", "/users/{id}", classInstanceAdmin, uh.update)
						ac.route(r, "DELETE", "/users/{id}", classInstanceAdmin, uh.delete)
						ac.route(r, "POST", "/users/{id}/password", classInstanceAdmin, uh.resetPassword)

						// The backup target holds external S3 credentials;
						// replacing or removing it needs sudo mode.
						if bth != nil {
							ac.route(r, "PUT", "/system/backup-target", classInstanceAdmin, bth.put)
							ac.route(r, "DELETE", "/system/backup-target", classInstanceAdmin, bth.delete)
						}

						// Starting or resuming an update rolls every node
						// and the control plane; channel and auto-update
						// decide what future scans may start on their own.
						if uph != nil {
							ac.route(r, "POST", "/system/updates/apply", classInstanceAdmin, uph.apply)
							ac.route(r, "POST", "/system/updates/resume", classInstanceAdmin, uph.resume)
							ac.route(r, "PUT", "/system/updates/settings", classInstanceAdmin, uph.putSettings)
						}

						// Retuning a pool can restart its instances.
						if plh != nil {
							ac.route(r, "PUT", "/system/database-pools/{name}/settings", classInstanceAdmin, plh.putSettings)
						}

						// Changing the volume size limit rolls the object
						// store's masters.
						if osh != nil {
							ac.route(r, "PUT", "/system/object-storage/settings", classInstanceAdmin, osh.putSettings)
						}
					})
				})
			})
		})
	})

	return r, ac
}
