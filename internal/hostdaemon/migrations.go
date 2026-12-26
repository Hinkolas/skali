package hostdaemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/Hinkolas/skali/internal/clusterstate"
	"github.com/Hinkolas/skali/internal/installer"
	"github.com/Hinkolas/skali/internal/installer/host"
	"github.com/Hinkolas/skali/internal/layout"
	"github.com/Hinkolas/skali/internal/registrymigration"
	"github.com/Hinkolas/skali/internal/version"
)

var errRegistryApproval = errors.New("moving registry images to S3 pauses writes and needs approval")

// Handlers are compiled into the target coordinator. Each must tolerate a
// second invocation after a crash between its effects and the checkpoint.
// Keep data-specific checkpoints (and any write fences) in its own journal.
type migrationHandler func(context.Context, migrationContext) error

type migrationContext struct {
	OperationID, Attempt, Action string
	Store                        *clusterstate.Store
	Runner                       host.Runner
}

type platformMigration struct {
	ID, Title, Introduced                    string
	Required                                 func(*clusterstate.State) bool
	Preflight, Prepare, Run, Verify, Cleanup migrationHandler
}

// Register in release order, including migrations from skipped releases.
func platformMigrations() []platformMigration {
	registry := func(ctx context.Context, m migrationContext) error {
		return registrymigration.RunRelease(ctx, m.Store, m.Runner, clusterstate.RegistryClaim{
			OperationID: m.OperationID, Attempt: m.Attempt, Action: m.Action,
		})
	}
	return []platformMigration{{
		ID: clusterstate.RegistryReleaseMigration, Title: "Move registry images to S3", Introduced: clusterstate.RegistryReleaseVersion,
		Required: func(s *clusterstate.State) bool {
			p := s.Revisions[s.ConvergedRevision].Platform
			return p.Enabled && p.RegistryBackend != layout.RegistryS3
		},
		Preflight: registry, Prepare: registry, Run: registry, Verify: registry, Cleanup: registry,
	}}
}

func (m platformMigration) handler(action string) migrationHandler {
	switch action {
	case clusterstate.MigrationPreflight:
		return m.Preflight
	case clusterstate.MigrationPrepare:
		return m.Prepare
	case clusterstate.MigrationRun:
		return m.Run
	case clusterstate.MigrationVerify:
		return m.Verify
	case clusterstate.MigrationCleanup:
		return m.Cleanup
	}
	return nil
}

func migrationPlan(state *clusterstate.State, target string, catalog []platformMigration) ([]clusterstate.MigrationTask, error) {
	var checks, work, cleanup []clusterstate.MigrationTask
	var previous string
	seen := map[string]bool{}
	for _, m := range catalog {
		if m.ID == "" || seen[m.ID] || m.Title == "" || !version.IsRelease(m.Introduced) || previous != "" && version.Older(m.Introduced, previous) || m.Required == nil || m.Run == nil || m.Verify == nil {
			return nil, fmt.Errorf("invalid or out-of-order platform migration %q", m.ID)
		}
		seen[m.ID] = true
		previous = m.Introduced
		if version.Older(target, m.Introduced) || state.ReleaseWork.Applied[m.ID] != "" || !m.Required(state) {
			continue
		}
		add := func(tasks *[]clusterstate.MigrationTask, action string) {
			if m.handler(action) != nil {
				*tasks = append(*tasks, clusterstate.MigrationTask{ID: m.ID, Title: m.Title, Action: action})
			}
		}
		add(&checks, clusterstate.MigrationPreflight)
		add(&work, clusterstate.MigrationPrepare)
		add(&work, clusterstate.MigrationRun)
		add(&work, clusterstate.MigrationVerify)
		add(&cleanup, clusterstate.MigrationCleanup)
	}
	return slices.Concat(checks, work, cleanup), nil
}

// Include the claim in failure reporting so an old leader cannot fail a
// task that another coordinator has already taken over.
type migrationFailure struct {
	error
	attempt string
}

func (f *migrationFailure) Unwrap() error { return f.error }

func migrationActivity(task clusterstate.MigrationTask, index, total int) string {
	action := map[string]string{
		clusterstate.MigrationPreflight: "Checking prerequisites",
		clusterstate.MigrationPrepare:   "Preparing",
		clusterstate.MigrationRun:       "Migrating",
		clusterstate.MigrationVerify:    "Verifying",
		clusterstate.MigrationCleanup:   "Cleaning up",
	}[task.Action]
	return fmt.Sprintf("%s · %s (step %d of %d)", task.Title, action, index+1, total)
}

