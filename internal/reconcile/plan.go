package reconcile

import (
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/Hinkolas/skali/internal/compiler"
	"github.com/Hinkolas/skali/internal/edge"
	"github.com/Hinkolas/skali/internal/kube"
	rendering "github.com/Hinkolas/skali/internal/kubernetes"
	"github.com/Hinkolas/skali/internal/module"
	"github.com/Hinkolas/skali/internal/observe"
)

// OpKind is one primitive cluster operation.
type OpKind string

const (
	OpApply  OpKind = "apply"
	OpDelete OpKind = "delete"
	OpDisown OpKind = "disown"
)

// Op is one planned cluster operation. Ops are ordered: scale-mode
// transitions depend on it (autoscaler before releasing replicas; deleting
// the autoscaler before retaking them).
type Op struct {
	Kind   OpKind
	Object runtime.Object // OpApply
	Ref    kube.ObjectRef // OpDelete, OpDisown
	Force  bool           // OpApply: retake field ownership with explicit values
	Paths  []string       // OpDisown
}

// serviceObjects groups one service's rendered objects by role. The release
// Job is held apart from the appliable set: the environment pass runs it to
// completion before the workload of a new release is applied.
type serviceObjects struct {
	pvcs       []runtime.Object
	releaseJob *batchv1.Job
	deployment *appsv1.Deployment
	autoscaler *autoscalingv2.HorizontalPodAutoscaler
	rest       []runtime.Object // services, ingresses
}

// planServiceOps orders one service's operations around the scale-mode
// contract. The desired mode comes exclusively from the revision (an
// autoscaler is rendered or not); observation only informs the transition
// mechanics, so a stale cache can never flip modes.
//
// Fixed to autoscaled: apply the HPA first, release f:spec.f:replicas from
// skalid's apply entry, then apply the Deployment without replicas; the
// live count persists. Autoscaled to fixed: delete the HPA so its
// controller stops writing, then one forced apply WITH replicas retakes
// ownership through an explicit value, never through the default.
//
// holdReplicas marks a blue-green color waiting for traffic on an autoscaled
// application: the autoscaler still steers the serving color, and this
// Deployment carries the explicit count the kernel sized it with, so
// skalid keeps owning its replicas until the switch hands them over.
func planServiceOps(objs serviceObjects, liveWorkload, liveAutoscaler *observe.Object, holdReplicas bool) []Op {
	ops := make([]Op, 0, 4+len(objs.pvcs)+len(objs.rest))
	for _, pvc := range objs.pvcs {
		ops = append(ops, Op{Kind: OpApply, Object: pvc})
	}
	switch {
	case objs.autoscaler != nil && holdReplicas:
		ops = append(ops, Op{Kind: OpApply, Object: objs.autoscaler})
		if objs.deployment != nil {
			ops = append(ops, Op{Kind: OpApply, Object: objs.deployment})
		}
	case objs.autoscaler != nil:
		ops = append(ops, Op{Kind: OpApply, Object: objs.autoscaler})
		if liveWorkload != nil && kube.OwnsField(liveWorkload.ManagedFields, kube.FieldManagerProject, kube.ReplicasFieldPath) {
			ops = append(ops, Op{Kind: OpDisown, Ref: liveWorkload.Ref, Paths: []string{kube.ReplicasFieldPath}})
		}
		if objs.deployment != nil {
			ops = append(ops, Op{Kind: OpApply, Object: objs.deployment})
		}
	default:
		if liveAutoscaler != nil {
			ops = append(ops, Op{Kind: OpDelete, Ref: liveAutoscaler.Ref})
		}
		if objs.deployment != nil {
			force := liveWorkload != nil &&
				!kube.OwnsField(liveWorkload.ManagedFields, kube.FieldManagerProject, kube.ReplicasFieldPath)
			ops = append(ops, Op{Kind: OpApply, Object: objs.deployment, Force: force})
		}
	}
	ops = append(ops, applyAll(objs.rest)...)
	return ops
}

func applyAll(objects []runtime.Object) []Op {
	ops := make([]Op, 0, len(objects))
	for _, obj := range objects {
		ops = append(ops, Op{Kind: OpApply, Object: obj})
	}
	return ops
}

