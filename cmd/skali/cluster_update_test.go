package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"github.com/Hinkolas/skali/internal/cliconfig"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Hinkolas/skali/internal/client"
	"github.com/Hinkolas/skali/internal/platform"
	"github.com/Hinkolas/skali/internal/updates"
	"github.com/stretchr/testify/require"
)

func TestManagedCLIUsesAggregateAction(t *testing.T) {
	for _, action := range []string{"update", "finish", "retry"} {
		t.Run(action, func(t *testing.T) {
			var paths []string
			status := updates.Status{Installed: updates.Installed{Version: "v0.1.0-alpha.4", PlatformVersion: "v0.1.0-alpha.3"}, Managed: true, Manageable: true,
				Summary: updates.Summary{State: "incomplete", Action: action, TargetVersion: "v0.1.0-alpha.4", ConvergedVersion: "v0.1.0-alpha.3"}}
			if action == "update" {
				status.Summary.State = "available"
			}
			if action == "retry" {
				status.Summary.State = "failed"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.Method+" "+r.URL.Path)
				require.Equal(t, "Bearer token", r.Header.Get("Authorization"))
				if strings.HasSuffix(r.URL.Path, "/apply") {
					var request map[string]string
					require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
					require.Equal(t, "v0.1.0-alpha.4", request["version"])
				}
				if strings.HasSuffix(r.URL.Path, "/apply") || strings.HasSuffix(r.URL.Path, "/resume") {
					status.Operation = &updates.OperationState{ID: "op", Phase: "pending"}
				}
				w.Header().Set("Content-Type", "application/json")
				require.NoError(t, json.NewEncoder(w).Encode(status))
			}))
			defer server.Close()
			var out bytes.Buffer
			err := runManagedUpdate(context.Background(), &out, bufio.NewReader(strings.NewReader("")), client.New(server.URL, "token", client.Caller{UserAgent: "test"}), "", true, false, false)
			require.NoError(t, err)
			if action == "update" {
				require.Contains(t, paths, "POST /v1/system/updates/scan")
			} else {
				require.NotContains(t, paths, "POST /v1/system/updates/scan")
			}
			if action == "retry" {
				require.Contains(t, paths, "POST /v1/system/updates/resume")
				require.NotContains(t, paths, "POST /v1/system/updates/apply")
			} else {
				require.Contains(t, paths, "POST /v1/system/updates/apply")
			}
			require.Contains(t, out.String(), "Work continues")
		})
	}
}

