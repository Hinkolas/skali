package bundle

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	kt "k8s.io/client-go/testing"

	"github.com/Hinkolas/skali/internal/kube"
	"github.com/Hinkolas/skali/internal/layout"
	"github.com/Hinkolas/skali/internal/platform"
	"github.com/Hinkolas/skali/internal/registrys3"
)

// An upgrade renders skali-bootstrap-user with the new skalid image; the
// API server refuses the changed pod template on the finished job from the
// previous release. The applier must delete that job and create the new
// one instead of failing the converge (issue 23).
func TestApplyObjectsReplacesJobWithImmutableTemplate(t *testing.T) {
	t.Parallel()
	objects, err := Render(Profile{
		SkalidImage: "ghcr.io/hinkolas/skalid:v0.1.0-alpha.8", AuthSecret: "secret",
		AdminEmail: "admin@example.com", AdminPassword: "password", RegistryHost: "localhost:5510",
		Local: localCA(),
	})
	require.NoError(t, err)
	var job *unstructured.Unstructured
	for index := range objects.BootstrapUser {
		if objects.BootstrapUser[index].GetKind() == "Job" {
			job = &objects.BootstrapUser[index]
		}
	}
	require.NotNil(t, job)

	previous := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: job.GetName(), Namespace: job.GetNamespace()}}
	clientset := k8sfake.NewSimpleClientset(previous)
	jobKind := schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"}
	dynamic := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "batch", Version: "v1"}})
	mapper.Add(jobKind, meta.RESTScopeNamespace)

	// First apply: the finished alpha.6 job is live and the template
	// differs. Second apply, after the delete: creation succeeds.
	applies, deleted := 0, false
	dynamic.PrependReactor("patch", "jobs", func(action kt.Action) (bool, runtime.Object, error) {
		applies++
		if !deleted {
			return true, nil, apierrors.NewInvalid(jobKind.GroupKind(), job.GetName(),
				field.ErrorList{field.Invalid(field.NewPath("spec", "template"), "{...}", "field is immutable")})
		}
		return true, job.DeepCopy(), nil
	})
	clientset.PrependReactor("delete", "jobs", func(action kt.Action) (bool, runtime.Object, error) {
		deleted = true
		return false, nil, nil
	})

	applier := &Applier{Client: &kube.Client{Clientset: clientset, Dynamic: dynamic, Mapper: mapper},
		PollInterval: time.Millisecond, WaitTimeout: time.Second}
	require.NoError(t, applier.ApplyObjects(context.Background(), []unstructured.Unstructured{*job}))
	require.Equal(t, 2, applies, "the apply is retried once after the delete")
	require.True(t, deleted)
	_, err = clientset.BatchV1().Jobs(job.GetNamespace()).Get(context.Background(), job.GetName(), metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "the previous job is gone")
}

// Any other invalid apply, and an immutable-field rejection on a kind whose
// replacement is not idempotent, still fail the converge.
func TestApplyObjectsDoesNotReplaceOtherInvalidObjects(t *testing.T) {
	t.Parallel()
	deployment := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "skalid", "namespace": Namespace},
	}}
	kind := schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	dynamic := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "apps", Version: "v1"}})
	mapper.Add(kind, meta.RESTScopeNamespace)
	dynamic.PrependReactor("patch", "deployments", func(action kt.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInvalid(kind.GroupKind(), "skalid",
			field.ErrorList{field.Invalid(field.NewPath("spec", "selector"), "{...}", "field is immutable")})
	})
	applier := &Applier{Client: &kube.Client{Clientset: k8sfake.NewSimpleClientset(), Dynamic: dynamic, Mapper: mapper},
		PollInterval: time.Millisecond, WaitTimeout: time.Second}
	err := applier.ApplyObjects(context.Background(), []unstructured.Unstructured{*deployment})
	require.ErrorContains(t, err, "field is immutable")
}

