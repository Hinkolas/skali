// Package deploy owns candidate preparation and promotion: it turns a
// stored definition version plus environment values plus resolved artifacts
// into an immutable revision, and moves the environment target atomically
// with value and draft promotion. Artifact resolution is a pluggable seam:
// the record resolver serves real builds and imports, tests use a fake.
package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Hinkolas/skali/internal/artifactstore"
	"github.com/Hinkolas/skali/internal/buildstore"
	"github.com/Hinkolas/skali/internal/compiler"
	"github.com/Hinkolas/skali/internal/diagnostic"
	"github.com/Hinkolas/skali/internal/feed"
	"github.com/Hinkolas/skali/internal/journal"
	"github.com/Hinkolas/skali/internal/plan"
	"github.com/Hinkolas/skali/internal/revision"
	"github.com/Hinkolas/skali/internal/store"
	"github.com/Hinkolas/skali/internal/utils"
	"github.com/Hinkolas/skali/internal/values"
	"github.com/Hinkolas/skali/internal/valuestore"
)

var (
	ErrEnvironmentNotFound = errors.New("deploy: environment not found")
	ErrRevisionNotFound    = errors.New("deploy: revision not found")
	// ErrDefinitionMismatch: the definition version belongs to another
	// project than the environment.
	ErrDefinitionMismatch = errors.New("deploy: definition version does not belong to the project")
	// ErrRevisionMismatch: the revision belongs to another environment.
	ErrRevisionMismatch = errors.New("deploy: revision does not belong to the environment")
	// ErrAlreadyTargeted: the environment already targets the requested
	// revision.
	ErrAlreadyTargeted = errors.New("deploy: the environment already targets this revision")
	// ErrApplicationNotFound: the target revision declares no such
	// application.
	ErrApplicationNotFound = errors.New("deploy: application not found in the target revision")
)

// ArtifactResolver turns one application source into a verified artifact.
type ArtifactResolver interface {
	Resolve(ctx context.Context, application string, source compiler.ApplicationSource) (artifactstore.Resolved, error)
}

// Enqueuer hands a promoted environment to the reconciliation kernel. It is
// an interface so deploy never imports the kernel; nil means no kernel is
// wired (tests) and Execute finishes its run at promote.
type Enqueuer interface {
	Enqueue(environmentID uuid.UUID)
}

type Service struct {
	st        *store.Store
	values    *valuestore.Service
	artifacts *artifactstore.Service
	builds    *buildstore.Service
	version   string
	enqueuer  Enqueuer
	feed      *feed.Projects
	// bucketUsage measures buckets for quota reductions (transitions.go);
	// nil refuses every reduction as unmeasurable.
	bucketUsage BucketUsage
	// lifetimeCtx is the daemon's context for work that outlives the
	// request that started it (deployment completion). nil means
	// context.Background(), which is what tests want. Its cancellation is
	// shutdown: a completion it interrupts stays preparing for the next
	// boot to resume (RecoverOnBoot).
	lifetimeCtx context.Context
	// requestWait and promotionWait bound how long a change waits on the
	// environment lock (lock.go).
	requestWait, promotionWait time.Duration

	mu sync.Mutex
	// completing holds the deployments whose completion runs in a
	// goroutine right now; a repeated complete call must not start a
	// second promotion. In-memory is exact: a daemon restart kills the
	// goroutine too, and RecoverOnBoot picks up what it left behind.
	completing map[uuid.UUID]struct{}
	// inflight counts the claims in completing, so shutdown can wait for
	// them; draining refuses new claims once it has begun (Drain).
	inflight sync.WaitGroup
	draining bool
}

func New(st *store.Store, valueSvc *valuestore.Service, artifactSvc *artifactstore.Service, compilerVersion string) *Service {
	return &Service{
		st: st, values: valueSvc, artifacts: artifactSvc,
		builds: buildstore.New(st), version: compilerVersion,
		requestWait: requestLockWait, promotionWait: promotionLockWait,
		completing: make(map[uuid.UUID]struct{}),
	}
}

// SetEnqueuer wires the reconciliation kernel after construction (the kernel
// depends on this service, so the cycle is broken here).
func (s *Service) SetEnqueuer(e Enqueuer) { s.enqueuer = e }

// SetFeed publishes environment and project deletions to the project
// stream.
func (s *Service) SetFeed(f *feed.Projects) { s.feed = f }

