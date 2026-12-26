// Package substrate is the shared database substrate controller: it places claims onto pools, ensures the CNPG objects and
// credentials behind them, mirrors connection outputs into environment
// namespaces, and drives claim phases. It owns everything in the
// skali-platform namespace under the skalid-platform field manager. The
// installer-owned bootstrap database in skali-system is invisible here: the
// substrate only operates on pools it created itself.
//
// The controller runs beside the reconcile kernel with its own queue and
// workers. The environment loop records desired claims and consumes outputs;
// it never touches CNPG objects or credentials.
package substrate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/workqueue"

	"github.com/Hinkolas/skali/internal/dbstore"
	"github.com/Hinkolas/skali/internal/kube"
	"github.com/Hinkolas/skali/internal/layout"
	"github.com/Hinkolas/skali/internal/observe"
	"github.com/Hinkolas/skali/internal/platform"
	"github.com/Hinkolas/skali/internal/store"
	"github.com/Hinkolas/skali/internal/substrate/seaweed"
	"github.com/Hinkolas/skali/internal/workstats"
)

// Namespace is the skalid-owned platform namespace holding every substrate
// pool, tenant object, and credential Secret. The installer's uninstall
// waves already delete it between project namespaces and skali-system.
const Namespace = platform.Namespace

// The loopback NodePort range for pools and the dev S3 gateway lives in
// the bundle package (bundle.PoolNodePortMin..Max, bundle.S3NodePort) so
// the CLI shares the numbers without importing the substrate.

const (
	// DefaultEngine/DefaultMajor identify the default shared pool a
	// production installation ensures eagerly at boot.
	DefaultEngine = "postgres"
	DefaultMajor  = 17

	// Pool storage defaults; per-tenant quotas are a later policy.
	defaultPoolStorage    = int64(10) << 30 // managed clusters
	defaultDevPoolStorage = int64(1) << 30  // disposable local dev

	// requeueWait is the retry interval while a claim waits on placement,
	// pool readiness, or tenant provisioning. Watch-driven enqueues arrive
	// with the dynamic observation source; this keeps progress before then
	// and remains the backstop after.
	requeueWait = 10 * time.Second
)

// Cluster is the substrate's view of the Kubernetes API: server-side apply
// plus the reads provisioning needs. *kube.Client satisfies it through the
// KubeCluster adapter; tests substitute fakes.
type Cluster interface {
	ApplyAs(ctx context.Context, obj runtime.Object, manager string, force bool) (kube.ApplyResult, error)
	Delete(ctx context.Context, ref kube.ObjectRef) (bool, error)
	GetSecret(ctx context.Context, namespace, name string) (*corev1.Secret, error)
	// UpdateSecret replaces a Secret as read, a compare-and-swap on its
	// resource version (a stale read answers a conflict). Credential
	// rotation commits through it so two writers never interleave.
	UpdateSecret(ctx context.Context, secret *corev1.Secret) (*corev1.Secret, error)
	GetObject(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error)
	// ProxyCIDRs derives the /32 source addresses skalid's service-proxy
	// traffic presents to pods, the platform access policies' admit list
	// for probes and scrapes.
	ProxyCIDRs(ctx context.Context) ([]string, error)
	// PodCIDRs lists every node's pod CIDR; a local platform's access
	// policies admit the host's loopback NodePort traffic as every source
	// outside them.
	PodCIDRs(ctx context.Context) ([]string, error)
	// ListPods lists a namespace's pods by label selector; pool members
	// are read live because instance pods carry no managed label and so
	// never enter the observed store.
	ListPods(ctx context.Context, namespace, selector string) ([]corev1.Pod, error)
	// ExecInPod runs one command in the first ready pod matching the
	// selector and returns its stdout; kube.ErrNoReadyPod when none is.
	// The database substrate runs `psql` in a pool's primary through it
	// for the role settings CNPG cannot express.
	ExecInPod(ctx context.Context, namespace, selector, container string, command []string) (string, error)
}

