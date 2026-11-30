package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Hinkolas/skali/internal/artifact"
	"github.com/Hinkolas/skali/internal/artifactstore"
	"github.com/Hinkolas/skali/internal/buildstore"
	"github.com/Hinkolas/skali/internal/compiler"
	"github.com/Hinkolas/skali/internal/diagnostic"
	"github.com/Hinkolas/skali/internal/gitsource"
	"github.com/Hinkolas/skali/internal/journal"
	"github.com/Hinkolas/skali/internal/kubernetes"
	"github.com/Hinkolas/skali/internal/plan"
	"github.com/Hinkolas/skali/internal/redact"
	"github.com/Hinkolas/skali/internal/revision"
	"github.com/Hinkolas/skali/internal/store"
	"github.com/Hinkolas/skali/internal/utils"
	"github.com/Hinkolas/skali/internal/valuestore"
)

var (
	// ErrDestructiveChange: the plan removes or destroys service state and
	// the caller did not explicitly allow it.
	ErrDestructiveChange = errors.New("deploy: the plan contains destructive changes")
	// ErrRegistryDisabled: artifact work is required but no managed
	// registry is configured.
	ErrRegistryDisabled = errors.New("deploy: no managed registry configured")
	// Promotion source guards.
	ErrSourceEnvironmentNotFound = errors.New("deploy: source environment not found")
	ErrSameEnvironment           = errors.New("deploy: source and target environments are the same")
	ErrSourceProjectMismatch     = errors.New("deploy: source environment belongs to another project")
	ErrNoActiveRevision          = errors.New("deploy: source environment has no active revision")
)

// UnsupportedCapabilitiesError: the revision needs capabilities this
// installation does not declare.
type UnsupportedCapabilitiesError struct{ Missing []string }

func (e *UnsupportedCapabilitiesError) Error() string {
	return "deploy: this installation cannot run the definition; missing capabilities: " +
		strings.Join(e.Missing, ", ")
}

// UnsupportedBucketPolicyError: an authored bucket field whose policy has
// not landed yet (public access, versioning, and lifecycle
// rules remain later policies built on the same substrate). Rejected fast
// at deploy open, like a missing capability; the authoring schema keeps the
// field so definitions stay portable.
type UnsupportedBucketPolicyError struct {
	Bucket string
	Field  string
}

func (e *UnsupportedBucketPolicyError) Error() string {
	return "deploy: buckets." + e.Bucket + ": " + e.Field +
		" is not enforced yet and is refused rather than silently ignored; quotas.storage is the enforced quota (see docs/buckets.md, Quotas)"
}

// validateBucketPolicies enforces the v1 bucket product surface: private
// visibility, storage quota, versioning disabled.
func validateBucketPolicies(definition compiler.ProjectDefinition) error {
	keys := make([]string, 0, len(definition.Buckets))
	for key := range definition.Buckets {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		bucket := definition.Buckets[key]
		switch {
		case bucket.Visibility == "public-read":
			return &UnsupportedBucketPolicyError{Bucket: key, Field: "visibility: public-read"}
		case bucket.Versioning == "enabled":
			return &UnsupportedBucketPolicyError{Bucket: key, Field: "versioning: enabled"}
		case bucket.ObjectQuota > 0:
			return &UnsupportedBucketPolicyError{Bucket: key, Field: "quotas.objects"}
		case bucket.MaxObjectSizeBytes > 0:
			return &UnsupportedBucketPolicyError{Bucket: key, Field: "quotas.maxObjectSize"}
		case bucket.ExpireNoncurrentVersionsAfterSec > 0:
			return &UnsupportedBucketPolicyError{Bucket: key, Field: "lifecycle.expireNoncurrentVersionsAfter"}
		}
	}
	return nil
}

// MissingBuildInputError: a build-sourced application arrived without its
// client-computed input hashes.
type MissingBuildInputError struct{ Application string }

func (e *MissingBuildInputError) Error() string {
	return "deploy: application " + e.Application + " uses a build source but no build input hashes were submitted"
}

// PlatformMismatchError: an application's image targets none of the
// platforms it may run on, so it could not run on any allowed node. For a
// build source that is the submitted build platform against the declared
// platforms intersected with the observed cluster platforms; for an image
// source it is the declared platforms against the cluster platforms.
type PlatformMismatchError struct {
	Application string
	Submitted   string
	Declared    []string
	Cluster     []string
}

func (e *PlatformMismatchError) Error() string {
	cluster := " but the cluster's application nodes run " + strings.Join(e.Cluster, ", ")
	if e.Submitted == "" {
		return "deploy: application " + e.Application + " supports only " +
			strings.Join(e.Declared, ", ") + cluster
	}
	message := "deploy: application " + e.Application + " would be built for " + e.Submitted
	if len(e.Declared) > 0 {
		message += " but declares platforms " + strings.Join(e.Declared, ", ") +
			" and the cluster's application nodes run " + strings.Join(e.Cluster, ", ")
	} else {
		message += cluster
	}
	return message +
		"; upgrade the skali CLI (newer versions build for the cluster platform automatically) or pass a matching --platform"
}

// ArtifactsIncompleteError: completion was requested before every artifact
// verified.
type ArtifactsIncompleteError struct{ Missing []string }

func (e *ArtifactsIncompleteError) Error() string {
	return "deploy: artifacts are not verified for: " + strings.Join(e.Missing, ", ")
}

// BuildInput carries the client-computed hashes of one build-sourced
// application; the input hash is the artifact dedup key.
type BuildInput struct {
	InputHash  string `json:"input_hash"`
	ConfigHash string `json:"config_hash"`
	Platform   string `json:"platform"`
}

// LocalApplication declares one application the client runs on the host
// during a dev session: it builds nothing and ships no artifact, and the
// reconciler intercepts its Service to the declared host ports instead of
// running a Deployment. Ports is keyed by manifest port name.
type LocalApplication struct {
	Ports map[string]int32 `json:"ports,omitempty"`
}

// LocalApplicationsUnsupportedError: the request declared local
// applications in a context that cannot intercept them.
type LocalApplicationsUnsupportedError struct{ Reason string }

func (e *LocalApplicationsUnsupportedError) Error() string {
	return "deploy: local applications " + e.Reason
}

// UnknownLocalApplicationError: a declared local application is not in the
// definition.
type UnknownLocalApplicationError struct{ Application string }

func (e *UnknownLocalApplicationError) Error() string {
	return "deploy: local application " + e.Application + " is not declared in the project definition"
}

// InvalidInterceptPortsError: the declared host ports cannot cover the
// application's rendered service ports.
type InvalidInterceptPortsError struct {
	Application string
	Detail      string
}

func (e *InvalidInterceptPortsError) Error() string {
	return "deploy: local application " + e.Application + " " + e.Detail
}

// VolumeShrinkError: a candidate revision declares an application volume
// smaller than the active revision's. Kubernetes rejects claim shrinks
// outright, so the deploy refuses up front with the volume named instead
// of failing mid-rollout on a rejected apply.
type VolumeShrinkError struct {
	Application string
	Volume      string
	FromBytes   int64
	ToBytes     int64
}

func (e *VolumeShrinkError) Error() string {
	return fmt.Sprintf("deploy: volume %s.%s cannot shrink from %d to %d bytes; volumes only grow",
		e.Application, e.Volume, e.FromBytes, e.ToBytes)
}

// ArtifactAction is one per-application decision taken at open: reuse a
// verified artifact, build, or import. Stored on the deployment row so
// completion re-reads decisions instead of trusting the client.
type ArtifactAction struct {
	Application string    `json:"application"`
	Action      string    `json:"action"` // reuse | build | import
	Kind        string    `json:"kind"`   // revision artifact kind
	ArtifactID  uuid.UUID `json:"artifact_id,omitzero"`
	BuildID     uuid.UUID `json:"build_id,omitzero"`
	Upstream    string    `json:"upstream,omitempty"`
	InputHash   string    `json:"input_hash,omitempty"`
	Platform    string    `json:"platform,omitempty"`
	// Reference and Digest are set for reuse actions so clients can report
	// what is being reused.
	Reference string `json:"reference,omitempty"`
	Digest    string `json:"digest,omitempty"`
}

