package installer

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Hinkolas/skali/internal/bundle"
	"github.com/Hinkolas/skali/internal/installer/host"
	"github.com/Hinkolas/skali/internal/kube"
	"github.com/Hinkolas/skali/internal/layout"
	"github.com/Hinkolas/skali/internal/platform"
	"github.com/Hinkolas/skali/internal/substrate/seaweed"
)

func cnpgCluster(instances, ready int64, phase string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1",
		"kind":       "Cluster",
		"metadata":   map[string]any{"name": "skali-db", "namespace": bundle.Namespace},
		"spec":       map[string]any{"instances": instances},
		"status":     map[string]any{"phase": phase, "readyInstances": ready},
	}}
}

func healthyDeployment(name string) *appsv1.Deployment {
	replicas := int32(1)
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: bundle.Namespace},
		Spec:       appsv1.DeploymentSpec{Replicas: &replicas},
		Status:     appsv1.DeploymentStatus{AvailableReplicas: 1},
	}
}

func diagnoseClient(clientObjects []runtime.Object, dynamicObjects ...runtime.Object) *kube.Client {
	scheme := runtime.NewScheme()
	dynamic := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{
			{Group: "postgresql.cnpg.io", Version: "v1", Resource: "clusters"}:  "ClusterList",
			{Group: "cert-manager.io", Version: "v1", Resource: "certificates"}: "CertificateList",
		}, dynamicObjects...)
	return &kube.Client{
		Clientset: k8sfake.NewSimpleClientset(clientObjects...),
		Dynamic:   dynamic,
	}
}

// diagnoseHost is a managed server whose unit answers active, whose k3s
// matches the pin, and whose registries.yaml is complete.
func diagnoseHost(t *testing.T) *host.Fake {
	t.Helper()
	fake := withRecord(t, withK3s(linuxHost(), "k3s.service", true), layout.RoleServer)
	fake.FS[K3sRegistriesPath] = []byte(k3sRegistriesYAML("pull-secret-value"))
	record, err := LoadRecord(context.Background(), fake)
	require.NoError(t, err)
	record.Versions.Bundle = "test"
	require.NoError(t, SaveRecord(context.Background(), fake, record))
	fake.Writes = nil
	return fake
}

func findCheck(t *testing.T, diagnosis *Diagnosis, name string) Check {
	t.Helper()
	for _, check := range diagnosis.Checks {
		if check.Name == name {
			return check
		}
	}
	t.Fatalf("no check named %q in %+v", name, diagnosis.Checks)
	return Check{}
}

func TestDiagnoseHealthy(t *testing.T) {
	t.Parallel()
	client := diagnoseClient(
		[]runtime.Object{liveProfileNode(), healthyDeployment("skali-registry"), healthyDeployment("skalid")},
		cnpgCluster(1, 1, "Cluster in healthy state"),
	)
	diagnosis, err := Diagnose(context.Background(), diagnoseHost(t), DiagnoseOptions{Client: client})
	require.NoError(t, err)
	require.Zero(t, diagnosis.Fails())
	require.Empty(t, diagnosis.Suggestions)
	require.Equal(t, "active", findCheck(t, diagnosis, "k3s service").Detail)
	require.Equal(t, "reachable", findCheck(t, diagnosis, "kubernetes api").Detail)
	require.Equal(t, "1/1 ready", findCheck(t, diagnosis, "nodes").Detail)
	require.Equal(t, "healthy (single)", findCheck(t, diagnosis, "bootstrap database").Detail)
	require.Equal(t, "healthy", findCheck(t, diagnosis, "skalid").Detail)
}

