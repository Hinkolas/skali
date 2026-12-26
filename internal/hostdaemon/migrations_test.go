package hostdaemon

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Hinkolas/skali/internal/clusterstate"
	"github.com/Hinkolas/skali/internal/installer"
	"github.com/Hinkolas/skali/internal/layout"
	"github.com/Hinkolas/skali/internal/version"
)

func migrationStore(t *testing.T) (*clusterstate.Store, *clusterstate.State) {
	t.Helper()
	now := time.Now()
	previous := version.Version
	version.Version = "v0.4.0"
	t.Cleanup(func() { version.Version = previous })
	state, err := clusterstate.NewSeedState("test", clusterstate.Node{
		ID: "cp", Name: "cp", InstallationID: "install", Role: "server", Capabilities: layout.Capabilities,
		LastSeen: now, AgentVersion: version.Version, K3sVersion: installer.K3sVersion,
	}, now)
	require.NoError(t, err)
	_, err = state.EditCandidate(now, func(_ map[string]clusterstate.RevisionNode, p *clusterstate.PlatformState) error {
		p.Enabled, p.Version, p.RegistryNode = true, "v0.1.0", "cp"
		return nil
	})
	require.NoError(t, err)
	state.ConvergedRevision = state.CandidateRevision
	state.Updates.Coordinators = map[string]clusterstate.CoordinatorReport{"cp": {LastSeen: now, Version: version.Version}}
	op, err := clusterstate.RequestRelease(state, version.Version, clusterstate.RegistryApprovalToken(version.Version, ""), now)
	require.NoError(t, err)
	require.NoError(t, clusterstate.StartNodeAction(state, "cp", "update", now))
	require.NoError(t, clusterstate.CompleteNodeAction(state, "cp", "update", true, "", now))
	require.NoError(t, clusterstate.MarkTopologyActivated(state, now))
	require.NoError(t, clusterstate.StartPlatform(state, op.ID, now))
	store := &clusterstate.Store{Client: fake.NewSimpleClientset()}
	_, err = store.Bootstrap(t.Context(), state)
	require.NoError(t, err)
	return store, state
}

func TestMigrationPlanSkipsFutureAndAppliedVersions(t *testing.T) {
	noop := func(context.Context, migrationContext) error { return nil }
	def := func(id, v string) platformMigration {
		return platformMigration{ID: id, Title: id, Introduced: v, Required: func(*clusterstate.State) bool { return true },
			Preflight: noop, Run: noop, Verify: noop, Cleanup: noop}
	}
	catalog := []platformMigration{def("done", "v0.1.0"), def("a", "v0.2.0"), def("b", "v0.3.0"), def("future", "v0.5.0")}
	state := &clusterstate.State{ReleaseWork: clusterstate.ReleaseWork{Applied: map[string]string{"done": "v0.1.0"}}}
	plan, err := migrationPlan(state, "v0.4.0", catalog)
	require.NoError(t, err)
	var got []string
	for _, task := range plan {
		got = append(got, task.ID+"-"+task.Action)
	}
	require.Equal(t, []string{"a-preflight", "b-preflight", "a-run", "a-verify", "b-run", "b-verify", "a-cleanup", "b-cleanup"}, got)
	_, err = migrationPlan(state, "v0.4.0", append(catalog, catalog[3]))
	require.Error(t, err)
}

