package registrymigration

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/Hinkolas/skali/internal/clusterstate"
	"github.com/Hinkolas/skali/internal/kube"
	"github.com/Hinkolas/skali/internal/layout"
)

const sourceUID = "4f0e442c-717b-4721-9468-4d729dc16a4e"

func retirementFixture(t *testing.T) (*migration, *clusterstate.State, *fake.Clientset) {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC()
	s, err := clusterstate.NewSeedState("test", clusterstate.Node{
		ID: "source", Name: "host", Role: layout.RoleServer, InstallationID: "install", Capabilities: layout.Capabilities, LastSeen: now,
	}, now)
	require.NoError(t, err)
	s.Platform = clusterstate.PlatformState{Enabled: true, RegistryBackend: layout.RegistryS3}
	rev := s.Revisions[s.ConvergedRevision]
	rev.Platform = s.Platform
	s.Revisions[rev.ID] = rev
	s.RegistryMigration = clusterstate.RegistryMigration{
		ID: "migration", Phase: clusterstate.RegistryComplete, InstallationID: "install",
		SourceNode: "source", ClaimUID: sourceUID, VolumeName: "pvc-" + sourceUID, VolumeUID: "pv-uid",
		RetireAfter: now.Add(-time.Hour),
	}
	class := "local-path"
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: claimName, Namespace: ns, UID: sourceUID, ResourceVersion: "12"},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: s.RegistryMigration.VolumeName, StorageClassName: &class},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: pvc.Spec.VolumeName, UID: "pv-uid", ResourceVersion: "34", Annotations: map[string]string{"pv.kubernetes.io/provisioned-by": "rancher.io/local-path"}},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource:        corev1.PersistentVolumeSource{Local: &corev1.LocalVolumeSource{Path: clusterstate.RegistrySourcePath(sourceUID)}},
			ClaimRef:                      &corev1.ObjectReference{UID: pvc.UID, Name: pvc.Name, Namespace: ns},
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete, StorageClassName: class,
			NodeAffinity: &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
				MatchExpressions: []corev1.NodeSelectorRequirement{{Key: corev1.LabelHostname, Operator: corev1.NodeSelectorOpIn, Values: []string{"host"}}},
			}}}},
		},
		Status: corev1.PersistentVolumeStatus{Phase: corev1.VolumeBound},
	}
	client := fake.NewSimpleClientset(pvc, pv)
	store := &clusterstate.Store{Client: client}
	_, err = store.Bootstrap(ctx, s)
	require.NoError(t, err)
	s, err = store.Load(ctx)
	require.NoError(t, err)
	return &migration{Client: &kube.Client{Clientset: client}, journal: s.RegistryMigration, store: store}, s, client
}

func TestRetireSourceResumesAfterDeleteAndWaitsForDisk(t *testing.T) {
	ctx := t.Context()
	m, s, client := retirementFixture(t)
	calls := 0
	verify := func(context.Context) error { calls++; return nil }
	require.True(t, s.RegistryCleanupDue(time.Now()))
	require.NoError(t, m.retireSource(ctx, s, false, verify))
	require.Equal(t, 1, calls)
	var deleted int
	for _, a := range client.Actions() {
		if a.GetVerb() == "delete" {
			deleted++
			require.Equal(t, "persistentvolumeclaims", a.GetResource().Resource)
			pre := a.(ktesting.DeleteAction).GetDeleteOptions().Preconditions
			require.Equal(t, sourceUID, string(*pre.UID))
			require.Equal(t, "12", *pre.ResourceVersion)
		}
	}
	require.Equal(t, 1, deleted)
	// Simulate leadership handoff after acceptance, including the case
	// where the provisioner still has work to do after the claim vanished.
	resume := func(confirmed bool) clusterstate.RegistryMigration {
		current, err := m.store.Update(ctx, func(s *clusterstate.State) error {
			s.RegistryMigration.NextCheck = time.Time{}
			s.RegistryMigration.DiskConfirmed = confirmed
			return nil
		})
		require.NoError(t, err)
		fresh := migration{Client: m.Client, store: m.store, journal: current.RegistryMigration}
		require.NoError(t, fresh.retireSource(ctx, current, false, verify))
		return fresh.journal
	}
	require.Equal(t, clusterstate.RegistryComplete, resume(false).Phase)
	require.NoError(t, client.CoreV1().PersistentVolumes().Delete(ctx, m.journal.VolumeName, metav1.DeleteOptions{}))
	require.True(t, resume(false).AwaitingDisk)
	require.Contains(t, resume(false).RetireError, "host")
	done := resume(true)
	require.Equal(t, clusterstate.RegistryRetired, done.Phase)
	require.False(t, done.RetiredAt.IsZero())
	require.Equal(t, 1, calls)
}