func TestDiagnoseReadOnly(t *testing.T) {
	t.Parallel()
	clientset := k8sfake.NewSimpleClientset(
		liveProfileNode(), healthyDeployment("skali-registry"), healthyDeployment("skalid"))
	scheme := runtime.NewScheme()
	dynamic := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{
			{Group: "postgresql.cnpg.io", Version: "v1", Resource: "clusters"}:  "ClusterList",
			{Group: "cert-manager.io", Version: "v1", Resource: "certificates"}: "CertificateList",
		}, cnpgCluster(1, 1, "Cluster in healthy state"))
	client := &kube.Client{Clientset: clientset, Dynamic: dynamic}

	_, err := Diagnose(context.Background(), diagnoseHost(t), DiagnoseOptions{Client: client})
	require.NoError(t, err)
	verbs := func(actions []k8stesting.Action) {
		for _, action := range actions {
			verb := action.GetVerb()
			require.Contains(t, []string{"get", "list"}, verb,
				"diagnose must stay read-only, saw verb %q on %s", verb, action.GetResource().Resource)
		}
	}
	verbs(clientset.Actions())
	verbs(dynamic.Actions())
}

func TestDiagnoseHostOnlyWhenUnitDown(t *testing.T) {
	t.Parallel()
	fake := withRecord(t, withK3s(linuxHost(), "k3s.service", false), layout.RoleServer)
	fake.FS[K3sRegistriesPath] = []byte(k3sRegistriesYAML(""))

	diagnosis, err := Diagnose(context.Background(), fake, DiagnoseOptions{})
	require.NoError(t, err)
	require.Equal(t, 2, diagnosis.Fails(), "unit down and credential missing")
	require.Equal(t, SeverityFail, findCheck(t, diagnosis, "k3s service").Severity)
	require.Contains(t, findCheck(t, diagnosis, "registry mirror").Detail, "node pull credential")
	require.Contains(t, diagnosis.Suggestions, "skali cluster repair")
	for _, check := range diagnosis.Checks {
		require.NotEqual(t, "kubernetes api", check.Name,
			"the kubernetes ladder must not run while the unit is down")
	}
}

func TestDiagnoseVersionDriftWarns(t *testing.T) {
	t.Parallel()
	fake := withRecord(t, withK3s(linuxHost(), "k3s.service", true), layout.RoleServer)
	fake.FS[K3sRegistriesPath] = []byte(k3sRegistriesYAML("pull-secret-value"))
	record, err := LoadRecord(context.Background(), fake)
	require.NoError(t, err)
	record.Versions.Bundle = "test"
	require.NoError(t, SaveRecord(context.Background(), fake, record))
	fake.Handlers["k3s"] = func(cmd host.Command) (host.Result, error) {
		return host.Result{Stdout: "k3s version v1.36.2+k3s1 (0000)\n"}, nil
	}
	client := diagnoseClient(
		[]runtime.Object{liveProfileNode(), healthyDeployment("skali-registry"), healthyDeployment("skalid")},
		cnpgCluster(1, 1, "Cluster in healthy state"),
	)
	diagnosis, err := Diagnose(context.Background(), fake, DiagnoseOptions{Client: client})
	require.NoError(t, err)
	require.Zero(t, diagnosis.Fails(), "a version drift warns, never fails")
	require.Equal(t, SeverityWarn, findCheck(t, diagnosis, "k3s version").Severity)
	require.Contains(t, diagnosis.Suggestions, "skali cluster upgrade")
}

func TestDiagnoseBeforeInitializationSkipsMissingBundle(t *testing.T) {
	t.Parallel()
	fake := withRecord(t, withK3s(linuxHost(), "k3s.service", true), layout.RoleServer)
	fake.FS[K3sRegistriesPath] = []byte(k3sRegistriesYAML("pull-secret-value"))
	client := diagnoseClient([]runtime.Object{liveProfileNode()})

	diagnosis, err := Diagnose(context.Background(), fake, DiagnoseOptions{Client: client})
	require.NoError(t, err)
	require.Zero(t, diagnosis.Fails())
	require.Equal(t, "not initialized yet (expected)",
		findCheck(t, diagnosis, "platform bundle").Detail)
	for _, name := range []string{"bootstrap database", "managed registry", "skalid"} {
		for _, check := range diagnosis.Checks {
			require.NotEqual(t, name, check.Name)
		}
	}
	require.Empty(t, diagnosis.Suggestions)
}