// SetLifetime wires the context that background completion work runs
// under. Cancelling it (daemon shutdown past Drain's deadline) stops
// in-flight completions without failing them and leaves them for the next
// boot to resume; it must be set before RecoverOnBoot.
func (s *Service) SetLifetime(ctx context.Context) { s.lifetimeCtx = ctx }

func (s *Service) lifetime() context.Context {
	if s.lifetimeCtx != nil {
		return s.lifetimeCtx
	}
	return context.Background()
}

// tryClaim marks a deployment as completing; ErrDeploymentCompleting when
// another completion already holds it, ErrShuttingDown once Drain began.
func (s *Service) tryClaim(id uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.draining {
		return ErrShuttingDown
	}
	if _, held := s.completing[id]; held {
		return ErrDeploymentCompleting
	}
	s.completing[id] = struct{}{}
	s.inflight.Add(1)
	return nil
}

func (s *Service) release(id uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, held := s.completing[id]; !held {
		return
	}
	delete(s.completing, id)
	s.inflight.Done()
}

// Drain is the first half of shutdown: it refuses every later completion
// with ErrShuttingDown and waits until the running ones have finished, or
// until ctx ends, which it reports as ctx's error. Completions still
// running then stop when the lifetime context is cancelled, and the next
// boot resumes them. Calling it again only waits again.
func (s *Service) Drain(ctx context.Context) error {
	s.mu.Lock()
	s.draining = true
	s.mu.Unlock()
	done := make(chan struct{})
	go func() {
		s.inflight.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type PrepareInput struct {
	EnvironmentID       uuid.UUID
	DefinitionVersionID uuid.UUID
	// CandidateID selects a staged values batch; uuid.Nil deploys the
	// environment's current values unchanged.
	CandidateID uuid.UUID
	Resolver    ArtifactResolver
	// LocalApplications are host-run intercepts: no artifact resolves for
	// them and Promote replaces the environment's intercept rows with the
	// set (empty clears them).
	LocalApplications map[string]LocalApplication
	// PruneValues turns the orphaned stored values into Pruned: Promote
	// unsets them in the promotion transaction instead of ignoring them.
	PruneValues bool
	// ActionPlatforms is each application's platform string from the
	// deployment's recorded actions; artifactPlatforms folds it into the
	// stored revision's artifacts. Missing entries record no platforms.
	ActionPlatforms map[string]string
}

// Prepared carries everything Promote needs; it exists only in memory.
type Prepared struct {
	RevisionID          uuid.UUID
	Revision            *revision.Revision
	ProjectID           uuid.UUID
	EnvironmentID       uuid.UUID
	DefinitionVersionID uuid.UUID
	CandidateID         uuid.UUID
	ArtifactIDs         []uuid.UUID
	// Orphaned lists stored value names the definition no longer references;
	// they were ignored, not deployed. Advisory only. Empty when pruning:
	// the same names travel in Pruned instead.
	Orphaned []string
	// Pruned lists the stored value names Promote unsets: the orphaned set
	// of a deployment that asked to prune. Pinned revisions keep resolving
	// their versions; only the current generation goes.
	Pruned []string
	// Restart makes Promote stamp a workload restart on the target (a
	// forced deployment); Prepare never sets it, the caller does.
	Restart bool
	// RunID is the run the promotion hands to the kernel: Promote binds it
	// to the revision in the transaction that moves the target, the moment
	// the kernel may adopt it. uuid.Nil promotes without a run (tests).
	RunID uuid.UUID
	// DeploymentID is the multi-request deployment this promotion closes:
	// Promote marks it promoted in the same transaction that moves the
	// target. uuid.Nil promotes outside that flow (Execute, tests) and
	// touches no deployment row.
	DeploymentID uuid.UUID
	// LocalApplications is the intercept set Promote writes; it always
	// replaces the environment's stored rows, so an empty set clears them.
	LocalApplications map[string]LocalApplication
	// Replaced is the revision that was active when Promote moved the
	// target, read in the same transaction: activation is guarded on the
	// target it activates, so no late activation of the previous target
	// can slip in between. Nil before a first activation; Promote sets it.
	Replaced *uuid.UUID
}

// Prepare loads and re-validates the inputs, resolves artifacts outside any
// transaction, builds the pure revision, and stores it with its leases. Any
// failure leaves the target untouched and staged values merely staged.
func (s *Service) Prepare(ctx context.Context, in PrepareInput) (*Prepared, error) {
	env, err := s.st.GetEnvironmentByID(ctx, in.EnvironmentID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrEnvironmentNotFound
		}
		return nil, fmt.Errorf("deploy: get environment: %w", err)
	}
	definitionVersion, err := s.st.GetDefinitionVersionByID(ctx, in.DefinitionVersionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("deploy: definition version not found")
		}
		return nil, fmt.Errorf("deploy: get definition version: %w", err)
	}
	if definitionVersion.ProjectID != env.ProjectID {
		return nil, ErrDefinitionMismatch
	}
	definition, err := compiler.DecodeDefinition(definitionVersion.Definition)
	if err != nil {
		return nil, err
	}

	secretVersions, orphaned, err := s.resolveValues(ctx, env.ID, in.CandidateID, definition.RequiredVariables)
	if err != nil {
		return nil, err
	}

	// Artifact resolution runs outside any transaction: real resolvers
	// build and push for minutes. Each resolver call manages its own
	// record lifecycle through the artifact store.
	artifacts := make(map[string]revision.Artifact, len(definition.Applications))
	artifactIDs := make([]uuid.UUID, 0, len(definition.Applications))
	for _, key := range utils.SortedKeys(definition.Applications) {
		if _, ok := in.LocalApplications[key]; ok {
			// Host-run intercepts resolve no artifact.
			continue
		}
		source := definition.Applications[key].Source
		resolved, err := in.Resolver.Resolve(ctx, key, source)
		if err != nil {
			return nil, fmt.Errorf("deploy: %w", err)
		}
		// The same derivation the plan preview used: the stored revision
		// must checksum-equal a preview of identical inputs.
		resolved.Artifact.Platforms = artifactPlatforms(source, in.ActionPlatforms[key])
		artifacts[key] = resolved.Artifact
		artifactIDs = append(artifactIDs, resolved.ArtifactID)
	}

	built, err := revision.Build(revision.Input{
		Result:            &compiler.Result{Hash: definitionVersion.DefinitionHash, Definition: definition},
		Environment:       env.Name,
		SecretVersions:    secretVersions,
		Artifacts:         artifacts,
		CompilerVersion:   s.version,
		LocalApplications: localNames(in.LocalApplications),
	})
	if err != nil {
		return nil, fmt.Errorf("deploy: build revision: %w", err)
	}
	document, err := revision.EncodeStored(built)
	if err != nil {
		return nil, fmt.Errorf("deploy: encode revision: %w", err)
	}

	prepared := &Prepared{
		Revision:            built,
		ProjectID:           env.ProjectID,
		EnvironmentID:       env.ID,
		DefinitionVersionID: definitionVersion.ID,
		CandidateID:         in.CandidateID,
		ArtifactIDs:         artifactIDs,
		Orphaned:            orphaned,
		LocalApplications:   in.LocalApplications,
	}
	if in.PruneValues {
		prepared.Orphaned, prepared.Pruned = nil, orphaned
	}
	// Identical inputs reuse the stored row. One stored by another writer
	// after the statement's snapshot is neither inserted nor found; the
	// second statement finds it.
	for range 2 {
		id, err := uuid.NewV7()
		if err != nil {
			return nil, fmt.Errorf("deploy: generate id: %w", err)
		}
		prepared.RevisionID, err = s.st.StoreRevision(ctx, store.StoreRevisionParams{
			ID:                  id,
			ProjectID:           env.ProjectID,
			EnvironmentID:       env.ID,
			DefinitionVersionID: definitionVersion.ID,
			SchemaVersion:       strconv.Itoa(built.Schema),
			Checksum:            built.Checksum,
			DefinitionHash:      built.DefinitionHash,
			ValuesHash:          built.ValuesHash,
			CompilerVersion:     built.CompilerVersion,
			Document:            document,
			ArtifactIds:         artifactIDs,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("deploy: store revision: %w", err)
		}
		return prepared, nil
	}
	return nil, fmt.Errorf("deploy: store revision: %s neither stored nor found", built.Checksum)
}

// Promote is the single atomic transaction of a deployment: move the target
// pointer, promote the candidate's staged values and secrets, advance the
// project draft to the promoted definition when it differs, and close the
// deployment's artifact window by marking it promoted. All or nothing; this
// is the only writer of target_revision_id besides Rollback.
//
// The deployment status belongs in this transaction rather than after it:
// every reader that branches on "still preparing" (the kernel's run
// adoption, run cancellation, the stale-deployment sweeper) would otherwise
// see a window where the target has already moved but the row still claims
// the client owns it.
func (s *Service) Promote(ctx context.Context, p *Prepared) error {
	// The routes resolve from the revision's pinned values, which never
	// change, so they are read before the environment is locked.
	routes, err := s.revisionRoutes(ctx, p.EnvironmentID, p.Revision)
	if err != nil {
		return err
	}
	// Open checked the stateful transitions before the builds; the claims
	// and bucket usage may have moved since, so check them again last.
	if err := s.checkTransitions(ctx, p.EnvironmentID, p.Revision.Definition); err != nil {
		return err
	}
	unlock, err := s.st.LockEnvironmentWithin(ctx, p.EnvironmentID, s.promotionWait)
	if err != nil {
		return err
	}
	defer unlock()
	var replaced *uuid.UUID
	err = s.st.WithTx(ctx, func(q *store.Queries) error {
		if err := s.claimRoutesTx(ctx, q, p.EnvironmentID, p.RevisionID, routes); err != nil {
			return err
		}
		rows, err := q.SetEnvironmentTarget(ctx, store.SetEnvironmentTargetParams{
			EnvironmentID:    p.EnvironmentID,
			TargetRevisionID: &p.RevisionID,
			Restart:          p.Restart,
		})
		if err != nil {
			return fmt.Errorf("deploy: set target: %w", err)
		}
		if rows == 0 {
			return unmovedTarget(ctx, q, p.EnvironmentID)
		}
		// The moved row is locked now: its active pointer is the revision
		// this promotion replaces.
		moved, err := q.GetEnvironmentTarget(ctx, p.EnvironmentID)
		if err != nil {
			return fmt.Errorf("deploy: get target: %w", err)
		}
		replaced = moved.ActiveRevisionID
		if err := s.values.PromoteTx(ctx, q, p.EnvironmentID, p.CandidateID); err != nil {
			return err
		}
		// Pruning follows promotion so a staged batch can never resurrect a
		// name this deployment was asked to remove.
		if err := s.values.UnsetTx(ctx, q, p.EnvironmentID, p.Pruned); err != nil {
			return err
		}
		// Replace the environment's intercept set: every deploy states the
		// whole truth, so a deploy without local applications clears it.
		if err := q.DeleteEnvironmentIntercepts(ctx, p.EnvironmentID); err != nil {
			return fmt.Errorf("deploy: clear intercepts: %w", err)
		}
		for _, key := range utils.SortedKeys(p.LocalApplications) {
			ports, err := json.Marshal(p.LocalApplications[key].Ports)
			if err != nil {
				return fmt.Errorf("deploy: encode intercept ports: %w", err)
			}
			if err := q.InsertEnvironmentIntercept(ctx, store.InsertEnvironmentInterceptParams{
				EnvironmentID:  p.EnvironmentID,
				ApplicationKey: key,
				Ports:          ports,
			}); err != nil {
				return fmt.Errorf("deploy: insert intercept: %w", err)
			}
		}
		if _, err := q.AdvanceProjectDraft(ctx, store.AdvanceProjectDraftParams{
			ProjectID:           p.ProjectID,
			DefinitionVersionID: p.DefinitionVersionID,
		}); err != nil {
			return fmt.Errorf("deploy: advance draft: %w", err)
		}
		if err := handOff(ctx, q, p.RunID, p.RevisionID); err != nil {
			return err
		}
		if p.DeploymentID == uuid.Nil {
			return nil // promotion outside the multi-request deployment flow
		}
		return setDeploymentStatusTx(ctx, q, p.DeploymentID, DeploymentPromoted, p.RevisionID)
	})
	if err != nil {
		return err
	}
	p.Replaced = replaced
	return nil
}

// RollbackInput describes one rollback: re-point the target at an existing
// revision of the environment under a journaled run of kind "rollback".
type RollbackInput struct {
	EnvironmentID uuid.UUID
	RevisionID    uuid.UUID
	Actor         string
	Journal       *journal.Service
	// AllowDestructive confirms a rollback that drops what the active
	// revision holds data in, as a deployment's AllowDestructive does.
	AllowDestructive bool
}

type RollbackResult struct {
	Warnings []diagnostic.Warning
	RunID    uuid.UUID
}

// DestructiveRollbackError: the rollback revision does not declare a
// database, bucket, or volume the active revision does, and the rollback
// was not confirmed. It matches ErrDestructiveChange; unlike a
// deployment, a rollback has no plan preview, so the error names the
// changes.
type DestructiveRollbackError struct {
	Changes []plan.Change
}

func (e *DestructiveRollbackError) Error() string {
	changes := make([]string, len(e.Changes))
	for i, change := range e.Changes {
		changes[i] = change.Service
		if change.Detail != "" {
			changes[i] += " (" + change.Detail + ")"
		}
	}
	return "deploy: the rollback is destructive: " + strings.Join(changes, ", ") +
		"; review it and explicitly allow it"
}

func (e *DestructiveRollbackError) Is(target error) bool {
	return target == ErrDestructiveChange
}

// Rollback points the target at an existing revision of this environment and
// hands rollout to the kernel exactly like a promotion. The run is created
// before the target moves so a failed move leaves a failed run and an
// untouched target; the unique running-run index serializes rollbacks
// against deployments.
func (s *Service) Rollback(ctx context.Context, in RollbackInput) (*RollbackResult, error) {
	unlock, err := s.st.LockEnvironmentWithin(ctx, in.EnvironmentID, s.requestWait)
	if err != nil {
		return nil, err
	}
	defer unlock()

	row, err := s.st.GetRevisionByID(ctx, in.RevisionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrRevisionNotFound
		}
		return nil, fmt.Errorf("deploy: get revision: %w", err)
	}
	if row.EnvironmentID != in.EnvironmentID {
		return nil, ErrRevisionMismatch
	}
	// The target must never point at a document this build cannot decode;
	// the reconciler would hot-loop on it.
	storedSchema, err := strconv.Atoi(row.SchemaVersion)
	if err != nil || storedSchema != revision.Schema {
		return nil, &revision.SchemaError{Got: storedSchema, Want: revision.Schema}
	}
	target, err := s.st.GetEnvironmentTarget(ctx, in.EnvironmentID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrEnvironmentNotFound
		}
		return nil, fmt.Errorf("deploy: get target: %w", err)
	}
	if err := restoreHold(target); err != nil {
		return nil, err
	}
	// Rolling back to the active revision while the target moved ahead stays
	// allowed: that aborts an in-flight rollout.
	if target.TargetRevisionID != nil && *target.TargetRevisionID == in.RevisionID {
		return nil, ErrAlreadyTargeted
	}
	if preparing, err := s.st.GetPreparingDeploymentForEnvironment(ctx, in.EnvironmentID); err == nil {
		return nil, preparingInFlight(preparing)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("deploy: check in-flight deployment: %w", err)
	}
	// An older revision can name another database version or a smaller
	// bucket quota than what is live now; a rollback must not ask for
	// what a deploy may not.
	rev, err := revision.Decode(row.Document)
	if err != nil {
		return nil, err
	}
	if err := s.checkTransitions(ctx, in.EnvironmentID, rev.Definition); err != nil {
		return nil, err
	}
	// The rest is checked against the active revision, as a deployment
	// is: volumes only grow, and a database or bucket the rollback
	// revision does not declare is released with its data once it is
	// active. Aborting a rollout in flight drops only what that rollout
	// added, as its fallback would, and needs no confirmation.
	active, err := s.revisionOrNil(ctx, target.ActiveRevisionID)
	if err != nil {
		return nil, err
	}
	if active != nil {
		if err := validateVolumeSizes(active.Definition, rev.Definition); err != nil {
			return nil, err
		}
		if changes := plan.Diff(active, rev).DestructiveChanges(); len(changes) > 0 && !in.AllowDestructive {
			return nil, &DestructiveRollbackError{Changes: changes}
		}
	}

	run, err := in.Journal.BeginRun(ctx, journal.RunInput{
		Kind:          "rollback",
		ProjectID:     row.ProjectID,
		EnvironmentID: in.EnvironmentID,
		Actor:         in.Actor,
	})
	if errors.Is(err, journal.ErrRunConflict) {
		return nil, s.inFlight(ctx, in.EnvironmentID)
	}
	if err != nil {
		return nil, err
	}
	// From here on a run exists that only this call can conclude: a client
	// that disconnects mid-rollback must not strand it running.
	ctx, cancel := detached(ctx)
	defer cancel()

	// The run says what the rollback reverses: the target it moves away
	// from. Explanatory only, like the deployment's.
	if err := s.recordRollback(ctx, in.Journal, run.ID, target.TargetRevisionID, in.RevisionID, rev); err != nil {
		slog.WarnContext(ctx, "deploy: record the rollback's plan", "run", run.ID, "err", err)
	}
	routes, err := s.revisionRoutes(ctx, in.EnvironmentID, rev)
	if err != nil {
		return nil, finishRunFailed(ctx, in.Journal, run.ID, err)
	}

	err = s.st.WithTx(ctx, func(q *store.Queries) error {
		if err := s.claimRoutesTx(ctx, q, in.EnvironmentID, in.RevisionID, routes); err != nil {
			return err
		}
		rows, err := q.SetEnvironmentTarget(ctx, store.SetEnvironmentTargetParams{
			EnvironmentID:    in.EnvironmentID,
			TargetRevisionID: &in.RevisionID,
		})
		if err != nil {
			return fmt.Errorf("deploy: set target: %w", err)
		}
		if rows == 0 {
			return unmovedTarget(ctx, q, in.EnvironmentID)
		}
		return handOff(ctx, q, run.ID, in.RevisionID)
	})
	if err != nil {
		return nil, finishRunFailed(ctx, in.Journal, run.ID, err)
	}

	redactor, err := s.values.Redactor(ctx, in.EnvironmentID, uuid.Nil)
	if err != nil {
		return nil, finishRunFailed(ctx, in.Journal, run.ID, err)
	}
	for _, warning := range compiler.Warnings(rev.Definition) {
		if err := unlessConcluded(s.instantStep(ctx, in.Journal, run.ID, redactor, warning.Code, "Backup policy warning", warning.Message)); err != nil {
			return nil, finishRunFailed(ctx, in.Journal, run.ID, err)
		}
	}
	if err := unlessConcluded(s.instantStep(ctx, in.Journal, run.ID, redactor, "promote", "Promote revision",
		"target set to revision "+row.Checksum)); err != nil {
		return nil, finishRunFailed(ctx, in.Journal, run.ID, err)
	}
	if s.enqueuer != nil {
		if _, err := in.Journal.EnsureStep(ctx, run.ID, nil, "rollout", "Roll out revision"); unlessConcluded(err) != nil {
			return nil, finishRunFailed(ctx, in.Journal, run.ID, err)
		}
		s.enqueuer.Enqueue(in.EnvironmentID)
		return &RollbackResult{RunID: run.ID, Warnings: compiler.Warnings(rev.Definition)}, nil
	}
	if err := in.Journal.FinishRun(ctx, run.ID, journal.RunSucceeded); err != nil {
		return nil, err
	}
	return &RollbackResult{RunID: run.ID, Warnings: compiler.Warnings(rev.Definition)}, nil
}