func TestMigrationResumesFrozenPlanAndDefersCleanup(t *testing.T) {
	ctx := t.Context()
	store, state := migrationStore(t)
	id := state.CurrentOperation
	var calls []string
	failAt := "run"
	hook := func(name string) migrationHandler {
		return func(ctx context.Context, m migrationContext) error {
			require.Equal(t, id, m.OperationID)
			s, err := m.Store.Load(ctx)
			require.NoError(t, err)
			require.Contains(t, s.Operations[id].Activity, "Example")
			calls = append(calls, name)
			if name == failAt {
				return errors.New("interrupted")
			}
			return nil
		}
	}
	catalog := []platformMigration{{ID: "move", Title: "Example", Introduced: "v0.2.0", Required: func(*clusterstate.State) bool { return len(calls) == 0 },
		Preflight: hook("check"), Prepare: hook("prepare"), Run: hook("run"), Verify: hook("verify"), Cleanup: hook("cleanup")}}
	run := func() error {
		// A new leader loads the persisted state each time.
		current, err := store.Load(ctx)
		require.NoError(t, err)
		return (&CoordinatorDaemon{}).runMigrations(ctx, store, current, catalog)
	}
	retry := func(phase string) {
		failed, err := store.Update(ctx, func(s *clusterstate.State) error { return clusterstate.FailOperation(s, "interrupted", time.Now()) })
		require.NoError(t, err)
		require.Equal(t, phase, failed.Operations[id].FailedPhase)
		require.NoError(t, (&CoordinatorDaemon{}).reconcile(ctx, store))
		current, err := store.Load(ctx)
		require.NoError(t, err)
		require.Equal(t, clusterstate.OperationFailed, current.Operations[id].Phase)
		_, err = store.Update(ctx, func(s *clusterstate.State) error {
			op, err := clusterstate.ResumeRelease(s, "", time.Now())
			require.Equal(t, phase, op.Phase)
			return err
		})
		require.NoError(t, err)
	}
	require.ErrorContains(t, run(), "interrupted")
	_, err := store.Update(ctx, func(s *clusterstate.State) error { return clusterstate.AdvancePlatform(s, true, "", time.Now()) })
	require.ErrorContains(t, err, "incomplete")
	retry(clusterstate.OperationPlatform)
	failAt = "cleanup"
	require.NoError(t, run())
	require.Equal(t, []string{"check", "prepare", "run", "run", "verify"}, calls)
	_, err = store.Update(ctx, func(s *clusterstate.State) error { return clusterstate.AdvancePlatform(s, true, "", time.Now()) })
	require.NoError(t, err)
	require.ErrorContains(t, run(), "interrupted")
	_, err = store.Update(ctx, func(s *clusterstate.State) error { return clusterstate.CompleteOperation(s, time.Now()) })
	require.ErrorContains(t, err, "incomplete")
	retry(clusterstate.OperationVerifying)
	failAt = ""
	require.NoError(t, run())
	require.NoError(t, run())
	final, err := store.Update(ctx, func(s *clusterstate.State) error { return clusterstate.CompleteOperation(s, time.Now()) })
	require.NoError(t, err)
	require.Equal(t, version.Version, final.ReleaseWork.Applied["move"])
	require.Equal(t, []string{"check", "prepare", "run", "run", "verify", "cleanup", "cleanup"}, calls)
}

func TestMigrationWaitsForUpdatedControllerAndFencesStaleAttempts(t *testing.T) {
	ctx := t.Context()
	store, state := migrationStore(t)
	id := state.CurrentOperation
	daemon := &CoordinatorDaemon{}
	calls := 0
	step := func(ctx context.Context, m migrationContext) error {
		calls++
		_, err := m.Store.Update(ctx, func(s *clusterstate.State) error {
			s.ReleaseWork.Attempt = "successor"
			return nil
		})
		return err
	}
	catalog := []platformMigration{{ID: "move", Title: "Move data", Introduced: "v0.2.0", Required: func(*clusterstate.State) bool { return true }, Run: step, Verify: step}}
	report := state.Updates.Coordinators["cp"]
	_, err := store.Update(ctx, func(s *clusterstate.State) error {
		s.Updates.Coordinators["cp"] = clusterstate.CoordinatorReport{}
		return nil
	})
	require.NoError(t, err)
	require.ErrorIs(t, daemon.runMigrations(ctx, store, state, catalog), errReleasePending)
	current, err := store.Update(ctx, func(s *clusterstate.State) error { s.Updates.Coordinators["cp"] = report; return nil })
	require.NoError(t, err)
	require.Equal(t, state.Operations[id].UpdatedAt, current.Operations[id].UpdatedAt)
	require.Contains(t, current.Operations[id].Activity, "coordinator")
	require.Zero(t, calls)
	require.ErrorIs(t, daemon.runMigrations(ctx, store, current, catalog), context.Canceled)
	require.ErrorIs(t, daemon.runMigrations(ctx, store, current, catalog), context.Canceled)
	require.Equal(t, 1, calls)
	current, err = store.Load(ctx)
	require.NoError(t, err)
	require.Zero(t, current.ReleaseWork.Next)
	require.ErrorContains(t, daemon.runMigrations(ctx, store, current, nil), "missing migration handler")
}