// KubeCluster adapts *kube.Client to the Cluster interface.
type KubeCluster struct {
	Client *kube.Client
}

func (k KubeCluster) ApplyAs(ctx context.Context, obj runtime.Object, manager string, force bool) (kube.ApplyResult, error) {
	return k.Client.ApplyAs(ctx, obj, manager, force)
}

func (k KubeCluster) Delete(ctx context.Context, ref kube.ObjectRef) (bool, error) {
	return k.Client.Delete(ctx, ref)
}

func (k KubeCluster) GetSecret(ctx context.Context, namespace, name string) (*corev1.Secret, error) {
	return k.Client.Clientset.CoreV1().Secrets(namespace).Get(ctx, name, metav1.GetOptions{})
}

func (k KubeCluster) UpdateSecret(ctx context.Context, secret *corev1.Secret) (*corev1.Secret, error) {
	return k.Client.Clientset.CoreV1().Secrets(secret.Namespace).Update(ctx, secret, metav1.UpdateOptions{})
}

func (k KubeCluster) GetObject(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error) {
	return k.Client.Dynamic.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
}

func (k KubeCluster) ProxyCIDRs(ctx context.Context) ([]string, error) {
	return k.Client.NodeProxyCIDRs(ctx)
}

func (k KubeCluster) PodCIDRs(ctx context.Context) ([]string, error) {
	return k.Client.PodCIDRs(ctx)
}