// RestartInput describes one service restart: stamp the application's
// restart and hand rollout to the kernel under a journaled run of kind
// "restart". Revision, values, and artifacts are untouched; only the
// pod-template restart annotation changes, so exactly the addressed
// workloads roll. An empty ApplicationKey restarts every application: it
// stamps the environment-wide restart the forced deployment uses.
type RestartInput struct {
	EnvironmentID  uuid.UUID
	ApplicationKey string
	Actor          string
	Journal        *journal.Service
}

type RestartResult struct {
	RunID uuid.UUID
}

// Restart stamps one application's restart (or the whole environment's)
// and hands rollout to the kernel like a promotion. The run is created
// before the stamp so a failed stamp leaves a failed run and untouched
// state; the unique running-run index serializes restarts against
// deployments. The environment lock holds the target still from its read
// to the stamp: a failed rollout's fallback and a cancellation move it
// back without a run of their own, and the restart must check and name
// the applications of the revision it actually restarts.
func (s *Service) Restart(ctx context.Context, in RestartInput) (*RestartResult, error) {
	unlock, err := s.st.LockEnvironmentWithin(ctx, in.EnvironmentID, s.requestWait)
	if err != nil {
		return nil, err
	}
	defer unlock()

	target, err := s.st.GetEnvironmentTarget(ctx, in.EnvironmentID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrEnvironmentNotFound
		}
		return nil, fmt.Errorf("deploy: get target: %w", err)
	}
	if target.TargetRevisionID == nil {
		return nil, ErrNoActiveRevision
	}
	rev, err := s.GetRevision(ctx, *target.TargetRevisionID)
	if err != nil {
		return nil, err
	}
	if in.ApplicationKey != "" {
		if _, ok := rev.Definition.Applications[in.ApplicationKey]; !ok {
			return nil, ErrApplicationNotFound
		}
	}
	if preparing, err := s.st.GetPreparingDeploymentForEnvironment(ctx, in.EnvironmentID); err == nil {
		return nil, preparingInFlight(preparing)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("deploy: check in-flight deployment: %w", err)
	}
	env, err := s.st.GetEnvironmentByID(ctx, in.EnvironmentID)
	if err != nil {
		return nil, fmt.Errorf("deploy: get environment: %w", err)
	}

	document := RunDeployment{Restarts: restartedApplications(rev)}
	if in.ApplicationKey != "" {
		document.Restarts = []string{"applications." + in.ApplicationKey}
	}
	encoded, err := document.encode()
	if err != nil {
		return nil, err
	}
	run, err := in.Journal.BeginRun(ctx, journal.RunInput{
		Kind:          "restart",
		ProjectID:     env.ProjectID,
		EnvironmentID: in.EnvironmentID,
		Actor:         in.Actor,
		Deployment:    encoded,
	})
	if errors.Is(err, journal.ErrRunConflict) {
		return nil, s.inFlight(ctx, in.EnvironmentID)
	}
	if err != nil {
		return nil, err
	}
	// From here on a run exists that only this call can conclude: a client
	// that disconnects mid-restart must not strand it running.
	ctx, cancel := detached(ctx)
	defer cancel()

	// The stamp and the handoff commit together: the kernel adopts the run
	// for the revision it restarts once the restart exists to roll out.
	err = s.st.WithTx(ctx, func(q *store.Queries) error {
		if in.ApplicationKey == "" {
			// The environment-wide stamp starts the rollout-deadline clock
			// itself.
			if _, err := q.StampEnvironmentRestart(ctx, in.EnvironmentID); err != nil {
				return fmt.Errorf("deploy: stamp restart: %w", err)
			}
		} else {
			if _, err := q.StampApplicationRestart(ctx, store.StampApplicationRestartParams{
				EnvironmentID:  in.EnvironmentID,
				ApplicationKey: in.ApplicationKey,
			}); err != nil {
				return fmt.Errorf("deploy: stamp restart: %w", err)
			}
			// The stamp begins a rollout without moving the target; the
			// rollout-deadline clock starts with it.
			if _, err := q.StartEnvironmentRollout(ctx, in.EnvironmentID); err != nil {
				return fmt.Errorf("deploy: start rollout: %w", err)
			}
		}
		return handOff(ctx, q, run.ID, *target.TargetRevisionID)
	})
	if err != nil {
		return nil, finishRunFailed(ctx, in.Journal, run.ID, err)
	}

	redactor, err := s.values.Redactor(ctx, in.EnvironmentID, uuid.Nil)
	if err != nil {
		return nil, finishRunFailed(ctx, in.Journal, run.ID, err)
	}
	stamped := "restart stamped for " + in.ApplicationKey
	if in.ApplicationKey == "" {
		stamped = "restart stamped for every application"
	}
	if err := unlessConcluded(s.instantStep(ctx, in.Journal, run.ID, redactor, "restart", "Restart application",
		stamped)); err != nil {
		return nil, finishRunFailed(ctx, in.Journal, run.ID, err)
	}
	if s.enqueuer != nil {
		if _, err := in.Journal.EnsureStep(ctx, run.ID, nil, "rollout", "Roll out revision"); unlessConcluded(err) != nil {
			return nil, finishRunFailed(ctx, in.Journal, run.ID, err)
		}
		s.enqueuer.Enqueue(in.EnvironmentID)
		return &RestartResult{RunID: run.ID}, nil
	}
	if err := in.Journal.FinishRun(ctx, run.ID, journal.RunSucceeded); err != nil {
		return nil, err
	}
	return &RestartResult{RunID: run.ID}, nil
}