func TestDiagnoseSectionSevenScene(t *testing.T) {
	t.Parallel()
	// The transcript scene: database degraded with a pending pod naming a
	// storage problem, skalid crashlooping because of it.
	pendingPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "skali-db-2", Namespace: bundle.Namespace,
			Labels: map[string]string{"cnpg.io/cluster": "skali-db"},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			Conditions: []corev1.PodCondition{{
				Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
				Message: "0/3 nodes available: insufficient storage on db-2",
			}},
		},
	}
	crashPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "skalid-abc", Namespace: bundle.Namespace,
			Labels: map[string]string{"app.kubernetes.io/name": "skalid"},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
					Reason: "CrashLoopBackOff",
				}},
			}},
		},
	}
	brokenSkalid := healthyDeployment("skalid")
	brokenSkalid.Status.AvailableReplicas = 0
	client := diagnoseClient(
		[]runtime.Object{liveProfileNode(), healthyDeployment("skali-registry"), brokenSkalid,
			pendingPod, crashPod},
		cnpgCluster(3, 1, "Waiting for the instances to become active"),
	)

	diagnosis, err := Diagnose(context.Background(), diagnoseHost(t), DiagnoseOptions{Client: client})
	require.NoError(t, err)
	require.Equal(t, 2, diagnosis.Fails())

	database := findCheck(t, diagnosis, "bootstrap database")
	require.Equal(t, SeverityFail, database.Severity)
	require.Equal(t, "1/3 instances ready", database.Detail)
	require.Len(t, database.Sub, 1)
	require.Contains(t, database.Sub[0], "pod skali-system/skali-db-2: Pending")
	require.Contains(t, database.Sub[0], "insufficient storage on db-2")

	skalid := findCheck(t, diagnosis, "skalid")
	require.Equal(t, "CrashLoopBackOff (cannot reach its database)", skalid.Detail)

	require.Contains(t, diagnosis.Suggestions,
		"free or expand storage on the named node, then: skali cluster repair")
}

func TestDiagnoseAgentSkipsKubernetes(t *testing.T) {
	t.Parallel()
	fake := withRecord(t, withK3s(linuxHost(), "k3s-agent.service", true), layout.RoleAgent)
	fake.FS[K3sRegistriesPath] = []byte(k3sRegistriesYAML("pull-secret-value"))
	diagnosis, err := Diagnose(context.Background(), fake, DiagnoseOptions{})
	require.NoError(t, err)
	require.Zero(t, diagnosis.Fails())
	for _, check := range diagnosis.Checks {
		require.NotEqual(t, "kubernetes api", check.Name, "agents have no kube api access by design")
	}
}