func (k KubeCluster) ListPods(ctx context.Context, namespace, selector string) ([]corev1.Pod, error) {
	list, err := k.Client.Clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

func (k KubeCluster) ExecInPod(ctx context.Context, namespace, selector, container string, command []string) (string, error) {
	return k.Client.ExecInPod(ctx, namespace, selector, container, command)
}

type Deps struct {
	DB       *dbstore.Service
	Cluster  Cluster
	Observed *observe.Store
	// Seaweed is the object store's admin client; nil disables bucket
	// provisioning with a visible waiting reason.
	Seaweed *seaweed.Client
	// Enqueue pokes the environment reconciler when a claim's outputs become
	// ready or its health-relevant state changes. Optional until the kernel
	// consumes claims.
	Enqueue func(environmentID uuid.UUID)
}

type Config struct {
	// Managed reports a production installation: capability node selectors
	// apply, tiers derive from database-capable node counts, and the default
	// shared pool is ensured eagerly at boot. Local dev leaves this false:
	// every claim collapses onto the single dev pool and pools start lazily.
	Managed    bool
	RegistryS3 bool
	// Capabilities is the installation's declared capability set; the eager
	// boot ensure runs only when it includes the database capability.
	Capabilities []string
	// Resync re-enqueues unsettled claims and live pools periodically as the
	// audit backstop.
	Resync time.Duration
	// PassTimeout bounds one work item's pass: a call that hangs fails the
	// pass, which retries, instead of holding a worker.
	PassTimeout time.Duration
	Workers     int
}

type workKind string

const (
	workClaim  workKind = "claim"
	workPool   workKind = "pool"
	workBoot   workKind = "boot"
	workBucket workKind = "bucket-claim"
	workStore  workKind = "object-store"
)

type workKey struct {
	kind workKind
	id   uuid.UUID
}

// Reasons work enters the queue, counted per arrival by the system
// observation endpoint.
const (
	reasonEnsure      = "ensure"       // an environment pass recorded the claim
	reasonRelease     = "release"      // a revision, or the object store, dropped the claim
	reasonBucket      = "bucket"       // a bucket claim's pass needs the object store
	reasonObjectStore = "object-store" // the object store's pass needs its metadata claim
	reasonRotation    = "rotation"     // a credential rotation committed or retires
	reasonMaintenance = "maintenance"  // storage upkeep found a passed retirement
	reasonTeardown    = "teardown"     // an environment's removal releases its claims
	reasonBoot        = "boot"         // startup, or the default pool's creation
	reasonResync      = "resync"       // the periodic sweep of unsettled work
	reasonRepair      = "repair"       // a settled claim's drift repair, at its slot
	reasonCheck       = "check"        // an environment pass asked for every claim: a rollout began, or health turned
	reasonAPI         = "api"          // an API handler's request
	reasonRequeue     = "requeue"      // a pass asked to run again after a delay
	reasonRetry       = "retry"        // a failed pass, after its backoff
)

// Controller drives the substrate. Create with New, start with Run.
type Controller struct {
	deps  Deps
	cfg   Config
	queue *workstats.Queue[workKey]

	mu        sync.Mutex
	waiting   map[uuid.UUID]string // claim id -> current waiting reason
	probePoke func()               // provider observer re-poll, set by SetProbePoke
	// settling records when a role drop first waited for the pool to
	// settle, keyed by the tenant (a retirement) or the claim (a release).
	settling map[uuid.UUID]time.Time
	// pendingExtensions holds, per provisioned claim whose extension list
	// just changed, the desired encoding until a pass applied exactly it.
	// See markExtensionsPending.
	pendingExtensions map[uuid.UUID][]byte
	// legacyEdgeSwept records that this process already deleted the
	// removed installation-wide S3 edge objects; see sweepLegacyS3Edge.
	legacyEdgeSwept bool
	// legacyS3OpenSwept records that this process already deleted the
	// policy that opened the S3 port to every pod; see sweepLegacyS3Open.
	legacyS3OpenSwept bool
	// driftMu guards drift: per bucket, the settings the last storage
	// upkeep pass reset, reported by the observation probe.
	driftMu sync.Mutex
	drift   map[string][]string
	// unpatched records, per pool, the image a held patch update was
	// logged for; see noteUnpatched.
	unpatched map[uuid.UUID]string
	// patchMu serialises patch update decisions, so two workers never
	// both find the pools settled and move two at once.
	patchMu sync.Mutex
	// accessMu serialises every list-render-apply of a platform access
	// policy (ensureS3Access, ensurePoolAccess): claim, pool and store
	// passes run on separate workers, and a listing applied after a newer
	// one would re-admit a released environment or drop a fresh holder.
	accessMu sync.Mutex
}

// accessPeers completes the peers a platform port admits beyond its claim
// holders: skalid's service-proxy sources, and on a local platform the host
// behind the loopback NodePorts. Either derivation failing fails it: a
// policy applied without that peer would cut skalid's own access off until
// the next pass put it back, so the caller keeps the policy it has and its
// pass retries.
func (c *Controller) accessPeers(ctx context.Context, environmentIDs []string) (platform.AccessPeers, error) {
	peers := platform.AccessPeers{Environments: environmentIDs}
	cidrs, err := c.deps.Cluster.ProxyCIDRs(ctx)
	if err != nil {
		return peers, fmt.Errorf("substrate: derive proxy cidrs: %w", err)
	}
	peers.ProxyCIDRs = cidrs
	if !c.cfg.Managed {
		cidrs, err := c.deps.Cluster.PodCIDRs(ctx)
		if err != nil {
			return peers, fmt.Errorf("substrate: derive pod cidrs: %w", err)
		}
		// Non-nil even without nodes: a local platform always admits the
		// host.
		peers.HostExcept = append([]string{}, cidrs...)
	}
	return peers, nil
}

// holderEnvironments collects the distinct environment ids of claim rows;
// system claims (no environment) hold nothing to admit.
func holderEnvironments(rows []store.DatabaseClaim, buckets []store.BucketClaim) []string {
	var ids []string
	for _, row := range rows {
		if row.EnvironmentID != nil {
			ids = append(ids, row.EnvironmentID.String())
		}
	}
	for _, row := range buckets {
		if row.EnvironmentID != nil {
			ids = append(ids, row.EnvironmentID.String())
		}
	}
	return ids
}

// SetProbePoke wires the provider observer's coalesced re-poll; the
// controller pokes it after every bucket mutation so usage and existence
// converge without waiting a full poll interval.
func (c *Controller) SetProbePoke(poke func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.probePoke = poke
}

func (c *Controller) pokeProbe() {
	c.mu.Lock()
	poke := c.probePoke
	c.mu.Unlock()
	if poke != nil {
		poke()
	}
}

func New(deps Deps, cfg Config) *Controller {
	if cfg.Workers <= 0 {
		cfg.Workers = 2
	}
	if cfg.Resync <= 0 {
		cfg.Resync = 5 * time.Minute
	}
	if cfg.PassTimeout <= 0 {
		cfg.PassTimeout = defaultPassTimeout
	}
	// The failure backoff is capped at the waiting cadence: a transient
	// error must never park in-flight claim work longer than an ordinary
	// waiting pass.
	c := &Controller{
		deps: deps,
		cfg:  cfg,
		queue: workstats.NewQueue(workqueue.NewTypedWithMaxWaitRateLimiter(
			workqueue.DefaultTypedControllerRateLimiter[workKey](), requeueWait),
			func(key workKey) string { return string(key.kind) }),
		waiting:           make(map[uuid.UUID]string),
		pendingExtensions: make(map[uuid.UUID][]byte),
		unpatched:         make(map[uuid.UUID]string),
	}
	c.pointFilerTarget()
	return c
}

// EnqueueClaim schedules one claim's reconciliation.
func (c *Controller) EnqueueClaim(id uuid.UUID, reason string) {
	c.queue.Add(workKey{kind: workClaim, id: id}, reason)
}

// EnqueuePool schedules one pool's reconciliation; the API's re-apply
// request.
func (c *Controller) EnqueuePool(id uuid.UUID) {
	c.enqueuePool(id, reasonAPI)
}

func (c *Controller) enqueuePool(id uuid.UUID, reason string) {
	c.queue.Add(workKey{kind: workPool, id: id}, reason)
}

// EnqueueBucketClaim schedules one bucket claim's reconciliation.
func (c *Controller) EnqueueBucketClaim(id uuid.UUID, reason string) {
	c.queue.Add(workKey{kind: workBucket, id: id}, reason)
}

// EnqueueObjectStore schedules the physical system's reconciliation; with
// one live store per installation the key carries no id.
func (c *Controller) EnqueueObjectStore(reason string) {
	c.queue.Add(workKey{kind: workStore}, reason)
}

// QueueStats reads the queue's accounting for the system observation
// endpoint.
func (c *Controller) QueueStats() workstats.QueueStats {
	stats := c.queue.Stats()
	stats.Workers = c.cfg.Workers
	return stats
}

// WaitingReason reports why a claim is not progressing, empty when it is.
func (c *Controller) WaitingReason(claimID uuid.UUID) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.waiting[claimID]
}