func TestManagedCLIPropagatesErrorsWithoutRecoveryFallback(t *testing.T) {
	for _, code := range []int{401, 403, 503} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "GET", r.Method)
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"error":{"code":"unavailable","message":"no"}}`))
		}))
		var out bytes.Buffer
		err := runManagedUpdate(context.Background(), &out, bufio.NewReader(strings.NewReader("")), client.New(server.URL, "token", client.Caller{UserAgent: "test"}), "", true, false, false)
		require.Error(t, err)
		require.Empty(t, out.String())
		server.Close()
	}
}

func TestRecoveryRequiresExactVersionBeforeInspectingHost(t *testing.T) {
	var out bytes.Buffer
	err := runRecoveryUpdate(context.Background(), &out, bufio.NewReader(strings.NewReader("")), "", true, false, false)
	require.ErrorContains(t, err, "requires an exact --version")
}

func TestManagedCLIPrioritizesAcceptedTarget(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "GET", r.Method, "must not submit another operation")
		_ = json.NewEncoder(w).Encode(updates.Status{Summary: updates.Summary{
			State: "updating", TargetVersion: "v0.1.0-alpha.4",
		}, Operation: &updates.OperationState{ID: "accepted", Phase: "pending"}})
	}))
	defer server.Close()
	var out bytes.Buffer
	err := runManagedUpdate(context.Background(), &out, bufio.NewReader(strings.NewReader("")), client.New(server.URL, "token", client.Caller{UserAgent: "test"}), "v0.1.0-alpha.5", true, false, false)
	require.ErrorContains(t, err, "finish the running update")
}

// TestManagedUpgradeHandsOffOnlyObservation: home v0.6.0 drives a v0.4.0
// cluster through the dispatched v0.4.0 worker; the update moves the
// cluster to v0.5.0, still below home, so observation hands off to that
// release with only the accepted operation ID.
func TestManagedUpgradeHandsOffOnlyObservation(t *testing.T) {
	withCLIVersion(t, "v0.4.0")
	f := newDispatchFixture(t, "v0.4.0", "cluster", "upgrade", "--version", "v0.5.0", "--wait", "--yes")
	f.d.executable = writeExecutable(t, t.TempDir(), "skali", fakeCLI("v0.6.0"))
	f.seedCache(t, "v0.5.0")
	submissions := 0
	status := updates.Status{Managed: true, Manageable: true, Installed: updates.Installed{Version: "v0.4.0", PlatformVersion: "v0.4.0"}, Summary: updates.Summary{State: "available", Action: "update", TargetVersion: "v0.5.0", ConvergedVersion: "v0.4.0"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		release := "v0.4.0"
		if submissions > 0 {
			release = "v0.5.0"
		}
		w.Header().Set(client.VersionHeader, release)
		w.Header().Set(client.InstanceHeader, "inst-1")
		if r.URL.Path == "/healthz" {
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		if submissions > 0 && r.Header.Get(client.ClientVersionHeader) != "v0.5.0" {
			w.WriteHeader(409)
			_, _ = w.Write([]byte(`{"error":{"code":"cli_version_mismatch","message":"requires skali v0.5.0"}}`))
			return
		}
		if r.Method == "POST" {
			require.Equal(t, "/v1/system/updates/apply", r.URL.Path)
			submissions++
			status.Operation = &updates.OperationState{ID: "accepted-once", Phase: "complete", TargetVersion: "v0.5.0"}
			status.Summary.State = "current"
			status.Summary.Action = ""
		}
		_ = json.NewEncoder(w).Encode(status)
	}))
	defer server.Close()
	f.seedRemote(t, "target", server.URL, "v0.4.0")
	previous := invocationContext
	invocationContext = &versionContext{Home: f.d.executable, HomeRelease: "v0.6.0", Remote: "target", Master: server.URL, Instance: "inst-1", Release: "v0.4.0", Source: "--remote", Mode: "verified"}
	t.Cleanup(func() { invocationContext = previous })
	factory := newObservationDispatcher
	t.Cleanup(func() { newObservationDispatcher = factory })
	newObservationDispatcher = func(args []string) (*dispatcher, error) { f.d.args = args; return f.d, nil }
	f.script = []func(spawnCall) (childStatus, error){func(call spawnCall) (childStatus, error) {
		require.Equal(t, []string{"cluster", "upgrade", "--observe-operation", "accepted-once", "--remote", "target"}, call.args)
		api := client.New(server.URL, "tok", client.Caller{Version: "v0.5.0"})
		return childStatus{}, waitAPIUpdate(context.Background(), &bytes.Buffer{}, api, "accepted-once")
	}}
	cfg, err := cliconfig.Load()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err = runManagedUpdate(ctx, &bytes.Buffer{}, bufio.NewReader(strings.NewReader("")), remoteClient(cfg, cfg.Remotes["target"]), "v0.5.0", true, true, false)
	var dispatched *dispatchedExit
	require.ErrorAs(t, err, &dispatched)
	require.Zero(t, dispatched.code)
	require.Equal(t, 1, submissions)
	require.Len(t, f.spawns, 1)
}

// TestManagedUpgradeRefusesTargetNewerThanHome: the CLI upgrades first,
// the cluster follows. Whether the target is explicit, chosen by the
// daemon's scan, or an update to finish or retry, a target above home is
// refused before anything is submitted.
func TestManagedUpgradeRefusesTargetNewerThanHome(t *testing.T) {
	withCLIVersion(t, "v0.4.0")
	previous := invocationContext
	invocationContext = &versionContext{HomeRelease: "v0.4.0", Remote: "target", Release: "v0.4.0", Source: "--remote", Mode: "verified"}
	t.Cleanup(func() { invocationContext = previous })
	for _, scenario := range []struct {
		name, action, state, target string
	}{
		{"explicit", "update", "available", "v0.5.0"},
		{"scan", "update", "available", ""},
		{"finish", "finish", "incomplete", ""},
		{"retry", "retry", "failed", ""},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var paths []string
			status := updates.Status{Installed: updates.Installed{Version: "v0.4.0", PlatformVersion: "v0.4.0"}, Managed: true, Manageable: true,
				Summary: updates.Summary{State: scenario.state, Action: scenario.action, TargetVersion: "v0.5.0", ConvergedVersion: "v0.4.0"}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.Method+" "+r.URL.Path)
				_ = json.NewEncoder(w).Encode(status)
			}))
			defer server.Close()
			var out bytes.Buffer
			err := runManagedUpdate(context.Background(), &out, bufio.NewReader(strings.NewReader("")), client.New(server.URL, "token", client.Caller{UserAgent: "test"}), scenario.target, true, false, false)
			require.EqualError(t, err, "cluster upgrade to v0.5.0 needs a skali at least that new; this is skali v0.4.0. Run skali upgrade --version v0.5.0 first, then skali cluster upgrade")
			for _, path := range paths {
				require.NotContains(t, path, "/apply")
				require.NotContains(t, path, "/resume")
			}
		})
	}
}

// TestUpdateObservationRefusesReleaseAboveHome: a daemon that self-updated
// past home while the CLI was watching is not followed; the error names the
// upgrade and the way back into the observation.
func TestUpdateObservationRefusesReleaseAboveHome(t *testing.T) {
	withCLIVersion(t, "v0.4.0")
	f := newDispatchFixture(t, "v0.4.0")
	factory := newObservationDispatcher
	t.Cleanup(func() { newObservationDispatcher = factory })
	newObservationDispatcher = func(args []string) (*dispatcher, error) { f.d.args = args; return f.d, nil }
	previous := invocationContext
	selected := &versionContext{Home: f.d.executable, HomeRelease: "v0.4.0", Remote: "target", Master: "https://target.example", Instance: "inst-1", Release: "v0.4.0", Source: "--remote", Mode: "verified"}
	invocationContext = selected
	t.Cleanup(func() { invocationContext = previous })

	err := runUpdateObserver(context.Background(), selected, "v0.5.0", "accepted-once")
	require.EqualError(t, err, "update accepted-once moved the cluster to skali v0.5.0, newer than this CLI v0.4.0; run skali upgrade --version v0.5.0, then skali cluster upgrade --wait --remote target to keep observing")
	require.Empty(t, f.spawns)
	require.Empty(t, f.stderr.String(), "no fetch is attempted")
}

// TestManagedCLIReportsLegacyBucketEndpoints: before confirming, the
// update names every bucket still published on the installation-wide S3
// endpoint (no route of its own, an endpoint that is not the in-cluster
// gateway); routed and in-cluster buckets and applications are not
// listed, and a caller who cannot see every project gets a note instead.
func TestManagedCLIReportsLegacyBucketEndpoints(t *testing.T) {
	for _, role := range []string{"admin", "member"} {
		t.Run(role, func(t *testing.T) {
			status := updates.Status{Installed: updates.Installed{Version: "v0.1.0-alpha.4", PlatformVersion: "v0.1.0-alpha.3"}, Managed: true, Manageable: true,
				Summary: updates.Summary{State: "available", Action: "update", TargetVersion: "v0.1.0-alpha.4", ConvergedVersion: "v0.1.0-alpha.3"}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				var payload any
				switch {
				case r.URL.Path == "/v1/auth/session":
					payload = map[string]any{"user": map[string]any{"id": "u1", "role": role}}
				case r.URL.Path == "/v1/projects":
					payload = map[string]any{"projects": []map[string]any{{"id": "p1", "name": "demo"}}}
				case r.URL.Path == "/v1/projects/p1/environments":
					payload = map[string]any{"environments": []map[string]any{{"id": "e1", "project_id": "p1", "name": "prod"}}}
				case r.URL.Path == "/v1/environments/e1/status":
					payload = map[string]any{"services": []map[string]any{
						{"key": "web", "type": "application", "routes": []map[string]any{{"key": "public", "domain": "demo.example.com"}}},
						{"key": "legacy", "type": "bucket"},
						{"key": "routed", "type": "bucket", "routes": []map[string]any{{"key": "route", "domain": "files.example.com"}}},
						{"key": "internal", "type": "bucket"},
					}}
				case r.URL.Path == "/v1/environments/e1/buckets/legacy/connection":
					payload = map[string]any{"service": "buckets.legacy", "endpoint": "https://s3.example.com"}
				case r.URL.Path == "/v1/environments/e1/buckets/internal/connection":
					payload = map[string]any{"service": "buckets.internal", "endpoint": platform.InternalS3Endpoint()}
				case strings.HasPrefix(r.URL.Path, "/v1/environments/e1/buckets/"):
					t.Errorf("unexpected connection lookup %s", r.URL.Path)
					payload = map[string]any{}
				default:
					if strings.HasSuffix(r.URL.Path, "/apply") {
						status.Operation = &updates.OperationState{ID: "op", Phase: "pending"}
					}
					payload = status
				}
				require.NoError(t, json.NewEncoder(w).Encode(payload))
			}))
			defer server.Close()
			var out bytes.Buffer
			err := runManagedUpdate(context.Background(), &out, bufio.NewReader(strings.NewReader("")), client.New(server.URL, "token", client.Caller{UserAgent: "test"}), "", true, false, false)
			require.NoError(t, err)
			if role == "admin" {
				require.Contains(t, out.String(), "1 bucket(s) still publish it")
				require.Contains(t, out.String(), "demo/prod  buckets.legacy  https://s3.example.com")
				require.NotContains(t, out.String(), "buckets.routed")
				require.NotContains(t, out.String(), "buckets.internal")
				require.Contains(t, out.String(), "declare route.domain")
			} else {
				require.Contains(t, out.String(), "only an instance admin can check")
				require.NotContains(t, out.String(), "buckets.legacy")
			}
			require.Contains(t, out.String(), "Work continues")
		})
	}
}

func TestRegistryApprovalForExactTarget(t *testing.T) {
	status := &updates.Status{Installed: updates.Installed{RegistryBackend: "filesystem"}}
	var out bytes.Buffer
	ctx := t.Context()
	token, err := confirmClusterUpdate(ctx, &out, nil, status, "v0.1.4", true, false)
	require.NoError(t, err)
	require.Empty(t, token)
	_, err = confirmClusterUpdate(ctx, &out, nil, status, "v0.1.5", true, false)
	require.ErrorContains(t, err, "--approve-registry-migration")
	require.Contains(t, out.String(), "Pushes")
	require.Contains(t, out.String(), "automatically deletes the original volume after 24 hours")
	token, err = confirmClusterUpdate(ctx, &out, nil, status, "v0.1.5", true, true)
	require.NoError(t, err)
	require.NotEmpty(t, token)
	require.Contains(t, token, "v0.1.5")
}

func TestObserveUpdateAcrossKubernetesRestart(t *testing.T) {
	t.Parallel()
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected request %s", r.Method)
		}
		calls++
		if calls == 1 {
			_ = json.NewEncoder(w).Encode(updates.Status{Reason: "cluster state unavailable: service unavailable", Summary: updates.Summary{State: "unknown"}})
			return
		}
		_ = json.NewEncoder(w).Encode(updates.Status{Managed: true, Operation: &updates.OperationState{ID: "original", Phase: "complete", TargetVersion: "v0.1.5-rc.5"}, Summary: updates.Summary{State: "current"}})
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var out bytes.Buffer
	err := waitAPIUpdate(ctx, &out, client.New(server.URL, "token", client.Caller{UserAgent: "test"}), "original")
	require.NoError(t, err)
	require.Contains(t, out.String(), "Reconnecting")
	require.Contains(t, out.String(), "Cluster updated to v0.1.5-rc.5")
}