// handOff binds a rollout run to the revision it rolls out, inside the
// transaction that moves the target or stamps the restart: from its commit
// the kernel adopts the run and concludes it, and not a pass before. A run
// that already finished (cancelled while its change prepared) is left
// alone; the change goes ahead without it, since runs never drive.
// uuid.Nil hands nothing off.
func handOff(ctx context.Context, q *store.Queries, runID, revisionID uuid.UUID) error {
	if runID == uuid.Nil {
		return nil
	}
	if _, err := q.HandOffRun(ctx, store.HandOffRunParams{ID: runID, RolloutRevisionID: revisionID}); err != nil {
		return fmt.Errorf("deploy: hand off run: %w", err)
	}
	return nil
}

// unlessConcluded passes err on unless the run had already finished. Once
// a change is promoted or stamped, the kernel owns its run, and a pass may
// conclude the run before the change journals its last steps; the change
// stands, and the steps have nothing left to explain.
func unlessConcluded(err error) error {
	if errors.Is(err, journal.ErrRunFinished) {
		return nil
	}
	return err
}

// finishRunFailed concludes a run after a failure and returns the original
// error.
func finishRunFailed(ctx context.Context, jsvc *journal.Service, runID uuid.UUID, cause error) error {
	ctx, cancel := detached(ctx)
	defer cancel()
	if err := jsvc.FailRun(ctx, runID, nil, cause.Error()); err != nil &&
		!errors.Is(err, journal.ErrInvalidTransition) {
		return fmt.Errorf("deploy: finish run after failure: %w (original: %w)", err, cause)
	}
	return cause
}