// prunableKinds are the stateless kinds the reconciler may delete when they
// are owned by the environment and absent from the desired set. Namespaces
// and PersistentVolumeClaims are never pruned: stateful removal requires an
// explicit destructive transition that does not exist yet (see
// docs/limitations.md). Secrets are not observed (the one
// rendered Secret is always desired), so they are not prunable either.
var prunableKinds = map[schema.GroupKind]bool{
	{Group: "apps", Kind: "Deployment"}:                     true,
	{Group: "", Kind: "Service"}:                            true,
	{Group: "autoscaling", Kind: "HorizontalPodAutoscaler"}: true,
	// The edge objects routes render to. The plain Ingress stays listed
	// (and watched) although nothing renders it anymore: environments
	// deployed before the IngressRoute rework still carry one, and its
	// absence from the desired set is what deletes it.
	{Group: "traefik.io", Kind: "IngressRoute"}:     true,
	{Group: "traefik.io", Kind: "Middleware"}:       true,
	{Group: "cert-manager.io", Kind: "Certificate"}: true,
	{Group: "networking.k8s.io", Kind: "Ingress"}:   true,
	// Finished release Jobs of superseded revisions; the current revision's
	// Job is always in the desired set, so a finished release is never
	// pruned into a re-run. A release Job still running is never pruned
	// (see planPrune).
	{Group: "batch", Kind: "Job"}: true,
	// Intercept EndpointSlices: desired exactly while their application is
	// intercepted, pruned as soon as the intercept clears so the Service's
	// restored selector takes over routing again.
	{Group: "discovery.k8s.io", Kind: "EndpointSlice"}: true,
}

// planPrune lists observed objects of the environment that are prunable and
// absent from the desired set, with their UIDs as delete preconditions.
// Callers must skip pruning entirely when the desired set could not be
// built: absence caused by a compiler error never prunes anything.
// protected names Deployments that outlive the desired set on purpose: the
// blue-green color still carrying traffic and every retiring color inside
// its drain window. A release Job outlives it while it runs: when a
// fallback or cancellation drops its revision, a migration killed halfway
// is worse than one left to finish, and its own deadline bounds the wait.
// It is pruned once it reaches a terminal state.
func planPrune(observed []observe.Object, desired []kube.ObjectRef, protected map[retireKey]bool) []kube.ObjectRef {
	type refKey struct {
		group, kind, namespace, name string
	}
	want := make(map[refKey]bool, len(desired))
	for _, ref := range desired {
		want[refKey{ref.GVK.Group, ref.GVK.Kind, ref.Namespace, ref.Name}] = true
	}
	var prune []kube.ObjectRef
	for _, obj := range observed {
		// Platform-scoped objects (database pools, seaweed components) join
		// environment snapshots through the shared-key mechanism but belong
		// to the substrate, never to any environment's desired set. Skipping
		// them here is defense in depth beside the label discipline (they
		// never carry the managed label).
		if obj.Environment == uuid.Nil {
			continue
		}
		gk := schema.GroupKind{Group: obj.Ref.GVK.Group, Kind: obj.Ref.GVK.Kind}
		if !prunableKinds[gk] {
			continue
		}
		if want[refKey{obj.Ref.GVK.Group, obj.Ref.GVK.Kind, obj.Ref.Namespace, obj.Ref.Name}] {
			continue
		}
		if gk.Kind == "Deployment" && protected[retireKey{obj.Ref.Namespace, obj.Ref.Name}] {
			continue
		}
		if obj.Kind == observe.KindReleaseJob && obj.Job != nil && !obj.Job.Succeeded && !obj.Job.Failed {
			continue
		}
		prune = append(prune, obj.Ref)
	}
	sort.Slice(prune, func(i, j int) bool { return prune[i].String() < prune[j].String() })
	return prune
}