func TestPlatformActivityAndVerificationDeadline(t *testing.T) {
	ctx := t.Context()
	store, state := migrationStore(t)
	id := state.CurrentOperation
	progress := platformProgress{ctx: ctx, store: store, id: id}
	progress.Start("Apply managed registry")
	progress.Note("private diagnostics")
	current, err := store.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, "Updating the container registry.", current.Operations[id].Activity)
	current, err = store.Update(ctx, func(s *clusterstate.State) error {
		return clusterstate.AdvancePlatform(s, true, "", time.Now())
	})
	require.NoError(t, err)
	op := current.Operations[id]
	require.Empty(t, op.Activity)
	reason := errors.New("waiting for a healthy report")
	require.ErrorIs(t, waitForRelease(ctx, store, op, reason), errReleasePending)
	progress.Start("Stale activity")
	current, err = store.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, reason.Error(), current.Operations[id].Activity)
	require.Equal(t, op.UpdatedAt, current.Operations[id].UpdatedAt)
	op.UpdatedAt = time.Now().Add(-11 * time.Minute)
	require.ErrorIs(t, waitForRelease(ctx, store, op, reason), reason)
}

func TestMigrationFailureOnlyStopsItsOwnAttempt(t *testing.T) {
	store, state := migrationStore(t)
	id := state.CurrentOperation
	current, err := store.Update(t.Context(), func(s *clusterstate.State) error {
		s.ReleaseWork = clusterstate.ReleaseWork{OperationID: id, Attempt: "current", Tasks: []clusterstate.MigrationTask{{ID: "move", Action: clusterstate.MigrationRun}}}
		return nil
	})
	require.NoError(t, err)
	failure := &migrationFailure{errors.New("late failure"), "former"}
	require.ErrorIs(t, recordFailure(current, id, failure), context.Canceled)
	require.ErrorIs(t, recordFailure(current, "older", errors.New("wrong operation")), context.Canceled)
	require.Equal(t, clusterstate.OperationPlatform, current.Operations[id].Phase)
	failure.attempt = "current"
	require.NoError(t, recordFailure(current, id, failure))
	require.Equal(t, clusterstate.OperationFailed, current.Operations[id].Phase)
}

func TestRegistryReleasePlan(t *testing.T) {
	_, s := migrationStore(t)
	r := s.Revisions[s.ConvergedRevision]
	for _, test := range []struct {
		from, version, backend string
		want                   int
	}{
		{"v0.1.0", "v0.1.4", "", 0},
		{"v0.1.4", "v0.1.5-rc.1", "", 5},
		{"v0.1.4", "v0.1.5-rc.4", "", 5},
		{"v0.1.4", "v0.1.5", "", 5},
		{"v0.1.4", "v0.1.5", layout.RegistryFilesystem, 5},
		{"v0.1.5-rc.2", "v0.1.5-rc.4", layout.RegistryS3, 0},
		{"v0.1.5-rc.4", "v0.1.5", layout.RegistryS3, 0},
		{"v0.1.4", "v0.4.0", layout.RegistryFilesystem, 5},
		{"v0.1.5", "v0.4.0", layout.RegistryS3, 0},
	} {
		r.Platform.Version = test.from
		r.Platform.RegistryBackend = test.backend
		s.Revisions[r.ID] = r
		plan, err := migrationPlan(s, test.version, platformMigrations())
		require.NoError(t, err)
		require.Len(t, plan, test.want, "%s to %s (%s)", test.from, test.version, test.backend)
		for _, task := range plan {
			require.Equal(t, clusterstate.RegistryReleaseMigration, task.ID)
		}
	}
}

