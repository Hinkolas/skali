package clusterstate

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Hinkolas/skali/internal/layout"
)

func TestOperationOrdersServersThenAgentsAndResumes(t *testing.T) {
	now := time.Date(2026, 7, 24, 10, 0, 0, 0, time.UTC)
	state, err := NewSeedState("test", Node{
		ID: "seed", InstallationID: "seed-install", Name: "seed",
		Role: layout.RoleServer, Capabilities: append([]string(nil), layout.Capabilities...),
	}, now)
	require.NoError(t, err)
	server := Node{
		ID: "server-2", InstallationID: "server-install", Name: "server-2",
		Role: layout.RoleServer, Capabilities: []string{layout.CapabilityDatabase},
		Phase: NodePhaseAwaitingApply,
	}
	agent := Node{
		ID: "agent-1", InstallationID: "agent-install", Name: "agent-1",
		Role: layout.RoleAgent, Capabilities: []string{layout.CapabilityApplication},
		Phase: NodePhaseAwaitingApply,
	}
	state.Nodes[server.ID] = server
	state.Nodes[agent.ID] = agent
	_, err = state.EditCandidate(now.Add(time.Second),
		func(nodes map[string]RevisionNode, _ *PlatformState) error {
			nodes[server.ID] = revisionNode(server)
			nodes[agent.ID] = revisionNode(agent)
			return nil
		})
	require.NoError(t, err)

	_, operation, err := FreezeCandidate(state, false, now.Add(2*time.Second))
	require.NoError(t, err)
	runnable, err := RunnableNodeActions(state)
	require.NoError(t, err)
	require.Equal(t, []string{server.ID}, stepKeys(runnable))

	require.NoError(t, StartNodeAction(state, server.ID, "server-attempt", now))
	require.NoError(t, CompleteNodeAction(state, server.ID, "server-attempt", true, "", now))
	runnable, err = RunnableNodeActions(state)
	require.NoError(t, err)
	require.Equal(t, []string{agent.ID}, stepKeys(runnable))

	require.NoError(t, StartNodeAction(state, agent.ID, "agent-attempt", now))
	require.NoError(t, CompleteNodeAction(state, agent.ID, "agent-attempt", false, "temporary", now))
	require.Equal(t, OperationFailed, state.Operations[operation.ID].Phase)
	runnable, err = RunnableNodeActions(state)
	require.NoError(t, err)
	require.Empty(t, runnable, "a failed operation waits for an explicit resume")

	_, resumed, err := FreezeCandidate(state, false, now.Add(time.Minute))
	require.NoError(t, err)
	require.Equal(t, operation.ID, resumed.ID)
	require.Equal(t, OperationPending, state.Operations[operation.ID].Phase)
	runnable, err = RunnableNodeActions(state)
	require.NoError(t, err)
	require.Equal(t, []string{agent.ID}, stepKeys(runnable))
	require.NoError(t, StartNodeAction(state, agent.ID, "agent-retry", now.Add(2*time.Minute)))
	require.Equal(t, "agent-retry",
		state.Operations[operation.ID].NodeSteps[agent.ID].AttemptID)
	require.NoError(t, CompleteNodeAction(state, agent.ID, "agent-retry", true, "",
		now.Add(2*time.Minute)))
}

