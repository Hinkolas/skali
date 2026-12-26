package substrate

import (
	"context"
	"crypto/rand"
	"net/http"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/require"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Hinkolas/skali/internal/bundle"
	"github.com/Hinkolas/skali/internal/dbstore"
	"github.com/Hinkolas/skali/internal/kube"
	"github.com/Hinkolas/skali/internal/kubetest"
	"github.com/Hinkolas/skali/internal/layout"
	"github.com/Hinkolas/skali/internal/observe"
	"github.com/Hinkolas/skali/internal/registrys3"
	"github.com/Hinkolas/skali/internal/registrytoken"
	"github.com/Hinkolas/skali/internal/store"
	"github.com/Hinkolas/skali/internal/substrate/seaweed"
	"github.com/Hinkolas/skali/internal/testdb"
)

// TestLiveRegistryStorage boots a store without application claims, using
// the production registry manifests against one or two registry hosts on the live fixture.
func TestLiveRegistryStorage(t *testing.T) {
	config := kubetest.Config(t)
	db := dbstore.New(store.NewStore(testdb.New(t)))
	ctx := t.Context()
	client, err := kube.NewFromConfig(config)
	require.NoError(t, err)
	const ns = bundle.Namespace
	core := client.Clientset.CoreV1()
	nodes, err := core.Nodes().List(ctx, metav1.ListOptions{LabelSelector: layout.CapabilityLabel(layout.CapabilityRegistry) + "=true"})
	require.NoError(t, err)
	var hosts []string
	for _, node := range nodes.Items {
		hosts = append(hosts, node.Name)
	}
	slices.Sort(hosts)
	budgets := client.Clientset.PolicyV1().PodDisruptionBudgets(ns)
	_, err = budgets.Get(ctx, "skali-registry", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "unexpected existing registry budget")
	deployments := client.Clientset.AppsV1().Deployments(ns)
	_, err = deployments.Get(ctx, "skali-registry", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "live tests require a disposable cluster without a registry")
	for _, name := range []string{"skali-registry-token", registrys3.Secret} {
		_, err = core.Secrets(ns).Get(ctx, name, metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "unexpected existing registry Secret")
	}
	_, err = core.ConfigMaps(ns).Get(ctx, "skali-registry-config", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "unexpected existing registry config")
	cleanupPlatform(t, client)
	installOperator(t, client)
	ensureNamespaceForTest(t, client, ns)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		foreground := metav1.DeletePropagationForeground
		check := func(err error) {
			if !apierrors.IsNotFound(err) {
				require.NoError(t, err)
			}
		}
		check(deployments.Delete(ctx, "skali-registry", metav1.DeleteOptions{PropagationPolicy: &foreground}))
		check(waitLivePods(ctx, client, ns, "app.kubernetes.io/name=skali-registry"))
		check(budgets.Delete(ctx, "skali-registry", metav1.DeleteOptions{}))
		check(core.ConfigMaps(ns).Delete(ctx, "skali-registry-config", metav1.DeleteOptions{}))
		for _, name := range []string{"skali-registry-token", registrys3.Secret} {
			check(core.Secrets(ns).Delete(ctx, name, metav1.DeleteOptions{}))
		}
	})

	key, cert, err := registrytoken.GenerateSigningKeypair()
	require.NoError(t, err)
	profile := bundle.Profile{
		SkalidImage: "example.org/skalid:v1", RegistryHost: bundle.RegistryInternalHost,
		Production: &bundle.Production{
			RegistryBackend: layout.RegistryS3, RegistryHosts: hosts, RegistryDomain: "registry.example.org", IngressHost: "api.example.org",
			TokenKeyPEM: string(key), TokenCertPEM: string(cert), NodePullSecret: "test", ACMEEmail: "test@example.org",
			Capabilities: layout.Capabilities, DatabaseTier: layout.TierSingle, DatabaseStorage: "1Gi", InstallationRecord: "test",
		},
	}
	objects, err := bundle.Render(profile)
	require.NoError(t, err)
	applier := bundle.Applier{Client: client, PollInterval: time.Second, WaitTimeout: 2 * time.Minute}
	var serving []unstructured.Unstructured
	for _, obj := range objects.Registry {
		switch obj.GetKind() {
		case "Secret", "ConfigMap", "PodDisruptionBudget":
			require.NoError(t, applier.ApplyObjects(ctx, []unstructured.Unstructured{obj}))
		case "Deployment":
			if len(hosts) == 0 {
				// The default single-node fixture has no production labels.
				unstructured.RemoveNestedField(obj.Object, "spec", "template", "spec", "nodeSelector")
			}
			serving = append(serving, obj)
		}
	}
	require.Len(t, serving, 1)
	controller := func() *Controller {
		return New(Deps{DB: db, Cluster: KubeCluster{Client: client}, Observed: observe.NewStore(nil), Seaweed: seaweed.NewClient(client, Namespace)},
			Config{RegistryS3: true, Capabilities: []string{layout.CapabilityObjectStorage}})
	}
	c := controller()
	drive := func(stage string) {
		driveLive(t, stage, 8*time.Minute, func(ctx context.Context) (bool, error) { return objectStorePass(ctx, c, db) })
	}
	drive("cold registry storage")
	claims, err := db.ListLiveBucketClaims(ctx)
	require.NoError(t, err)
	require.Empty(t, claims)
	require.NoError(t, applier.WaitRegistryStorage(ctx))
	// Resume after storage was published but before any registry pod ran.
	c = controller()
	drive("interrupted registry install")
	require.NoError(t, applier.WaitRegistryStorage(ctx))
	require.NoError(t, applier.ApplyObjects(ctx, serving))
	require.NoError(t, applier.WaitDeploymentReady(ctx, ns, "skali-registry"))
	signer, err := registrytoken.LoadSigner(key)
	require.NoError(t, err)
	token, err := signer.Mint(registrytoken.Service, "test", []registrytoken.Access{{Type: "repository", Name: registryRepo, Actions: []string{"pull", "push"}}}, time.Now(), registrytoken.TokenTTL)
	require.NoError(t, err)
	connect := func() registryReplica {
		host := kubetest.PortForward(t, config, ns, "app.kubernetes.io/name=skali-registry", 5000)
		return registryReplica{host: host, token: token, web: &http.Client{Timeout: time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	}
	r := connect()
	img, err := random.Image(8192, 1)
	require.NoError(t, err)
	require.NoError(t, remote.Write(r.repo(t).Tag("boot"), img, remote.WithContext(ctx), remote.WithAuth(authn.FromConfig(authn.AuthConfig{RegistryToken: token}))))
	r.checkImage(t, "boot", img)
	old, err := core.Secrets(ns).Get(ctx, registrys3.Secret, metav1.GetOptions{})
	require.NoError(t, err)
	// Reapplying the same deployment must reuse both secrets.
	c = controller()
	drive("registry restart")
	require.NoError(t, applier.WaitRegistryStorage(ctx))
	require.NoError(t, applier.ApplyObjects(ctx, serving))
	replay, err := core.Secrets(ns).Get(ctx, registrys3.Secret, metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, old.ResourceVersion == replay.ResourceVersion, "published credentials churned")

	require.NoError(t, core.Secrets(Namespace).Delete(ctx, registrys3.Secret, metav1.DeleteOptions{}))
	driveLive(t, "overlapping registry keys", time.Minute, func(ctx context.Context) (bool, error) {
		pending, err := c.ensureRegistryStorage(ctx)
		return pending, err
	})
	checkOld := func() error {
		return registrys3.Check(ctx, client, string(old.Data[registrys3.Access]), string(old.Data[registrys3.Key]))
	}
	require.NoError(t, checkOld())
	c = controller()
	drive("finish registry rotation")
	require.NoError(t, applier.WaitDeploymentReady(ctx, ns, "skali-registry"))
	fresh, err := core.Secrets(ns).Get(ctx, registrys3.Secret, metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, string(old.Data[registrys3.HTTPSecret]) == string(fresh.Data[registrys3.HTTPSecret]))
	require.NotEqual(t, string(old.Data[registrys3.Access]), string(fresh.Data[registrys3.Access]))
	require.Empty(t, fresh.Annotations[registryPreviousKey])
	identities, err := c.deps.Seaweed.Identities(ctx)
	require.NoError(t, err)
	id := identities.Find(registrys3.Bucket)
	require.NotNil(t, id)
	require.Len(t, id.Credentials, 1)
	require.Equal(t, string(fresh.Data[registrys3.Access]), id.Credentials[0].AccessKey)
	require.Eventually(t, func() bool { return checkOld() != nil }, time.Minute, time.Second)
	// Losing the published Secret must not invalidate an upload or create
	// an empty store. The controller can rebuild it from the source.
	require.NoError(t, core.Secrets(ns).Delete(ctx, registrys3.Secret, metav1.DeleteOptions{}))
	drive("recover published registry credentials")
	recovered, err := core.Secrets(ns).Get(ctx, registrys3.Secret, metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, fresh.Data != nil && reflect.DeepEqual(fresh.Data, recovered.Data))
	require.NoError(t, applier.ApplyObjects(ctx, serving))
	require.NoError(t, applier.WaitRegistryStorage(ctx))
	connect().checkImage(t, "boot", img)

	checkRegistryAvailability(t, client, c, profile, applier, r, img, drive)
	connect().checkImage(t, "boot", img)

	// A store that lost its metadata must never be treated as a fresh init.
	require.NoError(t, c.deps.Seaweed.DeleteBucket(ctx, registrys3.Bucket))
	_, err = c.ensureRegistryStorage(ctx)
	require.ErrorContains(t, err, "registry bucket disappeared")
	exists, err := c.deps.Seaweed.BucketExists(ctx, registrys3.Bucket)
	require.NoError(t, err)
	require.False(t, exists)
}

// Exercise the actual Deployment and its budget, including the scale-down
// that follows the departure of the second registry host.
func checkRegistryAvailability(t *testing.T, client *kube.Client, c *Controller, profile bundle.Profile,
	applier bundle.Applier, r registryReplica, img v1.Image, drive func(string)) {
	t.Helper()
	ctx := t.Context()
	const ns = bundle.Namespace
	core := client.Clientset.CoreV1()
	budgets := client.Clientset.PolicyV1().PodDisruptionBudgets(ns)
	hosts := profile.Production.RegistryHosts
	const selector = "app.kubernetes.io/name=skali-registry"
	readyPods := func(want int) []corev1.Pod {
		t.Helper()
		var result []corev1.Pod
		require.Eventually(t, func() bool {
			pods, err := core.Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: selector})
			if err != nil || len(pods.Items) != want {
				return false
			}
			for _, pod := range pods.Items {
				if pod.DeletionTimestamp != nil || len(pod.Status.ContainerStatuses) != 1 || !pod.Status.ContainerStatuses[0].Ready {
					return false
				}
			}
			result = pods.Items
			return true
		}, 2*time.Minute, time.Second)
		return result
	}
	if len(hosts) > 1 {
		// The credential roll above must finish even with exactly two hosts.
		pods := readyPods(2)
		require.NotEqual(t, pods[0].Spec.NodeName, pods[1].Spec.NodeName)
		t.Logf("rotated registry pair on %s and %s", pods[0].Spec.NodeName, pods[1].Spec.NodeName)
		replica := func(pod corev1.Pod) registryReplica {
			host := kubetest.PortForwardPod(t, kubetest.Config(t), client.Clientset, ns, pod.Name, 5000)
			return registryReplica{host: host, token: r.token, web: r.web}
		}
		a, b := replica(pods[0]), replica(pods[1])
		manifest, err := img.Manifest()
		require.NoError(t, err)
		layer := manifest.Layers[0]
		blob := registryPath + "blobs/" + layer.Digest.String()
		_, prefix := a.request(t, "GET", blob, nil, "bytes=0-511", http.StatusPartialContent)

		data := make([]byte, 12<<20)
		_, err = rand.Read(data)
		require.NoError(t, err)
		const offset = 11 << 20
		header, _ := a.request(t, "PATCH", a.beginUpload(t), data[:offset], "", 202)
		require.NotEmpty(t, header.Get("Location"))
		evict := func(pod corev1.Pod) error {
			return core.Pods(ns).EvictV1(ctx, &policyv1.Eviction{ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: ns}})
		}
		require.Eventually(t, func() bool {
			pdb, err := budgets.Get(ctx, "skali-registry", metav1.GetOptions{})
			return err == nil && pdb.Status.ExpectedPods == 2 && pdb.Status.DisruptionsAllowed == 1
		}, time.Minute, time.Second)
		require.NoError(t, evict(pods[0]))
		require.True(t, apierrors.IsTooManyRequests(evict(pods[1])), "budget must protect the surviving pod")
		require.Eventually(t, func() bool {
			_, err := core.Pods(ns).Get(ctx, pods[0].Name, metav1.GetOptions{})
			return apierrors.IsNotFound(err)
		}, time.Minute, time.Second)
		_, suffix := b.request(t, "GET", blob, nil, "bytes=512-", http.StatusPartialContent)
		require.Equal(t, layer.Digest.String(), contentDigest(append(prefix, suffix...)))
		b.finishUpload(t, header.Get("Location"), data[offset:], data)
		b.checkImage(t, "boot", img)
		readyPods(2)

		profile.Production.RegistryHosts = hosts[:1]
		single, err := bundle.Render(profile)
		require.NoError(t, err)
		for _, o := range single.Registry {
			if o.GetKind() == "Deployment" || o.GetKind() == "PodDisruptionBudget" {
				require.NoError(t, applier.ApplyObjects(ctx, []unstructured.Unstructured{o}))
			}
		}
		require.NoError(t, applier.WaitDeploymentReady(ctx, ns, "skali-registry"))
		readyPods(1)
		require.Eventually(t, func() bool {
			pdb, err := budgets.Get(ctx, "skali-registry", metav1.GetOptions{})
			return err == nil && pdb.Status.ExpectedPods == 1 && pdb.Status.DisruptionsAllowed == 1
		}, time.Minute, time.Second)
	}

	// Lose the entire gateway, including any open S3 connections.
	pod := readyPods(1)[0]
	scale := func(replicas int32) {
		t.Helper()
		_, err := client.Clientset.AppsV1().Deployments(Namespace).UpdateScale(ctx, seaweed.AllInOneApp,
			&autoscalingv1.Scale{ObjectMeta: metav1.ObjectMeta{Name: seaweed.AllInOneApp, Namespace: Namespace},
				Spec: autoscalingv1.ScaleSpec{Replicas: replicas}}, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	waitUnready := func() {
		t.Helper()
		require.Eventually(t, func() bool {
			p, err := core.Pods(ns).Get(ctx, pod.Name, metav1.GetOptions{})
			return err == nil && len(p.Status.ContainerStatuses) == 1 && !p.Status.ContainerStatuses[0].Ready
		}, 2*time.Minute, time.Second)
	}
	scale(0)
	waitUnready()
	// The dev gateway owns a single data volume. Let its previous process
	// exit before asking the replacement to open the same files.
	stopped, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	require.NoError(t, waitLivePods(stopped, client, Namespace, "app="+seaweed.AllInOneApp))
	scale(1)
	drive("recover registry gateway")
	readyPods(1)

	// Remove S3 access without stopping Distribution. The same container
	// must leave service and recover after the controller repairs its key.
	require.NoError(t, c.deps.Seaweed.DeleteIdentity(ctx, registrys3.Bucket))
	waitUnready()
	drive("recover registry access")
	after := readyPods(1)[0]
	require.Equal(t, pod.Status.ContainerStatuses[0].ContainerID, after.Status.ContainerStatuses[0].ContainerID)
}

func TestRegistryPreventsStoreRelease(t *testing.T) {
	t.Parallel()
	c := &Controller{cfg: Config{RegistryS3: true}}
	require.ErrorContains(t, c.releaseObjectStore(t.Context(), store.ObjectStore{}), "managed registry")
}
