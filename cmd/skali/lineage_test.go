package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Hinkolas/skali/internal/client"
	"github.com/Hinkolas/skali/internal/gitsource"
)

// incidentLineage is the 30 Nov shape: production runs a commit another
// checkout deployed without pushing, which this checkout cannot find.
func incidentLineage(mode string) *deployLineage {
	return &deployLineage{
		supported: true,
		mode:      mode,
		head:      &gitsource.Source{Commit: strings.Repeat("d", 40), Branch: "main"},
		live: &client.LiveSource{
			Source:     gitsource.Source{Commit: "79d53aa" + strings.Repeat("0", 33), Subject: "Remove German spare-part titles"},
			ActorName:  "Nicholas",
			DeployedAt: time.Now().Add(-2 * time.Hour),
		},
		check: gitsource.Check{Relation: gitsource.RelationUnknown, Fetched: true},
	}
}

func TestLineageRefusesACheckoutWithoutTheRunningCommit(t *testing.T) {
	var out bytes.Buffer
	err := incidentLineage(gitsource.ModeEnforce).enforce(&out, "production", "maintain", &deployOptions{}, false)
	require.Error(t, err)
	message := err.Error()
	require.Contains(t, message, "environment production runs 79d53aa (Remove German spare-part titles), deployed by Nicholas 2h ago")
	require.Contains(t, message, "probably never pushed")
	require.Contains(t, message, "ask Nicholas to push 79d53aa, then pull and deploy again")
	require.Contains(t, message, "--bypass-protection")
}

func TestLineageListsTheCommitsADeployWouldDrop(t *testing.T) {
	lineage := incidentLineage(gitsource.ModeEnforce)
	lineage.check = gitsource.Check{
		Relation:     gitsource.RelationDiverged,
		Missing:      []string{"79d53aa Remove German spare-part titles"},
		MissingCount: 1,
	}
	err := lineage.enforce(&bytes.Buffer{}, "production", "maintain", &deployOptions{}, false)
	require.ErrorContains(t, err, "your checkout has diverged from it and lacks 1 commit")
	require.ErrorContains(t, err, "\n    79d53aa Remove German spare-part titles\n")
	require.ErrorContains(t, err, "pull or merge those commits")
}

func TestLineageWarnPlanAndBypass(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, incidentLineage(gitsource.ModeWarn).enforce(&out, "staging", "deploy", &deployOptions{}, false))
	require.Contains(t, out.String(), "only warns about this (lineage: warn)")

	out.Reset()
	require.NoError(t, incidentLineage(gitsource.ModeEnforce).enforce(&out, "production", "deploy", &deployOptions{}, true),
		"a plan reports what the deploy would meet")
	require.Contains(t, out.String(), "warning: environment production runs 79d53aa")

	err := incidentLineage(gitsource.ModeEnforce).enforce(&bytes.Buffer{}, "production", "maintain",
		&deployOptions{BypassProtection: true}, false)
	require.ErrorContains(t, err, "bypassing protection needs admin on environment production")

	out.Reset()
	require.NoError(t, incidentLineage(gitsource.ModeEnforce).enforce(&out, "production", "admin",
		&deployOptions{BypassProtection: true}, false))
	require.Contains(t, out.String(), "bypassed: deploying over 79d53aa without its changes")

	require.NoError(t, incidentLineage(gitsource.ModeOff).enforce(&bytes.Buffer{}, "production", "deploy", &deployOptions{}, false))
}

func TestLineagePassesAndRemindsToPush(t *testing.T) {
	lineage := incidentLineage(gitsource.ModeEnforce)
	lineage.check = gitsource.Check{Relation: gitsource.RelationAhead, Ahead: 3}
	lineage.head.Unpushed = true
	var out bytes.Buffer
	require.NoError(t, lineage.enforce(&out, "production", "deploy", &deployOptions{}, false))
	require.Contains(t, out.String(), "ddddddd is not pushed")
}

func TestLineageRequestFields(t *testing.T) {
	var request client.DeployRequest
	var unsupported *deployLineage
	unsupported.request(&request)
	(&deployLineage{head: &gitsource.Source{Commit: strings.Repeat("a", 40)}}).request(&request)
	require.Nil(t, request.Source, "an older server rejects unknown fields")
	require.Nil(t, request.Lineage)

	lineage := incidentLineage(gitsource.ModeEnforce)
	lineage.request(&request)
	require.Equal(t, lineage.head, request.Source)
	require.Equal(t, &gitsource.Lineage{Base: lineage.live.Commit, Relation: gitsource.RelationUnknown}, request.Lineage)

	request = client.DeployRequest{}
	off := incidentLineage(gitsource.ModeOff)
	off.request(&request)
	require.NotNil(t, request.Source, "off still records the source")
	require.Nil(t, request.Lineage)
}

// inspectLineage reads a real checkout, asks the server for the running
// commit, fetches once for a commit it lacks, and prints the header rows;
// a server without the endpoint leaves the open unchanged.
func TestInspectLineageAgainstTheServer(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	gitIn := func(args ...string) {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", dir}, args...)...)
		command.Env = append(os.Environ(), "GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@example.com", "GIT_CONFIG_GLOBAL=/dev/null")
		out, err := command.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	gitIn("init", "--quiet", "--initial-branch=main")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "skali.yaml"), []byte("name: demo\n"), 0o644))
	gitIn("add", ".")
	gitIn("commit", "--quiet", "-m", "Add the popup")

	served := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !served || r.URL.Path != "/v1/environments/env-1/source" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"not found"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"lineage":"enforce","live":{"commit":"79d53aa` + strings.Repeat("0", 33) +
			`","subject":"Remove German spare-part titles","actor":"u1","actor_name":"Nicholas",` +
			`"deployed_at":"2026-11-26T22:40:00Z"}}`))
	}))
	defer server.Close()
	api := client.New(server.URL, "token", client.Caller{UserAgent: "test"})

	var out bytes.Buffer
	lineage, err := inspectLineage(context.Background(), &out, api, "env-1", dir)
	require.NoError(t, err)
	require.Equal(t, gitsource.RelationUnknown, lineage.check.Relation)
	require.Contains(t, out.String(), "source")
	require.Contains(t, out.String(), "main")
	require.Contains(t, out.String(), "fetching remotes to look for 79d53aa")
	require.Contains(t, out.String(), "79d53aa by Nicholas")
	require.Contains(t, out.String(), "not in your checkout or on its remotes")

	served = false
	lineage, err = inspectLineage(context.Background(), &bytes.Buffer{}, api, "env-1", dir)
	require.NoError(t, err)
	var request client.DeployRequest
	lineage.request(&request)
	require.Nil(t, request.Source)
	require.Nil(t, request.Lineage)
}
