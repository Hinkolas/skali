package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/Hinkolas/skali/internal/authz"
	"github.com/Hinkolas/skali/internal/deploy"
	"github.com/Hinkolas/skali/internal/gitsource"
	"github.com/Hinkolas/skali/internal/journal"
	"github.com/Hinkolas/skali/internal/module"
	"github.com/Hinkolas/skali/internal/project"
	"github.com/Hinkolas/skali/internal/reconcile"
	"github.com/Hinkolas/skali/internal/store"
)

// environmentsHandlers is the environment surface. Environments hang off a
// project for creation and listing, and are addressed directly otherwise.
// The scope middleware has resolved the caller's grant; a locked
// environment (effective role none) is listed by id and name only.
type environmentsHandlers struct {
	projects *project.Service
	deploy   *deploy.Service
	journal  *journal.Service
	// reconcile re-renders an environment whose priority changed so its
	// application pods move onto the new PriorityClass right away.
	reconcile *reconcile.Kernel
	// health is the kernel's cached verdict surface behind the listing's
	// optional summary; never the status projection per environment.
	health environmentHealthReader
}

type environmentPayload struct {
	ID            string   `json:"id"`
	ProjectID     string   `json:"project_id"`
	Name          string   `json:"name"`
	PreviousNames []string `json:"previous_names,omitempty"`
	// Access is the caller's effective role; none marks a locked
	// environment, which carries nothing below this line.
	Access    string                      `json:"access"`
	CreatedAt *time.Time                  `json:"created_at,omitempty"`
	Settings  *environmentSettingsPayload `json:"settings,omitempty"`
	// LastPromotionTarget names the environment this one was last promoted
	// to, derived from the recorded promotions; the Studio preselects it.
	// Only on the project listing, and only for unlocked environments.
	LastPromotionTarget string `json:"last_promotion_target,omitempty"`
	// State, Health and HealthEvaluatedAt are the listing's summary
	// (`?include=summary`): the target pointer state and the kernel's
	// cached health verdict, unlocked environments only. Same semantics as
	// the project list summary.
	State             string     `json:"state,omitempty"`
	Health            string     `json:"health,omitempty"`
	HealthEvaluatedAt *time.Time `json:"health_evaluated_at,omitempty"`
}

type environmentSettingsPayload struct {
	MaxRole      string   `json:"max_role"`
	DeployPolicy string   `json:"deploy_policy"`
	PromoteFrom  []string `json:"promote_from"`
	Priority     string   `json:"priority"`
	// Backup is always present: null when automatic backups are off.
	Backup *backupSchedulePayload `json:"backup"`
	// Lineage is how direct deploys are held to the commit the
	// environment runs: enforce, warn, or off.
	Lineage string `json:"lineage"`
}

// backupSchedulePayload is the automatic backup schedule on the wire.
type backupSchedulePayload struct {
	Schedule         string `json:"schedule"`
	RetentionSeconds int64  `json:"retention_seconds"`
	Strategy         string `json:"strategy"`
}

// optionalBackup tells apart an absent backup field (leave the schedule as
// it is), null (turn automatic backups off), and an object (set it).
// encoding/json hands UnmarshalJSON the literal null for a non-pointer
// field, which is what makes the distinction possible; a pointer field
// would read null and absent the same way.
type optionalBackup struct {
	set   bool
	value *backupSchedulePayload
}

func (o *optionalBackup) UnmarshalJSON(data []byte) error {
	o.set = true
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		o.value = nil
		return nil
	}
	// decodeJSON's strictness does not reach into nested raw bytes.
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var v backupSchedulePayload
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf("backup: %w", err)
	}
	o.value = &v
	return nil
}

func newEnvironmentSettingsPayload(settings authz.Settings) *environmentSettingsPayload {
	promoteFrom := settings.PromoteFrom
	if promoteFrom == nil {
		promoteFrom = []string{}
	}
	payload := &environmentSettingsPayload{
		MaxRole:      settings.MaxRole.String(),
		DeployPolicy: settings.DeployPolicy,
		PromoteFrom:  promoteFrom,
		Priority:     settings.Priority,
		Lineage:      settings.Lineage,
	}
	if b := settings.Backup; b != nil {
		payload.Backup = &backupSchedulePayload{
			Schedule:         b.Schedule,
			RetentionSeconds: b.RetentionSeconds,
			Strategy:         b.Strategy,
		}
	}
	return payload
}

