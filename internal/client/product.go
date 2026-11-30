package client

import (
	"context"
	"encoding/json"
	"github.com/Hinkolas/skali/internal/build"
	"github.com/Hinkolas/skali/internal/diagnostic"
	"github.com/Hinkolas/skali/internal/gitsource"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// --- product payload shapes (mirror api/openapi.yaml) ---

type Project struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Access is the caller's standing: the project role and the effective
	// role per environment name (locked environments report none).
	Access ProjectAccess `json:"access"`
	// Summary is the list rollup, present only from ListProjectSummaries.
	Summary *ProjectSummary `json:"summary,omitempty"`
	// DeletingAt is set once a delete was decided: the environments are
	// being deleted and the project goes with the last of them.
	DeletingAt *time.Time `json:"deleting_at,omitempty"`
}

// ProjectSummary is the daemon's list rollup: every environment with its
// pointer state, cached health verdict, and revision pointers. Nothing in
// it costs the daemon a status projection, so listing every project of an
// installation is one cheap request.
type ProjectSummary struct {
	Environments []SummaryEnvironment `json:"environments"`
}

// SummaryEnvironment is one environment in the rollup. A locked one carries
// id, name, and access only.
type SummaryEnvironment struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Access string `json:"access"`
	State  string `json:"state,omitempty"`
	Health string `json:"health,omitempty"`
	// TargetRevision and ActiveRevision are the pointer row's revisions,
	// nil where the pointer is unset.
	TargetRevision *RevisionRef `json:"target_revision,omitempty"`
	ActiveRevision *RevisionRef `json:"active_revision,omitempty"`
}

// RevisionRef names one revision.
type RevisionRef struct {
	ID       string `json:"id"`
	Checksum string `json:"checksum"`
}

type ProjectAccess struct {
	Role         string            `json:"role"`
	Environments map[string]string `json:"environments"`
}

type Environment struct {
	ID            string   `json:"id"`
	ProjectID     string   `json:"project_id"`
	Name          string   `json:"name"`
	PreviousNames []string `json:"previous_names,omitempty"`
	// Access is the caller's effective role; "none" marks a locked
	// environment, which carries nothing else.
	Access    string               `json:"access"`
	CreatedAt *time.Time           `json:"created_at,omitempty"`
	Settings  *EnvironmentSettings `json:"settings,omitempty"`
	// State is the desired presence: active, down (stopped), or releasing
	// (being deleted). Empty on a locked environment.
	State string `json:"state,omitempty"`
}

// Locked: the caller may see the environment's name and nothing inside.
func (e Environment) Locked() bool { return e.Access == "none" }

type EnvironmentSettings struct {
	MaxRole      string   `json:"max_role"`
	DeployPolicy string   `json:"deploy_policy"`
	PromoteFrom  []string `json:"promote_from"`
	Priority     string   `json:"priority"`
	// Backup is the automatic backup schedule; nil when automatic backups
	// are off.
	Backup *BackupSchedule `json:"backup"`
	// Lineage is how direct deploys are held to the commit the environment
	// runs: enforce, warn, or off; empty from servers that predate it.
	Lineage string `json:"lineage,omitempty"`
}

// BackupSchedule is an environment's automatic backup setting: a
// five-field cron expression evaluated in UTC and how long the snapshots
// it takes are kept (the newest is always kept).
type BackupSchedule struct {
	Schedule         string `json:"schedule"`
	RetentionSeconds int64  `json:"retention_seconds"`
	Strategy         string `json:"strategy,omitempty"`
}

// EnvironmentSettingsPatch is a partial settings update; nil fields keep
// their value. Backup is tri-state on the wire: absent leaves the schedule
// as it is, null turns automatic backups off, an object sets them; build
// it with BackupPatch.
type EnvironmentSettingsPatch struct {
	Name         *string         `json:"name,omitempty"`
	MaxRole      *string         `json:"max_role,omitempty"`
	DeployPolicy *string         `json:"deploy_policy,omitempty"`
	PromoteFrom  *[]string       `json:"promote_from,omitempty"`
	Priority     *string         `json:"priority,omitempty"`
	Lineage      *string         `json:"lineage,omitempty"`
	Backup       json.RawMessage `json:"backup,omitempty"`
}

// BackupPatch renders the backup field of a settings patch: nil turns
// automatic backups off, a schedule sets them.
func BackupPatch(schedule *BackupSchedule) json.RawMessage {
	if schedule == nil {
		return json.RawMessage("null")
	}
	raw, err := json.Marshal(schedule)
	if err != nil {
		return json.RawMessage("null")
	}
	return raw
}

// Member is one user's role on a project (membership) or on an environment
// (cell). The members listing also carries InstanceAdmin and the effective
// role per environment name (only environments the caller may read).
type Member struct {
	UserID        string                       `json:"user_id"`
	Email         string                       `json:"email"`
	Name          string                       `json:"name"`
	Role          string                       `json:"role"`
	InstanceAdmin bool                         `json:"instance_admin"`
	Environments  map[string]MemberEnvironment `json:"environments"`
}

// MemberEnvironment is one grid cell: the effective role and the explicit
// per-environment role when one exists (empty when inherited).
type MemberEnvironment struct {
	Role string  `json:"role"`
	Cell *string `json:"cell"`
}

type DefinitionVersion struct {
	DefinitionVersionID string `json:"definition_version_id"`
	DefinitionHash      string `json:"definition_hash"`
}

type StagedValues struct {
	CandidateID string   `json:"candidate_id"`
	Staged      []string `json:"staged"`
	// Skipped lists submitted names the definition does not reference;
	// they were not staged.
	Skipped []string `json:"skipped"`
}

type BuildInput struct {
	InputHash  string `json:"input_hash"`
	ConfigHash string `json:"config_hash,omitempty"`
	Platform   string `json:"platform,omitempty"`
}

type PlanChange struct {
	Service     string `json:"service"`
	Action      string `json:"action"`
	Destructive bool   `json:"destructive,omitempty"`
	Detail      string `json:"detail,omitempty"`
}

type PlanValueChange struct {
	Name   string `json:"name"`
	Action string `json:"action"`
}

type PlanDocument struct {
	Project string            `json:"project"`
	Changes []PlanChange      `json:"changes"`
	Values  []PlanValueChange `json:"values"`
}

func (p *PlanDocument) Empty() bool {
	return p == nil || (len(p.Changes) == 0 && len(p.Values) == 0)
}

func (p *PlanDocument) Destructive() bool {
	if p == nil {
		return false
	}
	for _, change := range p.Changes {
		if change.Destructive {
			return true
		}
	}
	return false
}

