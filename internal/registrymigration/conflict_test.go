package registrymigration

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/Hinkolas/skali/internal/clusterstate"
	"github.com/Hinkolas/skali/internal/layout"
)

func TestMigrationStateContention(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		now := time.Now()
		s, err := clusterstate.NewSeedState("test", clusterstate.Node{
			ID: "node-id", InstallationID: "install", Name: "source", Role: layout.RoleServer, Capabilities: layout.Capabilities, LastSeen: now,
		}, now)
		require.NoError(t, err)
		_, err = s.EditCandidate(now, func(_ map[string]clusterstate.RevisionNode, p *clusterstate.PlatformState) error {
			p.Enabled, p.RegistryNode, p.Version = true, "node-id", "v0.1.4"
			return nil
		})
		require.NoError(t, err)
		s.ConvergedRevision = s.CandidateRevision
		op, err := clusterstate.RequestRelease(s, "v0.1.5", clusterstate.RegistryApprovalToken("v0.1.5", ""), now)
		require.NoError(t, err)
		op.Phase = clusterstate.OperationPlatform
		s.Operations[op.ID] = op
		claim := clusterstate.RegistryClaim{OperationID: op.ID, Attempt: "first", Action: clusterstate.MigrationRun}
		task := clusterstate.MigrationTask{ID: clusterstate.RegistryReleaseMigration, Action: claim.Action}
		s.ReleaseWork = clusterstate.ReleaseWork{OperationID: op.ID, Attempt: claim.Attempt, Tasks: []clusterstate.MigrationTask{task}}
		s.RegistryMigration = clusterstate.RegistryMigration{ID: "migration", OperationID: op.ID, Phase: clusterstate.RegistryCopying, Owner: "source", SourceNode: "node-id", ClaimUID: "uid", InstallationID: "install"}
		client := fake.NewSimpleClientset()
		store := &clusterstate.Store{Client: client}
		_, err = store.Bootstrap(ctx, s)
		require.NoError(t, err)
		m := migration{store: store, claim: &claim, journal: s.RegistryMigration}
		writes := 0
		conflicts := 6
		client.PrependReactor("update", "configmaps", func(a ktesting.Action) (bool, runtime.Object, error) {
			writes++
			if writes > conflicts {
				return false, nil, nil
			}
			return true, nil, apierrors.NewConflict(a.GetResource().GroupResource(), clusterstate.StateName, errors.New("stale version"))
		})
		// A burst exceeding client-go's five attempts must still publish progress.
		require.NoError(t, m.report(ctx, "scanning"))
		require.Equal(t, 7, writes)
		// Under sustained contention only the activity message can be skipped.
		conflicts = 1000
		writes = 0
		client.ClearActions()
		require.NoError(t, m.report(ctx, "skipped"))
		attempts := writes
		actions := client.Actions()
		require.Equal(t, "get", actions[len(actions)-1].GetVerb())
		current, err := store.Load(ctx)
		require.NoError(t, err)
		require.Equal(t, "scanning", current.Operations[op.ID].Activity)
		err = m.advance(ctx, clusterstate.RegistryCommitted)
		require.True(t, apierrors.IsConflict(err), "%v", err)
		require.Equal(t, clusterstate.RegistryCopying, m.journal.Phase)
		// Lose ownership on the final conflict. Only a fresh read can
		// distinguish this from a harmless heartbeat.
		writes = 0
		successor := s.ReleaseWork
		successor.Attempt = "successor"
		raw, err := json.Marshal(successor)
		require.NoError(t, err)
		client.PrependReactor("get", "configmaps", func(a ktesting.Action) (bool, runtime.Object, error) {
			if writes < attempts {
				return false, nil, nil
			}
			obj, err := client.Tracker().Get(a.GetResource(), a.GetNamespace(), clusterstate.StateName)
			if err != nil {
				return true, nil, err
			}
			obj.(*corev1.ConfigMap).Data[clusterstate.ReleaseWorkKey] = string(raw)
			return true, obj, nil
		})
		require.ErrorIs(t, m.report(ctx, "late"), context.Canceled)
		require.Equal(t, attempts, writes)
		writes = 0
		short, cancel := context.WithTimeout(ctx, time.Millisecond)
		defer cancel()
		require.ErrorIs(t, m.report(short, "canceled"), context.DeadlineExceeded)
		require.Equal(t, 1, writes)
		denied := errors.New("forbidden")
		client.PrependReactor("update", "configmaps", func(ktesting.Action) (bool, runtime.Object, error) { return true, nil, denied })
		require.ErrorIs(t, m.report(ctx, "forbidden"), denied)
	})
}