// setWaiting records a claim's waiting reason, clearing it when empty, and
// reports whether the reason changed.
func (c *Controller) setWaiting(claimID uuid.UUID, reason string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.waiting[claimID] == reason {
		return false
	}
	if reason == "" {
		delete(c.waiting, claimID)
	} else {
		c.waiting[claimID] = reason
	}
	return true
}

// extensionsPendingReason is what a provisioned claim reports while CNPG
// has not yet created a newly requested extension.
const extensionsPendingReason = "applying the requested extensions"

// markExtensionsPending records that a provisioned claim's extension list
// changed to desired (the canonical dbstore.MarshalExtensions encoding). A
// provisioned claim never regresses in phase, yet an application must not
// roll before CNPG created what its migrations rely on, so Ensure withholds
// readiness until a pass applied exactly these bytes. The marker is keyed by
// the encoding, not a flag: a pass that read the row before the change may
// still finish with the old list applied, and must not clear it. It lives in
// memory only; a skalid restart inside the seconds between the fold and the
// apply loses it, which the next pass closes on its own.
func (c *Controller) markExtensionsPending(claimID uuid.UUID, desired []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pendingExtensions[claimID] = bytes.Clone(desired)
}

// extensionsPending reports whether a requested extension change is still
// unapplied for the claim.
func (c *Controller) extensionsPending(claimID uuid.UUID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, pending := c.pendingExtensions[claimID]
	return pending
}