type ArtifactAction struct {
	Application string `json:"application"`
	Action      string `json:"action"`
	Kind        string `json:"kind"`
	ArtifactID  string `json:"artifact_id"`
	BuildID     string `json:"build_id"`
	Upstream    string `json:"upstream"`
	Platform    string `json:"platform"`
	Reference   string `json:"reference"`
	Digest      string `json:"digest"`
	PushRef     string `json:"push_ref"`
	StepKey     string `json:"step_key"`
}

type PlanResult struct {
	Warnings []diagnostic.Warning `json:"warnings,omitempty"`
	Plan     *PlanDocument        `json:"plan"`
	Actions  []ArtifactAction     `json:"actions"`
	UpToDate bool                 `json:"up_to_date"`
	// Orphaned lists stored value names the definition no longer
	// references; deployments ignore them. Advisory only.
	Orphaned []string `json:"orphaned"`
	// VolumeSizesUnenforced: the manifest declares volumes but the target
	// cluster's storage driver enforces no sizes. Advisory only.
	VolumeSizesUnenforced bool `json:"volume_sizes_unenforced"`
	// RequiredRole is the environment role this deploy needs (deploy for
	// code-only, maintain when it changes the definition or values).
	RequiredRole string `json:"required_role"`
	// BypassProtection reports that the server consumed an explicit bypass
	// of the environment's promote-only policy for this request.
	BypassProtection bool `json:"bypass_protection"`
}

type Deployment struct {
	ID                  string `json:"id"`
	ProjectID           string `json:"project_id"`
	EnvironmentID       string `json:"environment_id"`
	DefinitionVersionID string `json:"definition_version_id"`
	Status              string `json:"status"`
	RevisionID          string `json:"revision_id"`
	RunID               string `json:"run_id"`
	BuildExecutor       string `json:"build_executor"`
	BypassProtection    bool   `json:"bypass_protection"`
}

type OpenedDeployment struct {
	Warnings              []diagnostic.Warning `json:"warnings,omitempty"`
	Deployment            *Deployment          `json:"deployment"`
	Plan                  *PlanDocument        `json:"plan"`
	Actions               []ArtifactAction     `json:"actions"`
	UpToDate              bool                 `json:"up_to_date"`
	Orphaned              []string             `json:"orphaned"`
	VolumeSizesUnenforced bool                 `json:"volume_sizes_unenforced"`
	RequiredRole          string               `json:"required_role"`
	BypassProtection      bool                 `json:"bypass_protection"`
}

// CompletedDeployment is the 202 body of complete: the run that carries the
// revision, promotion and rollout from here on.
type CompletedDeployment struct {
	RunID string `json:"run_id"`
}

type VerifiedArtifact struct {
	ID        string `json:"id"`
	Phase     string `json:"phase"`
	Reference string `json:"reference"`
	Digest    string `json:"digest"`
}

type Run struct {
	ID            string     `json:"id"`
	Kind          string     `json:"kind"`
	EnvironmentID *string    `json:"environment_id"`
	Actor         string     `json:"actor"`
	Status        string     `json:"status"`
	CreatedAt     time.Time  `json:"created_at"`
	StartedAt     *time.Time `json:"started_at"`
	FinishedAt    *time.Time `json:"finished_at"`
	// BypassProtection marks a deployment that entered a promote-only
	// environment on an environment admin's explicit bypass.
	BypassProtection bool `json:"bypass_protection"`
	// DeferredRoutes counts the routes whose TLS this run deferred because
	// the domain did not reach the installation yet (list views only).
	DeferredRoutes int64 `json:"deferred_routes,omitempty"`
	// Failure is the one-line reason a failed run recorded; empty when the
	// run did not fail or recorded none.
	Failure string `json:"failure,omitempty"`
	// Deployment is what a deployment, rollback, or restart run changes;
	// nil on other runs. Only the fields the CLI reads are decoded.
	Deployment *RunDeployment `json:"deployment,omitempty"`
}

// RunDeployment is the part of a run's deployment record the CLI shows.
type RunDeployment struct {
	// Source is the git commit the run's revision was built from.
	Source *gitsource.Source `json:"source,omitempty"`
}

type Attempt struct {
	ID         string     `json:"id"`
	Number     int64      `json:"number"`
	Status     string     `json:"status"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
}

type Step struct {
	ID         string     `json:"id"`
	Key        string     `json:"key"`
	Title      string     `json:"title"`
	Status     string     `json:"status"`
	CreatedAt  time.Time  `json:"created_at"`
	StartedAt  *time.Time `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
	Attempts   []Attempt  `json:"attempts"`
	Children   []Step     `json:"children"`
}

type RunTree struct {
	Run   Run    `json:"run"`
	Steps []Step `json:"steps"`
}

type LogEntry struct {
	Fields  map[string]any `json:"fields,omitempty"`
	Attempt int64          `json:"attempt"`
	Seq     int64          `json:"seq"`
	TS      time.Time      `json:"ts"`
	Level   string         `json:"level"`
	Message string         `json:"message"`
}

type Target struct {
	TargetRevisionID *string   `json:"target_revision_id"`
	ActiveRevisionID *string   `json:"active_revision_id"`
	UpdatedAt        time.Time `json:"updated_at"`
}

type RevisionSummary struct {
	ID                  string    `json:"id"`
	ProjectID           string    `json:"project_id"`
	EnvironmentID       string    `json:"environment_id"`
	DefinitionVersionID string    `json:"definition_version_id"`
	Schema              int       `json:"schema"`
	Checksum            string    `json:"checksum"`
	DefinitionHash      string    `json:"definition_hash"`
	ValuesHash          string    `json:"values_hash"`
	CompilerVersion     string    `json:"compiler_version"`
	CreatedAt           time.Time `json:"created_at"`
}

// --- projects and environments ---

func (c *Client) CreateProject(ctx context.Context, name string) (*Project, error) {
	var res struct {
		Project Project `json:"project"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/projects", map[string]string{"name": name}, &res); err != nil {
		return nil, err
	}
	return &res.Project, nil
}

func (c *Client) ListProjects(ctx context.Context) ([]Project, error) {
	var res struct {
		Projects []Project `json:"projects"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/projects", nil, &res); err != nil {
		return nil, err
	}
	return res.Projects, nil
}

