package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Hinkolas/skali/internal/diagnostic"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Hinkolas/skali/internal/artifactstore"
	"github.com/Hinkolas/skali/internal/auth"
	"github.com/Hinkolas/skali/internal/authz"
	"github.com/Hinkolas/skali/internal/backup"
	"github.com/Hinkolas/skali/internal/buildstore"
	"github.com/Hinkolas/skali/internal/compiler"
	"github.com/Hinkolas/skali/internal/deploy"
	"github.com/Hinkolas/skali/internal/gitsource"
	"github.com/Hinkolas/skali/internal/journal"
	"github.com/Hinkolas/skali/internal/plan"
	"github.com/Hinkolas/skali/internal/reconcile"
	"github.com/Hinkolas/skali/internal/registry"
	"github.com/Hinkolas/skali/internal/revision"
	"github.com/Hinkolas/skali/internal/store"
)

// deploymentsHandlers is the deployment coordination surface: plan preview,
// the open/complete artifact window, server-side digest verification, build
// heartbeats, and run cancellation with the automatic-fallback policy.
type deploymentsHandlers struct {
	st           *store.Store
	deploy       *deploy.Service
	artifacts    *artifactstore.Service
	builds       *buildstore.Service
	journal      *journal.Service
	registry     *registry.Client
	reconcile    *reconcile.Kernel
	capabilities []string
	managed      bool
	// backups stops the backup and restore runs it drives; nil without a
	// cluster, where no such run executes.
	backups *backup.Controller
	// auth answers session freshness for the protection bypass, which is
	// sudo-gated inside the handler because plan and open themselves are
	// not.
	auth *auth.Service
}

type localApplicationPayload struct {
	Ports map[string]int32 `json:"ports"`
}

func decodeLocalApplications(payload map[string]localApplicationPayload) map[string]deploy.LocalApplication {
	if len(payload) == 0 {
		return nil
	}
	locals := make(map[string]deploy.LocalApplication, len(payload))
	for application, local := range payload {
		locals[application] = deploy.LocalApplication{Ports: local.Ports}
	}
	return locals
}

type buildInputPayload struct {
	InputHash  string `json:"input_hash"`
	ConfigHash string `json:"config_hash"`
	Platform   string `json:"platform"`
}

type artifactActionPayload struct {
	Application string `json:"application"`
	Action      string `json:"action"`
	Kind        string `json:"kind"`
	ArtifactID  string `json:"artifact_id,omitempty"`
	BuildID     string `json:"build_id,omitempty"`
	Upstream    string `json:"upstream,omitempty"`
	Platform    string `json:"platform,omitempty"`
	Reference   string `json:"reference,omitempty"`
	Digest      string `json:"digest,omitempty"`
	// PushRef is where a build or import client pushes; assembled from the
	// managed registry host and the contract repository layout.
	PushRef string `json:"push_ref,omitempty"`
	// StepKey roots the client-owned journal steps of this application.
	StepKey string `json:"step_key,omitempty"`
}

type deploymentPayload struct {
	ID                  string `json:"id"`
	ProjectID           string `json:"project_id"`
	EnvironmentID       string `json:"environment_id"`
	DefinitionVersionID string `json:"definition_version_id"`
	Status              string `json:"status"`
	RevisionID          string `json:"revision_id,omitempty"`
	RunID               string `json:"run_id,omitempty"`
	BuildExecutor       string `json:"build_executor"`
	BypassProtection    bool   `json:"bypass_protection"`
}

func (h *deploymentsHandlers) actionPayloads(ctx context.Context, projectID uuid.UUID, actions []deploy.ArtifactAction) []artifactActionPayload {
	// Only a build pushes into the project's release repository.
	projectName := ""
	if !h.registry.Disabled() && slices.ContainsFunc(actions, func(action deploy.ArtifactAction) bool {
		return action.Action == "build"
	}) {
		if project, err := h.st.GetProjectByID(ctx, projectID); err == nil {
			projectName = project.Name
		}
	}
	payloads := make([]artifactActionPayload, len(actions))
	for index, action := range actions {
		payload := artifactActionPayload{
			Application: action.Application,
			Action:      action.Action,
			Kind:        action.Kind,
			Upstream:    action.Upstream,
			Platform:    action.Platform,
			Reference:   action.Reference,
			Digest:      action.Digest,
			StepKey:     "artifacts." + action.Application,
		}
		if action.ArtifactID != uuid.Nil {
			payload.ArtifactID = action.ArtifactID.String()
		}
		if action.BuildID != uuid.Nil {
			payload.BuildID = action.BuildID.String()
		}
		if !h.registry.Disabled() {
			switch action.Action {
			case "build":
				payload.PushRef = h.registry.PushRef(registry.ReleaseRepo(projectName, action.Application), shortDigestTag(action.InputHash))
			case "import":
				if repo, err := registry.CacheRepo(action.Upstream); err == nil {
					payload.PushRef = h.registry.PushRef(repo, "imported")
				}
			}
		}
		payloads[index] = payload
	}
	return payloads
}

func decodeBuildInputs(payload map[string]buildInputPayload) map[string]deploy.BuildInput {
	inputs := make(map[string]deploy.BuildInput, len(payload))
	for application, input := range payload {
		inputs[application] = deploy.BuildInput{
			InputHash:  input.InputHash,
			ConfigHash: input.ConfigHash,
			Platform:   input.Platform,
		}
	}
	return inputs
}

