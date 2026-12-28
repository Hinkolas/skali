package seaweed

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/minio/minio-go/v7"
)

// Doer is the transport seam: one HTTP request against an in-cluster
// Service, and one exec in a ready pod. kube.Client implements both; the
// API server is the only path (identical from a dev laptop, where
// ClusterIPs are unreachable, and from inside the cluster). Non-2xx answers
// come back as data + status, not errors.
type Doer interface {
	ServiceProxyDo(ctx context.Context, method, namespace, service string, port int, path string, query url.Values, body []byte) ([]byte, int, error)
	// ExecInPod runs one command in a ready pod matching the selector, the
	// identity admin channel (`weed shell s3.configure`): SeaweedFS loads
	// identities through its credential manager and broadcasts updates to
	// the gateways over gRPC, so raw file writes are load-only and NOT a
	// supported update path (measured on the pin).
	ExecInPod(ctx context.Context, namespace, selector, container string, command []string) (string, error)
	// ServiceAddress returns a host:port the process can dial for one port
	// of an in-cluster Service, for the one protocol the proxy cannot
	// carry: SigV4-signed S3 requests (the signature covers the Host
	// header and the path the proxy rewrites). ForgetServiceAddress drops
	// a cached answer after a transport failure.
	ServiceAddress(ctx context.Context, namespace, service string, port int) (string, error)
	ForgetServiceAddress(namespace, service string, port int)
}

// Client is the admin surface of the substrate's external ensures:
// idempotent operations against the filer's file API and reads against the
// master. The identity and filer.conf documents are cluster-global
// single-writer state; the mutex serializes every read-modify-write so
// concurrent claim work can never interleave a lost update.
type Client struct {
	doer      Doer
	namespace string

	// filerSelector matches the pod carrying the filer admin channel: the
	// filer Deployment in production, the all-in-one pod on dev. Guarded by
	// its own mutex: shell() reads it while mu is held for a document RMW.
	targetMu       sync.Mutex
	filerSelector  string
	filerContainer string

	mu sync.Mutex // serializes identity / filer.conf RMW

	platformCredentials
}

// Every external call is bounded: a wedged transport (a proxy that cannot
// upgrade a stream, a half-dead conntrack entry) must never jam a substrate
// worker; the level-triggered requeue retries instead.
const (
	httpTimeout  = 30 * time.Second
	shellTimeout = 60 * time.Second
)

// NewClient wires the client to a transport and the platform namespace.
func NewClient(doer Doer, namespace string) *Client {
	return &Client{doer: doer, namespace: namespace}
}

// SetFilerTarget points the exec channel at the current filer pods; the
// substrate flips it between the production and dev shapes.
func (c *Client) SetFilerTarget(selector, container string) {
	c.targetMu.Lock()
	defer c.targetMu.Unlock()
	c.filerSelector = selector
	c.filerContainer = container
}

func (c *Client) filerTarget() (string, string) {
	c.targetMu.Lock()
	defer c.targetMu.Unlock()
	return c.filerSelector, c.filerContainer
}

func (c *Client) filer(ctx context.Context, method, path string, query url.Values, body []byte) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, httpTimeout)
	defer cancel()
	return c.doer.ServiceProxyDo(ctx, method, c.namespace, FilerService, FilerPort, path, query, body)
}

func (c *Client) master(ctx context.Context, method, path string, query url.Values) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, httpTimeout)
	defer cancel()
	return c.doer.ServiceProxyDo(ctx, method, c.namespace, MasterService, MasterPort, path, query, nil)
}

// EnsureBucket creates the bucket directory; one directory = one bucket =
// one collection. Idempotent: an existing directory answers 409, which is
// exactly the converged state. The trailing slash is semantic (mkdir).
func (c *Client) EnsureBucket(ctx context.Context, name string) error {
	_, status, err := c.filer(ctx, http.MethodPost, BucketsPrefix+name+"/", nil, nil)
	if err != nil {
		return err
	}
	if status == http.StatusConflict || (status >= 200 && status < 300) {
		return nil
	}
	return fmt.Errorf("seaweed: create bucket %s: status %d", name, status)
}

