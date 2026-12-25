package cnpg

import (
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/Hinkolas/skali/internal/kubernetes"
	"github.com/Hinkolas/skali/internal/layout"
	"github.com/Hinkolas/skali/internal/platform"
)

// HibernationAnnotation is CNPG's declarative hibernation switch. Pools no
// longer hibernate (owner decision 2026-07-31: the dev substrate is always
// on), but the annotation stays rendered as an explicit "off" for one more
// release: server-side apply keeps sole ownership, so an existing
// hibernated dev pool is guaranteed to wake on its next converge. Dropping
// the annotation entirely is the later cleanup.
const HibernationAnnotation = "cnpg.io/hibernation"

var (
	ClusterGVK  = schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"}
	DatabaseGVK = schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Database"}
	ClusterGVR  = schema.GroupVersionResource{Group: "postgresql.cnpg.io", Version: "v1", Resource: "clusters"}
	DatabaseGVR = schema.GroupVersionResource{Group: "postgresql.cnpg.io", Version: "v1", Resource: "databases"}
)

// Role is one managed role on a pool. A login role's password is held by
// a basic-auth Secret in the pool's namespace; a role without a Secret is
// left alone by the operator unless DisablePassword wipes it. InRoles
// makes the role a member (inheriting privileges) of the listed roles: a
// tenant's login roles are members of its owner role after a rotation.
type Role struct {
	Name       string
	SecretName string
	Login      bool
	InRoles    []string
	// DisablePassword sets the role's password to NULL: a tenant's owner
	// role once it no longer logs in.
	DisablePassword bool
	BypassRLS       bool
}

// ClusterSpec is the desired shape of one pool.
type ClusterSpec struct {
	Namespace    string
	Name         string
	Image        string
	Instances    int
	StorageBytes int64
	// Synchronous renders the quorum replication block; the caller sets it
	// only at three or more instances (transactions wait for any one
	// standby).
	Synchronous bool
	// Managed pins the pool to database-capable nodes; local dev renders no
	// selector because its nodes carry no capability labels.
	Managed bool
	Roles   []Role
	// Parameters is the effective postgresql.conf set (pgtune.Effective):
	// budget-derived values with the administrator's overrides on top, in
	// PostgreSQL units. Empty renders no parameters block.
	Parameters map[string]string
	// MemoryRequestBytes becomes the instances' memory request (no limit)
	// so the scheduler accounts for the pool's budget; 0 renders none.
	MemoryRequestBytes int64
}

// RenderCluster renders the CNPG Cluster object for one pool.
func RenderCluster(spec ClusterSpec) *unstructured.Unstructured {
	roles := make([]any, 0, len(spec.Roles))
	for _, role := range spec.Roles {
		// The roles list is atomic, so each entry carries the CRD's
		// default connection limit: an entry without it differs from the
		// one the server keeps, and an unchanged pool would apply again
		// on every pass.
		entry := map[string]any{
			"name":            role.Name,
			"ensure":          "present",
			"login":           role.Login,
			"inherit":         true,
			"connectionLimit": int64(-1),
		}
		if role.SecretName != "" {
			entry["passwordSecret"] = map[string]any{"name": role.SecretName}
		}
		if len(role.InRoles) > 0 {
			members := make([]any, 0, len(role.InRoles))
			for _, name := range role.InRoles {
				members = append(members, name)
			}
			entry["inRoles"] = members
		}
		if role.BypassRLS {
			entry["bypassrls"] = true
		}
		if role.DisablePassword {
			entry["disablePassword"] = true
		}
		roles = append(roles, entry)
	}
	object := map[string]any{
		"apiVersion": ClusterGVK.GroupVersion().String(),
		"kind":       ClusterGVK.Kind,
		"metadata": map[string]any{
			"name":      spec.Name,
			"namespace": spec.Namespace,
			"labels": map[string]any{
				kubernetes.LabelManaged: "true",
				kubernetes.LabelPool:    spec.Name,
			},
			"annotations": map[string]any{
				HibernationAnnotation: "off",
			},
		},
		"spec": map[string]any{
			"instances": int64(spec.Instances),
			"imageName": spec.Image,
			// Databases are skali's own pods: they outrank every
			// application when resources are tight.
			"priorityClassName": layout.PriorityClassCritical,
			"storage": map[string]any{
				"size": resource.NewQuantity(spec.StorageBytes, resource.BinarySI).String(),
			},
		},
	}
	clusterSpec := object["spec"].(map[string]any)
	if len(roles) > 0 {
		clusterSpec["managed"] = map[string]any{"roles": roles}
	}
	if spec.Managed {
		clusterSpec["affinity"] = map[string]any{
			"nodeSelector": map[string]any{
				layout.CapabilityLabel(layout.CapabilityDatabase): layout.CapabilityLabelValue,
			},
		}
	}
	// One postgresql block carries the parameter set, the quorum
	// replication switch, and the ident line admitting the connection
	// check's login over the local socket.
	postgresql := map[string]any{
		"pg_ident": []any{probeIdentMap},
		// Only backup logins use the db_ prefix. Match the database name
		// exactly and reject every other destination before CNPG's default
		// password rule, including while a claim is being removed.
		"pg_hba": []any{
			"hostssl sameuser /^db_ all scram-sha-256",
			"host all /^db_ all reject",
		},
	}
	if len(spec.Parameters) > 0 {
		parameters := make(map[string]any, len(spec.Parameters))
		for key, value := range spec.Parameters {
			parameters[key] = value
		}
		postgresql["parameters"] = parameters
	}
	if spec.Synchronous {
		postgresql["synchronous"] = map[string]any{"method": "any", "number": int64(1)}
	}
	clusterSpec["postgresql"] = postgresql
	if spec.MemoryRequestBytes > 0 {
		clusterSpec["resources"] = map[string]any{
			"requests": map[string]any{
				"memory": resource.NewQuantity(spec.MemoryRequestBytes, resource.BinarySI).String(),
			},
		}
	}
	return &unstructured.Unstructured{Object: object}
}