// settleExtensions clears the marker once a pass applied the list it waits
// for; an older list leaves it in place. applied is the row's stored
// encoding, compared canonically. It reports whether it cleared the marker:
// the claim's phase did not move, so the environment waiting on the
// change needs its own wakeup.
func (c *Controller) settleExtensions(claimID uuid.UUID, applied []byte) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	desired, pending := c.pendingExtensions[claimID]
	if !pending || !bytes.Equal(desired, dbstore.CanonicalExtensions(applied)) {
		return false
	}
	delete(c.pendingExtensions, claimID)
	return true
}

// clearExtensions drops the marker regardless of what was applied; for
// released claims, so ids never accumulate.
func (c *Controller) clearExtensions(claimID uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.pendingExtensions, claimID)
}

// Run processes substrate work until the context ends.
func (c *Controller) Run(ctx context.Context) {
	defer c.queue.ShutDown()

	c.queue.Add(workKey{kind: workBoot}, reasonBoot)
	c.resyncEnqueue(ctx)
	c.repairEnqueue(ctx)

	var wg sync.WaitGroup
	for range c.cfg.Workers {
		wg.Go(func() {
			for c.processNext(ctx) {
			}
		})
	}
	if c.deps.Seaweed != nil {
		wg.Go(func() { c.runStorageMaintenance(ctx) })
	}

	ticker := time.NewTicker(c.cfg.Resync)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			c.queue.ShutDown()
			wg.Wait()
			return
		case <-ticker.C:
			c.resyncEnqueue(ctx)
		}
	}
}

// repairInterval bounds how long drift on a settled claim goes unrepaired
// (a deleted output Secret or credential Secret, a removed bucket
// identity): environment passes reconcile only new, changed, and unsettled
// claims, unless a rollout begins or the environment's health turns, so
// every live claim gets a pass once per interval instead. Bucket settings
// (policy, CORS, lifecycle, versioning) are reset by storage maintenance
// on its own 15-second cadence.
const repairInterval = 10 * time.Minute

// repairEnqueue schedules every live claim's first drift repair after a
// start; from then on each settled claim's pass books its next one.
func (c *Controller) repairEnqueue(ctx context.Context) {
	claims, err := c.deps.DB.ListLiveClaims(ctx)
	if err != nil {
		slog.Warn("substrate: list live claims", "error", err)
	}
	for _, row := range claims {
		c.scheduleRepair(workKey{kind: workClaim, id: row.ID})
	}
	buckets, err := c.deps.DB.ListLiveBucketClaims(ctx)
	if err != nil {
		slog.Warn("substrate: list live bucket claims", "error", err)
	}
	for _, row := range buckets {
		c.scheduleRepair(workKey{kind: workBucket, id: row.ID})
	}
}

// scheduleRepair books a claim's next drift repair at its slot.
func (c *Controller) scheduleRepair(key workKey) {
	c.queue.AddAfter(key, repairDelay(key.id, time.Now()), reasonRepair)
}

// repairDelay is how long from now until id's next repair slot. The slots
// sit at id's fixed phase of a repairInterval grid on the wall clock, so
// the claims' repairs spread across the interval, a claim is repaired
// once per interval however often it is scheduled, and one that settles
// at any moment waits at most an interval for its first repair.
func repairDelay(id uuid.UUID, now time.Time) time.Duration {
	into := time.Duration(now.UnixNano() % int64(repairInterval))
	delay := (workstats.Phase(id, repairInterval) - into + repairInterval) % repairInterval
	if delay == 0 {
		delay = repairInterval
	}
	return delay
}