// BucketExists reports whether the bucket directory exists.
func (c *Client) BucketExists(ctx context.Context, name string) (bool, error) {
	_, status, err := c.filer(ctx, http.MethodGet, BucketsPrefix+name+"/", url.Values{"limit": {"1"}}, nil)
	if err != nil {
		return false, err
	}
	switch {
	case status == http.StatusNotFound:
		return false, nil
	case status >= 200 && status < 300:
		return true, nil
	}
	return false, fmt.Errorf("seaweed: stat bucket %s: status %d", name, status)
}

// DeleteBucket removes the bucket's metadata recursively; with the
// postgres2 store that drops the per-bucket table. skipChunkDeletion on
// purpose: the caller follows with DeleteCollection, which removes the
// volume files wholesale; letting the filer ALSO schedule per-chunk deletes
// races that and a volume server re-announces a half-deleted volume
// (measured on the pin: a needle-sized phantom collection survives).
// Missing is fine: deletion is level-triggered.
func (c *Client) DeleteBucket(ctx context.Context, name string) error {
	query := url.Values{"recursive": {"true"}, "ignoreRecursiveError": {"true"}, "skipChunkDeletion": {"true"}}
	_, status, err := c.filer(ctx, http.MethodDelete, BucketsPrefix+name+"/", query, nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound || (status >= 200 && status < 300) {
		return nil
	}
	return fmt.Errorf("seaweed: delete bucket %s: status %d", name, status)
}

// DeleteCollection drops the bucket's collection on the master, the step
// that frees the volume files themselves the moment a bucket dies. The
// filer's recursive delete removes the metadata and the per-bucket table
// but only tombstones the chunk data; without this the bytes linger until
// vacuum. Any master proxies to the leader; a missing collection is
// converged (a bucket that never took a write has none).
func (c *Client) DeleteCollection(ctx context.Context, name string) error {
	data, status, err := c.master(ctx, http.MethodDelete, "/col/delete", url.Values{"collection": {name}})
	if err != nil {
		return err
	}
	// "does not exist" answers 400 (measured on the pin): converged, like
	// 404.
	if (status >= 200 && status < 300) || status == http.StatusNotFound ||
		strings.Contains(string(data), "does not exist") {
		return nil
	}
	return fmt.Errorf("seaweed: delete collection %s: status %d: %s", name, status, data)
}

// shell runs admin lines (s3.configure, the volume maintenance commands)
// through `weed shell` in a filer pod, one exec per call. Inputs are
// generated identifiers (b-<key>-<id> names, alphanumeric keys,
// replication codes); nothing user-controlled reaches the command line.
// A command that fails prints an "error:" line and the shell still exits
// zero; callers that need to know read the output.
func (c *Client) shell(ctx context.Context, lines ...string) (string, error) {
	selector, container := c.filerTarget()
	if selector == "" {
		return "", fmt.Errorf("seaweed: no filer target configured")
	}
	master := MasterService + "." + c.namespace + ".svc.cluster.local:" + fmt.Sprint(MasterPort)
	script := fmt.Sprintf("echo '%s' | weed shell -master=%s -filer=localhost:%d",
		strings.Join(lines, "\n"), master, FilerPort)
	ctx, cancel := context.WithTimeout(ctx, shellTimeout)
	defer cancel()
	out, err := c.doer.ExecInPod(ctx, c.namespace, selector, container,
		[]string{"sh", "-c", script})
	if err != nil {
		return "", fmt.Errorf("seaweed: weed shell: %w", err)
	}
	return out, nil
}

// Identities reads the live identity set via `s3.configure` (print mode),
// the same channel writes go through, so reads always see what the
// gateways enforce. Absent config reads as empty, never an error.
func (c *Client) Identities(ctx context.Context) (IdentityConfig, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.identities(ctx)
}

func (c *Client) identities(ctx context.Context) (IdentityConfig, error) {
	var cfg IdentityConfig
	out, err := c.shell(ctx, "s3.configure")
	if err != nil {
		return cfg, err
	}
	// The shell prints the config document among prompt noise; the JSON
	// object is the only braced block.
	start, end := strings.Index(out, "{"), strings.LastIndex(out, "}")
	if start < 0 || end < start {
		return cfg, nil // no config yet: a fresh store
	}
	if err := json.Unmarshal([]byte(out[start:end+1]), &cfg); err != nil {
		return cfg, fmt.Errorf("seaweed: parse identities: %w", err)
	}
	return cfg, nil
}

// EnsureIdentity converges one identity onto exactly ident: create it if
// absent, add/refresh every keypair, prune stray credentials and stray
// actions (s3.configure only ever appends: a rotation's overlap lists two
// keypairs and retiring one is an explicit -delete of its access key, and
// shrinking an action set is an explicit -delete of the actions no longer
// wanted). Settled identities are read-only passes; settled ignores the
// order the engine reports actions and keypairs in. Serialized like every
// identity write.
func (c *Client) EnsureIdentity(ctx context.Context, ident Identity) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	cfg, err := c.identities(ctx)
	if err != nil {
		return err
	}
	current := cfg.Find(ident.Name)

	var lines []string
	if current != nil && sameSet(current.Actions, ident.Actions) &&
		sameCredentials(current.Credentials, ident.Credentials) {
		return nil
	}

	for _, cred := range ident.Credentials {
		lines = append(lines, fmt.Sprintf(
			"s3.configure -user=%s -access_key=%s -secret_key=%s -actions=%s -apply",
			ident.Name, cred.AccessKey, cred.SecretKey, strings.Join(ident.Actions, ",")))
	}
	if current != nil {
		keep := map[string]bool{}
		for _, cred := range ident.Credentials {
			keep[cred.AccessKey] = true
		}
		for _, cred := range current.Credentials {
			if !keep[cred.AccessKey] {
				lines = append(lines, fmt.Sprintf(
					"s3.configure -user=%s -access_key=%s -delete -apply", ident.Name, cred.AccessKey))
			}
		}
		var stale []string
		for _, action := range current.Actions {
			if !slices.Contains(ident.Actions, action) {
				stale = append(stale, action)
			}
		}
		if len(stale) > 0 {
			lines = append(lines, fmt.Sprintf(
				"s3.configure -user=%s -actions=%s -delete -apply", ident.Name, strings.Join(stale, ",")))
		}
	}
	_, err = c.shell(ctx, lines...)
	return err
}