// newEnvironmentPayload renders one environment for a caller with the given
// effective role; a locked one keeps only id, project, name, and access.
func newEnvironmentPayload(e *store.Environment, role authz.Role) environmentPayload {
	payload := environmentPayload{
		ID:            e.ID.String(),
		ProjectID:     e.ProjectID.String(),
		Name:          e.Name,
		PreviousNames: e.PreviousNames,
		Access:        role.String(),
	}
	if role == authz.None {
		return payload
	}
	createdAt := e.CreatedAt
	payload.CreatedAt = &createdAt
	if settings, err := authz.SettingsOf(e); err == nil {
		payload.Settings = newEnvironmentSettingsPayload(settings)
	}
	return payload
}

// POST /v1/projects/{id}/environments: project maintain and up; high
// priority is an instance-admin decision. The creator gets an admin cell
// when they are below project admin.
func (h *environmentsHandlers) create(w http.ResponseWriter, r *http.Request) {
	projectID, ok := pathID(w, r)
	if !ok {
		return
	}
	var req struct {
		Name     string `json:"name"`
		Priority string `json:"priority"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	}
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, codeBadRequest, "name is required")
		return
	}
	if req.Priority != "" && !authz.ValidPriority(req.Priority) {
		writeError(w, http.StatusBadRequest, codeBadRequest, "priority must be normal or high")
		return
	}
	if req.Priority == authz.PriorityHigh && !isInstanceAdmin(r) {
		writeError(w, http.StatusForbidden, codeForbidden, "instance admin required to create a high priority environment")
		return
	}
	user := UserFrom(r.Context())
	env, err := h.projects.CreateEnvironment(r.Context(), projectID, req.Name, project.EnvironmentOptions{
		Creator:  user.ID,
		Priority: req.Priority,
	})
	if err != nil {
		writeProjectError(r.Context(), w, err)
		return
	}
	// The creator's role on the new environment: admin by project role or
	// by the cell just granted, which is exactly what the grant resolves.
	role := authz.Admin
	writeJSON(w, http.StatusCreated, struct {
		Environment environmentPayload `json:"environment"`
	}{newEnvironmentPayload(env, role)})
}

// GET /v1/projects/{id}/environments: every environment of the project,
// locked ones by id and name only. `?include=summary` adds each unlocked
// environment's pointer state and cached health verdict: one query and one
// cache read for the whole project, so a page listing environments never
// asks for the status projection per row.
func (h *environmentsHandlers) list(w http.ResponseWriter, r *http.Request) {
	projectID, ok := pathID(w, r)
	if !ok {
		return
	}
	environments, err := h.projects.ListEnvironments(r.Context(), projectID)
	if err != nil {
		writeProjectError(r.Context(), w, err)
		return
	}
	targets, err := h.deploy.LastPromotionTargets(r.Context(), projectID)
	if err != nil {
		writeProjectError(r.Context(), w, err)
		return
	}
	names := make(map[uuid.UUID]string, len(environments))
	for i := range environments {
		names[environments[i].ID] = environments[i].Name
	}
	grant := grantFrom(r.Context())
	payload := make([]environmentPayload, len(environments))
	var unlocked []uuid.UUID
	for i := range environments {
		role := authz.None
		if envGrant, ok := grant.Environment(environments[i].ID); ok {
			role = envGrant.Role
		}
		payload[i] = newEnvironmentPayload(&environments[i], role)
		// Environment names are visible even on locked rows, but a locked
		// row carries nothing beyond its identity.
		if role != authz.None {
			if target, ok := targets[environments[i].ID]; ok {
				payload[i].LastPromotionTarget = names[target]
			}
			unlocked = append(unlocked, environments[i].ID)
		}
	}
	if r.URL.Query().Get("include") == "summary" && len(unlocked) > 0 {
		if err := h.attachSummary(r.Context(), projectID, payload, unlocked); err != nil {
			writeProjectError(r.Context(), w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, struct {
		Environments []environmentPayload `json:"environments"`
	}{payload})
}

// attachSummary fills state and cached health for the unlocked rows of one
// project's listing. A missing verdict reads unknown without an evaluation
// time, exactly as on the project list.
func (h *environmentsHandlers) attachSummary(ctx context.Context, projectID uuid.UUID, payload []environmentPayload, unlocked []uuid.UUID) error {
	states, err := h.projects.ListEnvironmentStates(ctx, projectID)
	if err != nil {
		return err
	}
	var healths map[uuid.UUID]reconcile.EnvironmentHealth
	if h.health != nil {
		healths = h.health.EnvironmentHealths(unlocked)
	}
	for i := range payload {
		if payload[i].Access == authz.None.String() {
			continue
		}
		id, err := uuid.Parse(payload[i].ID)
		if err != nil {
			continue
		}
		payload[i].State = states[id]
		payload[i].Health = string(module.HealthUnknown)
		if verdict, ok := healths[id]; ok {
			payload[i].Health = string(verdict.Health)
			evaluatedAt := verdict.EvaluatedAt
			payload[i].HealthEvaluatedAt = &evaluatedAt
		}
	}
	return nil
}

// GET /v1/environments/{id}: the minimal shape for a locked environment.
func (h *environmentsHandlers) get(w http.ResponseWriter, r *http.Request) {
	env := environmentFrom(r.Context())
	envGrant := environmentGrantFrom(r.Context())
	writeJSON(w, http.StatusOK, struct {
		Environment environmentPayload `json:"environment"`
	}{newEnvironmentPayload(env, envGrant.Role)})
}

// PATCH /v1/environments/{id}: settings, partial. Environment admin;
// raising priority to high needs an instance admin.
func (h *environmentsHandlers) update(w http.ResponseWriter, r *http.Request) {
	env := environmentFrom(r.Context())
	var req struct {
		Name         *string   `json:"name"`
		MaxRole      *string   `json:"max_role"`
		DeployPolicy *string   `json:"deploy_policy"`
		PromoteFrom  *[]string `json:"promote_from"`
		Priority     *string   `json:"priority"`
		Lineage      *string   `json:"lineage"`
		// Backup: null turns automatic backups off, an object sets the
		// schedule, absent leaves it unchanged.
		Backup optionalBackup `json:"backup"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	}
	if req.Name != nil {
		if req.MaxRole != nil || req.DeployPolicy != nil || req.PromoteFrom != nil || req.Priority != nil || req.Lineage != nil || req.Backup.set {
			writeError(w, http.StatusBadRequest, codeBadRequest, "rename separately from settings changes")
			return
		}
		updated, err := h.projects.RenameEnvironment(r.Context(), env.ID, *req.Name)
		if err != nil {
			writeProjectError(r.Context(), w, err)
			return
		}
		logAccessChange(r, "environment renamed", "environment", env.ID.String(), map[string]any{"name": env.Name}, map[string]any{"name": updated.Name})
		writeJSON(w, http.StatusOK, struct {
			Environment environmentPayload `json:"environment"`
		}{newEnvironmentPayload(updated, environmentGrantFrom(r.Context()).Role)})
		return
	}
	if req.MaxRole == nil && req.DeployPolicy == nil && req.PromoteFrom == nil && req.Priority == nil && req.Lineage == nil && !req.Backup.set {
		writeError(w, http.StatusBadRequest, codeBadRequest,
			"nothing to update: provide max_role, deploy_policy, promote_from, priority, lineage, and/or backup")
		return
	}
	settings, err := authz.SettingsOf(env)
	if err != nil {
		writeInternalError(r.Context(), w, "decode environment settings", err)
		return
	}
	if req.MaxRole != nil {
		role, ok := authz.ParseRole(*req.MaxRole)
		if !ok {
			writeError(w, http.StatusBadRequest, codeBadRequest, "max_role must be one of none, read, deploy, maintain, admin")
			return
		}
		settings.MaxRole = role
	}
	if req.DeployPolicy != nil {
		settings.DeployPolicy = *req.DeployPolicy
	}
	if req.PromoteFrom != nil {
		settings.PromoteFrom = *req.PromoteFrom
	}
	if req.Lineage != nil {
		if !gitsource.ValidMode(*req.Lineage) {
			writeError(w, http.StatusBadRequest, codeBadRequest, "lineage must be enforce, warn, or off")
			return
		}
		settings.Lineage = *req.Lineage
	}
	if req.Priority != nil {
		if *req.Priority == authz.PriorityHigh && settings.Priority != authz.PriorityHigh && !isInstanceAdmin(r) {
			writeError(w, http.StatusForbidden, codeForbidden, "instance admin required to raise an environment to high priority")
			return
		}
		settings.Priority = *req.Priority
	}
	if req.Backup.set {
		settings.Backup = nil
		if v := req.Backup.value; v != nil {
			settings.Backup = &authz.BackupSchedule{Schedule: v.Schedule, RetentionSeconds: v.RetentionSeconds, Strategy: v.Strategy}
		}
	}
	updated, err := h.projects.UpdateEnvironmentSettings(r.Context(), env.ID, settings)
	if err != nil {
		writeProjectError(r.Context(), w, err)
		return
	}
	logAccessChange(r, "environment settings changed", "environment", env.ID.String(),
		map[string]any{"max_role": env.MaxRole, "deploy_policy": env.DeployPolicy, "promote_from": env.PromoteFrom, "priority": env.Priority,
			"backup_schedule": env.BackupSchedule, "backup_retention_seconds": env.BackupRetentionSeconds, "backup_strategy": env.BackupStrategy,
			"lineage": env.Lineage},
		map[string]any{"max_role": updated.MaxRole, "deploy_policy": updated.DeployPolicy, "promote_from": updated.PromoteFrom, "priority": updated.Priority,
			"backup_schedule": updated.BackupSchedule, "backup_retention_seconds": updated.BackupRetentionSeconds, "backup_strategy": updated.BackupStrategy,
			"lineage": updated.Lineage})
	if updated.Priority != env.Priority && h.reconcile != nil {
		// Priority renders live from the environment row: the kernel
		// re-applies the application workloads with the new class and the
		// Deployments roll.
		h.reconcile.EnqueueFor(env.ID, reconcile.ReasonAPI)
	}
	writeJSON(w, http.StatusOK, struct {
		Environment environmentPayload `json:"environment"`
	}{newEnvironmentPayload(updated, environmentGrantFrom(r.Context()).Role)})
}