func (s *Service) Target(ctx context.Context, environmentID uuid.UUID) (*store.EnvironmentTarget, error) {
	row, err := s.st.GetEnvironmentTarget(ctx, environmentID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrEnvironmentNotFound
		}
		return nil, fmt.Errorf("deploy: get target: %w", err)
	}
	return &row, nil
}

// ActiveDefinitionVersion is the definition version of the environment's
// active revision; ok is false when nothing is active. Definition versions
// are content-addressed per project, so equality with a submitted version
// means "the manifest is unchanged" (the deploy-versus-maintain boundary).
func (s *Service) ActiveDefinitionVersion(ctx context.Context, environmentID uuid.UUID) (id uuid.UUID, ok bool, err error) {
	target, err := s.Target(ctx, environmentID)
	if err != nil {
		return uuid.Nil, false, err
	}
	if target.ActiveRevisionID == nil {
		return uuid.Nil, false, nil
	}
	row, err := s.st.GetRevisionByID(ctx, *target.ActiveRevisionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, false, nil
		}
		return uuid.Nil, false, fmt.Errorf("deploy: get active revision: %w", err)
	}
	return row.DefinitionVersionID, true, nil
}

func (s *Service) ListRevisions(ctx context.Context, environmentID uuid.UUID) ([]store.ListRevisionsRow, error) {
	rows, err := s.st.ListRevisions(ctx, environmentID)
	if err != nil {
		return nil, fmt.Errorf("deploy: list revisions: %w", err)
	}
	return rows, nil
}