// sameCredentials reports whether two keypair lists hold the same pairs
// regardless of order (the engine appends; a rotation lists the current
// pair first).
func sameCredentials(a, b []Credential) bool {
	if len(a) != len(b) {
		return false
	}
	byKey := func(x, y Credential) int { return strings.Compare(x.AccessKey, y.AccessKey) }
	x, y := slices.Clone(a), slices.Clone(b)
	slices.SortFunc(x, byKey)
	slices.SortFunc(y, byKey)
	return slices.Equal(x, y)
}

// sameSet reports whether two action lists hold the same members
// regardless of order (the engine reports them in insertion order).
func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}

// DeleteIdentity removes an identity outright. Missing is converged;
// deletion is level-triggered like everything else.
func (c *Client) DeleteIdentity(ctx context.Context, name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	cfg, err := c.identities(ctx)
	if err != nil {
		return err
	}
	if cfg.Find(name) == nil {
		return nil
	}
	_, err = c.shell(ctx, fmt.Sprintf("s3.configure -user=%s -delete -apply", name))
	return err
}

// Conf reads the per-path configuration document; absent reads as empty.
// A read takes no lock: the filer serves whole documents, and only
// read-modify-writes need serializing. Observation must never queue behind
// an identity write's shell exec.
func (c *Client) Conf(ctx context.Context) (FilerConf, error) {
	return c.confLocked(ctx)
}

// SetReadOnlyPaths converges the read-only flag of every bucket path in
// one read-modify-write: true marks the bucket's path read-only, false
// reopens it. Buckets not named are left alone. It reports whether the
// document changed.
func (c *Client) SetReadOnlyPaths(ctx context.Context, readOnly map[string]bool) (bool, error) {
	changed := false
	err := c.UpdateConf(ctx, func(conf *FilerConf) bool {
		for _, bucket := range slices.Sorted(maps.Keys(readOnly)) {
			over := readOnly[bucket]
			prefix := BucketsPrefix + bucket + "/"
			entry := conf.Find(prefix)
			switch {
			case over && entry == nil:
				conf.Locations = append(conf.Locations, PathConf{LocationPrefix: prefix, ReadOnly: true})
				changed = true
			case over && !entry.ReadOnly:
				entry.ReadOnly = true
				changed = true
			case !over && entry != nil && entry.ReadOnly:
				entry.ReadOnly = false
				changed = true
			}
		}
		return changed
	})
	return changed, err
}