// An install from a release that rolled skalid holds a Deployment with
// defaulted rollingUpdate parameters, which the API server refuses beside
// the Recreate strategy the bundle now renders. The applier switches the
// strategy with a merge patch and applies again (issue 152).
func TestApplyObjectsSwitchesDeploymentToRecreate(t *testing.T) {
	t.Parallel()
	objects, err := Render(localProfile())
	require.NoError(t, err)
	var deployment *unstructured.Unstructured
	for index := range objects.Skalid {
		if objects.Skalid[index].GetKind() == "Deployment" {
			deployment = &objects.Skalid[index]
		}
	}
	require.NotNil(t, deployment)
	strategy, _, _ := unstructured.NestedString(deployment.Object, "spec", "strategy", "type")
	require.Equal(t, "Recreate", strategy, "skalid must never run beside its successor")

	kind := schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	clientset := k8sfake.NewSimpleClientset(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: deployment.GetName(), Namespace: deployment.GetNamespace()},
	})
	dynamic := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "apps", Version: "v1"}})
	mapper.Add(kind, meta.RESTScopeNamespace)
	applies, switched := 0, false
	dynamic.PrependReactor("patch", "deployments", func(action kt.Action) (bool, runtime.Object, error) {
		applies++
		if !switched {
			return true, nil, apierrors.NewInvalid(kind.GroupKind(), deployment.GetName(),
				field.ErrorList{field.Forbidden(field.NewPath("spec", "strategy", "rollingUpdate"),
					"may not be specified when strategy `type` is 'Recreate'")})
		}
		return true, deployment.DeepCopy(), nil
	})
	clientset.PrependReactor("patch", "deployments", func(action kt.Action) (bool, runtime.Object, error) {
		patch := action.(kt.PatchAction)
		require.Equal(t, types.MergePatchType, patch.GetPatchType())
		require.JSONEq(t, `{"spec":{"strategy":{"type":"Recreate","rollingUpdate":null}}}`, string(patch.GetPatch()))
		switched = true
		return true, &appsv1.Deployment{}, nil
	})

	applier := &Applier{Client: &kube.Client{Clientset: clientset, Dynamic: dynamic, Mapper: mapper},
		PollInterval: time.Millisecond, WaitTimeout: time.Second}
	require.NoError(t, applier.ApplyObjects(context.Background(), []unstructured.Unstructured{*deployment}))
	require.True(t, switched)
	require.Equal(t, 2, applies, "the apply is retried once after the switch")
}

// A wait whose deadline expires inside the probe's own request names what
// it waited for, not only the client's deadline error; a wait whose
// caller went away keeps the caller's error.
func TestWaitNamesWhatTimedOut(t *testing.T) {
	t.Parallel()
	applier := &Applier{PollInterval: time.Millisecond, WaitTimeout: 20 * time.Millisecond}
	blocking := func(ctx context.Context) (bool, error) {
		<-ctx.Done()
		return false, fmt.Errorf("client rate limiter Wait returned an error: %w", ctx.Err())
	}
	err := applier.wait(context.Background(), "database cluster skali-db", blocking)
	require.ErrorContains(t, err, "bundle: timed out waiting for database cluster skali-db: client rate limiter Wait returned an error")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = applier.wait(ctx, "database cluster skali-db", blocking)
	require.ErrorIs(t, err, context.Canceled)
	require.NotContains(t, err.Error(), "timed out")
}

func TestInterruptedRegistryInitRefusesBackendSwitch(t *testing.T) {
	t.Parallel()
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "skali-registry-data", Namespace: Namespace}}
	a := Applier{Client: &kube.Client{Clientset: k8sfake.NewSimpleClientset(pvc)}}
	require.ErrorContains(t, a.checkRegistryBackend(t.Context(), layout.RegistryS3, ""), "volume already exists")

	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: registrys3.Secret, Namespace: Namespace}}
	a.Client.Clientset = k8sfake.NewSimpleClientset(secret)
	require.NoError(t, a.checkRegistryBackend(t.Context(), layout.RegistryS3, ""))
	require.ErrorContains(t, a.checkRegistryBackend(t.Context(), layout.RegistryFilesystem, ""), "migration")
}

func TestRegistryRolloutWaitsForCurrentStorageAndFiler(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const release = "v0.1.5-rc.5"
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Namespace: Namespace, Name: registrys3.Secret,
		Annotations: map[string]string{registrys3.ReconciledBy: "v0.1.5-rc.4"},
	}}
	filer := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: platform.Namespace, Name: platform.FilerDeployment, Generation: 2},
		Status:     appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, AvailableReplicas: 1, UpdatedReplicas: 1},
	}
	client := k8sfake.NewSimpleClientset(secret, filer)
	a := &Applier{Client: &kube.Client{Clientset: client}, PollInterval: time.Millisecond, WaitTimeout: 40 * time.Millisecond}
	require.ErrorContains(t, a.waitRegistryRollout(ctx, release), "registry storage reconciliation")
	secret.Annotations[registrys3.ReconciledBy] = release
	_, err := client.CoreV1().Secrets(Namespace).Update(ctx, secret, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.ErrorContains(t, a.waitRegistryRollout(ctx, release), "deployment "+platform.FilerDeployment)
	filer.Status.ObservedGeneration = filer.Generation
	_, err = client.AppsV1().Deployments(platform.Namespace).UpdateStatus(ctx, filer, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, a.waitRegistryRollout(ctx, release))
}