func TestRemovalSeparatesClusterPreparationFromLocalCleanup(t *testing.T) {
	now := time.Date(2026, 7, 24, 10, 0, 0, 0, time.UTC)
	state, err := NewSeedState("test", Node{
		ID: "seed", InstallationID: "seed-install", Name: "seed",
		Role: layout.RoleServer, Capabilities: append([]string(nil), layout.Capabilities...),
	}, now)
	require.NoError(t, err)
	agent := Node{
		ID: "agent-1", InstallationID: "agent-install", Name: "agent-1",
		Role: layout.RoleAgent, Capabilities: []string{layout.CapabilityApplication},
		Phase: NodePhaseActive,
	}
	state.Nodes[agent.ID] = agent
	converged := state.Revisions[state.ConvergedRevision]
	converged.Nodes[agent.ID] = revisionNode(agent)
	state.Revisions[converged.ID] = converged
	_, err = state.EditCandidate(now.Add(time.Second),
		func(nodes map[string]RevisionNode, _ *PlatformState) error {
			delete(nodes, agent.ID)
			return nil
		})
	require.NoError(t, err)
	_, operation, err := FreezeCandidate(state, false, now.Add(2*time.Second))
	require.NoError(t, err)

	require.NoError(t, MarkTopologyActivated(state, now.Add(3*time.Second)))
	require.NoError(t, AdvancePlatform(state, true, "", now.Add(4*time.Second)))
	require.NoError(t, MarkNodeRemovalPrepared(state, agent.ID, now.Add(5*time.Second)))
	step := state.Operations[operation.ID].NodeSteps[agent.ID]
	require.True(t, step.ClusterPrepared)
	require.Equal(t, StepPending, step.Phase)
	require.Equal(t, NodePhaseAwaitingCleanup, state.Nodes[agent.ID].Phase)

	require.NoError(t, StartNodeAction(state, agent.ID, "remove-attempt", now.Add(6*time.Second)))
	require.NoError(t, CompleteNodeAction(state, agent.ID, "remove-attempt",
		true, "", now.Add(7*time.Second)))
	require.Equal(t, NodePhaseAwaitingCleanup, state.Nodes[agent.ID].Phase)
	require.NoError(t, CompleteNodeCleanup(state, agent.ID, now.Add(8*time.Second)))
	require.Equal(t, NodePhaseRemoved, state.Nodes[agent.ID].Phase)
}

func TestReplaceCandidateLayoutUsesOnlyEnrolledIdentity(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	state, err := NewSeedState("test", Node{
		ID: "seed", InstallationID: "seed-install", Name: "seed",
		Role: layout.RoleServer, Capabilities: append([]string(nil), layout.Capabilities...),
	}, now)
	require.NoError(t, err)
	agent := Node{
		ID: "agent-1", InstallationID: "agent-install", Name: "agent-1",
		Role: layout.RoleAgent, Capabilities: []string{layout.CapabilityApplication},
		Phase: NodePhaseAwaitingApply,
	}
	state.Nodes[agent.ID] = agent
	_, err = state.EditCandidate(now, func(nodes map[string]RevisionNode,
		_ *PlatformState) error {
		nodes[agent.ID] = revisionNode(agent)
		return nil
	})
	require.NoError(t, err)

	revision, err := state.ReplaceCandidateLayout(layout.Layout{
		Name: "test",
		Nodes: map[string]layout.Node{
			"seed": {
				Role: layout.RoleServer, Capabilities: append([]string(nil), layout.Capabilities...),
			},
			"agent-1": {
				Role:         layout.RoleAgent,
				Capabilities: []string{layout.CapabilityDatabase},
			},
		},
	}, now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, []string{layout.CapabilityDatabase},
		revision.Nodes[agent.ID].Capabilities)

	_, err = state.ReplaceCandidateLayout(layout.Layout{
		Name: "test",
		Nodes: map[string]layout.Node{
			"unknown": {
				Role:         layout.RoleAgent,
				Capabilities: []string{layout.CapabilityApplication},
			},
		},
	}, now.Add(2*time.Second))
	require.ErrorContains(t, err, "has not enrolled")
}

func stepKeys(steps map[string]NodeStep) []string {
	result := make([]string, 0, len(steps))
	for key := range steps {
		result = append(result, key)
	}
	return result
}