// BucketNames lists the bucket directories under /buckets/ in one paged
// filer listing: the probe's existence check for every bucket at once.
func (c *Client) BucketNames(ctx context.Context) (map[string]bool, error) {
	names := map[string]bool{}
	last := ""
	for {
		query := url.Values{"limit": {"1000"}}
		if last != "" {
			query.Set("lastFileName", last)
		}
		data, status, err := c.filer(ctx, http.MethodGet, BucketsPrefix, query, nil)
		if err != nil {
			return nil, fmt.Errorf("seaweed: list buckets: %w", err)
		}
		if status == http.StatusNotFound {
			return names, nil // no bucket was ever created
		}
		if status < 200 || status >= 300 {
			return nil, fmt.Errorf("seaweed: list buckets: status %d", status)
		}
		var listing uploadListing
		if err := json.Unmarshal(data, &listing); err != nil {
			return nil, fmt.Errorf("seaweed: parse bucket listing: %w", err)
		}
		for _, entry := range listing.Entries {
			names[path.Base(entry.FullPath)] = true
		}
		if !listing.ShouldDisplayLoadMore || listing.LastFileName == "" || listing.LastFileName == last {
			return names, nil
		}
		last = listing.LastFileName
	}
}

// UpdateConf read-modify-writes filer.conf (the replication setting,
// per-bucket read-only flips). Filers hot-reload it; no restarts. The
// callback returns whether anything changed.
func (c *Client) UpdateConf(ctx context.Context, fn func(*FilerConf) bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	cfg, err := c.confLocked(ctx)
	if err != nil {
		return err
	}
	if !fn(&cfg) {
		return nil
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return c.writeConfLocked(ctx, data)
}

// EnsureInlineConf migrates filer.conf written by older filers. The 4.59
// gateway reads lifecycle rules from the inline entry and fails if the
// document still lives in chunks, even when the replication rule matches.
// Keep the original bytes, including any fields unknown to Skali.
func (c *Client) EnsureInlineConf(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	data, status, err := c.filer(ctx, http.MethodGet, FilerConfPath, url.Values{"metadata": {"true"}}, nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return nil
	}
	if status != http.StatusOK {
		return fmt.Errorf("seaweed: read filer.conf metadata: status %d", status)
	}
	var entry struct {
		Chunks []json.RawMessage `json:"chunks"`
	}
	if err := json.Unmarshal(data, &entry); err != nil {
		return fmt.Errorf("seaweed: parse filer.conf metadata: %w", err)
	}
	if len(entry.Chunks) == 0 {
		return nil
	}
	data, status, err = c.filer(ctx, http.MethodGet, FilerConfPath, nil, nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("seaweed: read filer.conf for migration: status %d", status)
	}
	if !json.Valid(data) {
		return errors.New("seaweed: cannot migrate filer.conf: invalid JSON")
	}
	return c.writeConfLocked(ctx, data)
}

func (c *Client) writeConfLocked(ctx context.Context, data []byte) error {
	_, status, err := c.filer(ctx, http.MethodPut, FilerConfPath, url.Values{"saveInside": {"true"}}, data)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("seaweed: write filer.conf: status %d", status)
	}
	return nil
}

func (c *Client) confLocked(ctx context.Context) (FilerConf, error) {
	var cfg FilerConf
	data, status, err := c.filer(ctx, http.MethodGet, FilerConfPath, nil, nil)
	if err != nil {
		return cfg, err
	}
	switch {
	case status == http.StatusNotFound:
		return cfg, nil
	case status < 200 || status >= 300:
		return cfg, fmt.Errorf("seaweed: read filer.conf: status %d", status)
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("seaweed: parse filer.conf: %w", err)
	}
	return cfg, nil
}

// CollectionSizes reads every collection's footprint from the master's
// volume listing. Volumes are deduped by id: replicas appear once per node
// and quota charges logical bytes, not fleet disk. The empty-named default
// collection is skipped: buckets map 1:1 to collections named after them.
func (c *Client) CollectionSizes(ctx context.Context) (map[string]CollectionStat, error) {
	data, status, err := c.master(ctx, http.MethodGet, "/vol/status", nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("seaweed: volume status: status %d", status)
	}
	var vs volStatus
	if err := json.Unmarshal(data, &vs); err != nil {
		return nil, fmt.Errorf("seaweed: parse volume status: %w", err)
	}
	return collectionStats(vs), nil
}