// runMigrations freezes the plan before any effects, then checkpoints each
// successful handler. Only cleanup runs after platform and release checks.
// The active operation, phase and cursor fence writes by a former leader.
func (d *CoordinatorDaemon) runMigrations(ctx context.Context, store *clusterstate.Store, state *clusterstate.State, catalog []platformMigration) error {
	id := state.CurrentOperation
	op := state.Operations[id]
	target := state.Revisions[op.TargetRevision]
	w := state.ReleaseWork
	if w.OperationID != id && w.Pending(w.OperationID) {
		return fmt.Errorf("unfinished migration plan for operation %s", w.OperationID)
	}
	if len(catalog) == 0 && !w.Pending(id) {
		return nil
	}
	if version.Version != target.Platform.Version {
		return errLeaderStale
	}
	if state.RegistryApprovalRequired(op) {
		return fmt.Errorf("%w. Registry writes are still enabled. Back up the registry and check available storage, then approve in Software update or run skali cluster upgrade --version %s --approve-registry-migration --wait", errRegistryApproval, target.Platform.Version)
	}
	check := func(s *clusterstate.State) error {
		active := s.Operations[id]
		// Commit replaces the immutable target with an S3 snapshot at
		// the same release. Only that specific successor is admissible.
		current := s.Revisions[active.TargetRevision]
		cutover := s.RegistryMigration.OperationID == id && s.RegistryMigration.Phase == clusterstate.RegistryCommitted &&
			current.Parent == op.TargetRevision && current.Platform.Version == target.Platform.Version &&
			current.Platform.RegistryBackend == layout.RegistryS3 && s.TargetRevision == active.TargetRevision
		if s.CurrentOperation != id || (active.TargetRevision != op.TargetRevision && !cutover) || active.Phase != op.Phase ||
			s.Decommissioning || s.ReconciliationPaused || (op.Phase != clusterstate.OperationPlatform && op.Phase != clusterstate.OperationVerifying) {
			return context.Canceled
		}
		return nil
	}
	if w.OperationID != id {
		tasks, err := migrationPlan(state, target.Platform.Version, catalog)
		if err != nil {
			return err
		}
		if len(tasks) > 0 && op.Phase == clusterstate.OperationVerifying {
			return fmt.Errorf("required migrations were not planned before platform verification")
		}
		state, err = store.Update(ctx, func(s *clusterstate.State) error {
			if err := check(s); err != nil {
				return err
			}
			if s.ReleaseWork.OperationID != id {
				if s.ReleaseWork.OperationID != w.OperationID || s.ReleaseWork.Next != w.Next {
					return context.Canceled
				}
				s.ReleaseWork = clusterstate.ReleaseWork{OperationID: id, Tasks: tasks, Applied: s.ReleaseWork.Applied}
			}
			return nil
		})
		if err != nil {
			return err
		}
		w = state.ReleaseWork
	}
	if !w.Pending(id) {
		return nil
	}
	// A predecessor may have submitted this update without knowing about
	// migrations. Wait until all host services can honor the target protocol.
	pin := state.Updates.Operations[id].K3s
	if pin == "" {
		pin = installer.K3sVersion
	}
	if err := verifyReleaseReports(state, target, pin, time.Now()); err != nil {
		return waitForRelease(ctx, store, op, err)
	}
	for w.Pending(id) {
		task := w.Tasks[w.Next]
		if task.Action == clusterstate.MigrationCleanup && op.Phase != clusterstate.OperationVerifying {
			return nil
		}
		if task.Action != clusterstate.MigrationCleanup && op.Phase == clusterstate.OperationVerifying {
			return fmt.Errorf("unfinished migration %s before verification", task.ID)
		}
		var handler migrationHandler
		for _, m := range catalog {
			if m.ID == task.ID {
				handler = m.handler(task.Action)
				break
			}
		}
		if handler == nil {
			return fmt.Errorf("missing migration handler for %s (%s)", task.ID, task.Action)
		}
		// Claim before running any effect. A successor can retry the same
		// task but only the latest attempt can checkpoint it.
		attempt := uuid.NewString()
		_, err := store.Update(ctx, func(s *clusterstate.State) error {
			if err := check(s); err != nil {
				return err
			}
			current := &s.ReleaseWork
			if !current.Pending(id) || current.Next != w.Next || current.Attempt != w.Attempt || current.Tasks[current.Next] != task {
				return context.Canceled
			}
			current.Attempt = attempt
			active := s.Operations[id]
			active.Activity = migrationActivity(task, current.Next, len(current.Tasks))
			active.UpdatedAt = time.Now().UTC().Truncate(time.Second)
			s.Operations[id] = active
			return nil
		})
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := handler(ctx, migrationContext{OperationID: id, Attempt: attempt, Action: task.Action, Store: store, Runner: d.Runner}); err != nil {
			return &migrationFailure{fmt.Errorf("%s (%s): %w", task.Title, task.Action, err), attempt}
		}
		state, err = store.Update(ctx, func(s *clusterstate.State) error {
			if err := check(s); err != nil {
				return err
			}
			current := &s.ReleaseWork
			if !current.Pending(id) || current.Attempt != attempt || current.Next != w.Next || current.Tasks[current.Next] != task {
				return context.Canceled
			}
			current.Next++
			current.Attempt = ""
			if !current.Pending(id) {
				if current.Applied == nil {
					current.Applied = map[string]string{}
				}
				for _, step := range current.Tasks {
					current.Applied[step.ID] = target.Platform.Version
				}
			}
			active := s.Operations[id]
			active.UpdatedAt = time.Now().UTC().Truncate(time.Second)
			active.Activity = ""
			s.Operations[id] = active
			return nil
		})
		if err != nil {
			return err
		}
		w = state.ReleaseWork
		op = state.Operations[id]
	}
	return nil
}

// Waiting for reports is progress information, not a new verification
// attempt. Do not extend the verification deadline on every poll.
func waitForRelease(ctx context.Context, store *clusterstate.Store, op clusterstate.Operation, reason error) error {
	if time.Since(op.UpdatedAt) >= 10*time.Minute {
		return reason
	}
	if op.Activity != reason.Error() {
		_, err := store.Update(ctx, func(s *clusterstate.State) error {
			current := s.Operations[op.ID]
			if s.CurrentOperation != op.ID || current.Phase != op.Phase {
				return context.Canceled
			}
			current.Activity = reason.Error()
			s.Operations[op.ID] = current
			return nil
		})
		if err != nil {
			return err
		}
	}
	return fmt.Errorf("%w: %v", errReleasePending, reason)
}