// upgradeReadyState is a converged, initialized two-server one-agent
// cluster whose nodes all polled recently, the shape a Studio update
// starts from.
func upgradeReadyState(t *testing.T, now time.Time) *State {
	t.Helper()
	state, err := NewSeedState("test", Node{
		ID: "seed", InstallationID: "seed-install", Name: "seed",
		Role: layout.RoleServer, Capabilities: append([]string(nil), layout.Capabilities...),
	}, now)
	require.NoError(t, err)
	server := Node{
		ID: "server-2", InstallationID: "server-install", Name: "server-2",
		Role: layout.RoleServer, Capabilities: []string{layout.CapabilityDatabase},
		Phase: NodePhaseActive,
	}
	agent := Node{
		ID: "agent-1", InstallationID: "agent-install", Name: "agent-1",
		Role: layout.RoleAgent, Capabilities: []string{layout.CapabilityApplication},
		Phase: NodePhaseActive,
	}
	state.Nodes[server.ID] = server
	state.Nodes[agent.ID] = agent
	_, err = state.EditCandidate(now, func(nodes map[string]RevisionNode, platform *PlatformState) error {
		nodes[server.ID] = revisionNode(server)
		nodes[agent.ID] = revisionNode(agent)
		platform.Enabled = true
		platform.RegistryNode = "seed"
		platform.Version = "v0.1.0"
		return nil
	})
	require.NoError(t, err)
	// Converge the candidate directly: the topology is already in place.
	state.ConvergedRevision = state.CandidateRevision
	state.Platform = state.Revisions[state.ConvergedRevision].Platform
	for id, node := range state.Nodes {
		node.LastSeen = now
		state.Nodes[id] = node
	}
	return state
}

// These version-only operations predate the registry migration. The
// filesystem volume must remain pinned throughout the upgrade.
func TestRequestPlatformVersionUpgradesNodesSeriallyThenPlatform(t *testing.T) {
	now := time.Date(2026, 9, 8, 10, 0, 0, 0, time.UTC)
	state := upgradeReadyState(t, now)

	plan, operation, err := RequestPlatformVersion(state, "v0.1.4", now)
	require.NoError(t, err)
	require.NotEmpty(t, operation.ID)
	kinds := make([]ActionKind, 0, len(plan.Actions))
	for _, action := range plan.Actions {
		kinds = append(kinds, action.Kind)
	}
	require.Equal(t, []ActionKind{ActionUpgradeNode, ActionUpgradeNode, ActionUpgradeNode,
		ActionReconcilePlatform}, kinds)
	require.Equal(t, "v0.1.4", state.Revisions[state.TargetRevision].Platform.Version)
	require.Equal(t, "seed", state.Revisions[state.TargetRevision].Platform.RegistryNode,
		"the rest of the platform state rides along unchanged")

	// Servers first by name, strictly one at a time, then the agent.
	runnable, err := RunnableNodeActions(state)
	require.NoError(t, err)
	require.Equal(t, []string{"seed"}, stepKeys(runnable))
	require.NoError(t, StartNodeAction(state, "seed", "a1", now))
	require.Equal(t, OperationUpgrading, state.Operations[operation.ID].Phase)
	runnable, err = RunnableNodeActions(state)
	require.NoError(t, err)
	require.Equal(t, []string{"seed"}, stepKeys(runnable), "the running step is the only one exposed")
	require.NoError(t, CompleteNodeAction(state, "seed", "a1", true, "", now))
	require.Equal(t, NodePhaseActive, state.Nodes["seed"].Phase)
	runnable, err = RunnableNodeActions(state)
	require.NoError(t, err)
	require.Equal(t, []string{"server-2"}, stepKeys(runnable))
	require.NoError(t, StartNodeAction(state, "server-2", "a2", now))
	require.NoError(t, CompleteNodeAction(state, "server-2", "a2", true, "", now))
	runnable, err = RunnableNodeActions(state)
	require.NoError(t, err)
	require.Equal(t, []string{"agent-1"}, stepKeys(runnable))

	// The platform waits for the last upgrade.
	require.Error(t, AdvancePlatform(state, true, "", now))
	require.NoError(t, StartNodeAction(state, "agent-1", "a3", now))
	require.NoError(t, CompleteNodeAction(state, "agent-1", "a3", true, "", now))
	runnable, err = RunnableNodeActions(state)
	require.NoError(t, err)
	require.Empty(t, runnable)
	require.NoError(t, MarkTopologyActivated(state, now))
	require.NoError(t, AdvancePlatform(state, true, "", now))
	require.Equal(t, OperationVerifying, state.Operations[operation.ID].Phase)
	require.NoError(t, CompleteOperation(state, now))
	require.Equal(t, "v0.1.4", state.Platform.Version)
	require.Empty(t, state.CurrentOperation)

	// Repeating the same version is refused as not newer.
	_, _, err = RequestPlatformVersion(state, "v0.1.4", now)
	require.ErrorContains(t, err, "not newer")
}

