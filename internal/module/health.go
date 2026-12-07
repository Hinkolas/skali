package module

import "time"

// Health is the projected condition of one service, derived purely from
// prepared intent plus observed state.
type Health string

const (
	HealthUnknown     Health = "unknown"
	HealthProgressing Health = "progressing"
	HealthHealthy     Health = "healthy"
	HealthDegraded    Health = "degraded"
	HealthUnhealthy   Health = "unhealthy"
)

// healthRank orders healths for the rollup: anything mixed with healthy
// pulls the verdict toward the worse state, and unknown outranks healthy so
// a half-observed environment never reads as fine. The Studio mirrors this
// ladder in studio/src/lib/models/project.ts (HEALTH_RANK); app.floorHealth
// ranks in the other direction for a different purpose and is not this.
var healthRank = map[Health]int{
	HealthHealthy:     1,
	HealthUnknown:     2,
	HealthProgressing: 3,
	HealthDegraded:    4,
	HealthUnhealthy:   5,
}

// WorstHealth rolls service healths up to one verdict, the worst of them by
// healthRank. Nothing to evaluate is unknown, never healthy.
func WorstHealth(healths []Health) Health {
	if len(healths) == 0 {
		return HealthUnknown
	}
	worst := HealthHealthy
	for _, health := range healths {
		if healthRank[health] > healthRank[worst] {
			worst = health
		}
	}
	return worst
}

// Diagnostic is one structured observation attached to an evaluation.
type Diagnostic struct {
	Severity string `json:"severity"` // info | warning | error
	Code     string `json:"code"`
	Message  string `json:"message"`
	Resource string `json:"resource,omitempty"`
}

// Evaluation is the result of one pure health evaluation.
type Evaluation struct {
	Health      Health
	Diagnostics []Diagnostic
	// Advisory marks a verdict below healthy that reports on shared
	// capacity or on the monitoring itself, not a fault of this service: a
	// pool close to its connection limit, a connection check that could not
	// run. It shows in health everywhere but never holds a rollout, which
	// would otherwise stall every deployment on the pool for as long as the
	// pool stays busy.
	Advisory bool
}

// ObservedResource kinds. The vocabulary is skali's, not Kubernetes': the
// ObservedStore translates cluster objects into these projections so module
// evaluation stays free of Kubernetes types.
const (
	KindSource     = "source"
	KindWorkload   = "workload"
	KindPod        = "pod"
	KindAutoscaler = "autoscaler"
	KindService    = "service"
	KindIngress    = "ingress"
	KindVolume     = "volume"
	// KindDatabaseClaim is the substrate's provider observation of one
	// claim's durable phase: published by the substrate
	// controller, not by a Kubernetes watch, so evaluation stays pure over
	// observed input.
	KindDatabaseClaim = "database-claim"
	// KindDatabaseCluster/KindDatabaseTenant project the CNPG Cluster and
	// Database objects through the dynamic CRD watch. Cluster projections
	// are platform-scoped and join service snapshots through the shared-key
	// mechanism.
	KindDatabaseCluster = "database-cluster"
	KindDatabaseTenant  = "database-tenant"
	// KindDatabaseConnections is the substrate's connection check of one
	// pool through the poll-based connection observer: whether a new
	// ordinary login succeeds and how much of the shared limit is in use.
	// Platform-scoped like the pool's Cluster, under the same shared key.
	KindDatabaseConnections = "database-connections"
	// KindBucketClaim is the substrate's provider observation of one bucket
	// claim's durable phase, published like KindDatabaseClaim.
	KindBucketClaim = "bucket-claim"
	// KindEndpointSlice observes intercept EndpointSlices (local dev): they
	// exist so pruning sees them; no module evaluates their health.
	KindEndpointSlice = "endpointslice"
	// KindObjectStore/KindBucket project the SeaweedFS system and per-bucket
	// usage through the poll-based provider observer. Store
	// projections are platform-scoped and join service snapshots through the
	// shared-key mechanism.
	KindObjectStore = "object-store"
	KindBucket      = "bucket"
	// KindCertificate projects cert-manager Certificates through the dynamic
	// CRD watch; the app module gates route health on their issuance. The
	// watch registers only on installations that run cert-manager.
	KindCertificate = "certificate"
	// KindRollout is synthesized by the kernel for blue-green applications:
	// the color the revision wants and the color the Service serves. The
	// app module evaluates the desired color's workload and pods against
	// it, so a stale snapshot fails safe (no desired color observed means
	// not healthy) instead of judging whichever Deployment sorts first.
	KindRollout = "rollout"
	// KindEdge is synthesized by the kernel for TLS routes whose domain it
	// probed: whether the public hostname reaches this installation's edge.
	// The app module relaxes the certificate gate for a domain that is
	// still elsewhere (a migration in progress) instead of waiting on an
	// issuance that cannot validate yet.
	KindEdge = "edge"
)

