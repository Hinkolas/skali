package bundle

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Hinkolas/skali/internal/clusterstate"
	"github.com/Hinkolas/skali/internal/kube"
	"github.com/Hinkolas/skali/internal/layout"
	"github.com/Hinkolas/skali/internal/registrys3"
)

func TestReadOnlyRegistry(t *testing.T) {
	t.Parallel()
	for _, backend := range []string{layout.RegistryFilesystem, layout.RegistryS3} {
		p := productionProfile()
		p.Production.RegistryBackend = backend
		preview := backend == layout.RegistryS3
		if preview {
			p.Production.RegistryMigrationID = uuid.NewString()
			p.Production.RegistryHosts = []string{"a", "b"}
		} else {
			p.Production.RegistryNode = "source"
		}
		objects, err := Render(p)
		require.NoError(t, err)
		items, err := ReadOnlyRegistry(objects, backend, preview)
		require.NoError(t, err)
		require.Len(t, items, 2)
		cfg, ok, err := unstructured.NestedString(items[0].Object, "data", "config.yml")
		require.NoError(t, err)
		require.True(t, ok)
		require.Contains(t, cfg, "readonly:")
		require.Contains(t, cfg, "enabled: true")
		require.NotContains(t, cfg, "delete:")
		var dep appsv1.Deployment
		require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(items[1].Object, &dep))
		require.EqualValues(t, 1, *dep.Spec.Replicas)
		pod := dep.Spec.Template
		if preview {
			require.Contains(t, cfg, "rootdirectory: /"+registrys3.MigrationRoot(p.Production.RegistryMigrationID))
			require.Equal(t, RegistryPreview, pod.Labels["app.kubernetes.io/name"])
			require.Equal(t, pod.Labels, dep.Spec.Selector.MatchLabels)
			require.Nil(t, pod.Spec.Affinity)
		} else {
			require.Equal(t, "source", pod.Spec.NodeSelector["kubernetes.io/hostname"])
			require.True(t, pod.Spec.Volumes[0].PersistentVolumeClaim.ReadOnly)
			require.True(t, pod.Spec.Containers[0].VolumeMounts[0].ReadOnly)
		}
		for _, v := range pod.Spec.Volumes {
			if v.Name == "config" {
				require.Equal(t, items[0].GetName(), v.ConfigMap.Name)
			}
		}
	}
}

func TestRegistryConvergeRequiresMatchingJournal(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "skali-registry-data", Namespace: Namespace, UID: "original"}}
	client := fake.NewSimpleClientset(pvc)
	store := clusterstate.Store{Client: client}
	seed, err := clusterstate.NewSeedState("test", clusterstate.Node{ID: "id", Name: "seed", InstallationID: "install", Role: layout.RoleServer, Capabilities: layout.Capabilities}, time.Now())
	require.NoError(t, err)
	_, err = store.Bootstrap(ctx, seed)
	require.NoError(t, err)
	id := uuid.NewString()
	setPhase := func(phase string) {
		_, err := store.Update(ctx, func(s *clusterstate.State) error {
			s.Platform.RegistryBackend = layout.RegistryS3
			s.RegistryMigration = clusterstate.RegistryMigration{ID: id, ClaimUID: "original", Phase: phase}
			return nil
		})
		require.NoError(t, err)
	}
	a := Applier{Client: &kube.Client{Clientset: client}}
	setPhase(clusterstate.RegistryCopying)
	require.Error(t, a.checkRegistryBackend(ctx, layout.RegistryFilesystem, ""))
	require.Error(t, a.checkRegistryBackend(ctx, layout.RegistryS3, id))
	setPhase(clusterstate.RegistryAborted)
	require.ErrorContains(t, a.checkRegistryBackend(ctx, layout.RegistryS3, ""), "aborted")
	setPhase(clusterstate.RegistryComplete)
	require.NoError(t, a.checkRegistryBackend(ctx, layout.RegistryS3, id))
	require.Error(t, a.checkRegistryBackend(ctx, layout.RegistryS3, uuid.NewString()))
	require.Error(t, a.checkRegistryBackend(ctx, layout.RegistryFilesystem, ""))
	require.NoError(t, client.CoreV1().PersistentVolumeClaims(Namespace).Delete(ctx, pvc.Name, metav1.DeleteOptions{}))
	setPhase(clusterstate.RegistryRetired)
	require.Error(t, a.checkRegistryBackend(ctx, layout.RegistryS3, ""))
	require.NoError(t, a.checkRegistryBackend(ctx, layout.RegistryS3, id))
}
