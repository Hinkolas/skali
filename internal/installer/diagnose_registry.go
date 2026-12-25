package installer

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"

	"github.com/Hinkolas/skali/internal/bundle"
	"github.com/Hinkolas/skali/internal/kube"
	"github.com/Hinkolas/skali/internal/layout"
	"github.com/Hinkolas/skali/internal/platform"
	"github.com/Hinkolas/skali/internal/registrys3"
	"github.com/Hinkolas/skali/internal/substrate/seaweed"
	"github.com/Hinkolas/skali/internal/utils"
)

const registrySelector = "app.kubernetes.io/name=skali-registry"

func diagnoseRegistry(ctx context.Context, client *kube.Client, diagnosis *Diagnosis, suggest func(string),
	dep *appsv1.Deployment, record *Record, afterRepair bool) {
	s3 := record != nil && record.RegistryBackend == layout.RegistryS3
	check := Check{Name: "registry storage", Detail: "filesystem"}
	if dep != nil {
		// During cutover the serving Deployment can precede the record.
		// The separate preview Deployment never backs the public Service.
		for _, v := range dep.Spec.Template.Spec.Volumes {
			if v.ConfigMap == nil {
				continue
			}
			if backend, ok := strings.CutPrefix(v.ConfigMap.Name, "skali-registry-readonly-"); ok {
				check.Sub = append(check.Sub, "migration in progress, writes paused")
				s3 = backend == layout.RegistryS3
			}
		}
		// During bootstrap the record may not have been published yet.
		for _, c := range dep.Spec.Template.Spec.Containers {
			for _, source := range c.EnvFrom {
				if source.SecretRef != nil && source.SecretRef.Name == registrys3.Secret {
					s3 = true
				}
			}
		}
		line, ok := registryHosts(ctx, client, ptr.Deref(dep.Spec.Replicas, 1))
		check.Sub = append(check.Sub, line)
		if !ok {
			check.Severity = SeverityWarn
		}
	}
	if !s3 {
		diagnosis.Checks = append(diagnosis.Checks, check)
		return
	}
	check.Detail = "internal S3, authenticated listing succeeded"
	var err error
	if afterRepair {
		applier := bundle.Applier{Client: client, WaitTimeout: time.Minute}
		err = applier.WaitRegistryStorage(ctx)
	} else {
		err = bundle.CheckRegistryStorage(ctx, client)
	}
	if err != nil {
		check.Severity = SeverityFail
		check.Detail = "internal S3: " + err.Error()
		suggest("check skalid logs and object storage health")
	}
	diagnosis.Checks = append(diagnosis.Checks, check)

	// These are independent observations. A failed listing must not suppress
	// the information needed to distinguish capacity and metadata problems.
	sw := seaweed.NewClient(client, platform.Namespace)
	diagnosis.Checks = append(diagnosis.Checks, registryPool(ctx, client, sw), registryMetadata(ctx, client, sw))
}

// Count pods separately from hosts. A rolling update can temporarily run
// two revisions on one host. Terminating pods are already draining.
func registryHosts(ctx context.Context, client *kube.Client, desired int32) (string, bool) {
	pods, err := client.Clientset.CoreV1().Pods(bundle.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: registrySelector,
	})
	if err != nil {
		return "ready registry hosts unknown", false
	}
	var hosts []string
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp == nil && slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
			return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
		}) {
			hosts = append(hosts, pod.Spec.NodeName)
		}
	}
	slices.Sort(hosts)
	line := fmt.Sprintf("%d/%d replicas ready", len(hosts), desired)
	hosts = slices.Compact(hosts)
	if len(hosts) > 0 {
		line += " on " + strings.Join(hosts, ", ")
	}
	return line, len(hosts) >= int(desired) && desired > 0
}

func registryPool(ctx context.Context, client *kube.Client, sw *seaweed.Client) Check {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	check := Check{Name: "registry pool", Severity: SeverityWarn, Detail: "storage configuration unavailable"}
	masters, err := client.Clientset.AppsV1().StatefulSets(platform.Namespace).Get(ctx, seaweed.MasterService, metav1.GetOptions{})
	if err != nil {
		return check
	}
	replication, limit := masterSettings(masters.Spec.Template.Spec.Containers)
	if replication != "000" && replication != "001" {
		return check
	}
	copies := seaweed.ReplicationCopies(replication)
	check.Detail = fmt.Sprintf("replication %s, %d copies per volume", replication, copies)
	if copies == 1 {
		check.Detail = "replication 000, single copy"
	} else {
		check.Severity = SeverityOK
	}
	desired := ptr.Deref(masters.Spec.Replicas, 1)
	check.Sub = append(check.Sub, fmt.Sprintf("%d/%d masters ready", masters.Status.ReadyReplicas, desired))
	if masters.Status.ReadyReplicas < desired {
		check.Severity = SeverityWarn
	}
	stats, health, err := sw.VolumeReport(ctx, replication)
	if err != nil {
		check.Sub = append(check.Sub, "bucket usage and volume replication unknown")
		check.Severity = SeverityWarn
	} else {
		if bucket, ok := stats[registrys3.Bucket]; ok {
			check.Sub = append(check.Sub, fmt.Sprintf("%s bucket, %s live, %s before vacuum, %s, %d/%d volume copies",
				registrys3.Bucket, utils.FormatBytes(bucket.LiveBytes), utils.FormatBytes(bucket.SizeBytes),
				utils.PluralCount(bucket.Volumes, "volume"), bucket.Replicas, bucket.Volumes*copies))
		} else {
			check.Sub = append(check.Sub, registrys3.Bucket+" bucket, no volumes reported")
		}
		if health.Volumes > 0 {
			check.Sub = append(check.Sub, fmt.Sprintf("shared pool, %d/%d volumes under-replicated, %s",
				health.UnderReplicated, health.Volumes, utils.PluralCount(health.Unconfigured, "pending placement change")))
		}
		if health.UnderReplicated > 0 || health.Unconfigured > 0 {
			check.Severity = SeverityWarn
		}
	}
	slots, err := sw.Slots(ctx)
	if err != nil {
		check.Severity = SeverityWarn
		check.Sub = append(check.Sub, "shared pool capacity unknown")
	} else {
		headroom := slots.VolumeHeadroom(copies)
		line := fmt.Sprintf("%s, %d/%d slots free, room for %s", utils.PluralCount(len(slots.Servers), "volume server"),
			slots.Free(), slots.Total(), utils.PluralCount(headroom, "new volume"))
		if seaweed.ValidateVolumeSizeLimitMB(limit) == nil {
			line += fmt.Sprintf(" at %d MB each", limit)
		}
		check.Sub = append(check.Sub, line)
		if headroom == 0 {
			check.Severity = SeverityWarn
		}
	}
	return check
}