// SourceDatabaseConnections names the poll-based observer that checks
// every pool's connections; the database module reads its freshness.
const SourceDatabaseConnections = "database-connections"

// Observation source states. Anything but fresh means the projection may lag
// the cluster and modules must report unknown rather than guess.
const (
	SourceFresh   = "fresh"
	SourceStale   = "stale"
	SourceUnknown = "unknown"
)

// ObservedResource is one typed projection out of the ObservedStore.
// Exactly one of the typed members matching Kind is set. Every snapshot
// handed to Evaluate begins with the KindSource pseudo-resource describing
// observation freshness; when its state is not fresh, modules return
// HealthUnknown with an observation_stale_since diagnostic instead of
// evaluating stale counts as truth.
type ObservedResource struct {
	Kind string
	Name string
	// Revision is the skali.dev/revision label value, empty when absent.
	// Pods never carry it: the label stays off pod templates so a new
	// revision does not roll every application.
	Revision string
	// Color is the skali.dev/color of blue-green workloads and pods; the
	// serving color on Services. Empty on uncolored objects.
	Color string

	Source              *SourceStatus
	Rollout             *RolloutStatus
	Edge                *EdgeReach
	Workload            *WorkloadStatus
	Pod                 *PodStatus
	Autoscaler          *AutoscalerStatus
	Claim               *ClaimStatus
	DatabaseCluster     *DatabaseClusterStatus
	DatabaseTenant      *DatabaseTenantStatus
	DatabaseConnections *DatabaseConnectionsStatus
	ObjectStore         *ObjectStoreStatus
	Bucket              *BucketStatus
	Certificate         *CertificateStatus
}

// EdgeReach is the kernel's verdict on one route domain, keyed by the
// route's endpoint key (see CertRoute). Deferred means the domain does not reach this
// installation yet and nothing usable is on hand, so the certificate
// cannot be validated and must not gate health. Mismatch means a valid
// certificate exists but was issued for other names (Issued): the route's
// domain changed on the same key, and for the desired domain the
// certificate counts as unissued. State is empty before any probe.
type EdgeReach struct {
	Domain   string
	State    string
	Deferred bool
	Mismatch bool
	Issued   []string
}

// CertificateStatus projects one cert-manager Certificate: its Ready and
// Issuing conditions plus the issuance bookkeeping the app module and the
// status projection read. A zero NotAfter means the certificate was never
// issued.
type CertificateStatus struct {
	Ready   bool
	Issuing bool
	// Reason and Message carry the Ready condition's explanation, falling
	// back to the Issuing condition while issuance is in flight.
	Reason                   string
	Message                  string
	NotAfter                 time.Time
	RenewalTime              time.Time
	FailedAttempts           int32
	LastFailureTime          time.Time
	NextRetryTime            time.Time // estimate from the bundled cert-manager backoff; zero during issuance
	NextPrivateKeySecretName string
	SecretName               string
	DNSNames                 []string
}

// CertificateRetryTime follows the bundled cert-manager defaults (1h to
// 32h). This is an estimate: controller scheduling and CA rate limits can
// delay the attempt further. Never confuse renewalTime with failure retry.
func CertificateRetryTime(failed int32, lastFailure time.Time, issuing, ready bool) time.Time {
	if lastFailure.IsZero() || issuing || ready {
		return time.Time{}
	}
	shift := min(max(failed-1, 0), 5)
	return lastFailure.Add(time.Hour * time.Duration(1<<shift))
}