// defaultPassTimeout leaves room for the slowest item, a bucket's pass:
// a few admin shell execs of up to a minute each.
const defaultPassTimeout = 5 * time.Minute

// runPass runs one work item's pass under the pass deadline.
func (c *Controller) runPass(ctx context.Context, key workKey) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.PassTimeout)
	defer cancel()
	requeue, err := c.process(ctx, key)
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return 0, fmt.Errorf("substrate: the pass ran past its %s deadline: %w", c.cfg.PassTimeout, err)
	}
	return requeue, err
}

func (c *Controller) processNext(ctx context.Context) bool {
	key, waited, shutdown := c.queue.Take()
	if shutdown {
		return false
	}
	defer c.queue.Done(key)

	pass := workstats.NewPass("substrate")
	requeue, err := c.runPass(workstats.WithPass(ctx, pass), key)
	pass.Log(ctx, "substrate: pass", waited, "kind", key.kind, "id", key.id,
		"requeue", requeue, "error", err != nil)
	switch {
	case ctx.Err() != nil:
		return false
	case err != nil:
		slog.Warn("substrate: reconcile failed", "kind", key.kind, "id", key.id, "error", err)
		c.queue.AddRateLimited(key, reasonRetry)
	case requeue > 0:
		c.queue.Forget(key)
		c.queue.AddAfter(key, requeue, reasonRequeue)
	default:
		c.queue.Forget(key)
	}
	return true
}

func (c *Controller) process(ctx context.Context, key workKey) (time.Duration, error) {
	switch key.kind {
	case workBoot:
		return c.boot(ctx)
	case workClaim:
		return c.reconcileClaim(ctx, key.id)
	case workPool:
		return c.reconcilePool(ctx, key.id)
	case workBucket:
		return c.reconcileBucketClaim(ctx, key.id)
	case workStore:
		return c.reconcileObjectStore(ctx)
	}
	return 0, nil
}

// boot ensures the platform namespace, eagerly ensures the default shared
// pool on database-capable production installations, and enqueues all
// outstanding work.
func (c *Controller) boot(ctx context.Context) (time.Duration, error) {
	if err := c.ensureNamespace(ctx); err != nil {
		return 0, err
	}
	// Rebuild the observed claim projections before any evaluation trusts
	// them; the resync pass then drives outstanding work.
	if err := c.publishLiveClaims(ctx); err != nil {
		return 0, err
	}
	if hasCapability(c.cfg.Capabilities, layout.CapabilityDatabase) {
		if requeue, err := c.ensureDefaultSharedPool(ctx); err != nil || requeue > 0 {
			return requeue, err
		}
	}
	// The object store comes up eagerly wherever the capability exists
	// (owner decision 2026-07-31: the dev substrate is always on); an
	// existing store row resumes its reconciliation here either way.
	if hasCapability(c.cfg.Capabilities, layout.CapabilityObjectStorage) {
		c.EnqueueObjectStore(reasonBoot)
	} else if _, err := c.deps.DB.LiveObjectStore(ctx); err == nil {
		c.EnqueueObjectStore(reasonBoot)
	}
	return 0, nil
}

func (c *Controller) resyncEnqueue(ctx context.Context) {
	claims, err := c.deps.DB.ListUnsettledClaims(ctx)
	if err != nil {
		slog.Warn("substrate: list unsettled claims", "error", err)
	}
	for _, row := range claims {
		c.EnqueueClaim(row.ID, reasonResync)
	}
	pools, err := c.deps.DB.ListLiveClusters(ctx)
	if err != nil {
		slog.Warn("substrate: list live pools", "error", err)
	}
	for _, pool := range pools {
		c.enqueuePool(pool.ID, reasonResync)
	}
	buckets, err := c.deps.DB.ListUnsettledBucketClaims(ctx)
	if err != nil {
		slog.Warn("substrate: list unsettled bucket claims", "error", err)
	}
	for _, row := range buckets {
		c.EnqueueBucketClaim(row.ID, reasonResync)
	}
	if _, err := c.deps.DB.LiveObjectStore(ctx); err == nil {
		c.EnqueueObjectStore(reasonResync)
	} else if !errors.Is(err, dbstore.ErrNotFound) {
		slog.Warn("substrate: live object store", "error", err)
	}
}