// VolumeReport reads the master's volume listing once for both the
// per-collection footprint (CollectionSizes) and the replica accounting
// against the recorded replication code (VolumeHealth).
func (c *Client) VolumeReport(ctx context.Context, replication string) (map[string]CollectionStat, VolumeHealth, error) {
	desired, err := parseReplication(replication)
	if err != nil {
		return nil, VolumeHealth{}, err
	}
	data, status, err := c.master(ctx, http.MethodGet, "/vol/status", nil)
	if err != nil {
		return nil, VolumeHealth{}, err
	}
	if status < 200 || status >= 300 {
		return nil, VolumeHealth{}, fmt.Errorf("seaweed: volume status: status %d", status)
	}
	var vs volStatus
	if err := json.Unmarshal(data, &vs); err != nil {
		return nil, VolumeHealth{}, fmt.Errorf("seaweed: parse volume status: %w", err)
	}
	return collectionStats(vs), volumeHealth(vs, desired), nil
}

// VolumeSizesByNode reads each volume server's on-disk data footprint from
// the master's volume listing: bytes per server URL ("podIP:port"),
// deliberately NOT deduped by volume id. This is physical disk per node
// (a replica costs its node real bytes), the storage sampler's node
// category number; CollectionSizes stays the logical quota number. The
// empty default collection counts here: it is disk all the same.
func (c *Client) VolumeSizesByNode(ctx context.Context) (map[string]int64, error) {
	data, status, err := c.master(ctx, http.MethodGet, "/vol/status", nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("seaweed: volume status: status %d", status)
	}
	var vs volStatus
	if err := json.Unmarshal(data, &vs); err != nil {
		return nil, fmt.Errorf("seaweed: parse volume status: %w", err)
	}

	sizes := map[string]int64{}
	for _, dc := range vs.Volumes.DataCenters {
		for _, rack := range dc {
			for nodeURL, node := range rack {
				for _, vol := range node {
					sizes[nodeURL] += vol.Size
				}
			}
		}
	}
	return sizes, nil
}

// WritableVolumeSizes reads the sizes of every volume server's writable
// volumes from the master's volume listing, keyed by server URL: the room
// they may still grow into counts against the server's free disk when it
// derives its slots.
func (c *Client) WritableVolumeSizes(ctx context.Context) (map[string][]int64, error) {
	data, status, err := c.master(ctx, http.MethodGet, "/vol/status", nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("seaweed: volume status: status %d", status)
	}
	var vs volStatus
	if err := json.Unmarshal(data, &vs); err != nil {
		return nil, fmt.Errorf("seaweed: parse volume status: %w", err)
	}
	sizes := map[string][]int64{}
	for _, dc := range vs.Volumes.DataCenters {
		for _, rack := range dc {
			for nodeURL, node := range rack {
				for _, vol := range node {
					if !vol.ReadOnly {
						sizes[nodeURL] = append(sizes[nodeURL], vol.Size)
					}
				}
			}
		}
	}
	return sizes, nil
}

// ClusterStatus reads the master cluster view: leadership and the peer
// list, the probe's raft-health input.
func (c *Client) ClusterStatus(ctx context.Context) (leader string, peers []string, err error) {
	data, status, err := c.master(ctx, http.MethodGet, "/cluster/status", nil)
	if err != nil {
		return "", nil, err
	}
	if status < 200 || status >= 300 {
		return "", nil, fmt.Errorf("seaweed: cluster status: status %d", status)
	}
	var cs clusterStatus
	if err := json.Unmarshal(data, &cs); err != nil {
		return "", nil, fmt.Errorf("seaweed: parse cluster status: %w", err)
	}
	return cs.Leader, cs.Peers, nil
}

// Slots reads the master's directory topology: every connected volume
// server (a server counts from the moment it announces, volumes or not)
// with the slots it offers and holds.
func (c *Client) Slots(ctx context.Context) (SlotReport, error) {
	data, status, err := c.master(ctx, http.MethodGet, "/dir/status", nil)
	if err != nil {
		return SlotReport{}, err
	}
	if status < 200 || status >= 300 {
		return SlotReport{}, fmt.Errorf("seaweed: dir status: status %d", status)
	}
	var ds dirStatus
	if err := json.Unmarshal(data, &ds); err != nil {
		return SlotReport{}, fmt.Errorf("seaweed: parse dir status: %w", err)
	}
	return slotReport(ds), nil
}