// POST /v1/environments/{id}/plan
func (h *deploymentsHandlers) plan(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req struct {
		DefinitionVersionID string                             `json:"definition_version_id"`
		FromEnvironmentID   string                             `json:"from_environment_id"`
		Redeploy            bool                               `json:"redeploy"`
		CandidateID         string                             `json:"candidate_id"`
		Builds              map[string]buildInputPayload       `json:"builds"`
		Rebuild             bool                               `json:"rebuild"`
		LocalApplications   map[string]localApplicationPayload `json:"local_applications"`
		PruneValues         bool                               `json:"prune_values"`
		BypassProtection    bool                               `json:"bypass_protection"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	}
	definitionVersionID, fromEnvironmentID, candidateID, ok := parseDeploymentSelector(w,
		req.DefinitionVersionID, req.FromEnvironmentID, req.CandidateID, len(req.Builds), req.Rebuild, req.Redeploy)
	if !ok {
		return
	}
	env := environmentFrom(r.Context())
	request := deployRequest{
		definitionVersionID: definitionVersionID, fromEnvironmentID: fromEnvironmentID,
		redeploy: req.Redeploy, candidateID: candidateID,
		pruneValues: req.PruneValues, bypassProtection: req.BypassProtection,
	}
	requiredRole, ok := h.requireDeployRole(w, r, request)
	if !ok {
		return
	}
	bypassed, ok := h.requireDeployPolicy(w, r, request)
	if !ok {
		return
	}
	preview, err := h.deploy.PlanPreview(r.Context(), deploy.PlanInput{
		EnvironmentID:         id,
		DefinitionVersionID:   definitionVersionID,
		FromEnvironmentID:     fromEnvironmentID,
		Redeploy:              req.Redeploy,
		CandidateID:           candidateID,
		BuildInputs:           decodeBuildInputs(req.Builds),
		NodePlatforms:         h.reconcile.NodePlatforms(),
		Rebuild:               req.Rebuild,
		LocalApplications:     decodeLocalApplications(req.LocalApplications),
		ManagedCluster:        h.managed,
		PruneValues:           req.PruneValues,
		UnenforcedVolumeSizes: h.managed,
	})
	if err != nil {
		writeDeployError(r.Context(), w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Warnings              []diagnostic.Warning    `json:"warnings,omitempty"`
		Plan                  *plan.Plan              `json:"plan"`
		Actions               []artifactActionPayload `json:"actions"`
		UpToDate              bool                    `json:"up_to_date"`
		Orphaned              []string                `json:"orphaned,omitempty"`
		VolumeSizesUnenforced bool                    `json:"volume_sizes_unenforced,omitempty"`
		RequiredRole          string                  `json:"required_role"`
		BypassProtection      bool                    `json:"bypass_protection"`
	}{preview.Warnings, preview.Plan, h.actionPayloads(r.Context(), env.ProjectID, preview.Actions), preview.UpToDate, preview.Orphaned, preview.VolumeSizesUnenforced, requiredRole.String(), bypassed})
}

// deployRequest is what decides the role a deployment needs and whether
// the environment's protection policy lets it through.
type deployRequest struct {
	definitionVersionID uuid.UUID
	fromEnvironmentID   uuid.UUID
	redeploy            bool
	candidateID         uuid.UUID
	pruneValues         bool
	bypassProtection    bool
	// source and lineage are what the client reported about its checkout;
	// only open carries them.
	source  *gitsource.Source
	lineage *gitsource.Lineage
}

// direct reports whether the request deploys a definition built from a
// checkout, rather than re-running a revision (a promotion or redeploy).
func (req deployRequest) direct() bool {
	return req.fromEnvironmentID == uuid.Nil && !req.redeploy
}

// requireDeployRole places the request on the ladder and checks the
// caller's grant: deploy changes only what code runs (promotion, rollback,
// a direct deploy whose definition equals the active one); maintain is the
// blast radius of skali.yml (a changed or first definition, staged values,
// value pruning). A promotion additionally needs read on its source. The
// scope middleware already granted deploy on the target; this refines.
func (h *deploymentsHandlers) requireDeployRole(w http.ResponseWriter, r *http.Request, req deployRequest) (authz.Role, bool) {
	grant := grantFrom(r.Context())
	envGrant := environmentGrantFrom(r.Context())
	required := authz.Deploy
	reason := ""
	switch {
	case req.candidateID != uuid.Nil:
		required, reason = authz.Maintain, "this deploy stages values"
	case req.pruneValues:
		required, reason = authz.Maintain, "this deploy prunes values"
	case req.redeploy:
		// A redeploy re-runs the environment's own active revision with its
		// current values: nothing but what code runs changes, so the deploy
		// rung suffices, like a rollback.
	case req.fromEnvironmentID != uuid.Nil:
		source, ok := grant.Environment(req.fromEnvironmentID)
		if !ok {
			writeError(w, http.StatusNotFound, codeNotFound, "source environment not found")
			return 0, false
		}
		if !source.Role.AtLeast(authz.Read) {
			writeError(w, http.StatusForbidden, codeForbidden, authz.Required(authz.Read, "environment", source.Name)+": it is the promotion source")
			return 0, false
		}
	default:
		active, ok, err := h.deploy.ActiveDefinitionVersion(r.Context(), envGrant.ID)
		if err != nil {
			writeDeployError(r.Context(), w, err)
			return 0, false
		}
		switch {
		case !ok:
			required, reason = authz.Maintain, "this is the first deploy into the environment"
		case active != req.definitionVersionID:
			required, reason = authz.Maintain, "this deploy changes the definition"
		}
	}
	if !envGrant.Role.AtLeast(required) {
		message := authz.Required(required, "environment", envGrant.Name)
		if reason != "" {
			message += ": " + reason
		}
		writeError(w, http.StatusForbidden, codeForbidden, message)
		return 0, false
	}
	return required, true
}

// requireDeployPolicy applies the environment's protection after the role
// check. Under promote-only only a promotion from an allowed source passes;
// a direct deploy or a promotion from elsewhere is refused with
// environment_protected unless the caller bypasses explicitly, which takes
// environment admin and a fresh session (the sudo gate lives here because
// plan and open are not sudo routes). The bypass is consumed only when the
// policy would otherwise refuse; on an unprotected environment or an
// allowed promotion the flag is ignored and nothing is recorded. Returns
// whether a bypass was consumed.
func (h *deploymentsHandlers) requireDeployPolicy(w http.ResponseWriter, r *http.Request, req deployRequest) (bool, bool) {
	envGrant := environmentGrantFrom(r.Context())
	if !envGrant.Protected() {
		return false, true
	}
	if req.redeploy {
		// A redeploy re-runs the definition and artifacts the environment
		// already runs; promote-only guards where new code comes from, so it
		// passes like an allowed promotion. The values it picks up were
		// already gated by maintain when they were stored.
		return false, true
	}
	sourceName := ""
	if req.fromEnvironmentID != uuid.Nil {
		// requireDeployRole already answered 404 for an unknown source.
		if source, ok := grantFrom(r.Context()).Environment(req.fromEnvironmentID); ok {
			sourceName = source.Name
		}
		if envGrant.AcceptsPromotionFrom(sourceName) {
			return false, true
		}
	}
	if !req.bypassProtection {
		writeError(w, http.StatusForbidden, codeEnvironmentProtected, protectedMessage(envGrant, sourceName))
		return false, false
	}
	return h.consumeBypass(w, r)
}

// consumeBypass admits an explicit --bypass-protection that a protection
// would otherwise refuse: it takes environment admin and a fresh session.
func (h *deploymentsHandlers) consumeBypass(w http.ResponseWriter, r *http.Request) (bool, bool) {
	envGrant := environmentGrantFrom(r.Context())
	if !envGrant.Role.AtLeast(authz.Admin) {
		writeError(w, http.StatusForbidden, codeForbidden,
			authz.Required(authz.Admin, "environment", envGrant.Name)+": bypassing protection")
		return false, false
	}
	if sess := SessionFrom(r.Context()); sess == nil || !h.auth.IsSessionFresh(sess) {
		writeError(w, http.StatusForbidden, codeReauthRequired, "recent authentication required")
		return false, false
	}
	return true, true
}

// protectedMessage names the way in: the promote command with the allowed
// sources, and the bypass for environment admins.
func protectedMessage(env *authz.EnvironmentGrant, sourceName string) string {
	sources := env.Settings.PromoteFrom
	if sourceName != "" {
		return "environment " + env.Name + " accepts promotions from " + strings.Join(sources, " or ") +
			" only, not from " + sourceName + "; environment admins may pass --bypass-protection"
	}
	from := "<environment>"
	if len(sources) > 0 {
		from = strings.Join(sources, " or ")
	}
	return "environment " + env.Name + " is promote-only: promote with skali deploy --from " + from +
		" --env " + env.Name + "; environment admins may pass --bypass-protection"
}

// POST /v1/environments/{id}/deployments
func (h *deploymentsHandlers) open(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req struct {
		DefinitionVersionID string                             `json:"definition_version_id"`
		FromEnvironmentID   string                             `json:"from_environment_id"`
		Redeploy            bool                               `json:"redeploy"`
		CandidateID         string                             `json:"candidate_id"`
		BuildExecutor       string                             `json:"build_executor"`
		AllowDestructive    bool                               `json:"allow_destructive"`
		Builds              map[string]buildInputPayload       `json:"builds"`
		Force               bool                               `json:"force"`
		Rebuild             bool                               `json:"rebuild"`
		LocalApplications   map[string]localApplicationPayload `json:"local_applications"`
		PruneValues         bool                               `json:"prune_values"`
		BypassProtection    bool                               `json:"bypass_protection"`
		// Source is the commit the checkout is at; Lineage how it relates
		// to the commit the environment runs. Both only on a direct deploy.
		Source  *gitsource.Source  `json:"source"`
		Lineage *gitsource.Lineage `json:"lineage"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	}
	definitionVersionID, fromEnvironmentID, candidateID, ok := parseDeploymentSelector(w,
		req.DefinitionVersionID, req.FromEnvironmentID, req.CandidateID, len(req.Builds), req.Rebuild, req.Redeploy)
	if !ok {
		return
	}
	if err := validateLineageInput(req.Source, req.Lineage); err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	}
	if req.BuildExecutor != "" && req.BuildExecutor != "local" {
		writeError(w, http.StatusBadRequest, codeBadRequest,
			"build_executor must be local (cloud builders are not available yet)")
		return
	}
	request := deployRequest{
		definitionVersionID: definitionVersionID, fromEnvironmentID: fromEnvironmentID,
		redeploy: req.Redeploy, candidateID: candidateID,
		pruneValues: req.PruneValues, bypassProtection: req.BypassProtection,
		source: req.Source, lineage: req.Lineage,
	}
	requiredRole, ok := h.requireDeployRole(w, r, request)
	if !ok {
		return
	}
	bypassed, ok := h.requireDeployPolicy(w, r, request)
	if !ok {
		return
	}
	lineageBypassed, ok := h.requireLineage(w, r, request)
	if !ok {
		return
	}
	bypassed = bypassed || lineageBypassed
	var source *gitsource.Source
	var lineage *gitsource.Lineage
	if request.direct() {
		source, lineage = req.Source, req.Lineage
	}
	user := UserFrom(r.Context())
	opened, err := h.deploy.Open(r.Context(), deploy.OpenInput{
		PlanInput: deploy.PlanInput{
			EnvironmentID:         id,
			DefinitionVersionID:   definitionVersionID,
			FromEnvironmentID:     fromEnvironmentID,
			Redeploy:              req.Redeploy,
			CandidateID:           candidateID,
			BuildInputs:           decodeBuildInputs(req.Builds),
			NodePlatforms:         h.reconcile.NodePlatforms(),
			Rebuild:               req.Rebuild,
			LocalApplications:     decodeLocalApplications(req.LocalApplications),
			ManagedCluster:        h.managed,
			PruneValues:           req.PruneValues,
			UnenforcedVolumeSizes: h.managed,
		},
		Actor:              user.ID.String(),
		BuildExecutor:      req.BuildExecutor,
		AllowDestructive:   req.AllowDestructive,
		Capabilities:       h.capabilities,
		RegistryConfigured: !h.registry.Disabled(),
		Journal:            h.journal,
		Force:              req.Force,
		BypassProtection:   bypassed,
		Source:             source,
		Lineage:            lineage,
	})
	if err != nil {
		writeDeployError(r.Context(), w, err)
		return
	}
	if opened.UpToDate {
		writeJSON(w, http.StatusOK, struct {
			Warnings         []diagnostic.Warning `json:"warnings,omitempty"`
			UpToDate         bool                 `json:"up_to_date"`
			Plan             *plan.Plan           `json:"plan"`
			RequiredRole     string               `json:"required_role"`
			BypassProtection bool                 `json:"bypass_protection"`
		}{opened.Warnings, true, opened.Plan, requiredRole.String(), bypassed})
		return
	}
	writeJSON(w, http.StatusCreated, struct {
		Deployment            deploymentPayload       `json:"deployment"`
		Warnings              []diagnostic.Warning    `json:"warnings,omitempty"`
		Plan                  *plan.Plan              `json:"plan"`
		Actions               []artifactActionPayload `json:"actions"`
		UpToDate              bool                    `json:"up_to_date"`
		Orphaned              []string                `json:"orphaned,omitempty"`
		VolumeSizesUnenforced bool                    `json:"volume_sizes_unenforced,omitempty"`
		RequiredRole          string                  `json:"required_role"`
		BypassProtection      bool                    `json:"bypass_protection"`
	}{
		Warnings:              opened.Warnings,
		Deployment:            newDeploymentPayload(opened.Deployment),
		Plan:                  opened.Plan,
		Actions:               h.actionPayloads(r.Context(), opened.Deployment.ProjectID, opened.Actions),
		Orphaned:              opened.Orphaned,
		VolumeSizesUnenforced: opened.VolumeSizesUnenforced,
		RequiredRole:          requiredRole.String(),
		BypassProtection:      bypassed,
	})
}

