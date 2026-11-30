package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// commitName fabricates a full object name from one repeated hex digit.
func commitName(digit string) string { return strings.Repeat(digit, 40) }

func sourcePayload(commit, branch string) map[string]any {
	return map[string]any{"commit": commit, "tree": strings.Repeat("e", 40), "branch": branch, "subject": "Change " + commit[:7]}
}

// deployWithSource runs a direct deploy to promotion like deployAndActivate,
// with extra open fields (source, lineage, bypass).
func (a *testAPI) deployWithSource(t *testing.T, token, envID, definitionVersion, candidate string, extra map[string]any) string {
	t.Helper()
	payload := map[string]any{"definition_version_id": definitionVersion, "builds": buildsPayload(), "candidate_id": candidate}
	for key, value := range extra {
		payload[key] = value
	}
	status, body := a.do("POST", "/v1/environments/"+envID+"/deployments", token, payload)
	require.Equal(t, http.StatusCreated, status, "%v", body)
	deployment := body["deployment"].(map[string]any)
	for _, raw := range body["actions"].([]any) {
		action := raw.(map[string]any)
		if action["action"].(string) == "reuse" {
			continue
		}
		a.registryHolds("skali/demo/web", webDigest)
		status, body = a.do("POST", "/v1/artifacts/"+action["artifact_id"].(string)+"/verify", token, map[string]any{
			"deployment_id": deployment["id"], "digest": webDigest,
		})
		require.Equal(t, http.StatusOK, status, "%v", body)
	}
	status, body = a.do("POST", "/v1/deployments/"+deployment["id"].(string)+"/complete", token, nil)
	require.Equal(t, http.StatusAccepted, status, "%v", body)
	completed := a.awaitDeployment(t, token, deployment["id"].(string))
	require.Equal(t, "promoted", completed["status"], "%v", completed)
	a.finishRun(t, deployment["run_id"].(string))
	a.activate(t, envID)
	return completed["revision_id"].(string)
}

func (a *testAPI) liveSource(t *testing.T, token, envID string) (string, map[string]any) {
	t.Helper()
	status, body := a.do("GET", "/v1/environments/"+envID+"/source", token, nil)
	require.Equal(t, http.StatusOK, status, "%v", body)
	live, _ := body["live"].(map[string]any)
	return body["lineage"].(string), live
}

