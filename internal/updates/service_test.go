package updates

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Hinkolas/skali/internal/clusterstate"
	"github.com/Hinkolas/skali/internal/installer"
	"github.com/Hinkolas/skali/internal/journal"
	"github.com/Hinkolas/skali/internal/layout"
	"github.com/Hinkolas/skali/internal/store"
	"github.com/Hinkolas/skali/internal/testdb"
)

type staticFeed struct {
	release  *Release
	err      error
	calls    int
	checkErr error
}

func (f *staticFeed) CheckTarget(context.Context, string) error { return f.checkErr }

func (f *staticFeed) Latest(context.Context, Channel) (*Release, error) {
	f.calls++
	return f.release, f.err
}

func TestServiceScansAndPersistsSettings(t *testing.T) {
	st := store.NewStore(testdb.New(t))
	ctx := context.Background()
	feed := &staticFeed{release: &Release{
		Version: "v0.2.0", PublishedAt: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), URL: "u", K3s: "v1.36.3+k3s1",
	}}
	svc := &Service{Store: st, Feed: feed, Version: "v0.1.0"}

	status, err := svc.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, ChannelStable, status.Channel)
	require.False(t, status.AutoUpdate)
	require.Nil(t, status.Latest)
	require.False(t, status.Managed)
	require.Contains(t, status.Reason, "skali cluster upgrade")

	status, err = svc.Scan(ctx)
	require.NoError(t, err)
	require.NotNil(t, status.LastCheckedAt)
	require.Equal(t, "v0.2.0", status.Latest.Version)
	require.Equal(t, "v1.36.3+k3s1", status.Latest.K3s)
	require.True(t, status.UpdateAvailable)
	require.Empty(t, status.LastError)

	// A feed failure is recorded with its kind, and the last release stays
	// visible; an untyped error still lands as a classified one.
	feed.err = &FeedError{Kind: FeedOffline, Detail: "dial tcp: no route to host"}
	status, err = svc.Scan(ctx)
	require.NoError(t, err)
	require.Equal(t, FeedOffline, status.LastErrorKind)
	require.Equal(t, "update servers unreachable: dial tcp: no route to host", status.LastError)
	require.Equal(t, "v0.2.0", status.Latest.Version)
	require.True(t, status.UpdateAvailable, "a known release stays visible while the feed is down")
	feed.err = errors.New("garbage")
	status, err = svc.Scan(ctx)
	require.NoError(t, err)
	require.Equal(t, FeedInvalid, status.LastErrorKind)
	feed.err = nil
	status, err = svc.Scan(ctx)
	require.NoError(t, err)
	require.Empty(t, status.LastError)
	require.Empty(t, status.LastErrorKind, "a successful scan clears the failure")

	// A channel change rescans; auto-update persists.
	calls := feed.calls
	status, err = svc.UpdateSettings(ctx, ChannelBeta, true)
	require.NoError(t, err)
	require.Equal(t, ChannelBeta, status.Channel)
	require.True(t, status.AutoUpdate)
	require.Equal(t, calls+1, feed.calls)
	_, err = svc.UpdateSettings(ctx, Channel("nightly"), true)
	require.Error(t, err)

	// A dev build never reports an update as available, and a release
	// that is not newer is not one either.
	dev := &Service{Store: st, Feed: feed, Version: "v0.0.0-dev"}
	status, err = dev.Status(ctx)
	require.NoError(t, err)
	require.False(t, status.UpdateAvailable)
	current := &Service{Store: st, Feed: feed, Version: "v0.2.0"}
	status, err = current.Status(ctx)
	require.NoError(t, err)
	require.False(t, status.UpdateAvailable)

	// Apply on an unmanaged installation is blocked, not an internal error.
	_, err = svc.Apply(ctx, "v0.2.0", "")
	var blocked *BlockedError
	require.ErrorAs(t, err, &blocked)
	_, err = svc.Apply(ctx, "v0.0.1", "")
	require.ErrorIs(t, err, ErrNotNewer)

	disabled := &Service{Store: st, Version: "v0.1.0"}
	_, err = disabled.Scan(ctx)
	require.ErrorIs(t, err, ErrScanDisabled)
}

