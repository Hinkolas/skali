// Package seaweed pins and speaks to the blessed SeaweedFS system, the
// object-storage engine. Like internal/substrate/cnpg for
// databases, it owns the engine facts (image pin, ports, filer paths), the
// identity generators, pure rendering, and the admin client behind the
// substrate's external ensures. It deliberately imports nothing
// substrate-facing (only the dependency-free platform coordinates): the HTTP transport (the API server's service proxy) is
// injected by the caller.
package seaweed

import (
	"fmt"

	"github.com/Hinkolas/skali/internal/platform"
	"github.com/Hinkolas/skali/internal/registrys3"
)

// Image is the single SeaweedFS pin. Every rendered component uses exactly
// this image; the measured behaviors below (identity channel, deletion
// ordering, bootstrap-auth merge) were verified on this version and must be
// re-verified on any bump.
const Image = "chrislusf/seaweedfs:4.59"

// StoreName is the fixed component-name prefix in skali-platform; with one
// live store per installation the constant is the whole naming scheme.
const StoreName = "seaweed"

// Component names in skali-platform. The Service names are identical in the
// production and dev shapes (dev's Services select the all-in-one pod), so
// endpoints, output mirrors, and the probe are mode-independent.
const (
	MasterService = "seaweed-master"
	VolumeApp     = "seaweed-volume"
	FilerService  = platform.FilerDeployment
	S3Service     = platform.S3Service
	// S3ExternalService is the dev NodePort in front of the S3 gateway:
	// the loopback endpoint host-run applications and the developer's
	// browser reach (bundle.S3NodePort).
	S3ExternalService = S3Service + "-external"
	// AllInOneApp is the dev shape: one `weed server -filer -s3` process.
	AllInOneApp = "seaweed"
)

// Component ports (SeaweedFS defaults; gRPC = HTTP + 10000).
const (
	MasterPort     = 9333
	MasterGRPCPort = 19333
	VolumePort     = 8080
	VolumeGRPCPort = 18080
	FilerPort      = 8888
	FilerGRPCPort  = 18888
	S3Port         = platform.S3Port
)

// Region is the advertised S3 region. SeaweedFS accepts any; a stable
// AWS-shaped default keeps every SDK's validation happy.
const Region = registrys3.Region

// Filer paths, the file half of the admin surface, driven over plain filer
// HTTP. Identities are NOT a file concern: SeaweedFS loads them through its
// credential manager and broadcasts updates to the gateways over gRPC, so
// identity administration goes through `s3.configure` (Client.EnsureIdentity
// / DeleteIdentity via pod exec); raw identity-file writes are silently
// ignored at runtime (measured on the pin).
const (
	// BucketsPrefix is where buckets live: one directory = one bucket = one
	// collection, which is what makes bucket deletion free volume files
	// instantly.
	BucketsPrefix = "/buckets/"
	// FilerConfPath is the per-path configuration document (the replication
	// setting on BucketsPrefix, per-bucket readOnly quota flips); the filers
	// subscribe to changes and hot-reload, no restarts.
	FilerConfPath = "/etc/seaweedfs/filer.conf"
)

// The inert bootstrap identity: with zero identities SeaweedFS serves S3
// anonymously (auth is off, measured on the pin), so an identity must exist
// from process start. The rendered gateway carries it in -s3.config (it
// merges with the credential store's identities at boot), and the substrate
// keeps it in the identity set forever so the list can never go empty. Its
// credentials are deliberately public and grant nothing (actions: []); its
// only job is to force authentication on.
const (
	BootstrapIdentityName = "skali-bootstrap-deny"
	BootstrapAccessKey    = "SKALIBOOTSTRAPDENY00"
	BootstrapSecretKey    = "skali-bootstrap-deny-grants-nothing-000"
)

// SourceName is the provider observation source.
const SourceName = "seaweedfs"

// SharedKey is the observe shared key linking the platform-scoped store
// projection to every environment-owned bucket projection.
const SharedKey = "objectstore/" + StoreName

// ReplicationForNodes derives the default volume replication from the
// object-storage node count (owner decision 2026-07-29): one copy on a
// different server when the fleet can hold one, none on a single node.
// SeaweedFS codes are DataCenter/Rack/Server digits; with no rack topology
// declared every node shares the default rack, so "001" is "another
// server".
func ReplicationForNodes(nodes int) string {
	if nodes >= 2 {
		return "001"
	}
	return "000"
}

// MastersForNodes derives the master quorum size: three when the fleet can
// spread a raft quorum, else one (scale-up is a plain re-apply; raft forms
// and volume ids survive, measured on the pin).
func MastersForNodes(nodes int) int {
	if nodes >= 3 {
		return 3
	}
	return 1
}

// FilersForNodes derives the filer (S3 gateway) count from the number of
// object-storage nodes: two, one per node, as soon as they can be held
// apart, so losing a node leaves a gateway serving; one on a single
// node, where a second would only share the node's fate and its
// disruption budget would block every drain. Rollouts are zero-downtime
// at either count (the new pod is ready before the old one goes).
func FilersForNodes(nodes int) int {
	if nodes >= 2 {
		return 2
	}
	return 1
}

// Volume size limits, in megabytes as the master's -volumeSizeLimitMB
// takes them. Every bucket is its own collection and holds at least one
// volume per replica however little it stores, and a volume server with
// -max=0 derives its slot count from its free disk divided by the limit:
// the limit is the growth ceiling of one volume, not an allocation, but
// it decides how many buckets the store can hold (issue #289). 256 MB
// gives a 40 GB node about 130 slots and costs a small bucket half a
// gigabyte of reserved room at replication 001; large objects are
// unaffected, the S3 gateway chunks uploads.
const (
	DefaultVolumeSizeLimitMB = 256
	// MinVolumeSizeLimitMB: below about 100 MB a store under sustained
	// writes mostly grows volumes, one at a time.
	MinVolumeSizeLimitMB = 64
	// MaxVolumeSizeLimitMB is the pinned build's ceiling: its master
	// refuses to start above 30 GB ("30GB" in its version string).
	MaxVolumeSizeLimitMB = 30000
)

// VolumeSizeLimitMB resolves the recorded limit: nil (never set) or a
// non-positive value is the default.
func VolumeSizeLimitMB(recorded *int32) int {
	if recorded == nil || *recorded <= 0 {
		return DefaultVolumeSizeLimitMB
	}
	return int(*recorded)
}

// ValidateVolumeSizeLimitMB reports why a requested limit cannot be
// rendered, or nil.
func ValidateVolumeSizeLimitMB(mb int) error {
	if mb < MinVolumeSizeLimitMB || mb > MaxVolumeSizeLimitMB {
		return fmt.Errorf("the volume size limit must be between %d and %d MB", MinVolumeSizeLimitMB, MaxVolumeSizeLimitMB)
	}
	return nil
}

// VolumesPerBucket is how many volumes a new bucket's first write grows:
// the managed masters grow one volume per collection (copy_N = 1 in
// master.toml, renderMasterConfig), the dev all-in-one runs the engine
// default of seven for a single copy.
func VolumesPerBucket(managed bool) int {
	if managed {
		return 1
	}
	return 7
}
