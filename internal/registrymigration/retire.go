package registrymigration

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Hinkolas/skali/internal/clusterstate"
	"github.com/Hinkolas/skali/internal/installer"
	"github.com/Hinkolas/skali/internal/installer/host"
	"github.com/Hinkolas/skali/internal/layout"
)

// ReconcileSource runs on the elected coordinator independently of the
// completed software update. Never hold the update open for retention.
func ReconcileSource(ctx context.Context, store *clusterstate.Store, r host.Runner, state *clusterstate.State) error {
	if !state.RegistryCleanupDue(time.Now()) {
		return nil
	}
	m := migration{runner: r, store: store, journal: state.RegistryMigration, cleanupRevision: state.ConvergedRevision}
	client, err := installer.KubeClient(ctx, r)
	if err != nil {
		return m.block(ctx, "Cannot connect to Kubernetes for registry cleanup.", err)
	}
	m.Client = client
	return m.retire(ctx, state, false)
}

func (m *migration) retire(ctx context.Context, state *clusterstate.State, early bool) error {
	return m.retireSource(ctx, state, early, func(ctx context.Context) error {
		record, err := installer.InClusterRecord(ctx, m.Client)
		if err != nil {
			return err
		}
		if record == nil || !record.Reconciled() || record.Cluster != state.Cluster || record.RegistryBackend != layout.RegistryS3 ||
			record.RegistryMigrationID != m.journal.ID || record.InstallationID != m.journal.InstallationID {
			return errors.New("published installation no longer matches the migrated registry")
		}
		profile, live, err := installer.LiveProfile(ctx, m.Client, m.runner, record)
		if err != nil {
			return err
		}
		m.profile = profile
		m.storageNodes = live.Topology().Capable[layout.CapabilityObjectStorage]
		expected := 0
		for _, node := range state.Revisions[state.ConvergedRevision].Nodes {
			if slices.Contains(node.Capabilities, layout.CapabilityObjectStorage) {
				expected++
			}
		}
		if expected != m.storageNodes {
			return errors.New("live storage placement differs from the converged cluster")
		}
		return m.verifyWritable(ctx)
	})
}

// Compare the entire journal, including the delete lease, on every write.
// A delayed health check cannot authorize a different volume or overwrite
// another coordinator's successful retirement.
func (m *migration) checkpoint(ctx context.Context, next clusterstate.RegistryMigration) error {
	_, err := m.store.Update(ctx, func(s *clusterstate.State) error {
		if s.RegistryMigration != m.journal || s.CurrentOperation != "" || s.Decommissioning || s.ReconciliationPaused ||
			s.Platform.RegistryBackend != layout.RegistryS3 || s.ConvergedRevision != m.cleanupRevision {
			return clusterstate.ErrOperationActive
		}
		s.RegistryMigration = next
		return nil
	})
	if err == nil {
		m.journal = next
	}
	return err
}

func (m *migration) retireSource(ctx context.Context, state *clusterstate.State, early bool, verify func(context.Context) error) error {
	j := m.journal
	m.cleanupRevision = state.ConvergedRevision
	if j.Phase != clusterstate.RegistryComplete || j.ID == "" || j.ClaimUID == "" || state.Platform.RegistryBackend != layout.RegistryS3 {
		return errors.New("no completed registry migration to retire")
	}
	if state.CurrentOperation != "" || state.Decommissioning || state.ReconciliationPaused || time.Now().Before(j.DeleteLease) {
		return clusterstate.ErrOperationActive
	}
	if !early && !state.RegistryCleanupDue(time.Now()) {
		return nil
	}
	core := m.Clientset.CoreV1()
	claims := core.PersistentVolumeClaims(ns)
	pvc, err := claims.Get(ctx, claimName, metav1.GetOptions{})
	missing := apierrors.IsNotFound(err)
	if err != nil && !missing {
		return m.block(ctx, "Cannot inspect the original registry claim.", err)
	}
	if j.VolumeUID == "" || j.VolumeName == "" || j.RetireAfter.IsZero() {
		// Preserve the old manual workflow. Absence of the claim alone cannot
		// prove its volume was reclaimed, especially for Retain volumes.
		if !early || !missing {
			return errors.New("legacy migration requires manual removal of the archived claim and volume")
		}
		list, err := core.PersistentVolumes().List(ctx, metav1.ListOptions{})
		if err != nil {
			return err
		}
		for _, pv := range list.Items {
			if ref := pv.Spec.ClaimRef; ref != nil && string(ref.UID) == j.ClaimUID {
				return errors.New("original registry volume still exists")
			}
		}
		return m.markRetired(ctx)
	}
	if !missing && (string(pvc.UID) != j.ClaimUID || pvc.Spec.VolumeName != j.VolumeName) {
		return m.block(ctx, "The original registry claim or its binding changed.", nil)
	}
	pv, err := core.PersistentVolumes().Get(ctx, j.VolumeName, metav1.GetOptions{})
	if missing && apierrors.IsNotFound(err) && (!j.DeleteStartedAt.IsZero() || early) {
		if j.DiskConfirmed && j.AwaitingDisk {
			return m.markRetired(ctx)
		}
		next := j
		next.AwaitingDisk = true
		if next.DeleteStartedAt.IsZero() {
			next.DeleteStartedAt = time.Now().UTC()
		}
		next.RetireError = ""
		next.NextCheck = time.Now().UTC().Add(5 * time.Minute)
		if j.AwaitingDisk {
			next.RetireError = "The original host has not confirmed removal of the registry directory. Check its agent and local storage."
		}
		if err := m.checkpoint(ctx, next); err != nil {
			return err
		}
		if m.out != nil {
			fmt.Fprintln(m.out, "Waiting for the original host to confirm removal of the registry directory.")
		}
		return nil
	}
	if err != nil || string(pv.UID) != j.VolumeUID {
		return m.block(ctx, "Cannot verify the original registry volume identity.", err)
	}
	if missing || pvc.DeletionTimestamp != nil {
		if j.DeleteStartedAt.IsZero() {
			return m.block(ctx, "The original claim was removed outside Skali. Check the volume before releasing the host.", nil)
		}
		return m.waitForReclaim(ctx)
	}
	node := state.Revisions[state.ConvergedRevision].Nodes[j.SourceNode].Name
	if !managedBinding(pvc, pv, node) {
		return m.block(ctx, "Expected a bound local-path volume on the original node with the Delete reclaim policy.", nil)
	}
	if err := verify(ctx); err != nil {
		return m.block(ctx, "S3 verification failed. Check storage replication, registry access and the migrated data.", err)
	}
	// Recheck the binding after network I/O. UID and resourceVersion
	// preconditions below protect changes between this read and Delete.
	uid, current, err := m.sourceBinding(ctx)
	if err != nil || uid != j.ClaimUID || current.ResourceVersion != pv.ResourceVersion {
		return m.block(ctx, "The registry volume changed during verification.", err)
	}
	pods, err := core.Pods(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return m.block(ctx, "Cannot check registry volume consumers.", err)
	}
	for _, pod := range pods.Items {
		for _, v := range pod.Spec.Volumes {
			if c := v.PersistentVolumeClaim; c != nil && c.ClaimName == claimName {
				return m.block(ctx, "A pod still references the original registry claim.", nil)
			}
		}
	}
	// Fence new operations only for the destructive request. On leader
	// loss the lease expires and the next attempt repeats all checks.
	next := j
	next.DeleteStartedAt, next.RetireError = time.Now().UTC(), ""
	next.DeleteLease = time.Now().UTC().Add(time.Minute)
	deleteCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := m.checkpoint(deleteCtx, next); err != nil {
		return err
	}
	err = claims.Delete(deleteCtx, claimName, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{
		UID: &pvc.UID, ResourceVersion: &pvc.ResourceVersion,
	}})
	if err != nil && !apierrors.IsNotFound(err) {
		return m.block(ctx, "Kubernetes could not delete the original registry claim.", err)
	}
	return m.waitForReclaim(ctx)
}

