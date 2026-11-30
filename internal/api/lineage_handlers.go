package api

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/Hinkolas/skali/internal/deploy"
	"github.com/Hinkolas/skali/internal/gitsource"
)

// liveSourcePayload is the commit an environment runs, with who deployed
// it and when.
type liveSourcePayload struct {
	gitsource.Source
	// Actor is the deployer's user id; ActorName their name, or their
	// email when they have none, empty when the user no longer exists.
	Actor      string    `json:"actor"`
	ActorName  string    `json:"actor_name,omitempty"`
	DeployedAt time.Time `json:"deployed_at"`
}

// GET /v1/environments/{id}/source: the environment's lineage mode and
// the commit it runs (live is null when it runs none that was recorded).
// A deploying client compares its checkout with it before it plans.
func (h *deploymentsHandlers) source(w http.ResponseWriter, r *http.Request) {
	envGrant := environmentGrantFrom(r.Context())
	live, err := h.deploy.LiveSource(r.Context(), envGrant.ID)
	if err != nil {
		writeDeployError(r.Context(), w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Lineage string             `json:"lineage"`
		Live    *liveSourcePayload `json:"live"`
	}{envGrant.Settings.Lineage, h.liveSourcePayload(r, live)})
}

func (h *deploymentsHandlers) liveSourcePayload(r *http.Request, live *deploy.LiveSource) *liveSourcePayload {
	if live == nil || live.Source == nil {
		return nil
	}
	payload := &liveSourcePayload{Source: *live.Source, Actor: live.Actor, DeployedAt: live.DeployedAt}
	payload.ActorName = h.actorName(r, live.Actor)
	return payload
}

// validateLineageInput checks what a client reports about its checkout.
func validateLineageInput(source *gitsource.Source, lineage *gitsource.Lineage) error {
	if source != nil {
		if err := source.Validate(); err != nil {
			return err
		}
	}
	if lineage == nil {
		return nil
	}
	if !lineage.Relation.Valid() {
		return fmt.Errorf("lineage.relation %q is not a lineage relation", lineage.Relation)
	}
	if lineage.Base != "" {
		if err := (&gitsource.Source{Commit: lineage.Base}).Validate(); err != nil {
			return errors.New("lineage.base must be a full git object name")
		}
	}
	return nil
}

// requireLineage applies the environment's lineage mode to a direct
// deploy, after the role and protection checks. The client compares its
// checkout with the commit the environment runs and reports the verdict;
// the server holds it to the commit it compared with (lineage_changed when
// the environment moved since) and, under enforce, refuses a checkout that
// does not contain that commit with lineage_diverged unless an
// environment admin bypasses protection. A deploy that reports no lineage
// (built outside git, or by a client that predates the check) counts as
// unverified. Promotions and redeploys re-run a revision and are not
// checked; neither is an environment that runs no recorded commit. Returns
// whether a bypass was consumed.
func (h *deploymentsHandlers) requireLineage(w http.ResponseWriter, r *http.Request, req deployRequest) (bool, bool) {
	if !req.direct() {
		return false, true
	}
	envGrant := environmentGrantFrom(r.Context())
	mode := envGrant.Settings.Lineage
	if mode != gitsource.ModeEnforce && mode != gitsource.ModeWarn {
		return false, true
	}
	live, err := h.deploy.LiveSource(r.Context(), envGrant.ID)
	if err != nil {
		writeDeployError(r.Context(), w, err)
		return false, false
	}
	if live == nil || live.Source == nil {
		return false, true
	}
	relation := gitsource.RelationUnverified
	if req.lineage != nil {
		if req.lineage.Base != live.Source.Commit {
			writeError(w, http.StatusConflict, codeLineageChanged, fmt.Sprintf(
				"environment %s now runs commit %s; run the deploy again to compare your checkout with it",
				envGrant.Name, live.Source.Short()))
			return false, false
		}
		relation = consistentRelation(req.source, req.lineage)
	}
	if relation.Contained() || mode == gitsource.ModeWarn {
		return false, true
	}
	if !req.bypassProtection {
		writeError(w, http.StatusForbidden, codeLineageDiverged, h.divergedMessage(r, envGrant.Name, live, relation))
		return false, false
	}
	return h.consumeBypass(w, r)
}

// consistentRelation downgrades a reported relation that its own source
// contradicts to unverified: a claim of containment needs a source, and
// "same" needs the source to be the base.
func consistentRelation(source *gitsource.Source, lineage *gitsource.Lineage) gitsource.Relation {
	relation := lineage.Relation
	switch {
	case relation == gitsource.RelationNone:
		// The environment runs a commit; "none" cannot describe it.
		return gitsource.RelationUnverified
	case source == nil && relation.Contained():
		return gitsource.RelationUnverified
	case relation == gitsource.RelationSame && source.Commit != lineage.Base:
		return gitsource.RelationUnverified
	}
	return relation
}

// divergedMessage names the running commit, who deployed it, why the
// checkout does not qualify, and the way out.
func (h *deploymentsHandlers) divergedMessage(r *http.Request, environment string, live *deploy.LiveSource,
	relation gitsource.Relation) string {
	running := "commit " + live.Source.Short()
	if name := h.actorName(r, live.Actor); name != "" {
		running += ", deployed by " + name
	}
	var why string
	switch relation {
	case gitsource.RelationBehind:
		why = "your checkout is behind it"
	case gitsource.RelationDiverged:
		why = "your checkout has diverged from it"
	case gitsource.RelationUnknown:
		why = "it is neither in your checkout nor on its remotes"
	default:
		why = "this deploy reports no git commit to compare with it"
	}
	return fmt.Sprintf("environment %s runs %s, and %s; deploying would drop its changes. "+
		"Merge that commit and deploy again, or environment admins may pass --bypass-protection",
		environment, running, why)
}

// actorName is the deployer's name, their email when they have none, or
// empty when the user is gone or the id is not a user.
func (h *deploymentsHandlers) actorName(r *http.Request, actor string) string {
	id, err := uuid.Parse(actor)
	if err != nil {
		return ""
	}
	user, err := h.st.GetUserByID(r.Context(), id)
	if err != nil {
		return ""
	}
	if user.Name != "" {
		return user.Name
	}
	return user.Email
}