// ListProjectSummaries lists the caller's projects with the daemon's
// rollup attached: environments, states, cached health, and revision
// pointers, in one request.
func (c *Client) ListProjectSummaries(ctx context.Context) ([]Project, error) {
	var res struct {
		Projects []Project `json:"projects"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/projects?include=summary", nil, &res); err != nil {
		return nil, err
	}
	return res.Projects, nil
}

// CreateEnvironment creates an environment; priority is normal or high
// (empty means normal; high needs an instance admin).
func (c *Client) CreateEnvironment(ctx context.Context, projectID, name, priority string) (*Environment, error) {
	var res struct {
		Environment Environment `json:"environment"`
	}
	body := map[string]string{"name": name}
	if priority != "" {
		body["priority"] = priority
	}
	err := c.do(ctx, http.MethodPost, "/v1/projects/"+projectID+"/environments", body, &res)
	if err != nil {
		return nil, err
	}
	return &res.Environment, nil
}

// UpdateEnvironmentSettings patches environment settings. Requires a fresh
// session and environment admin.
func (c *Client) UpdateEnvironmentSettings(ctx context.Context, environmentID string, patch EnvironmentSettingsPatch) (*Environment, error) {
	var res struct {
		Environment Environment `json:"environment"`
	}
	if err := c.do(ctx, http.MethodPatch, "/v1/environments/"+environmentID, patch, &res); err != nil {
		return nil, err
	}
	return &res.Environment, nil
}

// --- members and cells ---

func (c *Client) ListMembers(ctx context.Context, projectID string) ([]Member, error) {
	var res struct {
		Members []Member `json:"members"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/projects/"+projectID+"/members", nil, &res); err != nil {
		return nil, err
	}
	return res.Members, nil
}

// SetMember adds or changes a membership; user is an id or an email.
// Requires a fresh session and project admin.
func (c *Client) SetMember(ctx context.Context, projectID, user, role string) (*Member, error) {
	var res struct {
		Member Member `json:"member"`
	}
	err := c.do(ctx, http.MethodPut, "/v1/projects/"+projectID+"/members/"+url.PathEscape(user),
		map[string]string{"role": role}, &res)
	if err != nil {
		return nil, err
	}
	return &res.Member, nil
}

func (c *Client) RemoveMember(ctx context.Context, projectID, user string) error {
	return c.do(ctx, http.MethodDelete, "/v1/projects/"+projectID+"/members/"+url.PathEscape(user), nil, nil)
}

func (c *Client) ListEnvironmentAccess(ctx context.Context, environmentID string) ([]Member, error) {
	var res struct {
		Access []Member `json:"access"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/environments/"+environmentID+"/access", nil, &res); err != nil {
		return nil, err
	}
	return res.Access, nil
}

// SetEnvironmentAccess sets a cell; user is an id or an email. Requires a
// fresh session and environment admin.
func (c *Client) SetEnvironmentAccess(ctx context.Context, environmentID, user, role string) (*Member, error) {
	var res struct {
		Access Member `json:"access"`
	}
	err := c.do(ctx, http.MethodPut, "/v1/environments/"+environmentID+"/access/"+url.PathEscape(user),
		map[string]string{"role": role}, &res)
	if err != nil {
		return nil, err
	}
	return &res.Access, nil
}

func (c *Client) RemoveEnvironmentAccess(ctx context.Context, environmentID, user string) error {
	return c.do(ctx, http.MethodDelete, "/v1/environments/"+environmentID+"/access/"+url.PathEscape(user), nil, nil)
}

func (c *Client) ListEnvironments(ctx context.Context, projectID string) ([]Environment, error) {
	var res struct {
		Environments []Environment `json:"environments"`
	}
	// The summary carries each environment's state from the daemon's cache.
	if err := c.do(ctx, http.MethodGet, "/v1/projects/"+projectID+"/environments?include=summary", nil, &res); err != nil {
		return nil, err
	}
	return res.Environments, nil
}

func (c *Client) GetEnvironment(ctx context.Context, environmentID string) (*Environment, error) {
	var res struct {
		Environment Environment `json:"environment"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/environments/"+environmentID, nil, &res); err != nil {
		return nil, err
	}
	return &res.Environment, nil
}

// ProjectDeletion is a project delete's answer: Deleted when the project
// had no environments and is gone already; otherwise the purges under way,
// and the project goes with the last of them.
type ProjectDeletion struct {
	Deleted bool
	Purges  []EnvironmentPurge `json:"purges"`
}

// EnvironmentPurge names one environment's purge; RunID is empty when the
// environment was already being deleted before this call.
type EnvironmentPurge struct {
	EnvironmentID string `json:"environment_id"`
	RunID         string `json:"run_id,omitempty"`
}

// DeleteProject deletes a project with every environment. Requires a
// fresh session. Repeating it resumes an interrupted delete.
func (c *Client) DeleteProject(ctx context.Context, projectID string) (*ProjectDeletion, error) {
	var res ProjectDeletion
	if err := c.do(ctx, http.MethodDelete, "/v1/projects/"+projectID, nil, &res); err != nil {
		return nil, err
	}
	res.Deleted = res.Purges == nil
	return &res, nil
}