// PlanInput are the shared inputs of plan preview and open.
type PlanInput struct {
	EnvironmentID       uuid.UUID
	DefinitionVersionID uuid.UUID
	// FromEnvironmentID promotes the source environment's active revision:
	// its definition version and artifact set are reused verbatim while
	// values resolve for the target environment. Mutually exclusive with
	// DefinitionVersionID and BuildInputs.
	FromEnvironmentID uuid.UUID
	// Redeploy re-deploys the environment's own active revision: the same
	// definition version and artifact set, re-rendered with the
	// environment's current values. A promotion whose source is the target
	// itself, so no bundle and no build machinery; unlike a promotion it
	// preserves the environment's intercept set instead of clearing it.
	// Mutually exclusive with DefinitionVersionID, FromEnvironmentID, and
	// BuildInputs.
	Redeploy bool
	// CandidateID selects a staged values batch; uuid.Nil plans against
	// current values.
	CandidateID uuid.UUID
	BuildInputs map[string]BuildInput
	// NodePlatforms are the observed cluster platforms; empty skips the
	// platform guard (observation not synced, or an api-only server).
	NodePlatforms []string
	// Rebuild ignores artifact reuse entirely: every build-sourced
	// application builds again and every image source re-imports, so moved
	// upstream tags and refreshed base images are picked up.
	Rebuild bool
	// LocalApplications declares the applications this deploy runs on the
	// host (skali dev interception). The set REPLACES the environment's
	// stored intercepts at promotion; an absent map clears them.
	LocalApplications map[string]LocalApplication
	// ManagedCluster rejects LocalApplications outright: interception
	// exists only on the local platform, where CLI and server versions are
	// locked together.
	ManagedCluster bool
	// PruneValues removes the stored values the definition no longer
	// references as part of this deployment: they show as prune rows in
	// the plan instead of the orphaned advisory, force a real deployment
	// window even when nothing else changed, and are unset in the
	// promotion transaction.
	PruneValues bool
	// UnenforcedVolumeSizes marks an installation whose application volume
	// class enforces no capacity (the local storage driver): declared
	// volume sizes are advisory there, and a definition that declares any
	// volume gets a warning flag on its preview. Never set on the dev
	// platform, where volumes are throwaway by design.
	UnenforcedVolumeSizes bool
}

// Preview is a computed plan with its artifact decisions; nothing is
// created or mutated.
type Preview struct {
	Warnings []diagnostic.Warning
	Plan     *plan.Plan
	Actions  []ArtifactAction
	// UpToDate: every artifact is reusable and the candidate revision
	// checksum equals the active revision. Deploying would be meaningless.
	UpToDate bool
	// Candidate is the revision the plan was computed against; its
	// checksum is only real when no placeholder artifacts were needed.
	Candidate *revision.Revision
	// Orphaned lists stored value names the definition no longer
	// references; they are ignored by deployments. Advisory only, and
	// empty when the plan prunes them instead.
	Orphaned []string
	// VolumeSizesUnenforced: the definition declares volumes but the
	// cluster's storage driver enforces no sizes (local-path quotas do not
	// exist). Advisory only.
	VolumeSizesUnenforced bool
}

type OpenInput struct {
	PlanInput
	Actor              string
	BuildExecutor      string
	AllowDestructive   bool
	Capabilities       []string
	RegistryConfigured bool
	Journal            *journal.Service
	// Force opens the deployment even when it is up to date; promotion then
	// stamps a workload restart so every application pod is recreated.
	// Stateful services are untouched: force recreates pods, never data.
	Force bool
	// BypassProtection records that the API consumed an environment
	// admin's explicit bypass of the promote-only policy or the lineage
	// check; the handler has already verified role and session freshness.
	BypassProtection bool
	// Source is the commit a direct deploy was built from, as the client
	// reported it; nil outside git. A promotion or redeploy ignores it and
	// carries the source of the revision it re-runs.
	Source *gitsource.Source
	// Lineage is the client's verdict on Source against the commit the
	// environment runs, which the handler already enforced; the run's
	// transcript states it.
	Lineage *gitsource.Lineage
}

// Opened is one accepted deployment: the coordination row, its run, and
// the work list the client executes. UpToDate short-circuits: nothing was
// created and there is nothing to do.
type Opened struct {
	Warnings   []diagnostic.Warning
	Deployment *store.Deployment
	RunID      uuid.UUID
	Plan       *plan.Plan
	Actions    []ArtifactAction
	UpToDate   bool
	// Orphaned lists stored value names the definition no longer
	// references; they are ignored by deployments. Advisory only.
	Orphaned []string
	// VolumeSizesUnenforced mirrors the preview's advisory: declared
	// volume sizes are not enforced on this cluster.
	VolumeSizesUnenforced bool
}

// PlanPreview validates the candidate server-side and returns the semantic
// and destructive plan without mutating anything (planning never stores
// values and never moves targets).
func (s *Service) PlanPreview(ctx context.Context, in PlanInput) (*Preview, error) {
	env, err := s.environment(ctx, in.EnvironmentID)
	if err != nil {
		return nil, err
	}
	if in.FromEnvironmentID != uuid.Nil || in.Redeploy {
		src, err := s.resolveReuseSource(ctx, env, &in)
		if err != nil {
			return nil, err
		}
		definitionVersion, definition, err := s.loadDefinition(ctx, env, in.DefinitionVersionID)
		if err != nil {
			return nil, err
		}
		preview, err := s.reusePreview(ctx, env, definitionVersion, definition, in, src)
		if err != nil {
			return nil, err
		}
		preview.VolumeSizesUnenforced = in.UnenforcedVolumeSizes && declaresVolumes(definition)
		return preview, nil
	}
	definitionVersion, definition, err := s.loadDefinition(ctx, env, in.DefinitionVersionID)
	if err != nil {
		return nil, err
	}
	if err := validateLocalApplications(definition, in); err != nil {
		return nil, err
	}
	preview, err := s.preview(ctx, env, definitionVersion, definition, in)
	if err != nil {
		return nil, err
	}
	preview.VolumeSizesUnenforced = in.UnenforcedVolumeSizes && declaresVolumes(definition)
	return preview, nil
}

// declaresVolumes reports whether any application of the definition
// declares a persistent volume.
func declaresVolumes(definition compiler.ProjectDefinition) bool {
	for _, application := range definition.Applications {
		if len(application.Volumes) > 0 {
			return true
		}
	}
	return false
}

// resolveReuseSource loads the artifact-reuse source of a promotion or a
// redeploy and mutates the input in place: the definition version becomes
// the source revision's, and a redeploy carries the environment's stored
// intercept set forward (a promotion clears it, stating the whole truth
// with an empty set). Callers pass in.LocalApplications on to the preview
// and the deployment row.
func (s *Service) resolveReuseSource(ctx context.Context, env store.Environment, in *PlanInput) (*promotionSource, error) {
	if len(in.LocalApplications) > 0 {
		reason := "cannot be combined with a promotion"
		if in.Redeploy {
			reason = "cannot be combined with a redeploy"
		}
		return nil, &LocalApplicationsUnsupportedError{Reason: reason}
	}
	if in.Redeploy {
		src, err := s.loadSourceRevision(ctx, env, env.ID)
		if err != nil {
			return nil, err
		}
		locals, err := s.loadLocalApplications(ctx, in.EnvironmentID)
		if err != nil {
			return nil, err
		}
		in.DefinitionVersionID = src.DefinitionVersionID
		in.LocalApplications = locals
		return src, nil
	}
	src, err := s.loadPromotionSource(ctx, env, in.FromEnvironmentID)
	if err != nil {
		return nil, err
	}
	in.DefinitionVersionID = src.DefinitionVersionID
	return src, nil
}