func managedBinding(pvc *corev1.PersistentVolumeClaim, pv *corev1.PersistentVolume, node string) bool {
	// Current k3s provisions local volumes. Existing installations can
	// still have hostPath volumes from an older local-path-provisioner.
	var path string
	switch {
	case pv.Spec.Local != nil && pv.Spec.HostPath == nil:
		path = pv.Spec.Local.Path
	case pv.Spec.HostPath != nil && pv.Spec.Local == nil:
		path = pv.Spec.HostPath.Path
	default:
		return false
	}
	ref, affinity := pv.Spec.ClaimRef, pv.Spec.NodeAffinity
	if node == "" || pvc.ResourceVersion == "" || pv.ResourceVersion == "" ||
		pvc.Status.Phase != corev1.ClaimBound || pv.Status.Phase != corev1.VolumeBound || pv.DeletionTimestamp != nil ||
		ref == nil || ref.UID != pvc.UID || ref.Namespace != ns || ref.Name != claimName ||
		pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName != "local-path" || pv.Spec.StorageClassName != "local-path" ||
		pv.Annotations["pv.kubernetes.io/provisioned-by"] != "rancher.io/local-path" ||
		pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimDelete ||
		pv.Name != "pvc-"+string(pvc.UID) || path == "" ||
		path != clusterstate.RegistrySourcePath(string(pvc.UID)) ||
		affinity == nil || affinity.Required == nil || len(affinity.Required.NodeSelectorTerms) != 1 {
		return false
	}
	for _, expr := range affinity.Required.NodeSelectorTerms[0].MatchExpressions {
		if expr.Key == corev1.LabelHostname && expr.Operator == corev1.NodeSelectorOpIn && len(expr.Values) == 1 && expr.Values[0] == node {
			return true
		}
	}
	return false
}

func (m *migration) block(ctx context.Context, reason string, cause error) error {
	next := m.journal
	next.RetireError, next.DeleteLease = reason, time.Time{}
	next.NextCheck = time.Now().UTC().Add(5 * time.Minute)
	return errors.Join(errors.New(reason), cause, m.checkpoint(ctx, next))
}

func (m *migration) waitForReclaim(ctx context.Context) error {
	next := m.journal
	if time.Since(next.DeleteStartedAt) >= 5*time.Minute {
		return m.block(ctx, "Kubernetes has not reclaimed the original registry volume. Check claim protection and the local-path provisioner.", nil)
	}
	next.DeleteLease, next.RetireError = time.Time{}, ""
	next.NextCheck = time.Now().UTC().Add(15 * time.Second)
	if err := m.checkpoint(ctx, next); err != nil {
		return err
	}
	if m.out != nil {
		fmt.Fprintln(m.out, "Waiting for Kubernetes to reclaim the original registry volume. Skali will confirm removal automatically.")
	}
	return nil
}

func (m *migration) markRetired(ctx context.Context) error {
	next := m.journal
	next.AwaitingDisk = false
	next.Phase, next.RetiredAt = clusterstate.RegistryRetired, time.Now().UTC()
	next.NextCheck, next.DeleteLease, next.RetireError = time.Time{}, time.Time{}, ""
	if err := m.checkpoint(ctx, next); err != nil {
		return err
	}
	if m.out != nil {
		fmt.Fprintln(m.out, "Registry migration retired")
	}
	return nil
}