// servingCertificate mints a k3s-shaped API certificate covering exactly
// the given addresses.
func servingCertificate(t *testing.T, addresses ...string) []byte {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "kube-apiserver"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"localhost", "kubernetes.default"},
	}
	for _, address := range addresses {
		template.IPAddresses = append(template.IPAddresses, net.ParseIP(address))
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// multiHomedHost is a reconciled server that declared the private address,
// but whose k3s certificate and coordinator socket still only know the
// public one: the exact shape a cluster installed before the declaration
// existed has.
func multiHomedHost(t *testing.T, coordinatorBound string) *host.Fake {
	t.Helper()
	fake := diagnoseHost(t)
	record, err := LoadRecord(context.Background(), fake)
	require.NoError(t, err)
	record.Version = RecordVersionReconciled
	record.Management = ManagementReconciled
	record.Node.ID = "node-1"
	record.Node.SetNetwork(NodeNetwork{
		ClusterIP: "10.0.1.2", PublicIPs: []string{"203.0.113.7"},
	})
	record.Coordinator = &CoordinatorRecord{
		Endpoints: []string{"https://10.0.1.2:6444"}, CAPin: "sha256:test",
	}
	require.NoError(t, SaveRecord(context.Background(), fake, record))
	fake.FS[K3sServingCertPath] = servingCertificate(t, "203.0.113.7")
	fake.FS[HostdBinaryPath] = []byte("hostd")
	// The host services are healthy here; the addresses are the only
	// thing wrong, which is what isolates the two scoped repairs.
	active := map[string]bool{
		"k3s.service": true, HostdAgentUnit: true, HostdCoordinatorUnit: true,
		"iscsid": true,
	}
	fake.Handlers["systemctl"] = func(cmd host.Command) (host.Result, error) {
		if len(cmd.Args) == 2 && active[cmd.Args[1]] {
			return host.Result{Stdout: "active\n"}, nil
		}
		return host.Result{ExitCode: 4, Stdout: "not-found\n"}, nil
	}
	fake.Handlers["ip"] = func(cmd host.Command) (host.Result, error) {
		if len(cmd.Args) > 0 && cmd.Args[0] == "route" {
			return host.Result{Stdout: "1.1.1.1 via 203.0.113.1 dev eth0 src 203.0.113.7 uid 0\n"}, nil
		}
		return host.Result{Stdout: hetznerAddresses}, nil
	}
	fake.Handlers["ss"] = func(host.Command) (host.Result, error) {
		return host.Result{Stdout: "LISTEN 0 4096 " + coordinatorBound + ":6444 0.0.0.0:*\n"}, nil
	}
	fake.Writes = nil
	return fake
}

func TestDiagnoseMultiHomedNodeFindsUnservedEndpointAndCertificate(t *testing.T) {
	t.Parallel()
	client := diagnoseClient(
		[]runtime.Object{liveProfileNode(), healthyDeployment("skali-registry"), healthyDeployment("skalid")},
		cnpgCluster(1, 1, "Cluster in healthy state"),
	)

	diagnosis, err := Diagnose(context.Background(), multiHomedHost(t, "203.0.113.7"),
		DiagnoseOptions{Client: client})

	require.NoError(t, err)
	certificate := findCheck(t, diagnosis, "api certificate")
	require.Equal(t, SeverityFail, certificate.Severity)
	require.Contains(t, certificate.Detail, "does not cover 10.0.1.2")
	endpoint := findCheck(t, diagnosis, "coordinator endpoint")
	require.Equal(t, SeverityFail, endpoint.Severity)
	require.Contains(t, endpoint.Detail, "https://10.0.1.2:6444")
	require.Contains(t, diagnosis.Suggestions, "skali cluster repair")

	// Both failures map onto the two scoped repairs, and neither of them
	// touches the advertised node address.
	actions, refusals := PlanRepairs(diagnosis, RepairDeps{Runner: multiHomedHost(t, "203.0.113.7"),
		Record: diagnosis.Host.Record, HostdBinary: []byte("hostd")})
	require.Empty(t, refusals)
	var ids []string
	for _, action := range actions {
		ids = append(ids, action.ID)
	}
	require.Contains(t, ids, "widen-api-certificate")
	require.Contains(t, ids, "rebind-coordinator")
}

func TestDiagnoseMultiHomedNodeAcceptsBoundEndpoint(t *testing.T) {
	t.Parallel()
	fake := multiHomedHost(t, "10.0.1.2")
	fake.FS[K3sServingCertPath] = servingCertificate(t, "203.0.113.7", "10.0.1.2")
	client := diagnoseClient(
		[]runtime.Object{liveProfileNode(), healthyDeployment("skali-registry"), healthyDeployment("skalid")},
		cnpgCluster(1, 1, "Cluster in healthy state"),
	)

	diagnosis, err := Diagnose(context.Background(), fake, DiagnoseOptions{Client: client})

	require.NoError(t, err)
	require.Equal(t, SeverityOK, findCheck(t, diagnosis, "api certificate").Severity)
	require.Equal(t, SeverityOK, findCheck(t, diagnosis, "coordinator endpoint").Severity)
	require.Equal(t, "cluster address 10.0.1.2, public 203.0.113.7",
		findCheck(t, diagnosis, "node addresses").Detail)
}

// A host that never declared an address, on a machine that has more than
// one, is the shape that silently puts cluster traffic on the public
// interface. It is a warning, not a failure: the cluster works.
func TestDiagnoseUndeclaredAddressOnMultiHomedHost(t *testing.T) {
	t.Parallel()
	fake := multiHomedHost(t, "203.0.113.7")
	record, err := LoadRecord(context.Background(), fake)
	require.NoError(t, err)
	record.Node.IP = ""
	record.Node.PublicIPs = nil
	require.NoError(t, SaveRecord(context.Background(), fake, record))

	diagnosis, err := Diagnose(context.Background(), fake, DiagnoseOptions{
		Client: diagnoseClient([]runtime.Object{liveProfileNode()}),
	})

	require.NoError(t, err)
	addresses := findCheck(t, diagnosis, "node addresses")
	require.Equal(t, SeverityWarn, addresses.Severity)
	require.Contains(t, addresses.Detail, "no cluster address is declared")
	require.Contains(t, addresses.Detail, "10.0.1.2 (enp7s0)")
}

// The shape this whole declaration exists for: a node advertising its
// public address while a private network sits unused.
func TestDiagnoseWarnsOnUnusedPrivateNetwork(t *testing.T) {
	t.Parallel()
	fake := multiHomedHost(t, "203.0.113.7")
	record, err := LoadRecord(context.Background(), fake)
	require.NoError(t, err)
	record.Node.SetNetwork(NodeNetwork{ClusterIP: "203.0.113.7"})
	record.Coordinator.Endpoints = []string{"https://203.0.113.7:6444"}
	require.NoError(t, SaveRecord(context.Background(), fake, record))
	fake.FS[K3sServingCertPath] = servingCertificate(t, "203.0.113.7")

	diagnosis, err := Diagnose(context.Background(), fake, DiagnoseOptions{
		Client: diagnoseClient(
			[]runtime.Object{liveProfileNode(), healthyDeployment("skali-registry"),
				healthyDeployment("skalid")},
			cnpgCluster(1, 1, "Cluster in healthy state")),
	})

	require.NoError(t, err)
	addresses := findCheck(t, diagnosis, "node addresses")
	require.Equal(t, SeverityWarn, addresses.Severity)
	require.Contains(t, addresses.Detail, "the private network 10.0.1.2 (enp7s0) carries no cluster traffic")
	require.Zero(t, diagnosis.Fails(), "an unused private network is advice, not a failure")
}

func TestDiagnoseRegistryWaitingForStorage(t *testing.T) {
	t.Parallel()
	fake := diagnoseHost(t)
	record, err := LoadRecord(t.Context(), fake)
	require.NoError(t, err)
	record.RegistryBackend = layout.RegistryS3
	require.NoError(t, SaveRecord(t.Context(), fake, record))
	client := diagnoseClient(
		[]runtime.Object{liveProfileNode(), healthyDeployment("skalid")},
		cnpgCluster(1, 1, "Cluster in healthy state"),
	)
	proxy := httptest.NewServer(http.NotFoundHandler())
	defer proxy.Close()
	client.Config = &rest.Config{Host: proxy.URL}
	diagnosis, err := Diagnose(t.Context(), fake, DiagnoseOptions{Client: client})
	require.NoError(t, err)
	check := findCheck(t, diagnosis, "registry storage")
	require.Equal(t, SeverityFail, check.Severity)
	require.Contains(t, check.Detail, "waiting for skalid")
	require.Equal(t, SeverityWarn, findCheck(t, diagnosis, "registry pool").Severity)
	require.Equal(t, SeverityWarn, findCheck(t, diagnosis, "registry metadata").Severity)
	require.Equal(t, "healthy", findCheck(t, diagnosis, "skalid").Detail)
}

func TestDiagnoseRegistryHosts(t *testing.T) {
	t.Parallel()
	pod := func(name, node string, ready corev1.ConditionStatus) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: bundle.Namespace, Labels: map[string]string{"app.kubernetes.io/name": "skali-registry"}},
			Spec:       corev1.PodSpec{NodeName: node},
			Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: ready}}},
		}
	}
	dep := healthyDeployment("skali-registry")
	*dep.Spec.Replicas = 2
	dep.Spec.Template.Spec.Volumes = []corev1.Volume{{VolumeSource: corev1.VolumeSource{
		ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "skali-registry-readonly-filesystem"}},
	}}}
	draining := pod("old", "c", corev1.ConditionTrue)
	now := metav1.Now()
	draining.DeletionTimestamp = &now
	preview := pod("preview", "d", corev1.ConditionTrue)
	preview.Labels["app.kubernetes.io/name"] = bundle.RegistryPreview
	client := diagnoseClient([]runtime.Object{draining, preview, pod("starting", "e", corev1.ConditionFalse),
		pod("first", "b", corev1.ConditionTrue), pod("second", "a", corev1.ConditionTrue)})
	var diagnosis Diagnosis
	diagnoseRegistry(t.Context(), client, &diagnosis, func(string) {}, dep, &Record{}, false)
	check := findCheck(t, &diagnosis, "registry storage")
	require.Equal(t, "filesystem", check.Detail)
	require.Equal(t, []string{"migration in progress, writes paused", "2/2 replicas ready on a, b"}, check.Sub)
	require.Len(t, diagnosis.Checks, 1)

	// Before committing the new record, the serving Deployment has
	// already switched to the read-only S3 configuration.
	proxy := httptest.NewServer(http.NotFoundHandler())
	defer proxy.Close()
	client.Config = &rest.Config{Host: proxy.URL}
	dep.Spec.Template.Spec.Volumes[0].ConfigMap.Name = "skali-registry-readonly-s3"
	diagnosis = Diagnosis{}
	diagnoseRegistry(t.Context(), client, &diagnosis, func(string) {}, dep, &Record{}, false)
	check = findCheck(t, &diagnosis, "registry storage")
	require.Contains(t, check.Detail, "internal S3")
	require.Equal(t, SeverityFail, check.Severity, "missing registry credentials")
	require.Contains(t, check.Sub, "migration in progress, writes paused")
}