// Exercise the real release planner, claims, storage CAS and checkpoints.
// Substitute only the external Kubernetes, registry and object store I/O.
func TestRegistryReleaseSurvivesInterruptions(t *testing.T) {
	t.Run("checkpoint after cutover", func(t *testing.T) { testRegistryRelease(t, false) })
	t.Run("leader stops before checkpoint", func(t *testing.T) { testRegistryRelease(t, true) })
}

func testRegistryRelease(t *testing.T, stopAfterCommit bool) {
	t.Helper()
	ctx := t.Context()
	store, seed := migrationStore(t)
	id := seed.CurrentOperation
	original := seed.TargetRevision
	_, err := store.Update(ctx, func(s *clusterstate.State) error {
		report := s.Updates.Coordinators["cp"]
		report.RegistryMigration = true
		s.Updates.Coordinators["cp"] = report
		return nil
	})
	require.NoError(t, err)
	catalog := platformMigrations()
	calls := []string{}
	var root string
	var oldClaim clusterstate.RegistryClaim
	handle := func(ctx context.Context, m migrationContext) error {
		claim := clusterstate.RegistryClaim{OperationID: m.OperationID, Attempt: m.Attempt, Action: m.Action}
		calls = append(calls, m.Action)
		interrupted := false
		_, err := m.Store.Update(ctx, func(s *clusterstate.State) error {
			require.NoError(t, claim.Check(s))
			now := time.Now()
			switch m.Action {
			case clusterstate.MigrationPrepare:
				require.NoError(t, s.BeginRegistryRelease(claim, "cp", "install", "pvc", now))
				s.RegistryMigration.VolumeUID = "pv"
				root = s.RegistryMigration.ID
				require.NotEmpty(t, root)
				require.Error(t, s.BeginRegistryMigration("cp", "pvc", now))
			case clusterstate.MigrationRun:
				require.Equal(t, root, s.RegistryMigration.ID)
				require.Error(t, s.AdvanceRegistryMigration(root, clusterstate.RegistryAborting, now))
				switch s.RegistryMigration.Phase {
				case clusterstate.RegistryPreparing:
					oldClaim = claim
					require.NoError(t, s.AdvanceRegistryRelease(claim, root, clusterstate.RegistryCopying, now))
					interrupted = true
				case clusterstate.RegistryCopying:
					require.ErrorIs(t, s.AdvanceRegistryRelease(oldClaim, root, clusterstate.RegistryCommitted, now), context.Canceled)
					require.NoError(t, s.AdvanceRegistryRelease(claim, root, clusterstate.RegistryCommitted, now))
					interrupted = stopAfterCommit
				case clusterstate.RegistryCommitted:
					require.Error(t, s.AdvanceRegistryRelease(claim, root, clusterstate.RegistryCopying, now))
				default:
					t.Fatalf("unexpected phase %s", s.RegistryMigration.Phase)
				}
			case clusterstate.MigrationVerify:
				require.NoError(t, s.AdvanceRegistryRelease(claim, root, clusterstate.RegistryComplete, now))
			case clusterstate.MigrationCleanup:
				require.Equal(t, clusterstate.OperationVerifying, s.Operations[id].Phase)
			}
			return nil
		})
		if err == nil && interrupted {
			return errors.New("interrupted")
		}
		return err
	}
	catalog[0].Preflight, catalog[0].Prepare, catalog[0].Run, catalog[0].Verify, catalog[0].Cleanup = handle, handle, handle, handle, handle
	run := func() error {
		s, err := store.Load(ctx)
		require.NoError(t, err)
		return (&CoordinatorDaemon{}).runMigrations(ctx, store, s, catalog)
	}
	interruptions := []string{clusterstate.RegistryCopying}
	if stopAfterCommit {
		interruptions = append(interruptions, clusterstate.RegistryCommitted)
	}
	for _, phase := range interruptions {
		failure := run()
		require.ErrorContains(t, failure, "interrupted")
		failed, err := store.Update(ctx, func(s *clusterstate.State) error { return recordFailure(s, id, failure) })
		require.NoError(t, err)
		require.Equal(t, phase, failed.RegistryMigration.Phase)
		require.Equal(t, "v0.1.0", failed.Revisions[failed.ConvergedRevision].Platform.Version)
		require.Equal(t, version.Version, failed.Revisions[failed.TargetRevision].Platform.Version)
		require.Equal(t, "cp", failed.Revisions[original].Platform.RegistryNode)
		if phase == clusterstate.RegistryCommitted {
			require.Equal(t, layout.RegistryS3, failed.Platform.RegistryBackend)
			require.Equal(t, original, failed.Revisions[failed.TargetRevision].Parent)
			require.Equal(t, failed.TargetRevision, failed.CandidateRevision)
		}
		_, _, err = clusterstate.FreezeCandidate(failed, false, time.Now())
		require.Error(t, err)
		_, err = store.Update(ctx, func(s *clusterstate.State) error {
			resumed, err := clusterstate.ResumeRelease(s, "", time.Now())
			require.Equal(t, id, resumed.ID)
			return err
		})
		require.NoError(t, err)
	}
	require.NoError(t, run())
	_, err = store.Update(ctx, func(s *clusterstate.State) error { return clusterstate.AdvancePlatform(s, true, "", time.Now()) })
	require.NoError(t, err)
	require.NoError(t, run())
	final, err := store.Update(ctx, func(s *clusterstate.State) error { return clusterstate.CompleteOperation(s, time.Now()) })
	require.NoError(t, err)
	require.Equal(t, layout.RegistryS3, final.Platform.RegistryBackend)
	require.Equal(t, version.Version, final.Platform.Version)
	require.Equal(t, root, final.RegistryMigration.ID)
	require.Equal(t, version.Version, final.ReleaseWork.Applied[clusterstate.RegistryReleaseMigration])
	expected := []string{"preflight", "prepare", "run", "run"}
	if stopAfterCommit {
		expected = append(expected, "run")
	}
	require.Equal(t, append(expected, "verify", "cleanup"), calls)
	require.Equal(t, final.Operations[id].CompletedAt.Add(24*time.Hour), final.RegistryMigration.RetireAfter)
	require.Error(t, final.AdvanceRegistryMigration(root, clusterstate.RegistryRetired, time.Now()))
}