// planBatches orders the revision's reconcilable services (applications,
// databases, and buckets) into dependency batches of dotted names. A
// dependency on a service kind the reconciler cannot manage puts the
// dependent service into the waiting map with a reason instead of failing
// the whole plan.
func planBatches(definition compiler.ProjectDefinition) (batches [][]string, waiting map[string]string, err error) {
	services := make([]string, 0,
		len(definition.Applications)+len(definition.Databases)+len(definition.Buckets))
	for key := range definition.Applications {
		services = append(services, "applications."+key)
	}
	for key := range definition.Databases {
		services = append(services, "databases."+key)
	}
	for key := range definition.Buckets {
		services = append(services, "buckets."+key)
	}
	sort.Strings(services)
	included := make(map[string]bool, len(services))
	for _, dotted := range services {
		included[dotted] = true
	}

	waiting = make(map[string]string)
	dependencies := make(map[string][]string, len(services))
	for _, dotted := range services {
		for _, dependency := range definition.Dependencies[dotted] {
			if included[dependency] {
				dependencies[dotted] = append(dependencies[dotted], dependency)
				continue
			}
			waiting[dotted] = "waiting for " + dependency + ": service kind is not reconciled yet"
		}
	}
	ordered, err := module.Order(services, dependencies)
	if err != nil {
		return nil, nil, fmt.Errorf("reconcile: order services: %w", err)
	}
	for i := range ordered {
		sort.Strings(ordered[i])
	}
	return ordered, waiting, nil
}

// splitService separates a dotted service name into its collection and bare
// key.
func splitService(dotted string) (collection, key string) {
	if before, after, ok := strings.Cut(dotted, "."); ok {
		return before, after
	}
	return "", dotted
}

// desiredSet is one revision's rendered desired state.
type desiredSet struct {
	namespace *corev1.Namespace
	secret    *corev1.Secret
	// policy is the environment's ingress isolation; like the namespace it
	// renders from the environment's identity alone and is never pruned.
	policy *networkingv1.NetworkPolicy
	// environment holds rendered objects owned by no single service (the
	// shared redirect Middleware): they apply with the namespace and the
	// values Secret, ahead of every service batch.
	environment []runtime.Object
	services    map[string]serviceObjects
	refs        []kube.ObjectRef // every desired object, for prune planning
	// colors is the desired blue-green color per application key; plans
	// the per-application traffic decision this render was made under.
	colors map[string]string
	plans  map[string]trafficPlan
	// certDomains maps each rendered Certificate name to the domain it
	// asks for (spec.dnsNames[0]): canonical, variables resolved, and known
	// before the object is ever observed. The edge probe keys on it.
	certDomains map[string]string
	// certificates binds each TLS endpoint to the Certificate serving its
	// hostname, as rendered.
	certificates rendering.CertificateBindings
	// bucketRoutes is each routed bucket's resolved hostname, recorded on
	// its claim by the same pass that rendered the edge for it.
	bucketRoutes map[string]BucketRoute
}

// groupObjects splits the flat rendered object list per service key.
func groupObjects(objects []runtime.Object) (map[string]serviceObjects, []kube.ObjectRef, map[string]string, error) {
	services := make(map[string]serviceObjects)
	refs := make([]kube.ObjectRef, 0, len(objects))
	certDomains := map[string]string{}
	for _, obj := range objects {
		accessor, err := meta.Accessor(obj)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("reconcile: object metadata: %w", err)
		}
		if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind() == edge.CertificateGVK {
			if names, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "dnsNames"); len(names) > 0 {
				certDomains[u.GetName()] = names[0]
			}
		}
		refs = append(refs, kube.ObjectRef{
			GVK:       obj.GetObjectKind().GroupVersionKind(),
			Namespace: accessor.GetNamespace(),
			Name:      accessor.GetName(),
		})
		key := accessor.GetLabels()[rendering.LabelService]
		grouped := services[key]
		switch typed := obj.(type) {
		case *appsv1.Deployment:
			grouped.deployment = typed
		case *autoscalingv2.HorizontalPodAutoscaler:
			grouped.autoscaler = typed
		case *batchv1.Job:
			grouped.releaseJob = typed
		case *corev1.PersistentVolumeClaim:
			grouped.pvcs = append(grouped.pvcs, typed)
		default:
			grouped.rest = append(grouped.rest, obj)
		}
		services[key] = grouped
	}
	return services, refs, certDomains, nil
}
