package clusterstate

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Hinkolas/skali/internal/layout"
)

func TestRegistryMigrationRecovery(t *testing.T) {
	for _, phases := range [][]string{
		{RegistryPreparing, RegistryAborting, RegistryAborted},
		{RegistryPreparing, RegistryCopying, RegistryAborting, RegistryAborted},
		{RegistryPreparing, RegistryCopying, RegistryCommitted, RegistryComplete, RegistryRetired},
	} {
		t.Run(phases[len(phases)-1], func(t *testing.T) {
			now := time.Now()
			ctx := t.Context()
			store := &Store{Client: fake.NewSimpleClientset()}
			seed := upgradeReadyState(t, now)
			require.ErrorContains(t, seed.BeginRegistryMigration("seed", "claim", now), "upgrade hostd")
			seed.Updates.Coordinators = map[string]CoordinatorReport{"seed": {RegistryMigration: true, LastSeen: now}, "server-2": {RegistryMigration: true, LastSeen: now}}
			_, err := store.Bootstrap(ctx, seed)
			require.NoError(t, err)
			id := ""
			for _, phase := range phases {
				_, err := store.Update(ctx, func(s *State) error {
					if phase == RegistryPreparing {
						return s.BeginRegistryMigration("seed", "claim", now)
					}
					return s.AdvanceRegistryMigration(id, phase, now)
				})
				require.NoError(t, err)
				// Re-open the persisted document after every possible interruption.
				fresh := &Store{Client: store.Client}
				state, err := fresh.Load(ctx)
				require.NoError(t, err)
				m := state.RegistryMigration
				if id == "" {
					id = m.ID
					require.NotEmpty(t, id)
				}
				require.Equal(t, RegistryMigration{ID: id, Phase: phase, Owner: "seed", SourceNode: "seed", ClaimUID: "claim"}, m)
				require.Error(t, state.AdvanceRegistryMigration("stale", RegistryCommitted, now))
				rev, err := state.Converged()
				require.NoError(t, err)
				require.Equal(t, state.Platform, rev.Platform)
				require.Equal(t, state.ConvergedRevision, state.CandidateRevision)
				switch phase {
				case RegistryCommitted, RegistryComplete, RegistryRetired:
					require.Equal(t, layout.RegistryS3, rev.Platform.RegistryBackend)
					require.Empty(t, rev.Platform.RegistryNode)
					require.Error(t, state.AdvanceRegistryMigration(id, RegistryAborting, now))
				default:
					require.Equal(t, "seed", rev.Platform.RegistryNode)
					require.Equal(t, seed.ConvergedRevision, state.ConvergedRevision)
				}
				switch phase {
				case RegistryAborted, RegistryComplete, RegistryRetired:
					require.NoError(t, Updatable(state, now))
					if phase == RegistryComplete {
						_, err := StageNodeRemoval(state, "seed", now)
						require.ErrorContains(t, err, "retire")
					}
				default:
					require.ErrorContains(t, Updatable(state, now), "migration")
					_, _, err := FreezeCandidate(state, false, now)
					require.ErrorContains(t, err, "migration")
					_, err = StageNodeRemoval(state, "agent-1", now)
					require.ErrorContains(t, err, "migration")
				}
			}
		})
	}
}

func TestRegistryReleaseRequiresStorageBeforeFreeze(t *testing.T) {
	now := time.Now()
	s := upgradeReadyState(t, now)
	// Simulate an existing revision written when storage was optional.
	rev := s.Revisions[s.ConvergedRevision]
	seed := rev.Nodes["seed"]
	seed.Capabilities = []string{layout.CapabilityApplication, layout.CapabilityDatabase, layout.CapabilityRegistry, layout.CapabilityEdge}
	rev.Nodes["seed"] = seed
	s.Revisions[rev.ID] = rev
	_, err := RequestRelease(s, "v0.1.5", "", now)
	require.ErrorContains(t, err, "object-storage")
	require.Empty(t, s.CurrentOperation)
	require.Empty(t, s.TargetRevision)
	require.Equal(t, s.CandidateRevision, s.ConvergedRevision)
}