// The daily rule relaxes to hourly while the feed is failing: an outage of
// the update servers is noticed within the hour of their return, and a
// healthy scan goes back to the daily cadence.
func TestServiceRetriesFailedScansHourly(t *testing.T) {
	st := store.NewStore(testdb.New(t))
	ctx := context.Background()
	feed := &staticFeed{err: &FeedError{Kind: FeedOffline, Detail: "dial tcp: i/o timeout"}}
	svc := &Service{Store: st, Feed: feed, Version: "v0.1.0"}

	svc.tick(ctx)
	require.Equal(t, 1, feed.calls, "first tick scans")
	svc.tick(ctx)
	require.Equal(t, 1, feed.calls, "a failure just recorded is not retried within the hour")

	// Ninety minutes later the failed scan is due again, though the daily
	// interval has not passed.
	_, err := st.Pool.Exec(ctx, "UPDATE update_settings SET last_checked_at = now() - interval '90 minutes'")
	require.NoError(t, err)
	svc.tick(ctx)
	require.Equal(t, 2, feed.calls, "a failed scan retries hourly")

	// Once the feed answers, the same age is no longer due.
	feed.err, feed.release = nil, &Release{Version: "v0.2.0", PublishedAt: time.Now()}
	_, err = st.Pool.Exec(ctx, "UPDATE update_settings SET last_checked_at = now() - interval '90 minutes'")
	require.NoError(t, err)
	svc.tick(ctx)
	require.Equal(t, 3, feed.calls)
	status, err := svc.Status(ctx)
	require.NoError(t, err)
	require.Empty(t, status.LastErrorKind)
	_, err = st.Pool.Exec(ctx, "UPDATE update_settings SET last_checked_at = now() - interval '90 minutes'")
	require.NoError(t, err)
	svc.tick(ctx)
	require.Equal(t, 3, feed.calls, "a healthy scan waits for the daily interval")
}

// managedCluster bootstraps a one-server reconciled cluster state in a fake
// clientset, converged at v0.1.0 with the platform enabled.
func managedCluster(t *testing.T, now time.Time) *Cluster {
	t.Helper()
	client := fake.NewSimpleClientset()
	cs := &clusterstate.Store{Client: client, Now: func() time.Time { return now }}
	state, err := clusterstate.NewSeedState("test", clusterstate.Node{
		ID: "seed", InstallationID: "install", Name: "seed", Role: layout.RoleServer,
		Capabilities: append([]string(nil), layout.Capabilities...),
		K3sVersion:   installer.K3sVersion, AgentVersion: "v0.1.0",
	}, now)
	require.NoError(t, err)
	_, err = state.EditCandidate(now, func(_ map[string]clusterstate.RevisionNode, platform *clusterstate.PlatformState) error {
		platform.Enabled = true
		platform.RegistryNode = "seed"
		platform.Version = "v0.1.0"
		return nil
	})
	require.NoError(t, err)
	state.ConvergedRevision = state.CandidateRevision
	state.Platform = state.Revisions[state.ConvergedRevision].Platform
	node := state.Nodes["seed"]
	node.LastSeen = now
	state.Nodes["seed"] = node
	_, err = cs.Bootstrap(context.Background(), state)
	require.NoError(t, err)
	_, err = cs.Update(context.Background(), func(s *clusterstate.State) error {
		s.Updates.Coordinators = map[string]clusterstate.CoordinatorReport{"seed": {Version: "v0.1.0", LastSeen: now}}
		return nil
	})
	require.NoError(t, err)
	return &Cluster{Client: client, now: func() time.Time { return now }}
}