// DatabaseSpec is the desired shape of one tenant's logical database.
type DatabaseSpec struct {
	Namespace    string
	ObjectName   string
	ClusterName  string
	DatabaseName string
	Owner        string
	Extensions   []string
	// Absent renders teardown intent; CNPG drops the database because the
	// reclaim policy is delete.
	Absent bool
	// Labels carry the claim's identity (environment/service for user
	// claims, the claim label always) for observation and fan-out.
	Labels map[string]string
}

// RenderDatabase renders the CNPG Database object for one tenant.
func RenderDatabase(spec DatabaseSpec) *unstructured.Unstructured {
	ensure := "present"
	if spec.Absent {
		ensure = "absent"
	}
	labels := map[string]any{
		kubernetes.LabelManaged: "true",
		kubernetes.LabelPool:    spec.ClusterName,
	}
	for key, value := range spec.Labels {
		labels[key] = value
	}
	extensions := make([]any, 0, len(spec.Extensions))
	for _, extension := range spec.Extensions {
		extensions = append(extensions, map[string]any{
			"name":   extension,
			"ensure": "present",
		})
	}
	object := map[string]any{
		"apiVersion": DatabaseGVK.GroupVersion().String(),
		"kind":       DatabaseGVK.Kind,
		"metadata": map[string]any{
			"name":      spec.ObjectName,
			"namespace": spec.Namespace,
			"labels":    labels,
		},
		"spec": map[string]any{
			"cluster":               map[string]any{"name": spec.ClusterName},
			"name":                  spec.DatabaseName,
			"owner":                 spec.Owner,
			"ensure":                ensure,
			"databaseReclaimPolicy": "delete",
		},
	}
	if len(extensions) > 0 {
		object["spec"].(map[string]any)["extensions"] = extensions
	}
	return &unstructured.Unstructured{Object: object}
}

// RenderCredentialSecret renders a tenant's basic-auth credential Secret in
// the platform namespace. Deliberately never logged.
func RenderCredentialSecret(namespace, name, poolName, username, password string, labels map[string]string) *corev1.Secret {
	merged := map[string]string{
		kubernetes.LabelManaged: "true",
		kubernetes.LabelPool:    poolName,
	}
	maps.Copy(merged, labels)
	return &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    merged,
		},
		Type: corev1.SecretTypeBasicAuth,
		Data: map[string][]byte{
			corev1.BasicAuthUsernameKey: []byte(username),
			corev1.BasicAuthPasswordKey: []byte(password),
		},
	}
}

// RenderPrimaryNodePortService exposes a pool's primary instance on a fixed
// NodePort for the local platform's loopback port maps (skali dev maps the
// identical number on 127.0.0.1). CNPG's own -rw Service stays the
// in-cluster path; this Service exists only so host processes can reach the
// pool, and it is never rendered on managed clusters. The selector mirrors
// the one CNPG puts on its -rw Service.
// MetricsPort is CNPG's built-in per-instance Prometheus exporter port;
// the vendored operator enables it by default with the stock monitoring
// queries (cnpg_pg_database_size_bytes included).
const MetricsPort = 9187