func TestRetireSourceSafetyChecks(t *testing.T) {
	for _, tc := range []string{"claim", "volume", "reclaim", "node", "directory", "pod", "health", "concurrent", "delete conflict", "old approval", "lease", "paused"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			m, s, client := retirementFixture(t)
			core := client.CoreV1()
			pvc, err := core.PersistentVolumeClaims(ns).Get(ctx, claimName, metav1.GetOptions{})
			require.NoError(t, err)
			pv, err := core.PersistentVolumes().Get(ctx, m.journal.VolumeName, metav1.GetOptions{})
			require.NoError(t, err)
			switch tc {
			case "claim":
				pvc.UID = "another"
			case "volume":
				pv.UID = "another"
			case "reclaim":
				pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimRetain
			case "node":
				pv.Spec.NodeAffinity.Required.NodeSelectorTerms[0].MatchExpressions[0].Values = []string{"other"}
			case "directory":
				pv.Spec.Local.Path = "/other"
			case "pod":
				now := metav1.Now()
				_, err = core.Pods(ns).Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "terminating", Namespace: ns, DeletionTimestamp: &now}, Spec: corev1.PodSpec{Volumes: []corev1.Volume{{VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claimName}}}}}}, metav1.CreateOptions{})
				require.NoError(t, err)
			case "delete conflict":
				client.PrependReactor("delete", "persistentvolumeclaims", func(a ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewConflict(a.GetResource().GroupResource(), claimName, errors.New("changed"))
				})
			case "old approval":
				m.journal.RetireAfter = time.Time{}
				s.RegistryMigration = m.journal
			case "lease":
				m.journal.DeleteLease = time.Now().Add(time.Minute)
				s.RegistryMigration = m.journal
			case "paused":
				s.ReconciliationPaused = true
			}
			_, err = core.PersistentVolumeClaims(ns).Update(ctx, pvc, metav1.UpdateOptions{})
			require.NoError(t, err)
			_, err = core.PersistentVolumes().Update(ctx, pv, metav1.UpdateOptions{})
			require.NoError(t, err)
			err = m.retireSource(ctx, s, true, func(ctx context.Context) error {
				switch tc {
				case "health":
					return errors.New("sensitive probe details")
				case "concurrent":
					_, err := m.store.Update(ctx, func(s *clusterstate.State) error { s.CurrentOperation = "another"; return nil })
					require.NoError(t, err)
				}
				return nil
			})
			require.Error(t, err)
			_, err = core.PersistentVolumeClaims(ns).Get(ctx, claimName, metav1.GetOptions{})
			require.NoError(t, err)
			if tc == "health" || tc == "delete conflict" {
				require.NotEmpty(t, m.journal.RetireError)
				require.NotContains(t, m.journal.RetireError, "sensitive")
				require.True(t, m.journal.NextCheck.After(time.Now()))
			}
		})
	}
}

func TestRetentionAndEarlyRetirement(t *testing.T) {
	ctx := t.Context()
	m, _, client := retirementFixture(t)
	s, err := m.store.Update(ctx, func(s *clusterstate.State) error {
		s.RegistryMigration.RetireAfter = time.Now().UTC().Add(24 * time.Hour)
		return nil
	})
	require.NoError(t, err)
	m.journal = s.RegistryMigration
	require.False(t, s.RegistryCleanupDue(m.journal.RetireAfter.Add(-time.Second)))
	require.True(t, s.RegistryCleanupDue(m.journal.RetireAfter))
	require.NoError(t, m.retireSource(ctx, s, false, nil))
	require.NoError(t, m.retireSource(ctx, s, true, func(context.Context) error { return nil }))
	_, err = client.CoreV1().PersistentVolumeClaims(ns).Get(ctx, claimName, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
}

func TestDeleteIntentExpiresAndRepeatsSafetyChecks(t *testing.T) {
	ctx := t.Context()
	m, _, client := retirementFixture(t)
	// The leader persisted the intent but stopped before issuing Delete.
	s, err := m.store.Update(ctx, func(s *clusterstate.State) error {
		s.RegistryMigration.DeleteStartedAt = time.Now().UTC().Add(-time.Minute)
		s.RegistryMigration.DeleteLease = time.Now().UTC().Add(time.Minute)
		return nil
	})
	require.NoError(t, err)
	require.Error(t, s.CheckRegistryIdle())
	require.False(t, s.RegistryCleanupDue(time.Now()))
	s, err = m.store.Update(ctx, func(s *clusterstate.State) error {
		s.RegistryMigration.DeleteLease = time.Now().UTC().Add(-time.Second)
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, s.CheckRegistryIdle())
	require.True(t, s.RegistryCleanupDue(time.Now()))
	m.journal = s.RegistryMigration
	require.ErrorContains(t, m.retireSource(ctx, s, false, func(context.Context) error { return errors.New("offline") }), "S3 verification")
	_, err = client.CoreV1().PersistentVolumeClaims(ns).Get(ctx, claimName, metav1.GetOptions{})
	require.NoError(t, err)
}

func TestReclaimStallKeepsHostPinned(t *testing.T) {
	m, _, client := retirementFixture(t)
	ctx := t.Context()
	require.NoError(t, client.CoreV1().PersistentVolumeClaims(ns).Delete(ctx, claimName, metav1.DeleteOptions{}))
	s, err := m.store.Update(ctx, func(s *clusterstate.State) error {
		s.RegistryMigration.DeleteStartedAt = time.Now().UTC().Add(-time.Hour)
		return nil
	})
	require.NoError(t, err)
	m.journal = s.RegistryMigration
	require.ErrorContains(t, m.retireSource(ctx, s, false, nil), "provisioner")
	require.Equal(t, clusterstate.RegistryComplete, m.journal.Phase)
	require.Contains(t, m.journal.RetireError, "provisioner")
}

func TestRegistryLocalPathVolumeTypes(t *testing.T) {
	_, _, client := retirementFixture(t)
	core := client.CoreV1()
	pvc, err := core.PersistentVolumeClaims(ns).Get(t.Context(), claimName, metav1.GetOptions{})
	require.NoError(t, err)
	pv, err := core.PersistentVolumes().Get(t.Context(), pvc.Spec.VolumeName, metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, managedBinding(pvc, pv, "host"))
	pv.Spec.HostPath = &corev1.HostPathVolumeSource{Path: pv.Spec.Local.Path}
	require.False(t, managedBinding(pvc, pv, "host"))
	pv.Spec.Local = nil
	require.True(t, managedBinding(pvc, pv, "host"))
	pv.Spec.HostPath.Path = "/other"
	require.False(t, managedBinding(pvc, pv, "host"))
	pv.Spec.HostPath = nil
	require.False(t, managedBinding(pvc, pv, "host"))
}
