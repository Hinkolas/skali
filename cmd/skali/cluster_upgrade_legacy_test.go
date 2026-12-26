package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Hinkolas/skali/internal/client"
	"github.com/Hinkolas/skali/internal/clusterstate"
	"github.com/Hinkolas/skali/internal/installer"
	"github.com/Hinkolas/skali/internal/updates"
)

func legacyApprovalStatus(target, id string) *updates.Status {
	return &updates.Status{Managed: true, Installed: updates.Installed{Version: target, PlatformVersion: "v0.1.4", RegistryBackend: "filesystem"},
		Summary:   updates.Summary{State: "failed", Action: "retry", TargetVersion: target, Approval: &updates.Approval{Waiting: true, Token: clusterstate.RegistryApprovalToken(target, id)}},
		Operation: &updates.OperationState{ID: id, Phase: "failed", TargetVersion: target}}
}

func TestLegacyDispatchApproval(t *testing.T) {
	const target = "v0.1.5"
	withCLIVersion(t, target)
	id := uuid.NewString()
	status := legacyApprovalStatus(target, id)
	f := newDispatchFixture(t, target, "cluster", "upgrade", "--version="+target, "--yes", "--approve-registry-migration")
	f.seedRemote(t, "target", fakeDaemon(t, "v0.1.4").URL, "v0.1.4")
	old := f.seedCache(t, "v0.1.4")
	next := f.seedCache(t, target)
	prev := invocationContext
	t.Cleanup(func() { invocationContext = prev })
	var receipt string
	f.script = []func(spawnCall) (childStatus, error){
		func(call spawnCall) (childStatus, error) {
			require.Equal(t, old, call.path)
			require.Equal(t, []string{"cluster", "upgrade", "--version=" + target, "--yes", "--wait"}, call.args)
			for _, entry := range call.env {
				if path, ok := strings.CutPrefix(entry, approvalReceiptEnv+"="); ok {
					receipt = path
				}
			}
			require.NotEmpty(t, receipt)
			t.Setenv(approvalReceiptEnv, receipt)
			invocationContext = &versionContext{Parent: os.Getppid(), Handoffs: 1}
			status.Summary.Approval.Waiting = false
			require.NoError(t, approvalReceipt(status))
			status.Summary.Approval.Waiting = true
			code, ok := passthroughExit(approvalReceipt(status))
			require.True(t, ok)
			return childStatus{Code: code}, nil
		},
		func(call spawnCall) (childStatus, error) {
			require.Equal(t, next, call.path)
			require.Contains(t, call.args, "--approve-registry-migration")
			require.Contains(t, fmt.Sprint(call.env), `"approveOperation":"`+id+`"`)
			return childStatus{}, nil
		},
	}
	handled, code := f.d.run()
	require.True(t, handled)
	require.Zero(t, code, f.stderr.String())
	require.Len(t, f.spawns, 2)
	require.NoFileExists(t, receipt)
	require.NoError(t, checkApprovalResume(status, target, id))
	require.Error(t, checkApprovalResume(status, target, uuid.NewString()))
	require.Error(t, checkApprovalResume(status, "v0.1.6", id))
	status.Summary.Approval.Waiting = false
	require.Error(t, checkApprovalResume(status, target, id))
}

func TestLegacyApprovalNeedsPinnedVersion(t *testing.T) {
	f := newDispatchFixture(t, "v0.1.5", "cluster", "upgrade", "--yes", "--approve-registry-migration")
	f.seedRemote(t, "target", fakeDaemon(t, "v0.1.4").URL, "v0.1.4")
	f.seedCache(t, "v0.1.4")
	_, code := f.d.run()
	require.NotZero(t, code)
	require.Empty(t, f.spawns)
	require.Contains(t, f.stderr.String(), "exact --version")
}

// Exercise the actual v0.1.4 dispatcher and the release worker against
// an isolated version-gated API. No real remote or cluster is used.
func TestLegacyUpgradeBinaries(t *testing.T) {
	old, current := os.Getenv("SKALI_TEST_CLI_014"), os.Getenv("SKALI_TEST_CLI_015")
	if old == "" || current == "" {
		t.Skip("requires v0.1.4 and v0.1.5 CLI fixtures (including release candidates)")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	banner, err := exec.CommandContext(t.Context(), current, "--version").Output()
	require.NoError(t, err)
	line, _, _ := strings.Cut(string(banner), "\n")
	target, ok := strings.CutPrefix(line, "skali version ")
	require.True(t, ok, line)
	require.Regexp(t, `^v0\.1\.5(-rc\.[0-9]+)?$`, target)
	id := uuid.NewString()
	var stage atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ver := "v0.1.4"
		if stage.Load() > 0 {
			ver = target
		}
		w.Header().Set(client.VersionHeader, ver)
		w.Header().Set(client.InstanceHeader, "inst-1")
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/healthz" {
			fmt.Fprint(w, `{"status":"ok"}`)
			return
		}
		if r.Header.Get(client.ClientVersionHeader) != ver {
			w.WriteHeader(409)
			fmt.Fprint(w, `{"error":{"code":"cli_version_mismatch","message":"release changed"}}`)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/v1/system/updates") {
			fmt.Fprint(w, "{}")
			return
		}
		if r.Method == "POST" {
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			switch r.URL.Path {
			case "/v1/system/updates/apply":
				if len(body) != 1 || body["version"] != target || !stage.CompareAndSwap(0, 1) {
					t.Error("wrong or repeated submission")
				}
			case "/v1/system/updates/resume":
				if body["approval"] != clusterstate.RegistryApprovalToken(target, id) || !stage.CompareAndSwap(1, 2) {
					t.Error("wrong or repeated approval")
				}
			default:
				t.Errorf("unexpected mutation %s", r.URL.Path)
			}
		}
		s := legacyApprovalStatus(target, id)
		if ver == "v0.1.4" {
			s.Installed.Version = ver
			s.Installed.RegistryBackend = ""
			s.Manageable = true
			s.Summary = updates.Summary{State: "available", Action: "update", TargetVersion: target, ConvergedVersion: ver}
			if r.Method == "POST" {
				s.Operation.Phase = "pending"
			} else {
				s.Operation = nil
			}
		} else if stage.Load() == 2 {
			s.Operation.Phase = "complete"
			s.Summary = updates.Summary{State: "current", ConvergedVersion: target}
		}
		_ = json.NewEncoder(w).Encode(s)
	}))
	defer server.Close()
	f := newDispatchFixture(t, target)
	f.seedRemote(t, "target", server.URL, "v0.1.4")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	for ver, file := range map[string]string{"v0.1.4": old, target: current} {
		data, err := os.ReadFile(file)
		require.NoError(t, err)
		require.NoError(t, installer.StoreBinary(installer.CLICachePath(installer.DefaultCacheDir(), ver), data, fmt.Sprintf("%x", sha256.Sum256(data))))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, current, "cluster", "upgrade", "--remote", "target", "--version", target, "--yes", "--approve-registry-migration", "--wait")
	cmd.Dir = t.TempDir()
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	require.Equal(t, int32(2), stage.Load(), string(out))
	require.Contains(t, string(out), "Cluster updated to "+target)
}
