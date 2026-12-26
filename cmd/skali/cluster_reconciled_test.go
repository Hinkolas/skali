package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Hinkolas/skali/internal/clusterstate"
	"github.com/Hinkolas/skali/internal/installer"
	"github.com/Hinkolas/skali/internal/layout"
)

func TestManagedRegistryInit(t *testing.T) {
	now := time.Now()
	s, err := clusterstate.NewSeedState("test", clusterstate.Node{
		ID: "node", Name: "cp", InstallationID: "install", Role: layout.RoleServer, Capabilities: layout.Capabilities,
	}, now)
	require.NoError(t, err)
	candidate, err := s.Candidate()
	require.NoError(t, err)
	require.NoError(t, enableManagedPlatform(s, now))
	target, err := s.Candidate()
	require.NoError(t, err)
	require.True(t, target.Platform.Enabled)
	require.Equal(t, layout.RegistryS3, target.Platform.RegistryBackend)
	require.Empty(t, target.Platform.RegistryNode)
	require.NoError(t, enableManagedPlatform(s, now))
	require.Equal(t, target.ID, s.CandidateRevision)
	_, _, err = clusterstate.FreezeCandidate(s, false, now)
	require.NoError(t, err)
	require.Equal(t, target.ID, s.TargetRevision)

	legacy := target
	legacy.Platform.RegistryBackend = ""
	legacy.Platform.RegistryNode = "node"
	s.Revisions[s.CandidateRevision] = legacy
	require.ErrorContains(t, enableManagedPlatform(s, now), "migration")
	_, err = clusterstate.BuildPlan(s, candidate, legacy, false)
	require.ErrorContains(t, err, "S3")
}

func TestRegistryStorageFlagIsCompatibilityOnly(t *testing.T) {
	cmd := newClusterInitCommand()
	require.NotContains(t, cmd.UsageString(), "registry-storage")
	require.NoError(t, cmd.ParseFlags([]string{"--registry-storage", "filesystem"}))
	require.ErrorContains(t, cmd.RunE(cmd, nil), "internal S3")
}

func TestHostdSiblingPaths(t *testing.T) {
	t.Parallel()
	require.Equal(t, []string{
		"/opt/skali/bin/skali-hostd",
		"/opt/skali/bin/" + installer.HostdAsset(runtime.GOARCH),
	}, hostdSiblingPaths("/opt/skali/bin/skali"))
}

func TestLoadHostdBinaryDevBuildNeedsLocalCopy(t *testing.T) {
	withCLIVersion(t, "v0.1.0-3-gabc1234-dirty")
	original := hostdBinFlag
	t.Cleanup(func() { hostdBinFlag = original })

	hostdBinFlag = ""
	_, _, err := loadHostdBinary(context.Background(), nil)
	if err == nil {
		t.Skip("a skali-hostd sits next to the test binary")
	}
	require.ErrorContains(t, err, "development build")
	require.ErrorContains(t, err, "--hostd-bin")

	explicit := filepath.Join(t.TempDir(), "hostd")
	require.NoError(t, os.WriteFile(explicit, []byte("built here"), 0o755))
	hostdBinFlag = explicit
	var out bytes.Buffer
	data, path, err := loadHostdBinary(context.Background(), &out)
	require.NoError(t, err)
	require.Equal(t, []byte("built here"), data)
	require.Equal(t, explicit, path)
	require.Empty(t, out.String(), "a local copy downloads nothing")
}