// POST /v1/environments/{id}/teardown
func (h *environmentsHandlers) teardown(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req struct {
		Purge bool `json:"purge"`
	}
	if r.ContentLength != 0 {
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
			return
		}
	}
	user := UserFrom(r.Context())
	run, existing, err := h.deploy.Teardown(r.Context(), id, req.Purge, h.journal, user.ID.String())
	if err != nil {
		switch {
		case errors.Is(err, deploy.ErrEnvironmentNotFound):
			writeError(w, http.StatusNotFound, codeNotFound, "environment not found")
		case errors.Is(err, deploy.ErrEnvironmentReleasing):
			writeError(w, http.StatusConflict, codeConflict, "environment is already releasing")
		case errors.Is(err, deploy.ErrDeploymentInFlight):
			writeError(w, http.StatusConflict, codeDeploymentInFlight,
				inFlightMessage(err, "a deployment is in flight"))
		case errors.Is(err, deploy.ErrEnvironmentBusy):
			writeEnvironmentBusy(w)
		default:
			writeInternalError(r.Context(), w, "teardown environment", err)
		}
		return
	}
	writeJSON(w, http.StatusAccepted, struct {
		RunID    string `json:"run_id"`
		Purge    bool   `json:"purge"`
		Existing bool   `json:"existing"`
	}{run.ID.String(), req.Purge, existing})
}

// DELETE /v1/environments/{id}. The raw delete removes rows only and leaves
// any cluster state orphaned; POST {id}/teardown is the paved path.
func (h *environmentsHandlers) delete(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := h.projects.DeleteEnvironment(r.Context(), id); err != nil {
		writeProjectError(r.Context(), w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