func TestRegistryApprovalBeforeFreezingAnyRelease(t *testing.T) {
	now := time.Now()
	s := upgradeReadyState(t, now)
	const target = "v0.1.5"
	_, _, err := RequestPlatformVersion(s, target, now)
	require.ErrorContains(t, err, "approve")
	for _, token := range []string{"", RegistryApprovalToken("v0.1.6", "")} {
		_, err := RequestRelease(s, target, token, now)
		require.ErrorContains(t, err, "approve")
		require.Equal(t, s.ConvergedRevision, s.CandidateRevision)
		require.Empty(t, s.CurrentOperation)
		require.Empty(t, s.MigrationApproval)
	}
	op, err := RequestRelease(s, target, RegistryApprovalToken(target, ""), now)
	require.NoError(t, err)
	require.False(t, s.RegistryApprovalRequired(op))
	s.MigrationApproval = ""
	require.True(t, s.RegistryApprovalRequired(op))
	s.RegistryMigration = RegistryMigration{ID: "copy", Phase: RegistryCopying, OperationID: op.ID}
	require.False(t, s.RegistryApprovalRequired(op), "a migration already in progress must finish")
}

func TestLegacyReleaseRepairsOnlyStagedStoragePlacement(t *testing.T) {
	now := time.Now()
	s := upgradeReadyState(t, now)
	const version = "v0.1.5-rc.1"
	op, err := RequestRelease(s, version, RegistryApprovalToken(version, ""), now)
	require.NoError(t, err)
	// A pre-migration daemon froze and upgraded hosts without storage or consent.
	s.MigrationApproval = ""
	for _, id := range []string{op.FromRevision, op.TargetRevision} {
		rev := s.Revisions[id]
		node := rev.Nodes["seed"]
		node.Capabilities = []string{"application", "database", "registry", "edge"}
		rev.Nodes[node.ID] = node
	}
	s.Updates.Coordinators = map[string]CoordinatorReport{}
	for id, node := range s.Nodes {
		node.AgentVersion = version
		s.Nodes[id] = node
		if node.Role == "server" {
			s.Updates.Coordinators[id] = CoordinatorReport{RegistryMigration: true, Version: version, LastSeen: now}
		}
		op.NodeSteps[id] = NodeStep{Action: NodeActionUpgrade, Phase: StepComplete}
	}
	op.Phase = OperationPlatform
	op.TopologyActivated = true
	s.Operations[op.ID] = op
	require.NoError(t, FailOperation(s, "needs approval", now))
	approval := RegistryApprovalToken(version, op.ID)
	_, err = ResumeRelease(s, approval, now)
	require.ErrorContains(t, err, "stage only")
	stage := func(caps ...string) {
		_, err = s.EditCandidate(now, func(nodes map[string]RevisionNode, _ *PlatformState) error {
			n := nodes["agent-1"]
			n.Capabilities = caps
			nodes[n.ID] = n
			return nil
		})
		require.NoError(t, err)
	}
	stage("application", "edge", "object-storage")
	_, err = ResumeRelease(s, approval, now)
	require.ErrorContains(t, err, "stage only")
	stage("object-storage")
	_, err = ResumeRelease(s, approval, now)
	require.ErrorContains(t, err, "stage only")
	stage("application", "object-storage")
	_, err = ResumeRelease(s, "", now)
	require.ErrorContains(t, err, "approve")
	require.Equal(t, op.TargetRevision, s.TargetRevision)
	resumed, err := ResumeRelease(s, approval, now)
	require.NoError(t, err)
	require.False(t, resumed.TopologyActivated)
	require.Equal(t, s.CandidateRevision, resumed.TargetRevision)
	require.Equal(t, StepComplete, resumed.NodeSteps["seed"].Phase)
	require.Equal(t, StepPending, resumed.NodeSteps["agent-1"].Phase)
	require.NoError(t, StartNodeAction(s, "agent-1", "step", now))
	require.NoError(t, CompleteNodeAction(s, "agent-1", "step", true, "", now))
	require.NoError(t, MarkTopologyActivated(s, now))
	require.NoError(t, StartPlatform(s, op.ID, now))
	claim := RegistryClaim{OperationID: op.ID, Action: MigrationPrepare, Attempt: "attempt"}
	s.ReleaseWork = ReleaseWork{OperationID: op.ID, Attempt: claim.Attempt, Tasks: []MigrationTask{{ID: RegistryReleaseMigration, Action: claim.Action}}}
	require.NoError(t, s.BeginRegistryRelease(claim, "seed", "install", "pvc", now))
	claim.Action = MigrationRun
	s.ReleaseWork.Tasks[0].Action = claim.Action
	for _, phase := range []string{RegistryCopying, RegistryCommitted} {
		require.NoError(t, s.AdvanceRegistryRelease(claim, s.RegistryMigration.ID, phase, now))
	}
	require.True(t, hasObjectStorage(s.Revisions[s.ConvergedRevision]))
	require.False(t, hasObjectStorage(s.Revisions[op.FromRevision]))
	require.Equal(t, layout.RegistryS3, s.Platform.RegistryBackend)
}
