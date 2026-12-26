package updates

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Hinkolas/skali/internal/clusterstate"
)

func TestReleaseProgressAcrossHandoffs(t *testing.T) {
	now := time.Now()
	op := &OperationState{Phase: clusterstate.OperationUpgrading, TargetVersion: "v0.4.0", Steps: []StepState{
		{NodeID: "a", Node: "controller", Phase: clusterstate.StepRunning},
		{NodeID: "b", Node: "worker", Phase: clusterstate.StepPending},
	}}
	status := &Status{Managed: true, Operation: op}
	check := func(stage, activity string, done int) {
		t.Helper()
		p := summarize(status, "", now).Progress
		require.Equal(t, stage, p.Stage)
		require.Contains(t, p.Activity, activity)
		require.Equal(t, 4, p.Total)
		require.Equal(t, done, p.Done)
		require.Equal(t, done*25, p.Percent)
	}
	check("nodes", "controller (node 1 of 2)", 0)
	status.Nodes = []NodeState{{ID: "a", Name: "controller", Role: "server", LastSeen: now, AgentVersion: op.TargetVersion}}
	check("nodes", "coordinator on controller", 0)
	status.Nodes[0].LastSeen = now.Add(-2 * clusterstate.HeartbeatWindow)
	check("nodes", "controller to reconnect", 0)
	op.Steps[0].Phase = clusterstate.StepComplete
	check("nodes", "Next up is worker (node 2 of 2)", 1)
	op.Steps[1].Phase = clusterstate.StepRunning
	check("nodes", "Updating worker", 1)
	op.Steps[1].Phase = clusterstate.StepComplete
	check("platform", "All nodes have finished", 2)
	op.Phase = clusterstate.OperationActivating
	check("platform", "All nodes have finished", 2)
	op.Phase, op.activity = clusterstate.OperationPlatform, "Apply managed registry"
	check("platform", "Apply managed registry", 2)
	op.Phase, op.activity = clusterstate.OperationVerifying, "Waiting for coordinator controller"
	check("verify", "Waiting for coordinator controller", 3)
	op.migration, op.activity = clusterstate.MigrationCleanup, "Cleaning up"
	check("verify", "Cleaning up", 3)
	require.Equal(t, "Post-update cleanup", summarize(status, "", now).Progress.Phase)
	op.Phase, op.failedPhase, op.Error = clusterstate.OperationFailed, op.Phase, "cleanup failed"
	check("verify", "cleanup failed", 3)
	op.Phase, op.migration, op.activity = clusterstate.OperationComplete, "", ""
	check("complete", "verified", 4)
}