// FilerAlive reports whether the filer answers its HTTP API.
func (c *Client) FilerAlive(ctx context.Context) bool {
	// Listing the root touches the metadata store: a filer whose database
	// is unreachable answers 5xx here, which is the difference between a
	// filer that is up and one that can serve.
	_, status, err := c.filer(ctx, http.MethodGet, "/", url.Values{"limit": {"1"}}, nil)
	return err == nil && status >= 200 && status < 400
}

// VolumeHealth reads the master's volume listing for replica accounting
// against the recorded replication code.
func (c *Client) VolumeHealth(ctx context.Context, replication string) (VolumeHealth, error) {
	desired, err := parseReplication(replication)
	if err != nil {
		return VolumeHealth{}, err
	}
	data, status, err := c.master(ctx, http.MethodGet, "/vol/status", nil)
	if err != nil {
		return VolumeHealth{}, err
	}
	if status < 200 || status >= 300 {
		return VolumeHealth{}, fmt.Errorf("seaweed: volume status: status %d", status)
	}
	var vs volStatus
	if err := json.Unmarshal(data, &vs); err != nil {
		return VolumeHealth{}, fmt.Errorf("seaweed: parse volume status: %w", err)
	}
	return volumeHealth(vs, desired), nil
}

// S3Ready is the authenticated readiness of the gateway: the platform
// identity can list buckets (auth, the credential store and the filer
// behind it all work) and an anonymous request is refused (auth is on: an
// identity list that went empty would serve every bucket to anyone).
// Before the platform keypair is loaded it falls back to S3Alive plus the
// anonymous check, which is all that can be known then.
func (c *Client) S3Ready(ctx context.Context) (bool, string) {
	ctx, cancel := context.WithTimeout(ctx, httpTimeout)
	defer cancel()
	_, status, err := c.doer.ServiceProxyDo(ctx, http.MethodGet, c.namespace, S3Service, S3Port, "/", nil, nil)
	switch {
	case err != nil:
		return false, "the S3 gateway does not answer: " + err.Error()
	case status == http.StatusOK:
		return false, "the S3 gateway serves anonymous requests"
	case status < 400 || status >= 500:
		return false, fmt.Sprintf("the S3 gateway answered %d to an anonymous request", status)
	}
	client, err := c.s3(ctx)
	if errors.Is(err, ErrNoPlatformCredentials) {
		return true, ""
	}
	if err != nil {
		return false, err.Error()
	}
	if _, err := client.ListBuckets(ctx); err != nil {
		c.doer.ForgetServiceAddress(c.namespace, S3Service, S3Port)
		return false, "the platform identity cannot list buckets: " + err.Error()
	}
	return true, ""
}

// EnsureReplicationPath sets the bucket path's replication in filer.conf
// so new volumes are created with it, and reports whether the document
// changed. Idempotent: a matching entry is left alone.
func (c *Client) EnsureReplicationPath(ctx context.Context, replication string) (bool, error) {
	changed := false
	err := c.UpdateConf(ctx, func(conf *FilerConf) bool {
		entry := conf.Find(BucketsPrefix)
		switch {
		case entry == nil:
			conf.Locations = append(conf.Locations, PathConf{LocationPrefix: BucketsPrefix, Replication: replication})
		case entry.Replication == replication:
			return false
		default:
			entry.Replication = replication
		}
		changed = true
		return true
	})
	return changed, err
}

// ConfigureVolumeReplication moves every existing volume on another
// placement to the replication code; the master's maintenance loop then
// creates the missing copies (volume.fix.replication -apply, one per
// volume per pass). The command needs the shell's maintenance lock, skips
// volumes already on the code, and stops at the first volume server that
// refuses, so a partial move is left for the next call. Errors the shell
// prints are surfaced: it exits zero regardless.
func (c *Client) ConfigureVolumeReplication(ctx context.Context, replication string) error {
	out, err := c.shell(ctx,
		"lock",
		fmt.Sprintf("volume.configure.replication -replication=%s -collectionPattern=*", replication),
		"unlock")
	if err != nil {
		return err
	}
	return shellError("volume.configure.replication", out)
}

