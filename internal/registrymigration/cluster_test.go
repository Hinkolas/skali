package registrymigration

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Hinkolas/skali/internal/clusterstate"
	"github.com/Hinkolas/skali/internal/installer"
	"github.com/Hinkolas/skali/internal/kube"
	"github.com/Hinkolas/skali/internal/registrys3"
)

func TestMigrationResourceOwnership(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "source"}, Spec: corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{UID: "uid"}}, Status: corev1.PersistentVolumeStatus{Phase: corev1.VolumeBound}}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: claimName, Namespace: ns, UID: "uid"}, Spec: corev1.PersistentVolumeClaimSpec{VolumeName: pv.Name}, Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound}}
	client := fake.NewSimpleClientset(pv, pvc)
	m := migration{Client: &kube.Client{Clientset: client}, local: &installer.Record{Node: installer.NodeRecord{Name: "source"}}}
	uid, err := m.sourceClaim(ctx)
	require.NoError(t, err)
	require.Equal(t, "uid", uid)
	m.journal.ClaimUID = "old-uid"
	require.ErrorContains(t, m.stream(ctx, func(io.Reader) error { t.Fatal("streamed a replaced volume"); return nil }), "source claim was replaced")
	core := client.CoreV1()
	pv.Spec.ClaimRef.UID = "different"
	_, err = core.PersistentVolumes().Update(ctx, pv, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = m.sourceClaim(ctx)
	require.ErrorContains(t, err, "does not belong")
	require.NoError(t, m.checkDestination(ctx))
	_, err = core.Secrets(ns).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: registrys3.Secret}}, metav1.CreateOptions{})
	require.NoError(t, err)
	require.ErrorContains(t, m.checkDestination(ctx), "unexpected existing")
	m.journal = clusterstate.RegistryMigration{ID: "previous", Phase: clusterstate.RegistryAborted}
	require.NoError(t, m.checkDestination(ctx))
	m.local.RegistryNode = "source"
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "registry", Namespace: ns, Labels: map[string]string{"app.kubernetes.io/name": registry}},
		Spec:       corev1.PodSpec{NodeName: "source", Volumes: []corev1.Volume{{VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claimName}}}}},
		Status:     corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Ready: true}}},
	}
	_, err = core.Pods(ns).Create(ctx, pod, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = m.sourcePod(ctx, true)
	require.ErrorContains(t, err, "unsafe")
	pod.Spec.Volumes[0].PersistentVolumeClaim.ReadOnly = true
	_, err = core.Pods(ns).Update(ctx, pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = m.sourcePod(ctx, true)
	require.NoError(t, err)
	pod.Name = "gc"
	pod.Labels = nil
	_, err = core.Pods(ns).Create(ctx, pod, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = m.sourcePod(ctx, true)
	require.ErrorContains(t, err, "unsafe")
}