// reusePreview finishes the preview of a promotion or a redeploy over the
// source's artifact set. A redeploy carries the environment's stored
// intercepts forward and re-runs its active revision, both read with the
// source; a promotion compares the stored intercepts with its empty set.
func (s *Service) reusePreview(ctx context.Context, env store.Environment, definitionVersion store.DefinitionVersion,
	definition compiler.ProjectDefinition, in PlanInput, src *promotionSource) (*Preview, error) {
	changed, active := false, src.Revision
	if !in.Redeploy {
		var err error
		if changed, err = s.interceptsChanged(ctx, env.ID, in.LocalApplications); err != nil {
			return nil, err
		}
		active = nil
	}
	return s.finishPreview(ctx, env, definitionVersion, definition, in.CandidateID, src.Actions, src.Artifacts,
		true, in.LocalApplications, changed, in.PruneValues, active)
}

// loadLocalApplications reads the environment's stored intercept rows back
// into the local-application set a redeploy carries forward.
func (s *Service) loadLocalApplications(ctx context.Context, environmentID uuid.UUID) (map[string]LocalApplication, error) {
	rows, err := s.st.ListEnvironmentIntercepts(ctx, environmentID)
	if err != nil {
		return nil, fmt.Errorf("deploy: list intercepts: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	locals := make(map[string]LocalApplication, len(rows))
	for _, row := range rows {
		var ports map[string]int32
		if err := json.Unmarshal(row.Ports, &ports); err != nil {
			return nil, fmt.Errorf("deploy: decode intercept ports for %s: %w", row.ApplicationKey, err)
		}
		locals[row.ApplicationKey] = LocalApplication{Ports: ports}
	}
	return locals, nil
}

// Open starts one deployment: it re-runs the plan gate, creates the run
// and the coordination row, journals the validation and value steps, and
// materializes pending artifact and build records for the client's work
// list. The environment's values, target, and active revision stay
// untouched until completion.
func (s *Service) Open(ctx context.Context, in OpenInput) (*Opened, error) {
	env, err := s.environment(ctx, in.EnvironmentID)
	if err != nil {
		return nil, err
	}
	var src *promotionSource
	if in.FromEnvironmentID != uuid.Nil || in.Redeploy {
		if src, err = s.resolveReuseSource(ctx, env, &in.PlanInput); err != nil {
			return nil, err
		}
	}
	definitionVersion, definition, err := s.loadDefinition(ctx, env, in.DefinitionVersionID)
	if err != nil {
		return nil, err
	}
	if err := validateLocalApplications(definition, in.PlanInput); err != nil {
		return nil, err
	}
	// The in-flight gate first: with a window already open, every other
	// verdict (plan, values, capabilities) would mislead. The partial
	// unique index still backs this against races.
	if preparing, err := s.st.GetPreparingDeploymentForEnvironment(ctx, in.EnvironmentID); err == nil {
		return nil, preparingInFlight(preparing)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("deploy: check in-flight deployment: %w", err)
	}
	if err := s.checkOpenable(ctx, env); err != nil {
		return nil, err
	}
	// An environment an incomplete restore holds is refused before anything
	// is built: Promote would refuse it anyway, after the work.
	if err := s.checkRestoreHold(ctx, in.EnvironmentID); err != nil {
		return nil, err
	}
	if missing := missingCapabilities(revision.RequiredCapabilities(definition), in.Capabilities); len(missing) > 0 {
		return nil, &UnsupportedCapabilitiesError{Missing: missing}
	}
	if err := validateBucketPolicies(definition); err != nil {
		return nil, err
	}
	var preview *Preview
	if src != nil {
		preview, err = s.reusePreview(ctx, env, definitionVersion, definition, in.PlanInput, src)
	} else {
		preview, err = s.preview(ctx, env, definitionVersion, definition, in.PlanInput)
	}
	if err != nil {
		return nil, err
	}
	preview.VolumeSizesUnenforced = in.UnenforcedVolumeSizes && declaresVolumes(definition)
	if preview.Plan.Destructive() && !in.AllowDestructive {
		return nil, ErrDestructiveChange
	}
	if preview.UpToDate && !in.Force {
		return &Opened{
			Plan: preview.Plan, Actions: preview.Actions, UpToDate: true, Warnings: preview.Warnings,
			Orphaned: preview.Orphaned, VolumeSizesUnenforced: preview.VolumeSizesUnenforced,
		}, nil
	}
	needsArtifactWork := false
	for _, action := range preview.Actions {
		if action.Action != "reuse" {
			needsArtifactWork = true
		}
	}
	if needsArtifactWork && !in.RegistryConfigured {
		return nil, ErrRegistryDisabled
	}

	// A direct deploy records the commit it was built from; a promotion or
	// redeploy re-runs a revision, so it carries that revision's commit.
	source := in.Source
	if src != nil {
		live, err := s.revisionSource(ctx, src.RevisionID)
		if err != nil {
			return nil, err
		}
		source = live.source()
	}

	// The run records what the deployer confirmed; promotion replaces the
	// plan with the stored revision's.
	document := RunDeployment{Source: source}
	document.setPlan(preview.Plan, preview.Candidate)
	if src != nil && !in.Redeploy {
		document.FromEnvironment = src.Environment
	}
	if in.Force {
		document.Restarts = restartedApplications(preview.Candidate)
	}
	encoded, err := document.encode()
	if err != nil {
		return nil, err
	}
	run, err := in.Journal.BeginRun(ctx, journal.RunInput{
		Kind:             "deployment",
		ProjectID:        env.ProjectID,
		EnvironmentID:    env.ID,
		Actor:            in.Actor,
		BypassProtection: in.BypassProtection,
		Deployment:       encoded,
	})
	if errors.Is(err, journal.ErrRunConflict) {
		return nil, s.inFlight(ctx, in.EnvironmentID)
	}
	if err != nil {
		return nil, err
	}

	opened, err := s.openUnderRun(ctx, in, env, run.ID, preview, source)
	if err != nil {
		return nil, s.abandonOpen(ctx, in.Journal, run.ID, err)
	}
	return opened, nil
}

// abandonOpen closes what a failed Open left behind: the window, when its
// deployment row was already created, and the run either way. It runs
// detached and bounded, since the failure may well be that the request is
// gone, and a run left running or a row left preparing would hold the
// environment until the stale sweep.
func (s *Service) abandonOpen(ctx context.Context, jsvc *journal.Service, runID uuid.UUID, cause error) error {
	ctx, cancel := detached(ctx)
	defer cancel()
	deployment, err := s.st.GetDeploymentByRunID(ctx, &runID)
	if err == nil {
		if err := s.FailDeployment(ctx, deployment.ID, jsvc, cause.Error()); err != nil &&
			!errors.Is(err, ErrInvalidDeploymentTransition) {
			return fmt.Errorf("deploy: close deployment after failed open: %w (original: %w)", err, cause)
		}
		return cause
	}
	if err := jsvc.FailRun(ctx, runID, nil, cause.Error()); err != nil &&
		!errors.Is(err, journal.ErrInvalidTransition) {
		return fmt.Errorf("deploy: close run after failed open: %w (original: %w)", err, cause)
	}
	return cause
}

func (s *Service) openUnderRun(ctx context.Context, in OpenInput, env store.Environment, runID uuid.UUID, preview *Preview,
	source *gitsource.Source) (*Opened, error) {
	redactor, err := s.values.Redactor(ctx, env.ID, in.CandidateID)
	if err != nil {
		return nil, err
	}

	// Materialize the client's work list: a pending artifact per build or
	// import, plus a running build record per build (the builds table, not
	// the journal, drives their staleness).
	actions := make([]ArtifactAction, len(preview.Actions))
	copy(actions, preview.Actions)
	for index := range actions {
		action := &actions[index]
		if action.Action == "reuse" {
			continue
		}
		pending, err := s.artifacts.CreatePending(ctx, artifactstore.Pending{
			ProjectID:   env.ProjectID,
			Application: action.Application,
			Kind:        action.Kind,
			Upstream:    action.Upstream,
			ContextHash: action.InputHash,
		})
		if err != nil {
			return nil, err
		}
		action.ArtifactID = pending.ID
	}

	encodedActions, err := json.Marshal(actions)
	if err != nil {
		return nil, fmt.Errorf("deploy: encode actions: %w", err)
	}
	var encodedSource json.RawMessage
	if source != nil {
		if encodedSource, err = json.Marshal(source); err != nil {
			return nil, fmt.Errorf("deploy: encode source: %w", err)
		}
	}
	var encodedLocals json.RawMessage
	if len(in.LocalApplications) > 0 {
		if encodedLocals, err = json.Marshal(in.LocalApplications); err != nil {
			return nil, fmt.Errorf("deploy: encode local applications: %w", err)
		}
	}
	deployment, err := s.CreateDeployment(ctx, NewDeployment{
		ProjectID:           env.ProjectID,
		EnvironmentID:       env.ID,
		DefinitionVersionID: in.DefinitionVersionID,
		CandidateID:         in.CandidateID,
		RunID:               runID,
		Actor:               in.Actor,
		BuildExecutor:       in.BuildExecutor,
		Actions:             encodedActions,
		Restart:             in.Force,
		LocalApplications:   encodedLocals,
		PruneValues:         in.PruneValues,
		BypassProtection:    in.BypassProtection,
		FromEnvironmentID:   in.FromEnvironmentID,
		Source:              encodedSource,
	})
	if err != nil {
		return nil, err
	}
	built := false
	for index := range actions {
		action := &actions[index]
		if action.Action != "build" {
			continue
		}
		built = true
		build, err := s.builds.CreateLocal(ctx, buildstore.Local{
			ProjectID:    env.ProjectID,
			DeploymentID: deployment.ID,
			Application:  action.Application,
			Platform:     action.Platform,
			ContextHash:  action.InputHash,
			ConfigHash:   in.BuildInputs[action.Application].ConfigHash,
			ArtifactID:   action.ArtifactID,
			RunID:        runID,
			StepKey:      "artifacts." + action.Application + ".build",
		})
		if err != nil {
			return nil, err
		}
		action.BuildID = build.ID
	}
	if built {
		// The build records' ids join the stored work list.
		encodedActions, err = json.Marshal(actions)
		if err != nil {
			return nil, fmt.Errorf("deploy: encode actions: %w", err)
		}
		if err := s.st.SetDeploymentActions(ctx, store.SetDeploymentActionsParams{
			ID: deployment.ID, Actions: encodedActions,
		}); err != nil {
			return nil, fmt.Errorf("deploy: store actions: %w", err)
		}
		deployment.Actions = encodedActions
	}

	// The server-owned opening steps of the transcript tree.
	if err := s.instantStep(ctx, in.Journal, runID, redactor, "validate", "Validate project definition",
		"definition "+utils.ShortChecksum(preview.Candidate.DefinitionHash)+" validated"); err != nil {
		return nil, err
	}
	if source != nil {
		if err := s.instantStep(ctx, in.Journal, runID, redactor, "source", "Record source",
			describeSource(source, in.Lineage)); err != nil {
			return nil, err
		}
	}
	for _, warning := range preview.Warnings {
		if err := s.instantStep(ctx, in.Journal, runID, redactor, warning.Code, "Backup policy warning", warning.Message); err != nil {
			return nil, err
		}
	}
	valuesLine := "using current environment values"
	if in.CandidateID != uuid.Nil {
		staged := countCandidate(ctx, s.values, env.ID, in.CandidateID)
		valuesLine = fmt.Sprintf("%d values staged", staged)
	}
	if err := s.instantStep(ctx, in.Journal, runID, redactor, "values", "Prepare environment values", valuesLine); err != nil {
		return nil, err
	}
	if _, err := in.Journal.EnsureStep(ctx, runID, nil, "artifacts", "Prepare artifacts"); err != nil {
		return nil, err
	}

	return &Opened{
		Warnings:              preview.Warnings,
		Deployment:            deployment,
		RunID:                 runID,
		Plan:                  preview.Plan,
		Actions:               actions,
		Orphaned:              preview.Orphaned,
		VolumeSizesUnenforced: preview.VolumeSizesUnenforced,
	}, nil
}

// ErrDeploymentCompleting: a completion for this deployment is already
// running; the caller should attach to its run.
var ErrDeploymentCompleting = errors.New("deploy: the deployment is already completing")

// ErrShuttingDown: the daemon is draining for shutdown and starts no new
// completion; the client retries against the next daemon.
var ErrShuttingDown = errors.New("deploy: the daemon is shutting down")

// errInterrupted marks a completion that shutdown stopped between stages.
// Nothing was failed or discarded: the deployment stays preparing and the
// next boot resumes it.
var errInterrupted = errors.New("deploy: completion interrupted by daemon shutdown")

// completion is the hand-off from the request-bound half of Complete to the
// half that runs on the service lifetime.
type completion struct {
	deploymentID uuid.UUID
	runID        uuid.UUID
	jsvc         *journal.Service
	actions      []ArtifactAction
	in           ExecuteInput
}

// Complete closes the artifact window and returns the deployment's run:
// every recorded action must reference a verified artifact, then revision
// creation, promotion, and the rollout handoff run under that run on the
// service lifetime context, not the caller's. A client that gives up on the
// request cannot strand the promotion or its cleanup; it follows the run
// instead. A second call while the first is still promoting returns
// ErrDeploymentCompleting. Failure leaves values, target, and active
// revision untouched.
func (s *Service) Complete(ctx context.Context, deploymentID uuid.UUID, jsvc *journal.Service) (uuid.UUID, error) {
	c, err := s.beginComplete(ctx, deploymentID, jsvc)
	if err != nil {
		return uuid.Nil, err
	}
	go s.runCompletion(c)
	return c.runID, nil
}

// beginComplete is the request-bound half: validation, run resolution, and
// closing the artifacts step. On success the deployment is claimed and the
// caller owns the release.
func (s *Service) beginComplete(ctx context.Context, deploymentID uuid.UUID, jsvc *journal.Service) (*completion, error) {
	deployment, err := s.GetDeployment(ctx, deploymentID)
	if err != nil {
		return nil, err
	}
	if deployment.Status != string(DeploymentPreparing) {
		return nil, fmt.Errorf("%w: %s deployments cannot complete", ErrInvalidDeploymentTransition, deployment.Status)
	}
	if err := s.tryClaim(deploymentID); err != nil {
		return nil, err
	}
	c, err := s.prepareCompletion(ctx, deployment, jsvc)
	if err == nil {
		// Closing the artifacts step is the durable mark that the client's
		// part is over: from here the daemon owns the deployment, and a
		// restart resumes it (see RecoverOnBoot).
		err = s.closeArtifactsStep(ctx, jsvc, c.runID, c.in.redactor, c.actions)
	}
	if err != nil {
		s.release(deploymentID)
		return nil, err
	}
	return c, nil
}

func (s *Service) prepareCompletion(ctx context.Context, deployment *store.Deployment, jsvc *journal.Service) (*completion, error) {
	var actions []ArtifactAction
	if err := json.Unmarshal(deployment.Actions, &actions); err != nil {
		return nil, fmt.Errorf("deploy: decode actions: %w", err)
	}

	records := make(map[string]*store.Artifact, len(actions))
	var missing []string
	for _, action := range actions {
		record, err := s.artifacts.Get(ctx, action.ArtifactID)
		if err != nil || artifact.Phase(record.Phase) != artifact.PhaseVerified {
			missing = append(missing, action.Application)
			continue
		}
		records[action.Application] = record
	}
	if len(missing) > 0 {
		return nil, &ArtifactsIncompleteError{Missing: missing}
	}

	runID := uuid.Nil
	if deployment.RunID != nil {
		runID = *deployment.RunID
	} else {
		// The journal never drives: if its rows were removed mid-window,
		// the remaining stages still run under a fresh run.
		input := journal.RunInput{
			Kind: "deployment", ProjectID: deployment.ProjectID,
			EnvironmentID: deployment.EnvironmentID, Actor: deployment.Actor,
			BypassProtection: deployment.BypassProtection,
		}
		run, err := jsvc.BeginRun(ctx, input)
		if errors.Is(err, journal.ErrRunConflict) {
			// Another run holds the environment: journal the remaining
			// stages under it instead of a second row. The journal still
			// never drives, so a lookup that finds nothing journals them
			// under a run that never starts.
			if existing, lookupErr := s.st.GetRunningRunByEnvironment(ctx, &deployment.EnvironmentID); lookupErr == nil {
				run, err = &existing, nil
			} else {
				run, err = jsvc.CreateRun(ctx, input)
			}
		}
		if err != nil {
			return nil, err
		}
		runID = run.ID
	}

	candidateID := uuid.Nil
	if deployment.CandidateID != nil {
		candidateID = *deployment.CandidateID
	}
	// One redactor serves the artifacts step and every later stage: the
	// environment's current secrets plus the candidate's staged ones.
	redactor, err := s.values.Redactor(ctx, deployment.EnvironmentID, candidateID)
	if err != nil {
		return nil, err
	}
	// The intercept set is re-read from the row, like actions: completion
	// never trusts the client's view of what was opened.
	var locals map[string]LocalApplication
	if len(deployment.LocalApplications) > 0 {
		if err := json.Unmarshal(deployment.LocalApplications, &locals); err != nil {
			return nil, fmt.Errorf("deploy: decode local applications: %w", err)
		}
	}
	actionPlatforms := make(map[string]string, len(actions))
	for _, action := range actions {
		if action.Platform != "" {
			actionPlatforms[action.Application] = action.Platform
		}
	}
	return &completion{
		deploymentID: deployment.ID,
		runID:        runID,
		jsvc:         jsvc,
		actions:      actions,
		in: ExecuteInput{
			ProjectID:           deployment.ProjectID,
			EnvironmentID:       deployment.EnvironmentID,
			DefinitionVersionID: deployment.DefinitionVersionID,
			CandidateID:         candidateID,
			Resolver:            &artifactstore.RecordResolver{Records: records},
			Journal:             jsvc,
			Actor:               deployment.Actor,
			Restart:             deployment.Restart,
			DeploymentID:        deployment.ID,
			LocalApplications:   locals,
			PruneValues:         deployment.PruneValues,
			ActionPlatforms:     actionPlatforms,
			redactor:            redactor,
			resumable:           true,
		},
	}, nil
}

// runCompletion drives finishComplete on the service lifetime and releases
// the claim; failures are journaled on the run, so the log line is only a
// trace.
func (s *Service) runCompletion(c *completion) {
	defer s.release(c.deploymentID)
	ctx := s.lifetime()
	_, err := s.finishComplete(ctx, c)
	switch {
	case errors.Is(err, errInterrupted):
		slog.WarnContext(ctx, "deploy: completion interrupted by shutdown; the next boot resumes it",
			"deployment", c.deploymentID, "run", c.runID, "err", err)
	case err != nil:
		slog.WarnContext(ctx, "deploy: complete deployment", "deployment", c.deploymentID, "run", c.runID, "err", err)
	}
}

// finishComplete is the half that moves state: revision, promotion, and the
// rollout handoff, with the deployment marked failed on any error but an
// interruption by shutdown, which leaves it for the next boot to resume.
// The failure mark runs detached from ctx so that it lands even when ctx
// ended for another reason.
func (s *Service) finishComplete(ctx context.Context, c *completion) (*ExecuteResult, error) {
	result, err := s.runStages(ctx, c.runID, c.in)
	if errors.Is(err, errInterrupted) {
		return result, err
	}
	if err != nil {
		// Promotion marks the deployment promoted inside its own
		// transaction, so a failure after that point (journal writes on the
		// way to the rollout handoff) finds a row the kernel already owns:
		// the target moved, and calling it failed would be a lie the
		// lifecycle machine correctly refuses.
		dctx, cancel := detached(ctx)
		defer cancel()
		if statusErr := s.setDeploymentStatus(dctx, c.deploymentID, DeploymentFailed, uuid.Nil); statusErr != nil &&
			!errors.Is(statusErr, ErrInvalidDeploymentTransition) {
			return result, fmt.Errorf("deploy: mark deployment failed: %w (original: %w)", statusErr, err)
		}
		return result, err
	}
	return result, nil
}

// FailDeployment closes an open artifact window as failed: pending
// artifacts are abandoned, running builds fail, the staged candidate is
// discarded, and the run finishes failed with reason as its one-line
// summary (the client's build error, or why the daemon gave up on the
// window). Values, target, and active revision are untouched by
// construction.
func (s *Service) FailDeployment(ctx context.Context, deploymentID uuid.UUID, jsvc *journal.Service, reason string) error {
	return s.closeDeployment(ctx, deploymentID, jsvc, DeploymentFailed, reason)
}

// CancelDeployment is FailDeployment with cancellation semantics.
func (s *Service) CancelDeployment(ctx context.Context, deploymentID uuid.UUID, jsvc *journal.Service) error {
	return s.closeDeployment(ctx, deploymentID, jsvc, DeploymentCancelled, "")
}

func (s *Service) closeDeployment(ctx context.Context, deploymentID uuid.UUID, jsvc *journal.Service, to DeploymentStatus, failure string) error {
	// Closing is all-or-nothing from the caller's point of view: a client
	// that disconnects after asking for it must not leave the row claimed
	// but the run still running.
	ctx, cancel := detached(ctx)
	defer cancel()
	deployment, err := s.GetDeployment(ctx, deploymentID)
	if err != nil {
		return err
	}
	// Claim the terminal state first; a concurrent Complete loses cleanly.
	if err := s.setDeploymentStatus(ctx, deploymentID, to, uuid.Nil); err != nil {
		return err
	}
	var actions []ArtifactAction
	if err := json.Unmarshal(deployment.Actions, &actions); err != nil {
		return fmt.Errorf("deploy: decode actions: %w", err)
	}
	for _, action := range actions {
		if action.Action == "reuse" {
			continue
		}
		if err := s.artifacts.Abandon(ctx, action.ArtifactID); err != nil &&
			!errors.Is(err, artifactstore.ErrInvalidTransition) && !errors.Is(err, artifactstore.ErrNotFound) {
			return err
		}
	}
	builds, err := s.builds.ListForDeployment(ctx, deploymentID)
	if err != nil {
		return err
	}
	buildOutcome := buildstore.StatusFailed
	if to == DeploymentCancelled {
		buildOutcome = buildstore.StatusCancelled
	}
	for _, build := range builds {
		if build.Status != "running" {
			continue
		}
		if err := s.builds.Finish(ctx, build.ID, buildOutcome); err != nil {
			return err
		}
	}
	// The failure reason may echo the candidate's staged secrets, so the
	// redactor is built while the candidate still exists. Best-effort: a
	// redactor that cannot be built must not leave the run running, so the
	// reason is then dropped rather than stored unredacted.
	var redactor *redact.Redactor
	if to == DeploymentFailed && deployment.RunID != nil {
		candidateID := uuid.Nil
		if deployment.CandidateID != nil {
			candidateID = *deployment.CandidateID
		}
		if built, err := s.values.Redactor(ctx, deployment.EnvironmentID, candidateID); err == nil {
			redactor = built
		} else {
			slog.WarnContext(ctx, "deploy: build redactor for failure reason", "deployment", deploymentID, "err", err)
			failure = ""
		}
	}
	if deployment.CandidateID != nil {
		if err := s.values.DiscardCandidate(ctx, deployment.EnvironmentID, *deployment.CandidateID); err != nil {
			return err
		}
	}
	if deployment.RunID != nil {
		var err error
		if to == DeploymentCancelled {
			err = jsvc.FinishRun(ctx, *deployment.RunID, journal.RunCancelled)
		} else {
			err = jsvc.FailRun(ctx, *deployment.RunID, redactor, failure)
		}
		if err != nil && !errors.Is(err, journal.ErrInvalidTransition) && !errors.Is(err, journal.ErrNotFound) {
			return err
		}
	}
	return nil
}

// SweepStaleDeployments fails preparing deployments whose client stopped
// reporting (no build heartbeat or artifact verification touched the row
// within the timeout).
func (s *Service) SweepStaleDeployments(ctx context.Context, jsvc *journal.Service, timeout time.Duration) (int, error) {
	rows, err := s.st.ListStalePreparingDeployments(ctx, time.Now().Add(-timeout))
	if err != nil {
		return 0, fmt.Errorf("deploy: list stale deployments: %w", err)
	}
	swept := 0
	for _, row := range rows {
		if err := s.FailDeployment(ctx, row.ID, jsvc, "the client stopped reporting build progress"); err != nil {
			if errors.Is(err, ErrInvalidDeploymentTransition) {
				continue
			}
			return swept, err
		}
		swept++
	}
	return swept, nil
}

// resumeStepKey journals that a restarted daemon picked a completion back
// up. A run that already carries it was interrupted twice and is failed
// instead, so a completion that brings the daemon down cannot loop.
const resumeStepKey = "resume"

// RecoverOnBoot picks up every preparing deployment whose completion the
// previous daemon owned when it stopped: the artifacts step of its run
// already succeeded, so the client's part was over and no client will ever
// finish the row. Everything the completion needs is persisted (the
// verified artifacts, the staged candidate, the run), and promotion is the
// one atomic step, so the completion runs again from revision creation on
// the service lifetime. A deployment that cannot resume (an artifact is
// gone, or this is its second interruption) is failed instead, which
// closes its run so the environment is free again. The journal's own
// recovery must run first: it fails the attempts the previous daemon left
// running. SetLifetime and SetEnqueuer must be wired before.
func (s *Service) RecoverOnBoot(ctx context.Context, jsvc *journal.Service) (resumed, failed int, err error) {
	rows, err := s.st.ListServerOwnedPreparingDeployments(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("deploy: list interrupted deployments: %w", err)
	}
	for _, row := range rows {
		reason, err := s.resume(ctx, &row, jsvc)
		if err != nil {
			return resumed, failed, err
		}
		if reason == "" {
			resumed++
			continue
		}
		if row.RunID != nil {
			if redactor, err := s.values.Redactor(ctx, row.EnvironmentID, uuid.Nil); err == nil {
				if err := s.instantStep(ctx, jsvc, *row.RunID, redactor, "restart", "Daemon restarted",
					"deployment failed: "+reason); err != nil {
					slog.WarnContext(ctx, "deploy: journal restart diagnostic", "run", *row.RunID, "err", err)
				}
			}
		}
		if err := s.FailDeployment(ctx, row.ID, jsvc, reason); err != nil {
			if errors.Is(err, ErrInvalidDeploymentTransition) {
				continue
			}
			return resumed, failed, err
		}
		failed++
	}
	return resumed, failed, nil
}

// resume starts the completion of one interrupted deployment in the
// background. It returns why the deployment cannot resume instead, and an
// error only when the journal cannot be read: one deployment that fails to
// resume must not keep the daemon from booting.
func (s *Service) resume(ctx context.Context, deployment *store.Deployment, jsvc *journal.Service) (string, error) {
	if deployment.RunID == nil {
		return "the daemon restarted while the deployment was completing", nil
	}
	steps, err := jsvc.StepStates(ctx, *deployment.RunID)
	if err != nil {
		return "", fmt.Errorf("deploy: read interrupted run: %w", err)
	}
	if _, ok := steps[resumeStepKey]; ok {
		return "the daemon restarted twice while the deployment was completing", nil
	}
	if err := s.tryClaim(deployment.ID); err != nil {
		return "", fmt.Errorf("deploy: claim interrupted deployment: %w", err)
	}
	c, err := s.prepareCompletion(ctx, deployment, jsvc)
	if err == nil {
		c.in.settled = map[string]bool{}
		for key, state := range steps {
			if state.Status == journal.StepSucceeded {
				c.in.settled[key] = true
			}
		}
		err = s.instantStep(ctx, jsvc, c.runID, c.in.redactor, resumeStepKey, "Daemon restarted",
			"the daemon restarted while the deployment was completing; resuming it")
	}
	if err != nil {
		s.release(deployment.ID)
		slog.WarnContext(ctx, "deploy: resume interrupted deployment", "deployment", deployment.ID, "err", err)
		var incomplete *ArtifactsIncompleteError
		if errors.As(err, &incomplete) {
			return "the daemon restarted while the deployment was completing, and the artifacts for " +
				strings.Join(incomplete.Missing, ", ") + " are no longer verified", nil
		}
		return "the daemon restarted while the deployment was completing and could not resume it", nil
	}
	go s.runCompletion(c)
	return "", nil
}

// TouchDeployment records artifact-window liveness.
func (s *Service) TouchDeployment(ctx context.Context, deploymentID uuid.UUID) error {
	if _, err := s.st.TouchDeployment(ctx, deploymentID); err != nil {
		return fmt.Errorf("deploy: touch deployment: %w", err)
	}
	return nil
}

// platformsOverlap reports whether a submitted platform string (possibly a
// comma-joined list) targets at least one observed cluster platform, i.e.
// whether the resulting image could run anywhere. Either side being empty
// means unknown and skips the guard: partial coverage is a deliberate
// client choice, only a fully unrunnable build is rejected.
func platformsOverlap(submitted string, cluster []string) bool {
	if submitted == "" || len(cluster) == 0 {
		return true
	}
	targets := make(map[string]struct{})
	for platform := range strings.SplitSeq(submitted, ",") {
		if platform = strings.TrimSpace(platform); platform != "" {
			targets[platform] = struct{}{}
		}
	}
	if len(targets) == 0 {
		return true
	}
	for _, platform := range cluster {
		if _, ok := targets[platform]; ok {
			return true
		}
	}
	return false
}

// splitPlatforms turns a submitted comma-joined platform string into a
// canonical set: trimmed, deduplicated, sorted. Empty input returns nil.
func splitPlatforms(submitted string) []string {
	var platforms []string
	for platform := range strings.SplitSeq(submitted, ",") {
		if platform = strings.TrimSpace(platform); platform != "" {
			platforms = append(platforms, platform)
		}
	}
	slices.Sort(platforms)
	return slices.Compact(platforms)
}

// intersectPlatforms intersects a declared platform set with the observed
// cluster platforms. Either side being empty means unknown and returns the
// other side unchanged, preserving the fail-open sentinel both carry.
func intersectPlatforms(declared, cluster []string) []string {
	if len(declared) == 0 {
		return cluster
	}
	if len(cluster) == 0 {
		return declared
	}
	var common []string
	for _, platform := range declared {
		if slices.Contains(cluster, platform) {
			common = append(common, platform)
		}
	}
	return common
}

// artifactPlatforms derives the platform set recorded on a revision
// artifact. A build's image runs on exactly the platforms it was built
// for; an image source runs on whatever the manifest declares. The
// candidate revision (preview) and the stored revision (Prepare) MUST
// derive it through this one function: the two revisions are compared by
// checksum to decide up-to-dateness, and any divergence would keep an
// environment permanently "not up to date".
func artifactPlatforms(source compiler.ApplicationSource, submitted string) []string {
	if source.Kind == "image" {
		return source.Platforms
	}
	return splitPlatforms(submitted)
}

// preview computes the plan and per-application artifact decisions without
// creating anything.
func (s *Service) preview(ctx context.Context, env store.Environment, definitionVersion store.DefinitionVersion,
	definition compiler.ProjectDefinition, in PlanInput) (*Preview, error) {

	actions := make([]ArtifactAction, 0, len(definition.Applications))
	artifacts := make(map[string]revision.Artifact, len(definition.Applications))
	allReuse := true
	for _, key := range utils.SortedKeys(definition.Applications) {
		if _, ok := in.LocalApplications[key]; ok {
			// Local applications build nothing and ship no artifact; the
			// revision records their absence and the kernel intercepts
			// their Service instead of running a Deployment.
			continue
		}
		source := definition.Applications[key].Source
		if source.Kind == "image" {
			if len(source.Platforms) > 0 && len(in.NodePlatforms) > 0 &&
				len(intersectPlatforms(source.Platforms, in.NodePlatforms)) == 0 {
				return nil, &PlatformMismatchError{Application: key, Declared: source.Platforms, Cluster: in.NodePlatforms}
			}
			upstream := source.Image
			row, err := s.st.GetVerifiedArtifactByUpstream(ctx, upstream)
			if in.Rebuild && err == nil {
				// Rebuild discards the reusable row: the upstream is
				// resolved and imported again, picking up a moved tag.
				err = pgx.ErrNoRows
			}
			switch {
			case err == nil:
				actions = append(actions, ArtifactAction{
					Application: key, Action: "reuse", Kind: row.Kind, ArtifactID: row.ID,
					Upstream: row.Upstream, Reference: row.Reference, Digest: *row.Digest,
				})
				artifacts[key] = revision.Artifact{
					Reference: row.Reference, Digest: *row.Digest, Kind: row.Kind, Upstream: row.Upstream,
					Platforms: artifactPlatforms(source, ""),
				}
			case errors.Is(err, pgx.ErrNoRows):
				allReuse = false
				actions = append(actions, ArtifactAction{
					Application: key, Action: "import", Kind: revision.KindImport, Upstream: upstream,
				})
				artifacts[key] = revision.Artifact{
					Reference: "pending", Digest: revision.PendingDigest,
					Kind: revision.KindImport, Upstream: upstream,
					Platforms: artifactPlatforms(source, ""),
				}
			default:
				return nil, fmt.Errorf("deploy: look up import artifact: %w", err)
			}
			continue
		}

		input, ok := in.BuildInputs[key]
		if !ok || input.InputHash == "" {
			return nil, &MissingBuildInputError{Application: key}
		}
		if !platformsOverlap(input.Platform, intersectPlatforms(source.Platforms, in.NodePlatforms)) {
			return nil, &PlatformMismatchError{
				Application: key, Submitted: input.Platform,
				Declared: source.Platforms, Cluster: in.NodePlatforms,
			}
		}
		row, err := s.st.GetReusableArtifact(ctx, store.GetReusableArtifactParams{
			ProjectID:   &env.ProjectID,
			Application: key,
			Kind:        revision.KindBuildLocal,
			ContextHash: input.InputHash,
		})
		if in.Rebuild && err == nil {
			// Rebuild discards the reusable row: the application builds
			// again even though a verified artifact matches the inputs.
			err = pgx.ErrNoRows
		}
		switch {
		case err == nil:
			actions = append(actions, ArtifactAction{
				Application: key, Action: "reuse", Kind: row.Kind, ArtifactID: row.ID,
				InputHash: input.InputHash, Platform: input.Platform,
				Reference: row.Reference, Digest: *row.Digest,
			})
			artifacts[key] = revision.Artifact{
				Reference: row.Reference, Digest: *row.Digest, Kind: row.Kind, ContextHash: row.ContextHash,
				Platforms: artifactPlatforms(source, input.Platform),
			}
		case errors.Is(err, pgx.ErrNoRows):
			allReuse = false
			actions = append(actions, ArtifactAction{
				Application: key, Action: "build", Kind: revision.KindBuildLocal,
				InputHash: input.InputHash, Platform: input.Platform,
			})
			artifacts[key] = revision.Artifact{
				Reference: "pending", Digest: revision.PendingDigest,
				Kind: revision.KindBuildLocal, ContextHash: input.InputHash,
				Platforms: artifactPlatforms(source, input.Platform),
			}
		default:
			return nil, fmt.Errorf("deploy: look up build artifact: %w", err)
		}
	}

	changed, err := s.interceptsChanged(ctx, env.ID, in.LocalApplications)
	if err != nil {
		return nil, err
	}
	return s.finishPreview(ctx, env, definitionVersion, definition, in.CandidateID, actions, artifacts, allReuse, in.LocalApplications, changed, in.PruneValues, nil)
}

// validateLocalApplications gates a request's local-application set: the
// local platform only, every key declared, and the declared host ports must
// cover the application's rendered service ports.
func validateLocalApplications(definition compiler.ProjectDefinition, in PlanInput) error {
	if len(in.LocalApplications) == 0 {
		return nil
	}
	if in.ManagedCluster {
		return &LocalApplicationsUnsupportedError{Reason: "are only supported on the local platform"}
	}
	for _, key := range utils.SortedKeys(in.LocalApplications) {
		application, ok := definition.Applications[key]
		if !ok {
			return &UnknownLocalApplicationError{Application: key}
		}
		if _, err := kubernetes.ResolveInterceptPorts(application, in.LocalApplications[key].Ports); err != nil {
			return &InvalidInterceptPortsError{Application: key, Detail: err.Error()}
		}
	}
	return nil
}

// interceptsChanged compares the requested local-application set with the
// environment's stored intercept rows. Any difference forces a real
// deployment window even when the revision checksum is unchanged: a
// ports-only change would otherwise strand stale routing, and clearing
// intercepts must re-render the Deployments.
func (s *Service) interceptsChanged(ctx context.Context, environmentID uuid.UUID, requested map[string]LocalApplication) (bool, error) {
	rows, err := s.st.ListEnvironmentIntercepts(ctx, environmentID)
	if err != nil {
		return false, fmt.Errorf("deploy: list intercepts: %w", err)
	}
	if len(rows) != len(requested) {
		return true, nil
	}
	for _, row := range rows {
		local, ok := requested[row.ApplicationKey]
		if !ok {
			return true, nil
		}
		var ports map[string]int32
		if err := json.Unmarshal(row.Ports, &ports); err != nil {
			return true, nil
		}
		if !maps.Equal(ports, local.Ports) {
			return true, nil
		}
	}
	return false, nil
}

// finishPreview resolves the target environment's values, builds the
// candidate revision over the decided artifact set, and diffs it against
// the active revision: active when the caller already read it, read here
// when nil. Shared by the ordinary preview and the promotion path, which
// substitutes a source revision's artifact set.
func (s *Service) finishPreview(ctx context.Context, env store.Environment,
	definitionVersion store.DefinitionVersion, definition compiler.ProjectDefinition,
	candidateID uuid.UUID, actions []ArtifactAction,
	artifacts map[string]revision.Artifact, allReuse bool,
	locals map[string]LocalApplication, interceptsChanged, pruneValues bool,
	active *revision.Revision) (*Preview, error) {

	secretVersions, orphaned, err := s.resolveValues(ctx, env.ID, candidateID, definition.RequiredVariables)
	if err != nil {
		return nil, err
	}
	var pruned []string
	if pruneValues {
		pruned, orphaned = orphaned, nil
	}
	candidate, err := revision.Build(revision.Input{
		Result:            &compiler.Result{Hash: definitionVersion.DefinitionHash, Definition: definition},
		Environment:       env.Name,
		SecretVersions:    secretVersions,
		Artifacts:         artifacts,
		CompilerVersion:   s.version,
		LocalApplications: localNames(locals),
	})
	if err != nil {
		return nil, fmt.Errorf("deploy: build candidate revision: %w", err)
	}

	if err := s.checkRoutes(ctx, env.ID, candidate); err != nil {
		return nil, err
	}

	if active == nil {
		if active, err = s.activeRevision(ctx, env.ID); err != nil {
			return nil, err
		}
	}
	activeChecksum := ""
	if active != nil {
		activeChecksum = active.Checksum
		if err := validateVolumeSizes(active.Definition, candidate.Definition); err != nil {
			return nil, err
		}
	}
	// Stateful services are checked against what is live, not against the
	// active revision: a failed rollout or fallback can leave them apart.
	if err := s.checkTransitions(ctx, env.ID, candidate.Definition); err != nil {
		return nil, err
	}

	document := plan.Diff(active, candidate)
	document.Prune(pruned)
	// Pruning is a change the deployment makes to the environment even
	// when the revision is unchanged, so it must open a real window.
	return &Preview{
		Warnings:  compiler.Warnings(definition),
		Plan:      document,
		Actions:   actions,
		UpToDate:  allReuse && !interceptsChanged && len(pruned) == 0 && active != nil && candidate.Checksum == activeChecksum,
		Candidate: candidate,
		Orphaned:  orphaned,
	}, nil
}

// validateVolumeSizes refuses a candidate that shrinks any volume still
// declared by the active revision. Removed applications and removed
// volumes pass: their claims are never pruned, so nothing shrinks.
func validateVolumeSizes(active, candidate compiler.ProjectDefinition) error {
	for _, key := range utils.SortedKeys(candidate.Applications) {
		application := candidate.Applications[key]
		current, ok := active.Applications[key]
		if !ok {
			continue
		}
		for _, volumeKey := range utils.SortedKeys(application.Volumes) {
			volume := application.Volumes[volumeKey]
			existing, ok := current.Volumes[volumeKey]
			if !ok {
				continue
			}
			if volume.SizeBytes < existing.SizeBytes {
				return &VolumeShrinkError{
					Application: key, Volume: volumeKey,
					FromBytes: existing.SizeBytes, ToBytes: volume.SizeBytes,
				}
			}
		}
	}
	return nil
}

// localNames projects a local-application set to the name set revision.Build
// consumes for its artifact leniency.
func localNames(locals map[string]LocalApplication) map[string]bool {
	if len(locals) == 0 {
		return nil
	}
	names := make(map[string]bool, len(locals))
	for key := range locals {
		names[key] = true
	}
	return names
}

// promotionSource is a source environment's active revision prepared for
// re-deployment into another environment of the same project: the stored
// definition version, the verbatim artifact set, and all-reuse actions over
// the revision's leased artifact rows.
type promotionSource struct {
	// Environment is the source environment's name.
	Environment         string
	DefinitionVersionID uuid.UUID
	Actions             []ArtifactAction
	Artifacts           map[string]revision.Artifact
	// Revision is the source environment's active revision.
	Revision   *revision.Revision
	RevisionID uuid.UUID
}

// loadPromotionSource resolves the source environment and its active
// revision. Artifact rows are recovered through the revision's leases and
// matched by reference and digest; reuse queries by context hash are never
// consulted, so the promotion pins exactly what the source runs.
func (s *Service) loadPromotionSource(ctx context.Context, env store.Environment, fromEnvironmentID uuid.UUID) (*promotionSource, error) {
	if fromEnvironmentID == env.ID {
		return nil, ErrSameEnvironment
	}
	return s.loadSourceRevision(ctx, env, fromEnvironmentID)
}

// loadSourceRevision is the guard-free body shared by promotions and
// redeploys (where source and target are deliberately the same
// environment).
func (s *Service) loadSourceRevision(ctx context.Context, env store.Environment, fromEnvironmentID uuid.UUID) (*promotionSource, error) {
	source := env
	if fromEnvironmentID != env.ID {
		var err error
		source, err = s.st.GetEnvironmentByID(ctx, fromEnvironmentID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, ErrSourceEnvironmentNotFound
			}
			return nil, fmt.Errorf("deploy: get source environment: %w", err)
		}
	}
	if source.ProjectID != env.ProjectID {
		return nil, ErrSourceProjectMismatch
	}
	target, err := s.st.GetEnvironmentTarget(ctx, source.ID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNoActiveRevision
		}
		return nil, fmt.Errorf("deploy: get source target: %w", err)
	}
	if target.ActiveRevisionID == nil {
		return nil, ErrNoActiveRevision
	}
	row, err := s.st.GetRevisionByID(ctx, *target.ActiveRevisionID)
	if err != nil {
		return nil, fmt.Errorf("deploy: get source revision: %w", err)
	}
	document, err := revision.Decode(row.Document)
	if err != nil {
		return nil, err
	}

	leased, err := s.st.ListLeasedArtifacts(ctx, row.ID)
	if err != nil {
		return nil, fmt.Errorf("deploy: list source artifacts: %w", err)
	}
	byIdentity := make(map[string]store.Artifact, len(leased))
	for _, art := range leased {
		if art.Digest != nil {
			byIdentity[art.Reference+"@"+*art.Digest] = art
		}
	}
	actions := make([]ArtifactAction, 0, len(document.Artifacts))
	for _, key := range utils.SortedKeys(document.Artifacts) {
		art := document.Artifacts[key]
		artRow, ok := byIdentity[art.Reference+"@"+art.Digest]
		if !ok {
			return nil, fmt.Errorf("deploy: no leased artifact matches application %s of the source revision", key)
		}
		actions = append(actions, ArtifactAction{
			Application: key, Action: "reuse", Kind: art.Kind, ArtifactID: artRow.ID,
			Upstream: art.Upstream, InputHash: art.ContextHash,
			Reference: art.Reference, Digest: art.Digest,
			Platform: strings.Join(art.Platforms, ","),
		})
	}
	return &promotionSource{
		Environment:         source.Name,
		DefinitionVersionID: row.DefinitionVersionID,
		Actions:             actions,
		Artifacts:           document.Artifacts,
		Revision:            document,
		RevisionID:          row.ID,
	}, nil
}