// GetProject reads one project; a 404 means it is gone (or invisible).
func (c *Client) GetProject(ctx context.Context, projectID string) (*Project, error) {
	var res struct {
		Project Project `json:"project"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/projects/"+projectID, nil, &res); err != nil {
		return nil, err
	}
	return &res.Project, nil
}

// TeardownEnvironment persists the destructive teardown decision on the
// server and returns the run to attach to; existing reports that the same
// decision was already running and no new run began. Requires a fresh
// session.
func (c *Client) TeardownEnvironment(ctx context.Context, environmentID string, purge bool) (runID string, existing bool, err error) {
	var res struct {
		RunID    string `json:"run_id"`
		Existing bool   `json:"existing"`
	}
	err = c.do(ctx, http.MethodPost, "/v1/environments/"+environmentID+"/teardown",
		map[string]bool{"purge": purge}, &res)
	if err != nil {
		return "", false, err
	}
	return res.RunID, res.Existing, nil
}

// Reauthenticate refreshes the session's recent-authentication window with
// the account password, unlocking the destructive endpoints.
func (c *Client) Reauthenticate(ctx context.Context, password string) error {
	return c.do(ctx, http.MethodPost, "/v1/auth/reauth", map[string]string{"password": password}, nil)
}

// ReauthenticateWithCode is the second-factor variant for accounts with
// two-factor authentication enrolled, which the server requires over the
// password.
func (c *Client) ReauthenticateWithCode(ctx context.Context, code string) error {
	return c.do(ctx, http.MethodPost, "/v1/auth/reauth", map[string]string{"code": code}, nil)
}

// --- deployment flow ---

func (c *Client) SubmitDefinition(ctx context.Context, projectID, source, format string) (*DefinitionVersion, error) {
	var res DefinitionVersion
	err := c.do(ctx, http.MethodPost, "/v1/projects/"+projectID+"/definitions",
		map[string]string{"source": source, "format": format}, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) StageValues(ctx context.Context, environmentID string, values map[string]string, definitionVersionID string) (*StagedValues, error) {
	var res StagedValues
	body := map[string]any{"values": values}
	if definitionVersionID != "" {
		body["definition_version_id"] = definitionVersionID
	}
	if err := c.do(ctx, http.MethodPut, "/v1/environments/"+environmentID+"/values", body, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

type DeployRequest struct {
	DefinitionVersionID string `json:"definition_version_id,omitempty"`
	// FromEnvironmentID promotes the source environment's active revision
	// instead of a submitted definition; exactly one of the two is set.
	FromEnvironmentID string                `json:"from_environment_id,omitempty"`
	CandidateID       string                `json:"candidate_id,omitempty"`
	BuildExecutor     string                `json:"build_executor,omitempty"`
	AllowDestructive  bool                  `json:"allow_destructive,omitempty"`
	Builds            map[string]BuildInput `json:"builds,omitempty"`
	// Force deploys even when the environment is up to date; application
	// workloads restart at promotion.
	Force bool `json:"force,omitempty"`
	// Rebuild ignores artifact reuse: builds run again and images
	// re-import, picking up moved upstream tags and refreshed bases.
	Rebuild bool `json:"rebuild,omitempty"`
	// LocalApplications declares applications this dev session runs on the
	// host: no build input, no artifact; the server intercepts their
	// Service to the declared host ports. Each deploy replaces the
	// environment's intercept set, so an absent map clears it.
	LocalApplications map[string]LocalApplication `json:"local_applications,omitempty"`
	// PruneValues removes the stored values the definition no longer
	// references as part of the deployment; they show as prune rows in the
	// plan instead of the orphaned advisory.
	PruneValues bool `json:"prune_values,omitempty"`
	// BypassProtection asks to deploy into a promote-only environment, or
	// past the lineage check, anyway; the server consumes it only when a
	// protection would refuse and then requires environment admin and a
	// fresh session.
	BypassProtection bool `json:"bypass_protection,omitempty"`
	// Source is the commit the checkout is at and Lineage how it relates
	// to the commit the environment runs. Open only, and only against a
	// server that serves the environment's source (skalid rejects unknown
	// fields); Plan never sends them.
	Source  *gitsource.Source  `json:"source,omitempty"`
	Lineage *gitsource.Lineage `json:"lineage,omitempty"`
}

// LocalApplication maps an application's manifest port names to the host
// ports its local dev process listens on.
type LocalApplication struct {
	Ports map[string]int `json:"ports,omitempty"`
}

func (c *Client) Plan(ctx context.Context, environmentID string, req DeployRequest) (*PlanResult, error) {
	var res PlanResult
	body := map[string]any{}
	if req.DefinitionVersionID != "" {
		body["definition_version_id"] = req.DefinitionVersionID
	}
	if req.FromEnvironmentID != "" {
		body["from_environment_id"] = req.FromEnvironmentID
	}
	if req.CandidateID != "" {
		body["candidate_id"] = req.CandidateID
	}
	if len(req.Builds) > 0 {
		body["builds"] = req.Builds
	}
	if req.Rebuild {
		body["rebuild"] = true
	}
	if len(req.LocalApplications) > 0 {
		body["local_applications"] = req.LocalApplications
	}
	if req.PruneValues {
		body["prune_values"] = true
	}
	// Sent only when set: skalid rejects unknown fields, and a newer CLI
	// must keep planning against an older installation.
	if req.BypassProtection {
		body["bypass_protection"] = true
	}
	if err := c.do(ctx, http.MethodPost, "/v1/environments/"+environmentID+"/plan", body, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) OpenDeployment(ctx context.Context, environmentID string, req DeployRequest) (*OpenedDeployment, error) {
	var res OpenedDeployment
	if err := c.do(ctx, http.MethodPost, "/v1/environments/"+environmentID+"/deployments", req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) GetDeployment(ctx context.Context, id string) (*OpenedDeployment, error) {
	var res OpenedDeployment
	if err := c.do(ctx, http.MethodGet, "/v1/deployments/"+id, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) CompleteDeployment(ctx context.Context, id string) (*CompletedDeployment, error) {
	var res CompletedDeployment
	if err := c.do(ctx, http.MethodPost, "/v1/deployments/"+id+"/complete", nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// FailDeployment closes the artifact window as failed; reason becomes the
// run's one-line failure summary.
func (c *Client) FailDeployment(ctx context.Context, id, reason string) error {
	return c.do(ctx, http.MethodPost, "/v1/deployments/"+id+"/fail", map[string]string{"reason": reason}, nil)
}

func (c *Client) VerifyArtifact(ctx context.Context, artifactID, deploymentID, digest string) (*VerifiedArtifact, error) {
	var res VerifiedArtifact
	err := c.do(ctx, http.MethodPost, "/v1/artifacts/"+artifactID+"/verify",
		map[string]string{"deployment_id": deploymentID, "digest": digest}, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) HeartbeatBuild(ctx context.Context, buildID string) (bool, error) {
	var res struct {
		Alive bool `json:"alive"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/builds/"+buildID+"/heartbeat", nil, &res); err != nil {
		return false, err
	}
	return res.Alive, nil
}

// --- runs and client steps ---

func (c *Client) ListRuns(ctx context.Context, environmentID string) ([]Run, error) {
	var res struct {
		Runs []Run `json:"runs"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/environments/"+environmentID+"/runs", nil, &res); err != nil {
		return nil, err
	}
	return res.Runs, nil
}

func (c *Client) GetRun(ctx context.Context, id string) (*RunTree, error) {
	var res RunTree
	if err := c.do(ctx, http.MethodGet, "/v1/runs/"+id, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// CancelOutcome is what cancelling a run did to its environment's target.
type CancelOutcome struct {
	Status string `json:"status"`
	// Fallback: the target returned to the prior active revision.
	Fallback bool `json:"fallback"`
	// Continues: a first deployment had no earlier revision to return to,
	// so its revision stays the target and keeps rolling out without a run.
	Continues bool `json:"continues"`
}

func (c *Client) CancelRun(ctx context.Context, id string) (*CancelOutcome, error) {
	var res CancelOutcome
	if err := c.do(ctx, http.MethodPost, "/v1/runs/"+id+"/cancel", nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) EnsureStep(ctx context.Context, runID, key, title, parentKey string) (*Step, error) {
	var res Step
	err := c.do(ctx, http.MethodPost, "/v1/runs/"+runID+"/steps",
		map[string]string{"key": key, "title": title, "parent_key": parentKey}, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) SetStepStatus(ctx context.Context, stepID, status string) error {
	return c.do(ctx, http.MethodPatch, "/v1/steps/"+stepID, map[string]string{"status": status}, nil)
}

// maxInsightsResponseBytes bounds a downloaded insights report: its
// encoded bound, with room for redaction lengthening its texts.
const maxInsightsResponseBytes = 4 * build.MaxInsightsJSONBytes

// PutBuildInsights uploads the insights report of the build a step ran.
func (c *Client) PutBuildInsights(ctx context.Context, stepID string, report build.Insights) error {
	return c.do(ctx, http.MethodPut, "/v1/steps/"+stepID+"/build-insights", report, nil)
}

// BuildInsights reads the insights report of the build a step ran;
// IsNotFound reports that none was uploaded.
func (c *Client) BuildInsights(ctx context.Context, stepID string) (*build.Insights, error) {
	var report build.Insights
	if err := c.read(ctx, "/v1/steps/"+stepID+"/build-insights", &report, maxInsightsResponseBytes); err != nil {
		return nil, err
	}
	return &report, nil
}

func (c *Client) StepLogs(ctx context.Context, stepID, after string, limit int) ([]LogEntry, string, error) {
	var res struct {
		Logs []LogEntry `json:"logs"`
		Next string     `json:"next"`
	}
	path := "/v1/steps/" + stepID + "/logs"
	if after != "" {
		path += "?after=" + after
	}
	_ = limit
	if err := c.do(ctx, http.MethodGet, path, nil, &res); err != nil {
		return nil, "", err
	}
	return res.Logs, res.Next, nil
}

func (c *Client) Target(ctx context.Context, environmentID string) (*Target, error) {
	var res struct {
		Target Target `json:"target"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/environments/"+environmentID+"/target", nil, &res); err != nil {
		return nil, err
	}
	return &res.Target, nil
}