func (c *Controller) ensureNamespace(ctx context.Context) error {
	namespace := &corev1.Namespace{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{
			Name: Namespace,
			// The system label keeps the namespace out of environment
			// semantics; the managed label is deliberately absent so the
			// environment-facing informers never index platform objects as
			// project state.
			Labels: map[string]string{"skali.dev/system": "true"},
		},
	}
	if _, err := c.deps.Cluster.ApplyAs(ctx, namespace, kube.FieldManagerPlatform, false); err != nil {
		return fmt.Errorf("substrate: ensure namespace: %w", err)
	}
	return nil
}

// ensureDefaultSharedPool creates the default shared pool row when database
// capability exists; readiness of the CNPG objects follows through the
// normal pool work path.
func (c *Controller) ensureDefaultSharedPool(ctx context.Context) (time.Duration, error) {
	_, err := c.deps.DB.LiveSharedCluster(ctx, DefaultEngine, DefaultMajor)
	if err == nil {
		return 0, nil
	}
	if !errors.Is(err, dbstore.ErrNotFound) {
		return 0, err
	}
	// Dev counts its single node without capability labels (the same
	// derivation claims use); managed installations size from observation.
	capable := c.capableNodes()
	if capable == 0 {
		// Observation has not synced yet (or no database nodes joined);
		// retry rather than sizing the pool wrong.
		return requeueWait, nil
	}
	tier := layout.DeriveTier(capable)
	if !c.cfg.Managed {
		tier = layout.TierSingle
	}
	pool, err := c.createPool(ctx, poolPlan{
		engine: DefaultEngine,
		major:  DefaultMajor,
		class:  dbstore.ClassShared,
		name:   sharedPoolName(DefaultEngine, DefaultMajor),
		tier:   tier,
	})
	if err != nil {
		return 0, err
	}
	slog.Info("substrate: default shared pool created", "pool", pool.Name, "instances", pool.Instances)
	c.enqueuePool(pool.ID, reasonBoot)
	return 0, nil
}

// reconcilePool re-applies one pool's desired objects, first moving it to
// a patched image when one is due; claims drive tenant work separately.
func (c *Controller) reconcilePool(ctx context.Context, id uuid.UUID) (time.Duration, error) {
	pool, err := c.deps.DB.GetCluster(ctx, id)
	if err != nil {
		if errors.Is(err, dbstore.ErrNotFound) {
			return 0, nil
		}
		return 0, err
	}
	switch pool.State {
	case dbstore.StateReleased:
		return 0, nil
	case dbstore.StateReleasing:
		return 0, c.releasePool(ctx, *pool)
	}
	patched, wait, err := c.patchPool(ctx, *pool)
	if err != nil {
		return 0, err
	}
	requeue, err := c.ensurePool(ctx, patched, time.Now())
	if err != nil || requeue > 0 {
		return requeue, err
	}
	return wait, nil
}

func hasCapability(capabilities []string, capability string) bool {
	return slices.Contains(capabilities, capability)
}

// ownerNames splits a service claim's denormalized owner ref
// ("project/<p>/environment/<e>/service/<k>"; names cannot contain slashes)
// back into the names that address its environment namespace and output
// Secret.
func ownerNames(ownerRef string) (project, environment, service string, ok bool) {
	parts := strings.Split(ownerRef, "/")
	if len(parts) != 6 || parts[0] != "project" || parts[2] != "environment" || parts[4] != "service" {
		return "", "", "", false
	}
	return parts[1], parts[3], parts[5], true
}

// QueueLen reports the number of queued work items, for tests that check
// a wake-up was recorded without running workers.
func (c *Controller) QueueLen() int {
	return c.queue.Len()
}