// Lineage: a direct deploy records the commit it was built from; the next
// direct deploy into an enforcing environment must report that its checkout
// contains that commit, or an environment admin bypasses protection.
// Promotions carry the source's commit, rollbacks restore the revision's,
// and warn and off relax the check.
func TestDeployLineage(t *testing.T) {
	a := newTestAPI(t)
	a.createUser("owner@example.com", "hunter2hunter2")
	a.createMember("dev@example.com", "hunter2hunter2")
	owner := a.login("owner@example.com", "hunter2hunter2")
	dev := a.login("dev@example.com", "hunter2hunter2")
	projectID, prodID := a.createEnvironment(t, owner)
	a.grantMember(t, projectID, "dev@example.com", "read")
	a.setCell(t, prodID, "dev@example.com", "maintain")
	definitionVersion := a.submitDefinition(t, owner, projectID, deployAPIManifest)

	// Nothing recorded yet: any deploy passes and records its source.
	mode, live := a.liveSource(t, owner, prodID)
	require.Equal(t, "enforce", mode)
	require.Nil(t, live)
	commitA, commitB := commitName("a"), commitName("b")
	first := a.deployWithSource(t, owner, prodID, definitionVersion, a.stageValues(t, owner, prodID, definitionVersion, "one"),
		map[string]any{"source": sourcePayload(commitA, "main"), "lineage": map[string]any{"base": "", "relation": "none"}})
	_, live = a.liveSource(t, dev, prodID)
	require.Equal(t, commitA, live["commit"])
	require.Equal(t, "main", live["branch"])
	require.Equal(t, "owner@example.com", live["actor_name"], "a user without a name is named by email")

	open := func(token string, extra map[string]any) (int, map[string]any) {
		t.Helper()
		payload := map[string]any{"definition_version_id": definitionVersion, "builds": buildsPayload(), "force": true}
		for key, value := range extra {
			payload[key] = value
		}
		return a.do("POST", "/v1/environments/"+prodID+"/deployments", token, payload)
	}
	cancel := func(token string, body map[string]any) {
		t.Helper()
		runID := body["deployment"].(map[string]any)["run_id"].(string)
		status, cancelBody := a.do("POST", "/v1/runs/"+runID+"/cancel", token, nil)
		require.Equal(t, http.StatusOK, status, "%v", cancelBody)
	}

	// A client that reports nothing (outside git, or older) is unverified.
	status, body := open(dev, nil)
	require.Equal(t, http.StatusForbidden, status, "%v", body)
	require.Equal(t, "lineage_diverged", errorCode(t, body))
	require.Contains(t, errorMessage(t, body), "environment production runs commit aaaaaaa, deployed by owner@example.com")
	require.Contains(t, errorMessage(t, body), "reports no git commit")

	// A verdict against another commit is stale.
	status, body = open(dev, map[string]any{"source": sourcePayload(commitB, "main"),
		"lineage": map[string]any{"base": commitName("c"), "relation": "ahead"}})
	require.Equal(t, http.StatusConflict, status, "%v", body)
	require.Equal(t, "lineage_changed", errorCode(t, body))

	// The incident: a checkout that never saw the running commit.
	unknown := map[string]any{"source": sourcePayload(commitB, "main"),
		"lineage": map[string]any{"base": commitA, "relation": "unknown"}}
	status, body = open(dev, unknown)
	require.Equal(t, http.StatusForbidden, status, "%v", body)
	require.Equal(t, "lineage_diverged", errorCode(t, body))
	require.Contains(t, errorMessage(t, body), "neither in your checkout nor on its remotes")

	// A claim its own source contradicts counts as unverified.
	status, body = open(dev, map[string]any{"source": sourcePayload(commitB, "main"),
		"lineage": map[string]any{"base": commitA, "relation": "same"}})
	require.Equal(t, http.StatusForbidden, status, "%v", body)
	require.Equal(t, "lineage_diverged", errorCode(t, body))

	// Malformed reports are rejected outright.
	status, body = open(dev, map[string]any{"source": map[string]any{"commit": "abc"}})
	require.Equal(t, http.StatusBadRequest, status, "%v", body)
	status, body = open(dev, map[string]any{"lineage": map[string]any{"base": commitA, "relation": "sideways"}})
	require.Equal(t, http.StatusBadRequest, status, "%v", body)

	// The bypass takes environment admin, then records itself.
	bypass := map[string]any{"bypass_protection": true}
	for key, value := range unknown {
		bypass[key] = value
	}
	status, body = open(dev, bypass)
	require.Equal(t, http.StatusForbidden, status, "%v", body)
	require.Equal(t, "admin on environment production required: bypassing protection", errorMessage(t, body))
	status, body = open(owner, bypass)
	require.Equal(t, http.StatusCreated, status, "%v", body)
	require.Equal(t, true, body["bypass_protection"])
	cancel(owner, body)

	// A checkout that builds on the running commit passes and becomes the
	// running commit; its run records the source.
	second := a.deployWithSource(t, dev, prodID, definitionVersion, a.stageValues(t, dev, prodID, definitionVersion, "two"),
		map[string]any{"source": sourcePayload(commitB, "feature"), "lineage": map[string]any{"base": commitA, "relation": "ahead"}})
	require.NotEqual(t, first, second)
	_, live = a.liveSource(t, owner, prodID)
	require.Equal(t, commitB, live["commit"])
	require.Equal(t, "dev@example.com", live["actor_name"])
	status, body = a.do("GET", "/v1/environments/"+prodID+"/runs", owner, nil)
	require.Equal(t, http.StatusOK, status, "%v", body)
	latest := body["runs"].([]any)[0].(map[string]any)
	require.Equal(t, commitB, latest["deployment"].(map[string]any)["source"].(map[string]any)["commit"])

	// A promotion carries the commit its source runs, unchecked.
	status, body = a.do("POST", "/v1/projects/"+projectID+"/environments", owner, map[string]any{"name": "staging"})
	require.Equal(t, http.StatusCreated, status, "%v", body)
	stagingID := body["environment"].(map[string]any)["id"].(string)
	status, body = a.do("POST", "/v1/environments/"+stagingID+"/deployments", owner, map[string]any{
		"from_environment_id": prodID, "candidate_id": a.stageValues(t, owner, stagingID, definitionVersion, "staging"),
	})
	require.Equal(t, http.StatusCreated, status, "%v", body)
	deployment := body["deployment"].(map[string]any)
	status, body = a.do("POST", "/v1/deployments/"+deployment["id"].(string)+"/complete", owner, nil)
	require.Equal(t, http.StatusAccepted, status, "%v", body)
	require.Equal(t, "promoted", a.awaitDeployment(t, owner, deployment["id"].(string))["status"])
	a.finishRun(t, deployment["run_id"].(string))
	_, live = a.liveSource(t, owner, stagingID)
	require.Equal(t, commitB, live["commit"])

	// A rollback runs the earlier revision, so its commit is live again.
	status, body = a.do("PUT", "/v1/environments/"+prodID+"/target", owner, map[string]any{"revision_id": first})
	require.Equal(t, http.StatusOK, status, "%v", body)
	a.finishRun(t, body["run_id"].(string))
	a.activate(t, prodID)
	_, live = a.liveSource(t, owner, prodID)
	require.Equal(t, commitA, live["commit"])

	// warn lets a diverged checkout through; off skips the check, and the
	// setting reads back on the environment.
	status, body = a.do("PATCH", "/v1/environments/"+prodID, owner, map[string]any{"lineage": "sometimes"})
	require.Equal(t, http.StatusBadRequest, status, "%v", body)
	for _, mode := range []string{"warn", "off"} {
		status, body = a.do("PATCH", "/v1/environments/"+prodID, owner, map[string]any{"lineage": mode})
		require.Equal(t, http.StatusOK, status, "%v", body)
		require.Equal(t, mode, body["environment"].(map[string]any)["settings"].(map[string]any)["lineage"])
		status, body = open(dev, map[string]any{"source": sourcePayload(commitB, "main"),
			"lineage": map[string]any{"base": commitA, "relation": "diverged"}})
		require.Equal(t, http.StatusCreated, status, "%s: %v", mode, body)
		require.Equal(t, false, body["bypass_protection"])
		cancel(dev, body)
	}
}