func (c *Client) ListRevisions(ctx context.Context, environmentID string) ([]RevisionSummary, error) {
	var res struct {
		Revisions []RevisionSummary `json:"revisions"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/environments/"+environmentID+"/revisions", nil, &res); err != nil {
		return nil, err
	}
	return res.Revisions, nil
}

// SetTargetResult is the rollback response: the moved pointer pair and the
// run that carries the rollout.
type SetTargetResult struct {
	Warnings []diagnostic.Warning `json:"warnings,omitempty"`
	Target   Target               `json:"target"`
	RunID    string               `json:"run_id"`
}

// SetTarget rolls the environment back to an existing revision.
// allowDestructive confirms a rollback the daemon refused with
// destructive_change; it is only sent when set, since daemons that predate
// it reject the field.
func (c *Client) SetTarget(ctx context.Context, environmentID, revisionID string,
	allowDestructive bool) (*SetTargetResult, error) {
	var res SetTargetResult
	body := struct {
		RevisionID       string `json:"revision_id"`
		AllowDestructive bool   `json:"allow_destructive,omitempty"`
	}{revisionID, allowDestructive}
	err := c.do(ctx, http.MethodPut, "/v1/environments/"+environmentID+"/target", body, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// EnvironmentStatus is the topology and health projection; the CLI shows
// it in dev status and after rollouts.
type EnvironmentStatus struct {
	EnvironmentID  string `json:"environment_id"`
	State          string `json:"state"`
	TargetRevision *struct {
		ID       string `json:"id"`
		Checksum string `json:"checksum"`
	} `json:"target_revision"`
	ActiveRevision *struct {
		ID       string `json:"id"`
		Checksum string `json:"checksum"`
	} `json:"active_revision"`
	Observation struct {
		State string `json:"state"`
	} `json:"observation"`
	// Platforms lists the observed platforms of the cluster's application
	// nodes; nil when the server predates the field or the observation has
	// not synced.
	Platforms []string `json:"platforms"`
	// PlatformPreference is the cluster's ordered build platform
	// preference; nil when the server predates the field or none is
	// configured.
	PlatformPreference []string        `json:"platform_preference"`
	Services           []ServiceStatus `json:"services"`
	// IncompleteRestore is the restore holding the environment down; nil
	// when none does (or the server predates the field).
	IncompleteRestore *IncompleteRestore `json:"incomplete_restore"`
}

// IncompleteRestore is a restore that stopped its environment and did not
// complete: deployments are refused until a restore completes or its data
// is accepted.
type IncompleteRestore struct {
	ID         string     `json:"id"`
	RunID      *string    `json:"run_id"`
	SnapshotID string     `json:"snapshot_id"`
	Status     string     `json:"status"`
	Error      string     `json:"error"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
	Components []string   `json:"components"`
}

type ServiceStatus struct {
	Key         string `json:"key"`
	Type        string `json:"type"`
	Health      string `json:"health"`
	Intercepted bool   `json:"intercepted,omitempty"`
	Diagnostics []struct {
		Severity string `json:"severity"`
		Code     string `json:"code"`
		Message  string `json:"message"`
	} `json:"diagnostics"`
	Pods []struct {
		Name  string `json:"name"`
		Ready bool   `json:"ready"`
		Phase string `json:"phase"`
	} `json:"pods"`
	Routes []RouteStatus `json:"routes,omitempty"`
}

// RouteStatus is one public route with its edge policies; Certificate is
// nil where none exists by design (tls disabled, local installation).
type RouteStatus struct {
	Key      string `json:"key"`
	Domain   string `json:"domain"`
	Path     string `json:"path"`
	TLS      string `json:"tls"`
	Strategy string `json:"strategy"`
	// Compress is false only where the route opted out of edge
	// compression (and on servers that predate the field).
	Compress    bool               `json:"compress"`
	Certificate *CertificateStatus `json:"certificate,omitempty"`
	// Edge reports whether the domain reaches this installation; nil where
	// no certificate is expected, before the first probe, or when the
	// server predates the field.
	Edge *EdgeStatus `json:"edge,omitempty"`
	// Aliases are the hostnames redirecting to Domain.
	Aliases []RouteAliasStatus `json:"aliases,omitempty"`
}

// RouteAliasStatus is one route alias with its own certificate and edge
// verdict, shaped like the route's.
type RouteAliasStatus struct {
	Domain      string             `json:"domain"`
	Certificate *CertificateStatus `json:"certificate,omitempty"`
	Edge        *EdgeStatus        `json:"edge,omitempty"`
}

// Deferred reports an alias whose certificate waits for its hostname to
// reach this installation, like RouteStatus.Deferred.
func (a RouteAliasStatus) Deferred() bool {
	return a.Edge != nil && a.Edge.Deferred
}

// EdgeStatus is the reconciler's last probe of a route domain.
type EdgeStatus struct {
	State     string     `json:"state"` // reachable | partial | unreachable | unresolved | unknown
	Message   string     `json:"message,omitempty"`
	CheckedAt *time.Time `json:"checked_at"`
	Addresses []string   `json:"addresses"`
	// Deferred is the reconciler's conclusion that TLS waits for the
	// domain: it does not reach this installation and no certificate
	// usable for it is on hand (a valid one issued for the route's
	// previous domain keeps serving but does not count).
	Deferred bool `json:"deferred"`
}

// Deferred reports a route whose certificate waits for its domain to reach
// this installation. The reconciler decides; an unprobed route never
// counts.
func (r RouteStatus) Deferred() bool {
	return r.Edge != nil && r.Edge.Deferred
}

type CertificateStatus struct {
	FailedAttempts           int32      `json:"failed_attempts"`
	LastFailureTime          *time.Time `json:"last_failure_time"`
	NextRetryTime            *time.Time `json:"next_retry_time"`
	NextPrivateKeySecretName string     `json:"next_private_key_secret_name,omitempty"`
	Name                     string     `json:"name"`
	SecretName               string     `json:"secret_name"`
	State                    string     `json:"state"` // pending | issuing | active | failing | expired
	Reason                   string     `json:"reason,omitempty"`
	Message                  string     `json:"message,omitempty"`
	NotAfter                 *time.Time `json:"not_after"`
	RenewalTime              *time.Time `json:"renewal_time"`
}

// ValueEntry is one stored environment value; values are write-only, so an
// entry carries the name and version alone.
type ValueEntry struct {
	Name    string `json:"name"`
	Version int64  `json:"version"`
}

func (c *Client) EnvironmentValues(ctx context.Context, environmentID string) ([]ValueEntry, error) {
	var res struct {
		Values []ValueEntry `json:"values"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/environments/"+environmentID+"/values", nil, &res); err != nil {
		return nil, err
	}
	return res.Values, nil
}

// RouteProbe is one manual edge probe of a route domain, or of one of the
// route's aliases (Alias set, Domain the alias hostname).
type RouteProbe struct {
	Service string    `json:"service"`
	Key     string    `json:"key"`
	Domain  string    `json:"domain"`
	Alias   bool      `json:"alias,omitempty"`
	Edge    EdgeProbe `json:"edge"`
}

// EdgeProbe is a probe's verdict with its per-address detail.
type EdgeProbe struct {
	State     string        `json:"state"` // reachable | partial | unreachable | unresolved | unknown
	Message   string        `json:"message,omitempty"`
	CheckedAt time.Time     `json:"checked_at"`
	Addresses []EdgeAddress `json:"addresses"`
}

type EdgeAddress struct {
	Address string `json:"address"`
	Outcome string `json:"outcome"` // ours | foreign | unreachable
	Detail  string `json:"detail,omitempty"`
}

// ProbeRoutes checks right now whether the environment's route domains
// reach the installation and returns one verdict per TLS route.
func (c *Client) ProbeRoutes(ctx context.Context, environmentID string) ([]RouteProbe, error) {
	var res struct {
		Routes []RouteProbe `json:"routes"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/environments/"+environmentID+"/routes/probe", nil, &res); err != nil {
		return nil, err
	}
	return res.Routes, nil
}

// EnvironmentSource is the environment's lineage mode and the commit it
// runs.
type EnvironmentSource struct {
	Lineage string `json:"lineage"`
	// Live is nil when the environment runs no recorded commit.
	Live *LiveSource `json:"live"`
}

// LiveSource is the commit an environment runs and who deployed it when.
type LiveSource struct {
	gitsource.Source
	Actor      string    `json:"actor"`
	ActorName  string    `json:"actor_name"`
	DeployedAt time.Time `json:"deployed_at"`
}

// GetEnvironmentSource reads the environment's lineage mode and running
// commit. A server that predates lineage answers 404; ok is false then.
func (c *Client) GetEnvironmentSource(ctx context.Context, environmentID string) (source *EnvironmentSource, ok bool, err error) {
	var res EnvironmentSource
	if err := c.do(ctx, http.MethodGet, "/v1/environments/"+environmentID+"/source", nil, &res); err != nil {
		if IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return &res, true, nil
}

func (c *Client) EnvironmentStatus(ctx context.Context, environmentID string) (*EnvironmentStatus, error) {
	var res EnvironmentStatus
	if err := c.do(ctx, http.MethodGet, "/v1/environments/"+environmentID+"/status", nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// ResolvedEnvironment is one application's fully resolved variable set: what
// its pod would receive, with endpoint-bearing outputs rewritten to the
// host's loopback ports. Variables whose services are not provisioned are
// omitted with a warning.
type ResolvedEnvironment struct {
	Values   map[string]string `json:"values"`
	Warnings []string          `json:"warnings"`
}

// ApplicationEnvironment resolves an application's environment for host-run
// processes (skali dev). Requires fresh authentication like credential
// reveal; portBase is the first host port of the CLI's loopback range.
func (c *Client) ApplicationEnvironment(ctx context.Context, environmentID, applicationKey string, portBase int) (*ResolvedEnvironment, error) {
	var res ResolvedEnvironment
	path := "/v1/environments/" + environmentID + "/applications/" + applicationKey +
		"/environment?audience=local&port_base=" + strconv.Itoa(portBase)
	if err := c.do(ctx, http.MethodGet, path, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// BackupTarget is a backup location as the API reports it: everything
// except the secret access key, which is write-only.
type BackupTarget struct {
	Name        string `json:"name"`
	Endpoint    string `json:"endpoint"`
	Region      string `json:"region"`
	Bucket      string `json:"bucket"`
	Prefix      string `json:"prefix"`
	AccessKeyID string `json:"access_key_id"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

// BackupTargetInput is one complete backup target write; there are no
// partial updates.
type BackupTargetInput struct {
	Endpoint        string `json:"endpoint"`
	Region          string `json:"region"`
	Bucket          string `json:"bucket"`
	Prefix          string `json:"prefix"`
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
}

func (c *Client) GetBackupTarget(ctx context.Context) (*BackupTarget, error) {
	var res struct {
		Target BackupTarget `json:"target"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/system/backup-target", nil, &res); err != nil {
		return nil, err
	}
	return &res.Target, nil
}

func (c *Client) PutBackupTarget(ctx context.Context, input BackupTargetInput) (*BackupTarget, error) {
	var res struct {
		Target BackupTarget `json:"target"`
	}
	if err := c.do(ctx, http.MethodPut, "/v1/system/backup-target", input, &res); err != nil {
		return nil, err
	}
	return &res.Target, nil
}

// DeleteBackupTarget removes the configured backup target and its stored
// credentials. Snapshots already written to the bucket stay untouched.
func (c *Client) DeleteBackupTarget(ctx context.Context) error {
	return c.do(ctx, http.MethodDelete, "/v1/system/backup-target", nil, nil)
}

// BackupSnapshot is one listable snapshot, read from its S3 manifest.
type BackupSnapshot struct {
	ID               string `json:"id"`
	Environment      string `json:"environment"`
	EnvironmentID    string `json:"environment_id,omitempty"`
	Orphaned         bool   `json:"orphaned,omitempty"`
	CreatedAt        string `json:"created_at"`
	RevisionChecksum string `json:"revision_checksum"`
	Encryption       string `json:"encryption"`
	// Trigger is manual or scheduled; scheduled snapshots expire under
	// their environment's retention.
	Trigger   string `json:"trigger"`
	Strategy  string `json:"strategy"`
	Databases int    `json:"databases"`
	Buckets   int    `json:"buckets"`
	Volumes   int    `json:"volumes"`
	Bytes     int64  `json:"bytes"`
}

// Origin words where a snapshot came from: "manual", or "scheduled" for
// one the environment's backup schedule took.
func (s *BackupSnapshot) Origin() string {
	if s.Trigger == "scheduled" {
		return "scheduled"
	}
	return "manual"
}

// CreateBackupResult identifies the accepted backup operation.
type CreateBackupResult struct {
	RunID    string `json:"run_id"`
	BackupID string `json:"backup_id"`
}

// CreateBackup requests a manual snapshot of the environment's data.
func (c *Client) CreateBackup(ctx context.Context, environmentID string) (*CreateBackupResult, error) {
	var res CreateBackupResult
	if err := c.do(ctx, http.MethodPost, "/v1/environments/"+environmentID+"/backups", nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// ListBackups returns the environment's snapshots, newest first.
func (c *Client) ListBackups(ctx context.Context, environmentID string) ([]BackupSnapshot, error) {
	var res struct {
		Snapshots []BackupSnapshot `json:"snapshots"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/environments/"+environmentID+"/backups", nil, &res); err != nil {
		return nil, err
	}
	return res.Snapshots, nil
}

// ListProjectBackups returns the snapshots of every environment of the
// project, newest first.
func (c *Client) ListProjectBackups(ctx context.Context, projectID string) ([]BackupSnapshot, error) {
	var res struct {
		Snapshots []BackupSnapshot `json:"snapshots"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/projects/"+projectID+"/backups", nil, &res); err != nil {
		return nil, err
	}
	return res.Snapshots, nil
}

// DeleteBackupSnapshot removes one of the project's snapshots from the
// backup target. One-way; the server refuses while a restore reads it.
func (c *Client) DeleteBackupSnapshot(ctx context.Context, projectID, snapshotID string) error {
	return c.do(ctx, http.MethodDelete, "/v1/projects/"+projectID+"/backups/"+snapshotID, nil, nil)
}

// RestoreBackup requests a stop-first restore of one of the project's
// snapshots into the environment; the environment stops, data is replaced,
// and the current revision resumes.
func (c *Client) RestoreBackup(ctx context.Context, environmentID, snapshotID string) (string, error) {
	var res struct {
		RunID string `json:"run_id"`
	}
	err := c.do(ctx, http.MethodPost, "/v1/environments/"+environmentID+"/restore",
		map[string]string{"snapshot_id": snapshotID}, &res)
	if err != nil {
		return "", err
	}
	return res.RunID, nil
}

// AcceptIncompleteRestore lifts the hold the named incomplete restore
// keeps on the environment, accepting its data as it is; the environment
// stays down until the next deployment. It returns the journaled run.
func (c *Client) AcceptIncompleteRestore(ctx context.Context, environmentID, restoreID string) (string, error) {
	var res struct {
		RunID string `json:"run_id"`
	}
	err := c.do(ctx, http.MethodPost, "/v1/environments/"+environmentID+"/restore/accept",
		map[string]string{"restore_id": restoreID}, &res)
	if err != nil {
		return "", err
	}
	return res.RunID, nil
}

// DatabasePool is one managed PostgreSQL pool with its tuning, from
// GET /v1/system/database-pools.
type DatabasePool struct {
	Name         string                 `json:"name"`
	Class        string                 `json:"class"`
	Engine       string                 `json:"engine"`
	Major        int                    `json:"major"`
	Instances    int                    `json:"instances"`
	StorageBytes int64                  `json:"storage_bytes"`
	Image        string                 `json:"image"`
	NodePort     *int                   `json:"node_port"`
	State        string                 `json:"state"`
	Memory       DatabasePoolMemory     `json:"memory"`
	Parameters   DatabasePoolParameters `json:"parameters"`
	Observed     *DatabasePoolObserved  `json:"observed"`
	// Connections is the pool's connection check; nil where nothing checks
	// connections and before the first check.
	Connections *DatabasePoolConnections `json:"connections"`
	CreatedAt   string                   `json:"created_at"`
	UpdatedAt   string                   `json:"updated_at"`
	// Members, Databases and Incidents come with
	// GET /v1/system/database-pools/{name} only; the list leaves them empty.
	Members   []DatabasePoolMember   `json:"members"`
	Databases []DatabasePoolDatabase `json:"databases"`
	Incidents []DatabasePoolIncident `json:"incidents"`
}

// DatabasePoolConnections is whether a new ordinary login to the pool
// succeeds (available, saturated, refusing, unknown) with the newest
// successful check's usage; Incident is the open refusal incident.
type DatabasePoolConnections struct {
	State     string                `json:"state"`
	Reason    string                `json:"reason,omitempty"`
	Since     *string               `json:"since"`
	CheckedAt *string               `json:"checked_at"`
	Used      *int                  `json:"used"`
	Limit     *int                  `json:"limit"`
	Max       *int                  `json:"max_connections"`
	Incident  *DatabasePoolIncident `json:"incident"`
}

// DatabasePoolIncident is one stretch of time a pool refused new
// connections; ClosedAt is nil while it lasts.
type DatabasePoolIncident struct {
	ID       string  `json:"id"`
	Code     string  `json:"code"`
	Message  string  `json:"message"`
	OpenedAt string  `json:"opened_at"`
	ClosedAt *string `json:"closed_at"`
}

// DatabasePoolMember is one instance pod of a pool.
type DatabasePoolMember struct {
	Name      string  `json:"name"`
	Role      string  `json:"role"`
	Node      string  `json:"node,omitempty"`
	Ready     bool    `json:"ready"`
	Restarts  int     `json:"restarts"`
	StartedAt *string `json:"started_at"`
	Phase     string  `json:"phase"`
}

// DatabasePoolDatabase is one logical database on a pool with its owner;
// Project and Environment are nil for system-owned databases.
type DatabasePoolDatabase struct {
	DatabaseName string `json:"database_name"`
	RoleName     string `json:"role_name"`
	Owner        string `json:"owner"`
	SystemKey    string `json:"system_key,omitempty"`
	ServiceKey   string `json:"service_key,omitempty"`
	Project      *struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		DisplayName string `json:"display_name"`
	} `json:"project"`
	Environment *struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"environment"`
	Phase        string `json:"phase"`
	StorageBytes int64  `json:"storage_bytes"`
	UsedBytes    *int64 `json:"used_bytes"`
	// Connections counts the database's client connections at the newest
	// connection check.
	Connections *int   `json:"connections"`
	CreatedAt   string `json:"created_at"`
}

// DatabasePoolMemory is a pool's memory budget. Bytes is nil while the
// automatic budget cannot be computed (no database node observed yet).
type DatabasePoolMemory struct {
	Bytes  *int64 `json:"bytes"`
	Auto   bool   `json:"auto"`
	Node   string `json:"node,omitempty"`
	Capped bool   `json:"capped,omitempty"`
}

// DatabasePoolParameters is the effective postgresql.conf set with the
// overrides that shaped it.
type DatabasePoolParameters struct {
	Effective   map[string]string `json:"effective"`
	Overrides   map[string]string `json:"overrides"`
	RestartKeys []string          `json:"restart_keys"`
	Allowed     []string          `json:"allowed"`
}

// DatabasePoolObserved is the CNPG cluster status when observed.
type DatabasePoolObserved struct {
	Phase          string `json:"phase"`
	Instances      int    `json:"instances"`
	ReadyInstances int    `json:"ready_instances"`
	Primary        string `json:"primary,omitempty"`
}

// DatabasePoolSettingsInput is a pool tuning write. MemoryBytes nil keeps
// the budget; AutoMemory returns it to automatic (an explicit JSON null);
// Parameters nil keeps the overrides, otherwise replaces them all.
type DatabasePoolSettingsInput struct {
	MemoryBytes *int64
	AutoMemory  bool
	Parameters  map[string]string
}

// MarshalJSON renders the three-way memory field: absent, null, or a number.
func (in DatabasePoolSettingsInput) MarshalJSON() ([]byte, error) {
	body := map[string]any{}
	switch {
	case in.AutoMemory:
		body["memory_bytes"] = nil
	case in.MemoryBytes != nil:
		body["memory_bytes"] = *in.MemoryBytes
	}
	if in.Parameters != nil {
		body["parameters"] = in.Parameters
	}
	return json.Marshal(body)
}

func (c *Client) ListDatabasePools(ctx context.Context) ([]DatabasePool, error) {
	var res struct {
		Pools []DatabasePool `json:"pools"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/system/database-pools", nil, &res); err != nil {
		return nil, err
	}
	return res.Pools, nil
}

// GetDatabasePool reads one pool with its members and databases.
func (c *Client) GetDatabasePool(ctx context.Context, name string) (*DatabasePool, error) {
	var res struct {
		Pool DatabasePool `json:"pool"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/system/database-pools/"+url.PathEscape(name), nil, &res); err != nil {
		return nil, err
	}
	return &res.Pool, nil
}

func (c *Client) PutDatabasePoolSettings(ctx context.Context, name string, input DatabasePoolSettingsInput) (*DatabasePool, error) {
	var res struct {
		Pool DatabasePool `json:"pool"`
	}
	if err := c.do(ctx, http.MethodPut, "/v1/system/database-pools/"+url.PathEscape(name)+"/settings", input, &res); err != nil {
		return nil, err
	}
	return &res.Pool, nil
}

// DatabaseConnection is a database's published connection data: the
// in-cluster host, port and database name, and the credential version
// consumers see; never a credential value.
type DatabaseConnection struct {
	Service           string `json:"service"`
	Phase             string `json:"phase"`
	Engine            string `json:"engine"`
	Major             int32  `json:"major"`
	Isolation         string `json:"isolation"`
	Availability      string `json:"availability"`
	Host              string `json:"host,omitempty"`
	Port              int32  `json:"port,omitempty"`
	Database          string `json:"database,omitempty"`
	CredentialVersion int64  `json:"credential_version,omitempty"`
	// CredentialRetireAt is set while a rotation's previous login role is
	// still accepted: the instant it retires.
	CredentialRetireAt *time.Time `json:"credential_retire_at,omitempty"`
}

func (c *Client) DatabaseConnection(ctx context.Context, environmentID, key string) (*DatabaseConnection, error) {
	var res DatabaseConnection
	if err := c.do(ctx, http.MethodGet, "/v1/environments/"+environmentID+"/databases/"+url.PathEscape(key)+"/connection", nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// RotateDatabaseCredentials issues a new login role for the database
// service as a journaled run (POST .../credentials/rotate) and returns the
// run id; the previous login role stays accepted for retireAfterSeconds.
// Sudo-gated.
func (c *Client) RotateDatabaseCredentials(ctx context.Context, environmentID, key string, retireAfterSeconds int64) (string, error) {
	var res struct {
		RunID string `json:"run_id"`
	}
	err := c.do(ctx, http.MethodPost, "/v1/environments/"+environmentID+"/databases/"+url.PathEscape(key)+"/credentials/rotate",
		map[string]int64{"retire_after_seconds": retireAfterSeconds}, &res)
	if err != nil {
		return "", err
	}
	return res.RunID, nil
}

// BucketConnection is a bucket's published connection data: the endpoint
// consumers sign against (its route's origin, or the in-cluster gateway),
// the allocated bucket name, and the region.
type BucketConnection struct {
	Service           string `json:"service"`
	Phase             string `json:"phase"`
	Visibility        string `json:"visibility"`
	Endpoint          string `json:"endpoint,omitempty"`
	InternalEndpoint  string `json:"internal_endpoint,omitempty"`
	Bucket            string `json:"bucket,omitempty"`
	Region            string `json:"region,omitempty"`
	CredentialVersion int64  `json:"credential_version,omitempty"`
	// CredentialRetireAt is set while a rotation's previous keypair is
	// still accepted: the instant it retires.
	CredentialRetireAt *time.Time `json:"credential_retire_at,omitempty"`
}

func (c *Client) BucketConnection(ctx context.Context, environmentID, key string) (*BucketConnection, error) {
	var res BucketConnection
	if err := c.do(ctx, http.MethodGet, "/v1/environments/"+environmentID+"/buckets/"+url.PathEscape(key)+"/connection", nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// RotateBucketCredentials issues a new keypair for the bucket service as a
// journaled run (POST .../credentials/rotate) and returns the run id; the
// previous keypair stays accepted for retireAfterSeconds. Sudo-gated.
func (c *Client) RotateBucketCredentials(ctx context.Context, environmentID, key string, retireAfterSeconds int64) (string, error) {
	var res struct {
		RunID string `json:"run_id"`
	}
	err := c.do(ctx, http.MethodPost, "/v1/environments/"+environmentID+"/buckets/"+url.PathEscape(key)+"/credentials/rotate",
		map[string]int64{"retire_after_seconds": retireAfterSeconds}, &res)
	if err != nil {
		return "", err
	}
	return res.RunID, nil
}