// POST /v1/environments/{id}/applications/{key}/restart and, without the
// application segment, POST /v1/environments/{id}/restart (every
// application: the environment-wide stamp).
func (h *deploymentsHandlers) restart(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	user := UserFrom(r.Context())
	result, err := h.deploy.Restart(r.Context(), deploy.RestartInput{
		EnvironmentID:  id,
		ApplicationKey: chi.URLParam(r, "key"),
		Actor:          user.ID.String(),
		Journal:        h.journal,
	})
	if err != nil {
		writeDeployError(r.Context(), w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, struct {
		RunID string `json:"run_id"`
	}{result.RunID.String()})
}

// GET /v1/deployments/{id}
func (h *deploymentsHandlers) get(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	deployment, err := h.deploy.GetDeployment(r.Context(), id)
	if err != nil {
		writeDeployError(r.Context(), w, err)
		return
	}
	var actions []deploy.ArtifactAction
	_ = json.Unmarshal(deployment.Actions, &actions)
	writeJSON(w, http.StatusOK, struct {
		Deployment deploymentPayload       `json:"deployment"`
		Actions    []artifactActionPayload `json:"actions"`
	}{newDeploymentPayload(deployment), h.actionPayloads(r.Context(), deployment.ProjectID, actions)})
}

// POST /v1/deployments/{id}/complete
//
// Validation is synchronous; revision, promotion and the rollout handoff
// continue on the daemon after the 202, under the returned run. Clients
// follow the run, never this request.
func (h *deploymentsHandlers) complete(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	runID, err := h.deploy.Complete(r.Context(), id, h.journal)
	if err != nil {
		writeDeployError(r.Context(), w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, struct {
		RunID string `json:"run_id"`
	}{runID.String()})
}

// POST /v1/deployments/{id}/fail
func (h *deploymentsHandlers) fail(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	// The body is optional: older clients send none, and the run then
	// records no reason.
	var req struct {
		Reason string `json:"reason"`
	}
	if r.ContentLength != 0 {
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
			return
		}
	}
	if err := h.deploy.FailDeployment(r.Context(), id, h.journal, req.Reason); err != nil {
		writeDeployError(r.Context(), w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "failed"})
}

// POST /v1/artifacts/{id}/verify
func (h *deploymentsHandlers) verifyArtifact(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req struct {
		DeploymentID string `json:"deployment_id"`
		Digest       string `json:"digest"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	}
	deploymentID, err := uuid.Parse(req.DeploymentID)
	if err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, "deployment_id must be a UUID")
		return
	}
	if req.Digest == "" {
		writeError(w, http.StatusBadRequest, codeBadRequest, "digest is required")
		return
	}
	deployment, err := h.deploy.GetDeployment(r.Context(), deploymentID)
	if err != nil {
		writeDeployError(r.Context(), w, err)
		return
	}
	var actions []deploy.ArtifactAction
	if err := json.Unmarshal(deployment.Actions, &actions); err != nil {
		writeInternalError(r.Context(), w, "decode deployment actions", err)
		return
	}
	var action *deploy.ArtifactAction
	for index := range actions {
		if actions[index].ArtifactID == id {
			action = &actions[index]
		}
	}
	if action == nil {
		writeError(w, http.StatusNotFound, codeNotFound, "the deployment does not expect this artifact")
		return
	}

	repository := ""
	if action.Kind == revision.KindImport {
		repository, err = registry.CacheRepo(action.Upstream)
		if err != nil {
			writeInternalError(r.Context(), w, "derive cache repository", err)
			return
		}
	} else {
		project, err := h.st.GetProjectByID(r.Context(), deployment.ProjectID)
		if err != nil {
			writeInternalError(r.Context(), w, "get project", err)
			return
		}
		repository = registry.ReleaseRepo(project.Name, action.Application)
	}

	// The registry itself is the authority; client-reported success is
	// never trusted as deployment state.
	if err := h.registry.VerifyManifest(r.Context(), repository, req.Digest); err != nil {
		writeDeployError(r.Context(), w, err)
		return
	}
	provenance, err := json.Marshal(map[string]string{
		"executor":      deployment.BuildExecutor,
		"deployment_id": deployment.ID.String(),
	})
	if err != nil {
		writeInternalError(r.Context(), w, "encode provenance", err)
		return
	}
	reference := h.registry.Host + "/" + repository
	if err := h.artifacts.Verify(r.Context(), id, reference, req.Digest, provenance); err != nil {
		if errors.Is(err, artifactstore.ErrInvalidTransition) {
			writeError(w, http.StatusConflict, codeConflict, "the artifact is not pending")
			return
		}
		if errors.Is(err, artifactstore.ErrNotFound) {
			writeError(w, http.StatusNotFound, codeNotFound, "not found")
			return
		}
		writeInternalError(r.Context(), w, "verify artifact", err)
		return
	}
	// Close the producing build and record window liveness.
	if build, err := h.st.GetBuildByArtifactID(r.Context(), &id); err == nil {
		if err := h.builds.Finish(r.Context(), build.ID, buildstore.StatusSucceeded); err != nil &&
			!errors.Is(err, buildstore.ErrInvalidTransition) {
			writeInternalError(r.Context(), w, "finish build", err)
			return
		}
	}
	_ = h.deploy.TouchDeployment(r.Context(), deployment.ID)

	record, err := h.artifacts.Get(r.Context(), id)
	if err != nil {
		writeInternalError(r.Context(), w, "read artifact", err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		ID        string `json:"id"`
		Phase     string `json:"phase"`
		Reference string `json:"reference"`
		Digest    string `json:"digest"`
	}{record.ID.String(), record.Phase, record.Reference, *record.Digest})
}

// POST /v1/builds/{id}/heartbeat
func (h *deploymentsHandlers) heartbeatBuild(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	alive, err := h.builds.Heartbeat(r.Context(), id)
	if err != nil {
		writeInternalError(r.Context(), w, "heartbeat build", err)
		return
	}
	if alive {
		if build, err := h.builds.Get(r.Context(), id); err == nil && build.DeploymentID != nil {
			_ = h.deploy.TouchDeployment(r.Context(), *build.DeploymentID)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"alive": alive})
}

// POST /v1/runs/{id}/cancel: cancellation is explicit (detaching never
// cancels) and applies the product policy: before promotion the artifact
// window closes; after promotion but before activation the target returns
// to the prior active revision, or, for a first deployment with none, stays
// and its rollout continues without a run; after activation cancellation is
// refused.
func (h *deploymentsHandlers) cancelRun(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	run, err := h.journal.Run(r.Context(), id)
	if err != nil {
		if errors.Is(err, journal.ErrNotFound) {
			writeError(w, http.StatusNotFound, codeNotFound, "not found")
			return
		}
		writeInternalError(r.Context(), w, "get run", err)
		return
	}
	if run.Status != string(journal.RunPending) && run.Status != string(journal.RunRunning) {
		writeError(w, http.StatusConflict, codeConflict, "the run is already "+run.Status)
		return
	}

	var outcome deploy.CancelOutcome
	environmentID := uuid.Nil
	deployment, err := h.st.GetDeploymentByRunID(r.Context(), &id)
	switch {
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		writeInternalError(r.Context(), w, "get deployment for run", err)
		return
	case err == nil && deployment.Status == string(deploy.DeploymentPreparing):
		if err := h.deploy.CancelDeployment(r.Context(), deployment.ID, h.journal); err != nil {
			writeDeployError(r.Context(), w, err)
			return
		}
	case err == nil && deployment.Status == string(deploy.DeploymentPromoted) && deployment.RevisionID != nil:
		environmentID = deployment.EnvironmentID
		outcome, err = h.deploy.CancelRollout(r.Context(), deploy.CancelRolloutInput{
			RunID: id, EnvironmentID: environmentID, RevisionID: deployment.RevisionID, Journal: h.journal,
		})
		if err != nil {
			writeCancelError(r.Context(), w, err)
			return
		}
	case run.Kind == "rollback" && run.EnvironmentID != nil:
		// A rollback returns the target to the prior active revision like a
		// cancelled promotion.
		environmentID = *run.EnvironmentID
		outcome, err = h.deploy.CancelRollout(r.Context(), deploy.CancelRolloutInput{
			RunID: id, EnvironmentID: environmentID, Journal: h.journal,
		})
		if err != nil {
			writeCancelError(r.Context(), w, err)
			return
		}
	case (run.Kind == backup.KindBackup || run.Kind == backup.KindRestore) && h.backups != nil:
		// The backup controller drives the run's row: a waiting row never
		// starts, a running one is interrupted.
		if err := h.backups.Cancel(r.Context(), id); err != nil {
			if errors.Is(err, journal.ErrInvalidTransition) {
				err = h.concludedRun(r.Context(), id)
			}
			writeCancelError(r.Context(), w, err)
			return
		}
	default:
		// Runs with no rollout to undo (reconcile, restart, teardown): the
		// journal is cancelled.
		if err := h.journal.FinishRun(r.Context(), id, journal.RunCancelled); err != nil {
			if errors.Is(err, journal.ErrInvalidTransition) {
				err = h.concludedRun(r.Context(), id)
			}
			writeCancelError(r.Context(), w, err)
			return
		}
	}
	if outcome.Fallback {
		h.reconcile.EnqueueFor(environmentID, reconcile.ReasonAPI)
	}
	writeJSON(w, http.StatusOK, struct {
		Status    string `json:"status"`
		Fallback  bool   `json:"fallback"`
		Continues bool   `json:"continues"`
	}{"cancelled", outcome.Fallback, outcome.Continues})
}

// inFlightMessage is the deployment_in_flight message: why the change was
// refused and, when the refusal names the run holding the environment,
// which run that is and how to follow or cancel it.
func inFlightMessage(err error, refused string) string {
	var inFlight *deploy.InFlightError
	if !errors.As(err, &inFlight) {
		return refused + "; cancel its run or wait for it to finish"
	}
	return fmt.Sprintf("%s: %s run %s; follow it with `skali run attach %[3]s` or cancel it with `skali run cancel %[3]s`",
		refused, inFlight.Kind, inFlight.RunID)
}

func newDeploymentPayload(deployment *store.Deployment) deploymentPayload {
	payload := deploymentPayload{
		ID:                  deployment.ID.String(),
		ProjectID:           deployment.ProjectID.String(),
		EnvironmentID:       deployment.EnvironmentID.String(),
		DefinitionVersionID: deployment.DefinitionVersionID.String(),
		Status:              deployment.Status,
		BuildExecutor:       deployment.BuildExecutor,
		BypassProtection:    deployment.BypassProtection,
	}
	if deployment.RevisionID != nil {
		payload.RevisionID = deployment.RevisionID.String()
	}
	if deployment.RunID != nil {
		payload.RunID = deployment.RunID.String()
	}
	return payload
}

func parseDeploymentIDs(w http.ResponseWriter, definitionVersion, candidate string) (uuid.UUID, uuid.UUID, bool) {
	definitionVersionID, err := uuid.Parse(definitionVersion)
	if err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, "definition_version_id must be a UUID")
		return uuid.Nil, uuid.Nil, false
	}
	candidateID, ok := parseCandidateID(w, candidate)
	if !ok {
		return uuid.Nil, uuid.Nil, false
	}
	return definitionVersionID, candidateID, true
}

func parseCandidateID(w http.ResponseWriter, candidate string) (uuid.UUID, bool) {
	if candidate == "" {
		return uuid.Nil, true
	}
	candidateID, err := uuid.Parse(candidate)
	if err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, "candidate_id must be a UUID")
		return uuid.Nil, false
	}
	return candidateID, true
}

// parseDeploymentSelector parses the revision selector shared by plan and
// open: exactly one of definition_version_id (an ordinary deployment),
// from_environment_id (a promotion), or redeploy (the environment's own
// active revision), plus the optional candidate.
func parseDeploymentSelector(w http.ResponseWriter, definitionVersion, from, candidate string,
	buildCount int, rebuild, redeploy bool) (definitionVersionID, fromEnvironmentID, candidateID uuid.UUID, ok bool) {
	if redeploy {
		if definitionVersion != "" || from != "" || buildCount > 0 || rebuild {
			writeError(w, http.StatusBadRequest, codeBadRequest,
				"redeploy cannot be combined with definition_version_id, from_environment_id, builds, or rebuild")
			return uuid.Nil, uuid.Nil, uuid.Nil, false
		}
		candidateID, ok = parseCandidateID(w, candidate)
		return uuid.Nil, uuid.Nil, candidateID, ok
	}
	if from == "" {
		definitionVersionID, candidateID, ok = parseDeploymentIDs(w, definitionVersion, candidate)
		return definitionVersionID, uuid.Nil, candidateID, ok
	}
	if definitionVersion != "" || buildCount > 0 || rebuild {
		writeError(w, http.StatusBadRequest, codeBadRequest,
			"from_environment_id cannot be combined with definition_version_id, builds, or rebuild")
		return uuid.Nil, uuid.Nil, uuid.Nil, false
	}
	fromEnvironmentID, err := uuid.Parse(from)
	if err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, "from_environment_id must be a UUID")
		return uuid.Nil, uuid.Nil, uuid.Nil, false
	}
	candidateID, ok = parseCandidateID(w, candidate)
	if !ok {
		return uuid.Nil, uuid.Nil, uuid.Nil, false
	}
	return uuid.Nil, fromEnvironmentID, candidateID, true
}

// concludedRun explains a cancel that found its run already finished.
func (h *deploymentsHandlers) concludedRun(ctx context.Context, id uuid.UUID) error {
	run, err := h.journal.Run(ctx, id)
	if err != nil {
		return err
	}
	return &deploy.RunConcludedError{Status: run.Status}
}

// writeCancelError answers a cancel that changed nothing.
func writeCancelError(ctx context.Context, w http.ResponseWriter, err error) {
	var concluded *deploy.RunConcludedError
	switch {
	case errors.As(err, &concluded):
		writeError(w, http.StatusConflict, codeConflict, trimDeployPrefix(err))
	case errors.Is(err, deploy.ErrRevisionActive):
		writeError(w, http.StatusConflict, codeConflict,
			"the rollout already activated its revision; roll back to undo it")
	default:
		// A busy environment, and an active revision whose hostname went to
		// another environment meanwhile, answer like any other change.
		writeDeployError(ctx, w, err)
	}
}

// writeEnvironmentBusy answers a change that waited out a reconcile pass or
// another change holding the environment lock.
func writeEnvironmentBusy(w http.ResponseWriter) {
	writeError(w, http.StatusConflict, codeEnvironmentBusy,
		"the environment is busy with a reconcile pass or another change; retry shortly")
}

// writeDeployError maps deploy and registry sentinel errors onto the
// envelope.
func writeDeployError(ctx context.Context, w http.ResponseWriter, err error) {
	var invalidRoute *compiler.RouteError
	if errors.As(err, &invalidRoute) {
		writeError(w, http.StatusBadRequest, "invalid_route", invalidRoute.Error())
		return
	}
	var held *deploy.RestoreIncompleteError
	if errors.As(err, &held) {
		writeError(w, http.StatusConflict, codeRestoreIncomplete, restoreIncompleteMessage(held.RestoreID))
		return
	}
	var hostname *deploy.HostnameConflict
	if errors.As(err, &hostname) {
		code := "hostname_claimed"
		if hostname.Reserved {
			code = "hostname_reserved"
		}
		writeError(w, http.StatusConflict, code, hostname.Error())
		return
	}

	var capabilities *deploy.UnsupportedCapabilitiesError
	var bucketPolicy *deploy.UnsupportedBucketPolicyError
	var missingInput *deploy.MissingBuildInputError
	var incomplete *deploy.ArtifactsIncompleteError
	var platformMismatch *deploy.PlatformMismatchError
	var localsUnsupported *deploy.LocalApplicationsUnsupportedError
	var unknownLocal *deploy.UnknownLocalApplicationError
	var invalidIntercept *deploy.InvalidInterceptPortsError
	var volumeShrink *deploy.VolumeShrinkError
	var destructiveRollback *deploy.DestructiveRollbackError
	var transition *deploy.TransitionError
	var quotaBelowUsage *deploy.BucketQuotaError
	var usageUnavailable *deploy.BucketUsageUnavailableError
	var invalidValues *revision.ValuesError
	var staleRevision *revision.SchemaError
	var staleDefinition *compiler.UnsupportedDefinitionError
	switch {
	case errors.Is(err, deploy.ErrEnvironmentNotFound),
		errors.Is(err, deploy.ErrRevisionNotFound),
		errors.Is(err, deploy.ErrDeploymentNotFound):
		writeError(w, http.StatusNotFound, codeNotFound, "not found")
	case errors.Is(err, deploy.ErrDeploymentInFlight):
		writeError(w, http.StatusConflict, codeDeploymentInFlight,
			inFlightMessage(err, "another deployment is already running for this environment"))
	case errors.Is(err, deploy.ErrProjectDeleting):
		writeError(w, http.StatusConflict, codeProjectDeleting, "the project is being deleted")
	case errors.Is(err, deploy.ErrEnvironmentReleasing):
		writeError(w, http.StatusConflict, codeConflict, "the environment is being deleted")
	case errors.Is(err, deploy.ErrEnvironmentBusy):
		writeEnvironmentBusy(w)
	case errors.As(err, &destructiveRollback):
		writeError(w, http.StatusConflict, codeDestructiveChange, trimDeployPrefix(destructiveRollback))
	case errors.Is(err, deploy.ErrDestructiveChange):
		writeError(w, http.StatusConflict, codeDestructiveChange,
			"the plan contains destructive changes; review it and explicitly allow them")
	case errors.Is(err, deploy.ErrRegistryDisabled), errors.Is(err, registry.ErrDisabled):
		writeError(w, http.StatusServiceUnavailable, codeRegistryDisabled,
			"no managed registry is configured on this installation")
	case errors.Is(err, registry.ErrManifestNotFound):
		writeError(w, http.StatusConflict, codeDigestMismatch,
			"the registry does not hold the reported digest")
	case errors.Is(err, registry.ErrUnavailable):
		writeError(w, http.StatusServiceUnavailable, codeRegistryUnavailable,
			"the managed registry did not answer")
	case errors.Is(err, deploy.ErrRevisionMismatch):
		writeError(w, http.StatusConflict, codeConflict, "the revision belongs to another environment")
	case errors.Is(err, deploy.ErrAlreadyTargeted):
		writeError(w, http.StatusConflict, codeConflict, "the environment already targets this revision")
	case errors.Is(err, deploy.ErrSourceEnvironmentNotFound):
		writeError(w, http.StatusNotFound, codeNotFound, "source environment not found")
	case errors.Is(err, deploy.ErrSameEnvironment):
		writeError(w, http.StatusBadRequest, codeBadRequest, trimDeployPrefix(err))
	case errors.Is(err, deploy.ErrSourceProjectMismatch):
		writeError(w, http.StatusUnprocessableEntity, codeBadRequest, trimDeployPrefix(err))
	case errors.Is(err, deploy.ErrNoActiveRevision):
		writeError(w, http.StatusConflict, codeConflict, "source environment has no active revision")
	case errors.Is(err, deploy.ErrApplicationNotFound):
		writeError(w, http.StatusNotFound, codeNotFound, "the target revision declares no such application")
	case errors.Is(err, deploy.ErrInvalidDeploymentTransition):
		writeError(w, http.StatusConflict, codeConflict, trimDeployPrefix(err))
	case errors.Is(err, deploy.ErrDeploymentCompleting):
		writeError(w, http.StatusConflict, codeDeploymentCompleting,
			"the deployment is already completing; attach to its run")
	case errors.Is(err, deploy.ErrShuttingDown):
		writeError(w, http.StatusServiceUnavailable, codeShuttingDown,
			"the daemon is shutting down; retry once it is back")
	case errors.Is(err, deploy.ErrDefinitionMismatch):
		writeError(w, http.StatusUnprocessableEntity, codeBadRequest, trimDeployPrefix(err))
	case errors.As(err, &capabilities):
		writeError(w, http.StatusUnprocessableEntity, codeUnsupportedCapabilities, trimDeployPrefix(err))
	case errors.As(err, &bucketPolicy):
		writeError(w, http.StatusUnprocessableEntity, codeBadRequest, trimDeployPrefix(err))
	case errors.As(err, &missingInput):
		writeError(w, http.StatusBadRequest, codeBadRequest, trimDeployPrefix(err))
	case errors.As(err, &platformMismatch):
		writeError(w, http.StatusUnprocessableEntity, codePlatformMismatch, trimDeployPrefix(err))
	case errors.As(err, &localsUnsupported), errors.As(err, &unknownLocal), errors.As(err, &invalidIntercept):
		writeError(w, http.StatusUnprocessableEntity, codeBadRequest, trimDeployPrefix(err))
	case errors.As(err, &volumeShrink):
		writeError(w, http.StatusUnprocessableEntity, codeBadRequest, trimDeployPrefix(err))
	case errors.As(err, &transition):
		writeError(w, http.StatusUnprocessableEntity, codeUnsupportedTransition, trimDeployPrefix(transition))
	case errors.As(err, &quotaBelowUsage):
		writeError(w, http.StatusUnprocessableEntity, codeQuotaBelowUsage, trimDeployPrefix(quotaBelowUsage))
	// 503: nothing is wrong with the request; the measurement it needs is
	// unavailable right now, and a retry may succeed.
	case errors.As(err, &usageUnavailable):
		writeError(w, http.StatusServiceUnavailable, codeUsageUnavailable, trimDeployPrefix(usageUnavailable))
	case errors.As(err, &invalidValues):
		writeError(w, http.StatusUnprocessableEntity, codeInvalidValues, invalidValues.Message)
	case errors.As(err, &incomplete):
		writeError(w, http.StatusConflict, codeArtifactsIncomplete, trimDeployPrefix(err))
	// 409, not 422: the request is well-formed; the conflict is with stored
	// state written by another build, and the remedy is a state transition.
	case errors.As(err, &staleRevision):
		writeError(w, http.StatusConflict, codeUnsupportedSchema, staleRevision.Error())
	case errors.As(err, &staleDefinition):
		writeError(w, http.StatusConflict, codeUnsupportedSchema, staleDefinition.Error())
	default:
		writeInternalError(ctx, w, "deploy error", err)
	}
}

func trimDeployPrefix(err error) string {
	message := err.Error()
	if after, found := strings.CutPrefix(message, "deploy: "); found {
		return after
	}
	return message
}

// shortDigestTag derives a stable human-scannable tag from an input hash.
func shortDigestTag(inputHash string) string {
	if len(inputHash) >= 12 {
		return "b" + inputHash[:12]
	}
	return "latest"
}