func TestRequestPlatformVersionRefusals(t *testing.T) {
	now := time.Date(2026, 9, 8, 10, 0, 0, 0, time.UTC)

	state := upgradeReadyState(t, now)
	_, _, err := RequestPlatformVersion(state, "v0.1.4-3-gabc1234", now)
	require.ErrorContains(t, err, "not a tagged release")

	state = upgradeReadyState(t, now)
	_, _, err = RequestPlatformVersion(state, "v0.0.9", now)
	require.ErrorContains(t, err, "not newer")

	state = upgradeReadyState(t, now)
	node := state.Nodes["agent-1"]
	node.LastSeen = now.Add(-HeartbeatWindow - time.Second)
	state.Nodes["agent-1"] = node
	_, _, err = RequestPlatformVersion(state, "v0.1.4", now)
	require.ErrorContains(t, err, "agent-1 has not reported")

	state = upgradeReadyState(t, now)
	_, err = state.EditCandidate(now, func(nodes map[string]RevisionNode, _ *PlatformState) error {
		delete(nodes, "agent-1")
		return nil
	})
	require.NoError(t, err)
	_, _, err = RequestPlatformVersion(state, "v0.1.4", now)
	require.ErrorContains(t, err, "staged but not applied")

	state = upgradeReadyState(t, now)
	_, _, err = RequestPlatformVersion(state, "v0.1.4", now)
	require.NoError(t, err)
	_, _, err = RequestPlatformVersion(state, "v0.3.0", now)
	require.ErrorIs(t, err, ErrOperationActive)

	// A failed upgrade step resumes without replaying the proven ones.
	state = upgradeReadyState(t, now)
	_, operation, err := RequestPlatformVersion(state, "v0.1.4", now)
	require.NoError(t, err)
	require.NoError(t, StartNodeAction(state, "seed", "a1", now))
	require.NoError(t, CompleteNodeAction(state, "seed", "a1", true, "", now))
	require.NoError(t, StartNodeAction(state, "server-2", "a2", now))
	require.NoError(t, CompleteNodeAction(state, "server-2", "a2", false, "download failed", now))
	require.Equal(t, OperationFailed, state.Operations[operation.ID].Phase)
	_, resumed, err := FreezeCandidate(state, false, now.Add(time.Minute))
	require.NoError(t, err)
	require.Equal(t, operation.ID, resumed.ID)
	runnable, err := RunnableNodeActions(state)
	require.NoError(t, err)
	require.Equal(t, []string{"server-2"}, stepKeys(runnable))
	require.Equal(t, StepComplete, state.Operations[operation.ID].NodeSteps["seed"].Phase)
}

func TestS3RegistryRequiresStorageInsteadOfDataNode(t *testing.T) {
	t.Parallel()
	platform := PlatformState{Enabled: true, RegistryBackend: layout.RegistryS3}
	seed := RevisionNode{ID: "seed", Name: "cp-1", Role: layout.RoleServer, Capabilities: []string{layout.CapabilityApplication, layout.CapabilityDatabase, layout.CapabilityRegistry, layout.CapabilityEdge}}
	nodes := map[string]RevisionNode{seed.ID: seed}
	require.ErrorContains(t, validateRevision(nodes, platform), "object-storage")
	seed.Capabilities = layout.Capabilities
	nodes[seed.ID] = seed
	require.NoError(t, validateRevision(nodes, platform))
	fs := Revision{Nodes: nodes, Platform: PlatformState{Enabled: true, RegistryNode: "seed"}}
	s3 := Revision{Nodes: nodes, Platform: platform}
	_, err := BuildPlan(&State{}, fs, s3, false)
	require.ErrorContains(t, err, "migrating")
	_, err = BuildPlan(&State{}, s3, fs, false)
	require.ErrorContains(t, err, "migrating")
	platform.RegistryNode = "seed"
	require.ErrorContains(t, validateRevision(nodes, platform), "local data node")
}

