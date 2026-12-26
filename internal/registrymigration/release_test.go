package registrymigration

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Hinkolas/skali/internal/bundle"
	"github.com/Hinkolas/skali/internal/clusterstate"
	"github.com/Hinkolas/skali/internal/installer"
	"github.com/Hinkolas/skali/internal/installer/host"
	"github.com/Hinkolas/skali/internal/kube"
	"github.com/Hinkolas/skali/internal/layout"
	"github.com/Hinkolas/skali/internal/registrytoken"
	"github.com/Hinkolas/skali/internal/version"
)

func TestReleaseUsesPublishedIdentityAndTargetController(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	previous := version.Version
	version.Version = "v0.1.5"
	t.Cleanup(func() { version.Version = previous })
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
	op, err := clusterstate.RequestRelease(s, version.Version, clusterstate.RegistryApprovalToken(version.Version, ""), now)
	require.NoError(t, err)
	op.Phase = clusterstate.OperationPlatform
	s.Operations[op.ID] = op
	task := clusterstate.MigrationTask{ID: clusterstate.RegistryReleaseMigration, Action: clusterstate.MigrationPreflight}
	s.ReleaseWork = clusterstate.ReleaseWork{OperationID: op.ID, Attempt: "first", Tasks: []clusterstate.MigrationTask{task}}
	record := installer.Record{
		Version: installer.RecordVersionReconciled, InstallationID: "install", Cluster: s.Cluster,
		Node: installer.NodeRecord{Name: "source", Role: layout.RoleServer}, RegistryNode: "source",
		Endpoints: &installer.Endpoints{API: "skali.example.test", Registry: "registry.example.test"},
		TLS:       &installer.TLSConfig{IssuerEmail: "admin@example.test"},
		Versions:  installer.Versions{Bundle: "v0.1.4"},
	}
	raw, err := record.CanonicalYAML()
	require.NoError(t, err)
	key, cert, err := registrytoken.GenerateSigningKeypair()
	require.NoError(t, err)
	labels := layout.CapabilityLabels(layout.Capabilities)
	labels[layout.ClusterLabel], labels[layout.ControlPlaneLabel] = s.Cluster, "true"
	meta := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: ns} }
	client := fake.NewSimpleClientset(
		&corev1.ConfigMap{ObjectMeta: meta(bundle.RecordName), Data: map[string]string{bundle.RecordKey: raw}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "source", Labels: labels}},
		&corev1.Secret{ObjectMeta: meta("skali-auth"), Data: map[string][]byte{"AUTH_SECRET": []byte("auth")}},
		&corev1.Secret{ObjectMeta: meta("skali-registry-token"), Data: map[string][]byte{"key.pem": key, "cert.pem": cert}},
		&appsv1.Deployment{
			ObjectMeta: meta("skalid"),
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{
					{Name: "skalid", Image: version.PublishedSkalidImage("v0.1.4")},
				}},
			}},
		},
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv"},
			Spec:       corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{UID: "uid"}},
			Status:     corev1.PersistentVolumeStatus{Phase: corev1.VolumeBound},
		},
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: claimName, Namespace: ns, UID: "uid"},
			Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pv"},
			Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: ns, Labels: map[string]string{"app.kubernetes.io/name": registry}},
			Spec: corev1.PodSpec{NodeName: "source", Volumes: []corev1.Volume{{
				VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claimName}},
			}}},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Ready: true}}},
		},
	)
	store := &clusterstate.Store{Client: client}
	_, err = store.Bootstrap(ctx, s)
	require.NoError(t, err)
	claim := clusterstate.RegistryClaim{OperationID: op.ID, Action: task.Action, Attempt: "first"}
	// Deliberately omit the original server's local installation file.
	m := migration{Client: &kube.Client{Clientset: client}, store: store, claim: &claim, runner: &host.Fake{FS: map[string][]byte{
		installer.K3sRegistriesPath: []byte(fmt.Sprintf("configs:\n  registry:\n    auth:\n      username: %s\n      password: pass\n", registrytoken.NodeUser)),
	}}}
	client.ClearActions()
	// The first API rollout must not start S3 provisioning before consent.
	_, err = store.Update(ctx, func(s *clusterstate.State) error { s.MigrationApproval = ""; return nil })
	require.NoError(t, err)
	objects, err := m.approvalBundle(ctx, op.ID)
	require.NoError(t, err)
	require.NotEmpty(t, objects.Skalid)
	require.Equal(t, version.PublishedSkalidImage(version.Version), m.profile.SkalidImage)
	require.NotEqual(t, layout.RegistryS3, m.profile.Production.RegistryBackend)
	require.Equal(t, "source", m.profile.Production.RegistryNode)
	require.NotContains(t, fmt.Sprint(objects.Skalid), "SKALI_REGISTRY_S3")
	_, err = store.Update(ctx, func(s *clusterstate.State) error { s.Cluster = "other"; return nil })
	require.NoError(t, err)
	_, err = m.approvalBundle(ctx, op.ID)
	require.ErrorContains(t, err, "does not match")
	_, err = store.Update(ctx, func(s *clusterstate.State) error {
		s.Cluster = record.Cluster
		s.MigrationApproval = clusterstate.RegistryApprovalToken(version.Version, op.ID)
		return nil
	})
	require.NoError(t, err)
	_, err = m.approvalBundle(ctx, op.ID)
	require.ErrorIs(t, err, context.Canceled)
	client.ClearActions()
	require.NoError(t, m.release(ctx))
	require.Equal(t, version.PublishedSkalidImage(version.Version), m.profile.SkalidImage)
	require.Equal(t, layout.RegistryS3, m.profile.Production.RegistryBackend)
	require.Equal(t, "source", m.local.RegistryNode)
	for _, a := range client.Actions() {
		require.Contains(t, []string{"get", "list"}, a.GetVerb())
	}
	_, err = store.Update(ctx, func(s *clusterstate.State) error {
		s.ReleaseWork.Attempt = "successor"
		return nil
	})
	require.NoError(t, err)
	require.ErrorIs(t, m.release(ctx), context.Canceled)
	require.ErrorIs(t, m.report(ctx, "old progress"), context.Canceled)
	claim.Attempt = "successor"
	_, err = store.Update(ctx, func(s *clusterstate.State) error {
		s.RegistryMigration = clusterstate.RegistryMigration{ID: "migration", InstallationID: "install", OperationID: op.ID, Phase: clusterstate.RegistryCopying, Owner: "source", ClaimUID: "replaced"}
		return nil
	})
	require.NoError(t, err)
	require.ErrorContains(t, m.release(ctx), "identity changed")

	// The copy committed before its checkpoint was saved. No source
	// deployment or S3 write may run when the new leader repeats the task.
	claim.Action = clusterstate.MigrationRun
	_, err = store.Update(ctx, func(s *clusterstate.State) error {
		s.ReleaseWork.Tasks[0].Action = claim.Action
		s.RegistryMigration.ClaimUID, s.RegistryMigration.SourceNode = "uid", "node-id"
		return s.AdvanceRegistryRelease(claim, "migration", clusterstate.RegistryCommitted, now)
	})
	require.NoError(t, err)
	client.ClearActions()
	require.NoError(t, m.release(ctx))
	for _, a := range client.Actions() {
		require.Contains(t, []string{"get", "list"}, a.GetVerb())
	}

	// Cleanup is repeatable and leaves the original claim bound.
	claim.Action = clusterstate.MigrationCleanup
	_, err = store.Update(ctx, func(s *clusterstate.State) error {
		s.ReleaseWork.Tasks[0].Action = claim.Action
		s.RegistryMigration.Phase = clusterstate.RegistryComplete
		op := s.Operations[s.CurrentOperation]
		op.Phase = clusterstate.OperationVerifying
		s.Operations[op.ID] = op
		return nil
	})
	require.NoError(t, err)
	require.ErrorContains(t, m.release(ctx), "published installation record")
	record.RegistryBackend, record.RegistryNode, record.RegistryMigrationID = layout.RegistryS3, "", "migration"
	raw, err = record.CanonicalYAML()
	require.NoError(t, err)
	_, err = client.CoreV1().ConfigMaps(ns).Update(ctx, &corev1.ConfigMap{ObjectMeta: meta(bundle.RecordName), Data: map[string]string{bundle.RecordKey: raw}}, metav1.UpdateOptions{})
	require.NoError(t, err)
	deployments := client.AppsV1().Deployments(ns)
	_, err = deployments.Create(ctx, &appsv1.Deployment{ObjectMeta: meta(bundle.RegistryPreview)}, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, m.release(ctx))
	require.NoError(t, m.release(ctx))
	_, err = deployments.Get(ctx, bundle.RegistryPreview, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
	uid, err := m.sourceClaim(ctx)
	require.NoError(t, err)
	require.Equal(t, "uid", uid)
}
