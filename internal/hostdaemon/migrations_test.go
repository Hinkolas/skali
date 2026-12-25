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
	op, err := clusterstate.RequestRelease(state, version.Version, now)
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
			op, err := clusterstate.ResumeRelease(s, time.Now())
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