// SourceStatus describes the freshness of the observation source itself.
type SourceStatus struct {
	State      string    // SourceFresh | SourceStale | SourceUnknown
	StaleSince time.Time // zero while fresh
	LastSync   time.Time // zero before the first successful sync
}

// RolloutStatus is the kernel's blue-green intent for one application:
// DesiredColor is the color the target revision renders, ServingColor the
// color the live Service selects (empty while uncolored). Equal colors mean
// a converged switch.
type RolloutStatus struct {
	DesiredColor string
	ServingColor string
}

// WorkloadAvailable reports whether a workload is fully available for its
// desired count: the controller has observed the latest spec, every member
// is updated, ready, and available, and the progress deadline has not
// passed. It is the one definition of "ready to take traffic" shared by
// the kernel's switch decision and the app module's verdict.
func WorkloadAvailable(workload *WorkloadStatus, desired int32) bool {
	if workload == nil || desired <= 0 {
		return false
	}
	if workload.ObservedGeneration > 0 && workload.ObservedGeneration < workload.Generation {
		return false
	}
	for _, condition := range workload.Conditions {
		if condition.Type == "Progressing" && condition.Status == "False" && condition.Reason == "ProgressDeadlineExceeded" {
			return false
		}
	}
	return workload.Updated >= desired && workload.Ready >= desired && workload.Available >= desired
}

// WorkloadStatus projects a Deployment-shaped workload. Desired is -1 when
// the field is autoscaler-owned and therefore absent from skali's intent.
type WorkloadStatus struct {
	Desired            int32
	Ready              int32
	Updated            int32
	Available          int32
	Generation         int64
	ObservedGeneration int64
	Conditions         []Condition
}

// PodStatus projects one pod: enough for topology and diagnostics without
// persisting pods anywhere.
type PodStatus struct {
	Phase    string
	Ready    bool
	Node     string
	Restarts int32
	Reason   string // e.g. CrashLoopBackOff, ImagePullBackOff, Unschedulable
	Message  string
	Started  time.Time
}

// AutoscalerStatus projects a HorizontalPodAutoscaler.
type AutoscalerStatus struct {
	Min             int32
	Max             int32
	Current         int32
	DesiredReplicas int32
}

// ClaimStatus projects one infrastructure claim's durable phase plus the
// current waiting reason while it is not provisioned. Phases follow
// internal/claim.
type ClaimStatus struct {
	Phase   string
	Waiting string
}

// DatabaseClusterStatus projects one CNPG pool: desired and ready
// instances, the operator's phase, and the current primary.
type DatabaseClusterStatus struct {
	Instances      int32
	ReadyInstances int32
	Phase          string
	Primary        string
}

// Connection check states of a pool. Available and saturated mean an
// ordinary login succeeded; refusing means the server turned it away for
// lack of connection slots; unknown means the check could not run or gave
// an answer that proves nothing either way.
const (
	ConnectionsAvailable = "available"
	ConnectionsSaturated = "saturated"
	ConnectionsRefusing  = "refusing"
	ConnectionsUnknown   = "unknown"
)

// DatabaseConnectionsStatus is one pool's connection check: a fresh login
// as an ordinary role, the way an application connects, plus the pool's
// connection usage read over that login. State changes only once the same
// verdict repeated (the substrate's connection monitor), so one slow check
// does not flip health back and forth.
type DatabaseConnectionsStatus struct {
	State string
	// Reason explains any state but available: the server's refusal, the
	// share of the limit in use, or why the check could not run.
	Reason string
	// Since is when the current state was confirmed.
	Since time.Time

	// Usage from the newest successful check. Counts moving on their own
	// change no verdict and wake no pass.
	CheckedAt time.Time
	// Used counts client connections, superusers included: they take the
	// same slots. Limit is what ordinary roles may reach before the server
	// refuses them (max_connections less the reserved slots).
	Used  int32
	Limit int32
	Max   int32
	// Databases counts client connections per database, for operators.
	Databases map[string]int32
}

// DatabaseTenantStatus projects one CNPG Database object: whether the
// operator reconciled it, its message when it did not, and the pool it
// lives on (matching the pool projection's Name).
type DatabaseTenantStatus struct {
	Applied bool
	Message string
	Pool    string
}