func TestServiceAppliesThroughClusterState(t *testing.T) {
	st := store.NewStore(testdb.New(t))
	ctx := context.Background()
	now := time.Now().UTC()
	feed := &staticFeed{release: &Release{Version: "v0.2.0", PublishedAt: now}}
	svc := &Service{Store: st, Feed: feed, Cluster: managedCluster(t, now), Version: "v0.1.0",
		now: func() time.Time { return now }}

	status, err := svc.Scan(ctx)
	require.NoError(t, err)
	require.True(t, status.Managed)
	require.True(t, status.Manageable, status.Reason)
	require.Len(t, status.Nodes, 1)
	require.Equal(t, "v0.1.0", status.Installed.PlatformVersion)
	require.Equal(t, "https://github.com/Hinkolas/skali/releases/tag/v0.1.0", status.Installed.URL, "the release page rides with the installed version")
	require.Nil(t, status.Operation)

	// In-flight work blocks the roll.
	journalSvc := journal.NewService(st, uuid.NewString())
	run, err := journalSvc.CreateRun(ctx, journal.RunInput{Kind: "deployment", Actor: "test"})
	require.NoError(t, err)
	require.NoError(t, journalSvc.StartRun(ctx, run.ID))
	_, err = svc.Apply(ctx, "v0.2.0", "")
	require.ErrorIs(t, err, ErrBusy)
	require.NoError(t, journalSvc.FinishRun(ctx, run.ID, journal.RunSucceeded))

	require.NotNil(t, status.Summary.Approval)
	status, err = svc.Apply(ctx, "v0.2.0", status.Summary.Approval.Token)
	require.NoError(t, err)
	require.NotNil(t, status.Operation)
	require.Equal(t, "v0.2.0", status.Operation.TargetVersion)
	require.Equal(t, "v0.1.0", status.Operation.FromVersion)
	require.Equal(t, clusterstate.OperationPending, status.Operation.Phase)
	require.Len(t, status.Operation.Steps, 1)
	require.Equal(t, "seed", status.Operation.Steps[0].Node)
	require.Equal(t, clusterstate.NodeActionUpgrade, status.Operation.Steps[0].Action)
	require.False(t, status.Manageable)

	_, err = svc.Apply(ctx, "v0.3.0", "")
	require.ErrorIs(t, err, clusterstate.ErrOperationActive)
	_, err = svc.Resume(ctx, "")
	require.ErrorIs(t, err, clusterstate.ErrOperationActive, "only a failed operation resumes")

	// The loop applies on its own when asked to, and stays quiet otherwise.
	// Both clocks agree so aggregate freshness uses the same observation time.
	autoFeed := &staticFeed{release: &Release{Version: "v0.3.0", PublishedAt: now}}
	auto := &Service{Store: st, Feed: autoFeed,
		Cluster: managedCluster(t, now), Version: "v0.1.0"}
	_, err = auto.UpdateSettings(ctx, ChannelStable, true)
	require.NoError(t, err)
	// UpdateSettings kept the channel, so it did not rescan; a tiny interval
	// makes the loop's next tick due immediately.
	auto.ScanInterval = time.Nanosecond
	auto.tick(ctx)
	status, err = auto.Status(ctx)
	require.NoError(t, err)
	require.Nil(t, status.Operation)
	require.True(t, status.AutoUpdate)
	require.Equal(t, "update", status.Summary.Action)
	require.NotNil(t, status.Summary.Approval)
	require.Contains(t, status.Summary.Approval.Detail, "pause")
	_, err = auto.Apply(ctx, "v0.3.0", "")
	require.ErrorContains(t, err, "explicitly approve")
	_, err = auto.Apply(ctx, "v0.4.0", status.Summary.Approval.Token)
	require.ErrorContains(t, err, "explicitly approve")

	// An S3 installation continues to take ordinary updates automatically.
	cs := clusterstate.Store{Client: auto.Cluster.Client}
	_, err = cs.Update(ctx, func(s *clusterstate.State) error {
		rev, err := s.EditCandidate(now, func(_ map[string]clusterstate.RevisionNode, p *clusterstate.PlatformState) error {
			p.RegistryBackend, p.RegistryNode = layout.RegistryS3, ""
			return nil
		})
		if err != nil {
			return err
		}
		s.ConvergedRevision, s.Platform = rev.ID, rev.Platform
		return nil
	})
	require.NoError(t, err)
	// The listing still advertises this release, but it was withdrawn
	// before the automatic update could start. Cached and pinned requests
	// must pass the same check, even when the lookup fails.
	autoFeed.checkErr = errors.New("release withdrawn")
	auto.tick(ctx)
	status, err = auto.Status(ctx)
	require.NoError(t, err)
	require.Nil(t, status.Summary.Approval)
	require.Equal(t, "update", status.Summary.Action)
	require.Nil(t, status.Operation)
	_, err = auto.Apply(ctx, status.Latest.Version, "")
	var blocked *BlockedError
	require.ErrorAs(t, err, &blocked)
	require.ErrorContains(t, err, "withdrawn")
	autoFeed.checkErr = errors.New("cannot verify release")
	_, err = auto.Apply(ctx, "v0.4.0", "")
	require.ErrorContains(t, err, "cannot verify release")
	autoFeed.checkErr = nil
	auto.tick(ctx)
	status, err = auto.Status(ctx)
	require.NoError(t, err)
	require.Nil(t, status.Summary.Approval)
	require.NotNil(t, status.Operation)
	require.Equal(t, "v0.3.0", status.Operation.TargetVersion)
}