// shellError reads a `weed shell` transcript for the "error:" lines a
// failed command leaves behind.
func shellError(command, out string) error {
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "error:") {
			return fmt.Errorf("seaweed: %s: %s", command, line)
		}
	}
	return nil
}

// S3Alive reports whether the S3 gateway answers; an anonymous request is
// denied (403), which is exactly an alive, authenticating gateway.
func (c *Client) S3Alive(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, httpTimeout)
	defer cancel()
	_, status, err := c.doer.ServiceProxyDo(ctx, http.MethodGet, c.namespace, S3Service, S3Port, "/", nil, nil)
	return err == nil && status >= 200 && status < 500
}

// uploadEntry is one multipart upload as the filer lists it under
// /buckets/<bucket>/.uploads/: the directory name is the upload id, the
// creation time is when the upload was initiated, and the object key
// rides in an extended attribute. The S3 listing on the pin carries no
// initiation time (measured), which is why the filer is asked.
type uploadEntry struct {
	FullPath string            `json:"FullPath"`
	Crtime   time.Time         `json:"Crtime"`
	Extended map[string]string `json:"Extended"`
}

type uploadListing struct {
	Entries               []uploadEntry `json:"Entries"`
	LastFileName          string        `json:"LastFileName"`
	ShouldDisplayLoadMore bool          `json:"ShouldDisplayLoadMore"`
}

// staleUpload is one upload to abort: its id and the object key it was
// started for.
type staleUpload struct {
	ID  string
	Key string
}

// staleUploads picks the entries initiated before cutoff, decoding the
// key the S3 abort needs; entries without one are skipped (nothing to
// abort by S3 means, the filer has no upload there).
func staleUploads(entries []uploadEntry, cutoff time.Time) []staleUpload {
	var stale []staleUpload
	for _, entry := range entries {
		if entry.Crtime.IsZero() || !entry.Crtime.Before(cutoff) {
			continue
		}
		key, err := base64.StdEncoding.DecodeString(entry.Extended["key"])
		if err != nil || len(key) == 0 {
			continue
		}
		stale = append(stale, staleUpload{ID: path.Base(entry.FullPath), Key: string(key)})
	}
	return stale
}

// AbortStaleUploads aborts the bucket's multipart uploads initiated more
// than olderThan ago and returns how many it removed. Parts of an upload
// a browser never completed would otherwise count against the quota
// forever. Ages come from the filer's listing of the upload directories;
// the abort goes through S3 as the platform identity, so the bucket's own
// identity is not involved.
func (c *Client) AbortStaleUploads(ctx context.Context, bucket string, olderThan time.Duration) (int, error) {
	client, err := c.s3(ctx)
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().Add(-olderThan)
	var stale []staleUpload
	last := ""
	for {
		query := url.Values{"limit": {"1000"}}
		if last != "" {
			query.Set("lastFileName", last)
		}
		data, status, err := c.filer(ctx, http.MethodGet, BucketsPrefix+bucket+"/.uploads/", query, nil)
		if err != nil {
			return 0, fmt.Errorf("seaweed: list uploads of %s: %w", bucket, err)
		}
		if status == http.StatusNotFound {
			return 0, nil // no upload was ever started
		}
		if status < 200 || status >= 300 {
			return 0, fmt.Errorf("seaweed: list uploads of %s: status %d", bucket, status)
		}
		var listing uploadListing
		if err := json.Unmarshal(data, &listing); err != nil {
			return 0, fmt.Errorf("seaweed: parse uploads of %s: %w", bucket, err)
		}
		stale = append(stale, staleUploads(listing.Entries, cutoff)...)
		if !listing.ShouldDisplayLoadMore || listing.LastFileName == "" || listing.LastFileName == last {
			break
		}
		last = listing.LastFileName
	}
	core := &minio.Core{Client: client}
	aborted := 0
	for _, upload := range stale {
		if err := core.AbortMultipartUpload(ctx, bucket, upload.Key, upload.ID); err != nil {
			if absent(err) || minio.ToErrorResponse(err).Code == "NoSuchUpload" {
				continue
			}
			if minio.ToErrorResponse(err).Code == "" {
				c.doer.ForgetServiceAddress(c.namespace, S3Service, S3Port)
			}
			return aborted, fmt.Errorf("seaweed: abort upload %s of %s: %w", upload.ID, bucket, err)
		}
		aborted++
	}
	return aborted, nil
}