// ObjectStoreStatus projects the SeaweedFS system: desired and ready
// component counts plus gateway health.
type ObjectStoreStatus struct {
	MastersDesired       int32
	MastersReady         int32
	VolumeServersDesired int32
	VolumeServersReady   int32
	// FilerReady: the filer answers and its metadata store serves.
	FilerReady bool
	// S3Ready: the gateway answers an authenticated request and refuses
	// an anonymous one; S3Detail explains a false.
	S3Ready  bool
	S3Detail string
	// UnderReplicatedVolumes counts volumes with fewer copies than the
	// recorded replication calls for (a node lost, or copies the
	// maintenance loop has not created yet).
	UnderReplicatedVolumes int32
	// ReplicationPendingVolumes counts volumes whose placement still
	// differs from the recorded replication; the substrate moves them on
	// its next pass, and they gain no copy until it does.
	ReplicationPendingVolumes int32
	// Placement names the components whose replicas share a node although
	// the fleet has room to spread them: the placement rule keeps them
	// apart at scheduling time, but a replacement scheduled during a node
	// outage stays where it landed when the node returns.
	Placement []ComponentPlacement
	// SlotsObserved reports whether the slot accounting below was read on
	// this pass; the counts are zero, not exhausted, when it was not.
	SlotsObserved bool
	// VolumeSlots and FreeVolumeSlots are the volume servers' slots, all
	// and unused. VolumeHeadroom is how many more volumes can grow with
	// every copy on a different server; zero means a bucket that needs a
	// new volume (every new bucket, and any bucket whose volumes are full)
	// refuses writes. BucketHeadroom is how many more buckets fit.
	VolumeSlots     int32
	FreeVolumeSlots int32
	VolumeHeadroom  int32
	BucketHeadroom  int32
	// VolumeSizeLimitMB is the limit the masters were rendered with.
	VolumeSizeLimitMB int32
}

// ComponentPlacement is one node carrying more of a store component's
// pods than an even spread allows.
type ComponentPlacement struct {
	Component string
	Node      string
	Pods      int32
}

// BucketStatus projects one bucket's existence and usage as reported by the
// provider observer. Usage is approximate by up to one poll interval.
type BucketStatus struct {
	Exists bool
	// UsedBytes is the live footprint the quota is judged on: bytes of
	// objects that exist, deleted ones no longer counted. DiskBytes is what
	// the store holds until its vacuum reclaims the deleted ones.
	UsedBytes int64
	DiskBytes int64
	// EntryCount is the live entry count on the store's volumes: large
	// objects are chunked into several entries, so it approximates the
	// object count from above.
	EntryCount int64
	QuotaBytes int64
	ReadOnly   bool
	// ConfigurationDrift names the bucket settings the provider had to
	// reset on this pass (policy, cors, lifecycle, versioning): something
	// changed them behind the platform.
	ConfigurationDrift []string
}

// Condition is one status condition, provider-agnostic.
type Condition struct {
	Type    string
	Status  string
	Reason  string
	Message string
}

// StaleSource returns the leading source pseudo-resource when it reports
// anything but fresh, so modules share one guard: evaluate nothing on a
// stale view. Snapshots order the kubernetes source first, so this guard
// covers cluster observation; provider sources are opted into by name via
// SourceNamed.
func StaleSource(observed []ObservedResource) *SourceStatus {
	for _, resource := range observed {
		if resource.Kind != KindSource || resource.Source == nil {
			continue
		}
		if resource.Source.State != SourceFresh {
			return resource.Source
		}
		return nil
	}
	// No source resource at all: the snapshot's provenance is unknown.
	return &SourceStatus{State: SourceUnknown}
}

// SourceNamed returns one named source's status from a snapshot, or nil when
// the source is not registered. Modules that consume a provider observer
// (e.g. the bucket module and "seaweedfs") select it explicitly so one
// provider's staleness never blocks another module's evaluation.
func SourceNamed(observed []ObservedResource, name string) *SourceStatus {
	for _, resource := range observed {
		if resource.Kind == KindSource && resource.Name == name {
			return resource.Source
		}
	}
	return nil
}