func TestServiceFinishesPlatformAheadWithoutFeedAndDoesNotRepairAutomatically(t *testing.T) {
	st := store.NewStore(testdb.New(t))
	now := time.Now()
	svc := &Service{Store: st, Cluster: managedCluster(t, now), Version: "v0.2.0", now: func() time.Time { return now }}
	ctx := context.Background()
	status, err := svc.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, "finish", status.Summary.Action)
	require.Equal(t, "v0.2.0", status.Summary.TargetVersion)
	require.Equal(t, "v0.1.0", status.Summary.ConvergedVersion)
	require.Nil(t, status.Latest)
	require.True(t, status.UpdateAvailable)
	// Automatic updates never interpret an out-of-band platform upgrade as consent.
	svc.Feed = &staticFeed{release: &Release{Version: "v0.3.0", PublishedAt: now}, checkErr: errors.New("withdrawn")}
	_, err = svc.UpdateSettings(ctx, ChannelStable, true)
	require.NoError(t, err)
	svc.tick(ctx)
	status, err = svc.Status(ctx)
	require.NoError(t, err)
	require.Nil(t, status.Operation)
	require.Equal(t, "finish", status.Summary.Action)
	require.NotNil(t, status.Summary.Approval)
	status, err = svc.Apply(ctx, "v0.2.0", status.Summary.Approval.Token)
	require.NoError(t, err)
	require.Equal(t, "updating", status.Summary.State)
	require.Equal(t, "v0.1.0", status.Summary.ConvergedVersion)
	require.Equal(t, "v0.2.0", status.Operation.TargetVersion)
}

// The Studio's update indicator is memoized: writers on the service drop
// the memo so a user's own action shows at once, while a change that
// reaches the settings row from elsewhere waits for the TTL.
func TestUpdateHintMemoizesUntilWritersOrTTL(t *testing.T) {
	st := store.NewStore(testdb.New(t))
	ctx := context.Background()
	now := time.Now().UTC()
	svc := &Service{Store: st, Feed: &staticFeed{release: &Release{Version: "v0.2.0", PublishedAt: now}},
		Version: "v0.1.0", now: func() time.Time { return now }}

	hint, err := svc.UpdateHint(ctx)
	require.NoError(t, err)
	require.Nil(t, hint, "nothing scanned yet")

	_, err = svc.Scan(ctx)
	require.NoError(t, err)
	hint, err = svc.UpdateHint(ctx)
	require.NoError(t, err)
	require.NotNil(t, hint)
	require.Equal(t, "v0.2.0", hint.Version, "a writer on the service drops the memo")

	newer := "v0.3.0"
	_, err = st.RecordUpdateScan(ctx, store.RecordUpdateScanParams{LatestVersion: &newer, LatestPublishedAt: &now})
	require.NoError(t, err)
	hint, err = svc.UpdateHint(ctx)
	require.NoError(t, err)
	require.Equal(t, "v0.2.0", hint.Version, "a change from outside the service waits for the TTL")

	now = now.Add(hintTTL + time.Second)
	hint, err = svc.UpdateHint(ctx)
	require.NoError(t, err)
	require.Equal(t, "v0.3.0", hint.Version)
}

func TestRetryOfUnapprovedLegacyRequest(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	svc := &Service{Store: store.NewStore(testdb.New(t)), Cluster: managedCluster(t, now), Version: "v0.1.0", now: func() time.Time { return now }}
	cs := clusterstate.Store{Client: svc.Cluster.Client}
	const target = "v0.1.5"
	initial := clusterstate.RegistryApprovalToken(target, "")
	s, err := cs.Update(ctx, func(s *clusterstate.State) error {
		if _, err := clusterstate.RequestRelease(s, target, initial, now); err != nil {
			return err
		}
		s.MigrationApproval = "" // Older request without a recorded decision.
		op := s.Operations[s.CurrentOperation]
		op.AwaitingRegistryApproval = true
		s.Operations[op.ID] = op
		return clusterstate.FailOperation(s, "approval required", now)
	})
	require.NoError(t, err)
	status, err := svc.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, "retry", status.Summary.Action)
	require.NotNil(t, status.Summary.Approval)
	require.True(t, status.Summary.Approval.Waiting)
	token := status.Summary.Approval.Token
	svc.Feed = &staticFeed{checkErr: errors.New("withdrawn")}
	require.Contains(t, token, s.CurrentOperation)
	for _, stale := range []string{"", initial} {
		_, err := svc.Resume(ctx, stale)
		require.ErrorContains(t, err, "explicitly approve")
	}
	status, err = svc.Resume(ctx, token)
	require.NoError(t, err)
	require.Equal(t, s.CurrentOperation, status.Operation.ID)
	require.Nil(t, status.Summary.Approval)
	_, err = cs.Update(ctx, func(s *clusterstate.State) error {
		return clusterstate.FailOperation(s, "temporary outage", now)
	})
	require.NoError(t, err)
	status, err = svc.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, "retry", status.Summary.Action)
	require.Nil(t, status.Summary.Approval)
	_, err = svc.Resume(ctx, "")
	require.NoError(t, err)
}