func masterSettings(containers []corev1.Container) (replication string, limit int) {
	// The substrate keeps the target when a server disappears. Inferring
	// replication from the surviving nodes would hide a lost copy.
	for _, c := range containers {
		if c.Name != "master" {
			continue
		}
		for _, arg := range c.Args {
			if code, ok := strings.CutPrefix(arg, "-defaultReplication="); ok {
				replication = code
			}
			if size, ok := strings.CutPrefix(arg, "-volumeSizeLimitMB="); ok {
				limit, _ = strconv.Atoi(size)
			}
		}
	}
	return replication, limit
}

func registryMetadata(ctx context.Context, client *kube.Client, sw *seaweed.Client) Check {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	check := Check{Name: "registry metadata", Detail: "filer listing failed", Severity: SeverityWarn}
	if sw.FilerAlive(ctx) {
		check.Detail = "filer listing succeeded"
		check.Severity = SeverityOK
	}
	// One successful request can mask a second gateway that is down.
	filers, err := client.Clientset.AppsV1().Deployments(platform.Namespace).Get(ctx, seaweed.FilerService, metav1.GetOptions{})
	if err != nil {
		check.Detail += ", filer readiness unknown"
		check.Severity = SeverityWarn
	} else {
		desired := ptr.Deref(filers.Spec.Replicas, 1)
		check.Detail += fmt.Sprintf(", %d/%d filers ready", filers.Status.ReadyReplicas, desired)
		if filers.Status.ReadyReplicas < desired || desired == 0 {
			check.Severity = SeverityWarn
		}
	}
	pool := filerDatabase(ctx, client)
	if pool == nil {
		check.Severity = SeverityWarn
		check.Sub = append(check.Sub, "PostgreSQL metadata pool unknown")
		return check
	}
	phase, _, _ := unstructured.NestedString(pool.Object, "status", "phase")
	ready, _, _ := unstructured.NestedInt64(pool.Object, "status", "readyInstances")
	want, _, _ := unstructured.NestedInt64(pool.Object, "spec", "instances")
	// The shared pool can keep its original tier after the bootstrap
	// database grows. Read the actual CNPG spec, not the node count.
	mode := "single instance"
	if want > 1 {
		mode = "asynchronous"
		if n, _, _ := unstructured.NestedInt64(pool.Object, "spec", "postgresql", "synchronous", "number"); n > 0 {
			mode = "synchronous"
		}
	}
	check.Sub = append(check.Sub, fmt.Sprintf("PostgreSQL %s, %d/%d ready, %s, %s", pool.GetName(), ready, want, mode, phase))
	members, _, _ := unstructured.NestedStringSlice(pool.Object, "status", "instanceNames")
	primary, _, _ := unstructured.NestedString(pool.Object, "status", "currentPrimary")
	if len(members) > 0 {
		slices.Sort(members)
		for i, member := range members {
			if member == primary {
				members[i] += " (primary)"
			}
		}
		check.Sub = append(check.Sub, "members "+strings.Join(members, ", "))
	}
	if phase != "Cluster in healthy state" || ready < want || want < 2 {
		check.Severity = SeverityWarn
	}
	return check
}

// Follow the filer's binding instead of guessing which shared pool hosts
// the metadata database. Never include secret contents in the report.
func filerDatabase(ctx context.Context, client *kube.Client) *unstructured.Unstructured {
	secret, err := client.Clientset.CoreV1().Secrets(platform.Namespace).Get(ctx, seaweed.FilerStoreSecret, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	pool, ok := strings.CutSuffix(string(secret.Data["WEED_POSTGRES2_HOSTNAME"]), "-rw."+platform.Namespace+".svc.cluster.local")
	if !ok || pool == "" {
		return nil
	}
	clusters := client.Dynamic.Resource(schema.GroupVersionResource{
		Group: "postgresql.cnpg.io", Version: "v1", Resource: "clusters",
	}).Namespace(platform.Namespace)
	cluster, err := clusters.Get(ctx, pool, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	return cluster
}