// environment reads the environment a deployment targets.
func (s *Service) environment(ctx context.Context, id uuid.UUID) (store.Environment, error) {
	env, err := s.st.GetEnvironmentByID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return env, ErrEnvironmentNotFound
	}
	if err != nil {
		return env, fmt.Errorf("deploy: get environment: %w", err)
	}
	return env, nil
}

// loadDefinition loads the definition version, checks that it belongs to
// the environment's project, and decodes the stored definition.
func (s *Service) loadDefinition(ctx context.Context, env store.Environment, definitionVersionID uuid.UUID) (store.DefinitionVersion, compiler.ProjectDefinition, error) {
	var definition compiler.ProjectDefinition
	definitionVersion, err := s.st.GetDefinitionVersionByID(ctx, definitionVersionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return definitionVersion, definition, fmt.Errorf("deploy: definition version not found")
		}
		return definitionVersion, definition, fmt.Errorf("deploy: get definition version: %w", err)
	}
	if definitionVersion.ProjectID != env.ProjectID {
		return definitionVersion, definition, ErrDefinitionMismatch
	}
	definition, err = compiler.DecodeDefinition(definitionVersion.Definition)
	if err != nil {
		return definitionVersion, definition, err
	}
	return definitionVersion, definition, nil
}

// instantStep journals one server-owned step that begins and succeeds
// within the open request.
func (s *Service) instantStep(ctx context.Context, jsvc *journal.Service, runID uuid.UUID,
	redactor *redact.Redactor, key, title, message string) error {
	_, err := jsvc.RecordStep(ctx, journal.StepRecord{RunID: runID, Key: key, Title: title, To: journal.StepSucceeded,
		Entries: []journal.LogEntry{{Level: "info", Message: message}}}, redactor)
	return err
}