// GetRevision decodes the stored canonical document. A schema mismatch
// surfaces as the revision package's typed error, unwrapped, so API layers
// can map it.
func (s *Service) GetRevision(ctx context.Context, id uuid.UUID) (*revision.Revision, error) {
	row, err := s.st.GetRevisionByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrRevisionNotFound
		}
		return nil, fmt.Errorf("deploy: get revision: %w", err)
	}
	return revision.Decode(row.Document)
}

// storedVersions merges the environment's current value versions with the
// staged candidate batch (staged wins per name). Plaintexts are never
// loaded here.
func (s *Service) storedVersions(ctx context.Context, environmentID, candidateID uuid.UUID) (map[string]int, error) {
	versions, err := s.values.CurrentVersions(ctx, environmentID)
	if err != nil {
		return nil, err
	}
	if candidateID != uuid.Nil {
		staged, err := s.values.StagedVersions(ctx, environmentID, candidateID)
		if err != nil {
			return nil, err
		}
		maps.Copy(versions, staged)
	}
	provided := make(map[string]int, len(versions))
	for name, version := range versions {
		provided[name] = int(version)
	}
	return provided, nil
}

// resolveValues intersects the environment's stored value versions with the
// definition's requirements. Orphaned names (stored but no longer
// referenced by the definition) are reported for advisory surfacing, never
// as errors: a removed reference must not wedge the environment.
func (s *Service) resolveValues(ctx context.Context, environmentID, candidateID uuid.UUID,
	requirements []compiler.VariableRequirement) (map[string]int, []string, error) {

	provided, err := s.storedVersions(ctx, environmentID, candidateID)
	if err != nil {
		return nil, nil, err
	}
	kept, _, orphaned := values.Conform(requirements, provided)
	return kept, orphaned, nil
}