func TestRegistryHostRemoval(t *testing.T) {
	t.Parallel()
	now := time.Now()
	makeState := func(extra ...string) *State {
		s := upgradeReadyState(t, now)
		rev := s.Revisions[s.ConvergedRevision]
		rev.Platform.RegistryNode = ""
		rev.Platform.RegistryBackend = layout.RegistryS3
		agent := rev.Nodes["agent-1"]
		agent.Capabilities = slices.Compact(append([]string{layout.CapabilityRegistry}, extra...))
		rev.Nodes[agent.ID] = agent
		s.Revisions[rev.ID] = rev
		s.Platform = rev.Platform
		return s
	}

	t.Run("registry only", func(t *testing.T) {
		s := makeState()
		cancelled, err := StageNodeRemoval(s, "agent-1", now)
		require.NoError(t, err)
		require.False(t, cancelled)
		plan, _, err := FreezeCandidate(s, false, now)
		require.NoError(t, err)
		require.Len(t, plan.Actions, 2)
		require.Equal(t, ActionReconcilePlatform, plan.Actions[0].Kind)
		require.Equal(t, ActionRemoveAgent, plan.Actions[1].Kind)
		require.NotContains(t, strings.Join(plan.Warnings, " "), "removing object storage on agent-1")
	})
	t.Run("storage co-location", func(t *testing.T) {
		s := makeState(layout.CapabilityObjectStorage)
		_, err := StageNodeRemoval(s, "agent-1", now)
		require.NoError(t, err)
		plan, _, err := FreezeCandidate(s, false, now)
		require.NoError(t, err)
		require.Contains(t, strings.Join(plan.Warnings, " "), "removing object storage on agent-1")
	})
	for _, capability := range []string{layout.CapabilityRegistry, layout.CapabilityObjectStorage, layout.CapabilityDatabase} {
		t.Run("last "+capability, func(t *testing.T) {
			s := makeState(capability)
			rev := s.Revisions[s.ConvergedRevision]
			for id, node := range rev.Nodes {
				if id != "agent-1" {
					node.Capabilities = slices.DeleteFunc(slices.Clone(node.Capabilities), func(c string) bool { return c == capability })
					rev.Nodes[id] = node
				}
			}
			_, err := StageNodeRemoval(s, "agent-1", now)
			require.ErrorContains(t, err, capability)
			require.Equal(t, s.ConvergedRevision, s.CandidateRevision)
		})
	}
	t.Run("candidate cannot release committed local data", func(t *testing.T) {
		s := makeState()
		committed := s.Revisions[s.ConvergedRevision]
		committed.Platform.RegistryBackend = ""
		committed.Platform.RegistryNode = "agent-1"
		committed.ID = "filesystem"
		s.Revisions[committed.ID] = committed
		s.ConvergedRevision = committed.ID
		_, err := StageNodeRemoval(s, "agent-1", now)
		require.ErrorContains(t, err, "local data")

		// Even a direct edit that keeps filesystem storage cannot drop or
		// silently redirect its original local-path volume.
		for _, replacement := range []string{"", "seed"} {
			edited := committed
			edited.Platform.RegistryNode = replacement
			_, err = BuildPlan(s, committed, edited, false)
			require.ErrorContains(t, err, "local data")
		}

		s.ConvergedRevision, s.TargetRevision = s.CandidateRevision, committed.ID
		_, err = StageNodeRemoval(s, "agent-1", now)
		require.ErrorContains(t, err, "local data")
	})
}