// MetricsServiceName names a pool's exporter Service.
func MetricsServiceName(poolName string) string { return poolName + "-metrics" }

// RenderMetricsService exposes the primary instance's built-in exporter
// for the storage sampler's ServiceProxyDo scrape. Primary only: database
// sizes are identical on replicas and the selector mirrors the NodePort
// Service precedent.
func RenderMetricsService(namespace, poolName string) *corev1.Service {
	return &corev1.Service{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      MetricsServiceName(poolName),
			Namespace: namespace,
			Labels: map[string]string{
				kubernetes.LabelPool: poolName,
			},
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{
				"cnpg.io/cluster":      poolName,
				"cnpg.io/instanceRole": "primary",
			},
			Ports: []corev1.ServicePort{{
				Name:       "metrics",
				Port:       MetricsPort,
				TargetPort: intstr.FromInt32(MetricsPort),
			}},
		},
	}
}

// OperatorNamespace is where the vendored CNPG operator runs
// (bundle.OperatorNamespaces lists it with the other blessed operators).
// The operator reaches every instance's manager port directly, so pool
// access policies admit the namespace whole.
const OperatorNamespace = "cnpg-system"

// AccessPolicyName names a pool's ingress policy.
func AccessPolicyName(poolName string) string { return poolName + "-access" }

// RenderAccessPolicy closes a pool's instance pods to everything but what
// a pool needs: its own pods (replication, join Jobs, the instance manager)
// and the operator on every port; the platform namespace (the object
// store's filer keeps its metadata here, backup and restore Jobs run here)
// and each namespace holding a claim on the pool on the postgres port;
// skalid's service-proxy sources on the postgres and exporter ports; and on
// a local platform every non-pod source on the postgres port, which is the
// host behind the loopback NodePort. Rules with no peers are not rendered:
// an ingress rule without any admits everyone.
func RenderAccessPolicy(namespace, poolName string, peers platform.AccessPeers) *networkingv1.NetworkPolicy {
	tcp := corev1.ProtocolTCP
	postgres := intstr.FromInt32(5432)
	metrics := intstr.FromInt32(MetricsPort)
	postgresPort := []networkingv1.NetworkPolicyPort{{Port: &postgres, Protocol: &tcp}}
	rules := []networkingv1.NetworkPolicyIngressRule{
		{From: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{LabelCluster: poolName},
		}}}},
		{From: []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{"kubernetes.io/metadata.name": OperatorNamespace},
		}}}},
		{From: []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{"kubernetes.io/metadata.name": namespace},
		}}}, Ports: postgresPort},
	}
	var holders []networkingv1.NetworkPolicyPeer
	for _, id := range peers.EnvironmentIDs() {
		holders = append(holders, networkingv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{kubernetes.LabelEnvironment: id},
		}})
	}
	if len(holders) > 0 {
		rules = append(rules, networkingv1.NetworkPolicyIngressRule{From: holders, Ports: postgresPort})
	}
	var proxies []networkingv1.NetworkPolicyPeer
	for _, cidr := range peers.ProxyCIDRs {
		proxies = append(proxies, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: cidr}})
	}
	if len(proxies) > 0 {
		rules = append(rules, networkingv1.NetworkPolicyIngressRule{From: proxies, Ports: []networkingv1.NetworkPolicyPort{
			{Port: &postgres, Protocol: &tcp},
			{Port: &metrics, Protocol: &tcp},
		}})
	}
	if peers.HostExcept != nil {
		rules = append(rules, networkingv1.NetworkPolicyIngressRule{
			From:  []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0", Except: slices.Clone(peers.HostExcept)}}},
			Ports: postgresPort,
		})
	}
	return &networkingv1.NetworkPolicy{
		TypeMeta: metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      AccessPolicyName(poolName),
			Namespace: namespace,
			Labels:    map[string]string{kubernetes.LabelPool: poolName},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{LabelCluster: poolName}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress:     rules,
		},
	}
}

func RenderPrimaryNodePortService(namespace, poolName string, nodePort int32) *corev1.Service {
	return &corev1.Service{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      poolName + "-external",
			Namespace: namespace,
			Labels: map[string]string{
				kubernetes.LabelPool: poolName,
			},
		},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeNodePort,
			Selector: map[string]string{
				"cnpg.io/cluster":      poolName,
				"cnpg.io/instanceRole": "primary",
			},
			Ports: []corev1.ServicePort{{
				Name:       "postgres",
				Port:       5432,
				TargetPort: intstr.FromInt32(5432),
				NodePort:   nodePort,
			}},
		},
	}
}