func TestDiagnoseRegistryPool(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, replication, volumes, servers string
		want                                Severity
		lines                               []string
	}{
		{"healthy", "001", `"n1":[{"Id":1,"Collection":"skali-registry","Size":4096,"DeletedByteCount":1024,"ReplicaPlacement":{"node":1}},{"Id":2,"Collection":"other","Size":10000,"ReplicaPlacement":{"node":1}}],
		 "n2":[{"Id":1,"Collection":"skali-registry","Size":4096,"DeletedByteCount":1024,"ReplicaPlacement":{"node":1}},{"Id":2,"Collection":"other","Size":10000,"ReplicaPlacement":{"node":1}}]`,
			`{"Max":10,"Volumes":2},{"Max":4,"Volumes":2}`, SeverityOK,
			[]string{"3.0KiB live, 4.0KiB before vacuum", "0/2 volumes under-replicated", "10/14 slots free, room for 2 new volumes at 128 MB each"}},
		{"lost server", "001", `"n1":[{"Id":1,"Collection":"skali-registry","Size":4096,"ReplicaPlacement":{"node":1}}]`,
			`{"Max":10,"Volumes":1}`, SeverityWarn, []string{"1/2 volume copies", "1/1 volumes under-replicated", "room for 0 new volumes"}},
		{"pending change", "001", `"n1":[{"Id":1,"Collection":"skali-registry"}]`,
			`{"Max":10,"Volumes":1},{"Max":10}`, SeverityWarn, []string{"1 pending placement change"}},
		{"single", "000", `"n1":[]`, `{"Max":10}`, SeverityWarn, []string{"no volumes reported", "single copy"}},
		{"unavailable", "001", "", "", SeverityWarn, []string{"bucket usage and volume replication unknown", "shared pool capacity unknown"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("unexpected method %s", r.Method)
				}
				switch {
				case strings.HasSuffix(r.URL.Path, "/vol/status") && tc.volumes != "":
					_, _ = w.Write([]byte(`{"Volumes":{"DataCenters":{"dc":{"rack":{` + tc.volumes + `}}}}}`))
				case strings.HasSuffix(r.URL.Path, "/dir/status") && tc.servers != "":
					_, _ = w.Write([]byte(`{"Topology":{"DataCenters":[{"Racks":[{"DataNodes":[` + tc.servers + `]}]}]}}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer proxy.Close()
			objects := seaweed.RenderProduction(seaweed.StoreSpec{Namespace: platform.Namespace, Masters: 1, Managed: true, Replication: tc.replication, VolumeSizeLimitMB: 128})
			for _, obj := range objects {
				if masters, ok := obj.(*appsv1.StatefulSet); ok {
					masters.Status.ReadyReplicas = 1
				}
			}
			client := diagnoseClient(objects)
			client.Config = &rest.Config{Host: proxy.URL}
			check := registryPool(t.Context(), client, seaweed.NewClient(client, platform.Namespace))
			require.Equal(t, tc.want, check.Severity, check)
			for _, line := range tc.lines {
				require.Contains(t, check.Detail+" "+strings.Join(check.Sub, " "), line)
			}
		})
	}
}

func TestDiagnoseRegistryMetadata(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, mode       string
		instances, ready int64
		filerStatus      int
		want             Severity
	}{
		{"single", "single instance", 1, 1, 200, SeverityWarn},
		{"healthy", "asynchronous", 2, 2, 200, SeverityOK},
		{"quorum", "synchronous", 3, 3, 200, SeverityOK},
		{"degraded pool", "asynchronous", 2, 1, 200, SeverityWarn},
		{"missing filer", "asynchronous", 2, 2, 200, SeverityWarn},
		{"filer unavailable", "asynchronous", 2, 2, 503, SeverityWarn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Query().Get("limit") != "1" {
					t.Errorf("unexpected filer request %s %s", r.Method, r.URL)
				}
				w.WriteHeader(tc.filerStatus)
			}))
			defer proxy.Close()
			secret := seaweed.RenderFilerStoreSecret(platform.Namespace, "pg17-shared-2-rw."+platform.Namespace+".svc.cluster.local", 5432, "user", "sensitive", "metadata")
			secret.Data = map[string][]byte{}
			for key, v := range secret.StringData {
				secret.Data[key] = []byte(v)
			}
			pool := cnpgCluster(tc.instances, tc.ready, "Cluster in healthy state")
			if tc.mode == "synchronous" {
				require.NoError(t, unstructured.SetNestedField(pool.Object, int64(1), "spec", "postgresql", "synchronous", "number"))
			}
			require.NoError(t, unstructured.SetNestedStringSlice(pool.Object, []string{"pg-1"}, "status", "instanceNames"))
			require.NoError(t, unstructured.SetNestedField(pool.Object, "pg-1", "status", "currentPrimary"))
			pool.SetNamespace(platform.Namespace)
			pool.SetName("pg17-shared-2")
			filers := healthyDeployment(seaweed.FilerService)
			filers.Namespace = platform.Namespace
			*filers.Spec.Replicas = 2
			filers.Status.ReadyReplicas = 2
			if tc.name == "missing filer" {
				filers.Status.ReadyReplicas = 1
			}
			client := diagnoseClient([]runtime.Object{secret, filers}, pool)
			client.Config = &rest.Config{Host: proxy.URL}
			check := registryMetadata(t.Context(), client, seaweed.NewClient(client, platform.Namespace))
			require.Equal(t, tc.want, check.Severity, check)
			require.Contains(t, check.Sub[0], "PostgreSQL pg17-shared-2")
			require.Contains(t, check.Sub[0], ", "+tc.mode+",")
			require.Contains(t, check.Sub[1], "pg-1 (primary)")
			require.NotContains(t, strings.Join(check.Sub, " "), "sensitive")
		})
	}
}