func TestOldUpdateStopsBeforeRegistryMigrationUntilApproved(t *testing.T) {
	store, s := migrationStore(t)
	ctx := t.Context()
	id := s.CurrentOperation
	// An older API and coordinator can upgrade nodes without recording approval.
	s, err := store.Update(ctx, func(s *clusterstate.State) error {
		s.MigrationApproval = ""
		return nil
	})
	require.NoError(t, err)
	err = (&CoordinatorDaemon{}).runMigrations(ctx, store, s, platformMigrations())
	require.ErrorContains(t, err, "--approve-registry-migration")
	stop := err
	s, err = store.Update(ctx, func(s *clusterstate.State) error {
		require.Empty(t, s.ReleaseWork.Tasks)
		require.Empty(t, s.RegistryMigration.ID)
		return recordFailure(s, id, stop)
	})
	require.NoError(t, err)
	require.True(t, s.Operations[id].AwaitingRegistryApproval)
	_, _, err = clusterstate.FreezeCandidate(s, false, time.Now())
	require.ErrorContains(t, err, "approve")
	for _, token := range []string{"", clusterstate.RegistryApprovalToken(version.Version, "another")} {
		_, err = clusterstate.ResumeRelease(s, token, time.Now())
		require.ErrorContains(t, err, "explicitly approve")
		require.Equal(t, clusterstate.OperationFailed, s.Operations[id].Phase)
	}
	_, err = store.Update(ctx, func(s *clusterstate.State) error {
		_, err := clusterstate.ResumeRelease(s, clusterstate.RegistryApprovalToken(version.Version, id), time.Now())
		return err
	})
	require.NoError(t, err)
	s, err = store.Load(ctx)
	require.NoError(t, err)
	require.False(t, s.RegistryApprovalRequired(s.Operations[id]))
	require.False(t, s.Operations[id].AwaitingRegistryApproval)
	require.NoError(t, clusterstate.FailOperation(s, "network outage", time.Now()))
	_, err = clusterstate.ResumeRelease(s, "", time.Now())
	require.NoError(t, err)
}