// closeArtifactsStep concludes the artifacts parent step once every
// artifact verified.
func (s *Service) closeArtifactsStep(ctx context.Context, jsvc *journal.Service, runID uuid.UUID,
	redactor *redact.Redactor, actions []ArtifactAction) error {
	entries := make([]journal.LogEntry, 0, len(actions))
	for _, action := range actions {
		entries = append(entries, journal.LogEntry{Level: "info", Message: action.Application + ": " + action.Action + " verified"})
	}
	step, err := jsvc.RecordStep(ctx, journal.StepRecord{RunID: runID, Key: "artifacts", Title: "Prepare artifacts",
		To: journal.StepSucceeded, Entries: entries}, redactor)
	if !errors.Is(err, journal.ErrAttemptConflict) {
		return err
	}
	// An attempt the client still holds open stays as it is; the step
	// closes without the summary.
	if step.Status == journal.StepPending || step.Status == journal.StepWaiting {
		if err := jsvc.SetStepStatus(ctx, step.ID, journal.StepRunning); err != nil {
			return err
		}
	}
	return jsvc.SetStepStatus(ctx, step.ID, journal.StepSucceeded)
}

func countCandidate(ctx context.Context, values *valuestore.Service, environmentID, candidateID uuid.UUID) int {
	staged, err := values.StagedVersions(ctx, environmentID, candidateID)
	if err != nil {
		return 0
	}
	return len(staged)
}

func missingCapabilities(required, available []string) []string {
	have := make(map[string]bool, len(available))
	for _, capability := range available {
		have[strings.TrimSpace(capability)] = true
	}
	var missing []string
	for _, capability := range required {
		if !have[capability] {
			missing = append(missing, capability)
		}
	}
	return missing
}
