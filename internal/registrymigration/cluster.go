package registrymigration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/Hinkolas/skali/internal/bundle"
	"github.com/Hinkolas/skali/internal/kube"
	"github.com/Hinkolas/skali/internal/layout"
	"github.com/Hinkolas/skali/internal/platform"
	"github.com/Hinkolas/skali/internal/registrys3"
	"github.com/Hinkolas/skali/internal/registrytoken"
	"github.com/Hinkolas/skali/internal/substrate/seaweed"
)

func (m *migration) sourceClaim(ctx context.Context) (string, error) {
	uid, _, err := m.sourceBinding(ctx)
	return uid, err
}

func (m *migration) sourceBinding(ctx context.Context) (string, *corev1.PersistentVolume, error) {
	core := m.Clientset.CoreV1()
	pvc, err := core.PersistentVolumeClaims(ns).Get(ctx, claimName, metav1.GetOptions{})
	if err != nil {
		return "", nil, err
	}
	if pvc.DeletionTimestamp != nil || pvc.Status.Phase != corev1.ClaimBound || pvc.Spec.VolumeName == "" {
		return "", nil, errors.New("source registry claim is not bound")
	}
	pv, err := core.PersistentVolumes().Get(ctx, pvc.Spec.VolumeName, metav1.GetOptions{})
	if err != nil {
		return "", nil, err
	}
	if pv.DeletionTimestamp != nil || pv.Status.Phase != corev1.VolumeBound || pv.Spec.ClaimRef == nil || pv.Spec.ClaimRef.UID != pvc.UID {
		return "", nil, errors.New("registry volume does not belong to the bound source claim")
	}
	if m.journal.VolumeUID != "" && (string(pv.UID) != m.journal.VolumeUID || pv.Name != m.journal.VolumeName) {
		return "", nil, errors.New("registry source volume was replaced")
	}
	return string(pvc.UID), pv, nil
}

func (m *migration) sourcePod(ctx context.Context, readonly bool) (string, error) {
	pods, err := m.Clientset.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", err
	}
	name := ""
	for _, pod := range pods.Items {
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		for _, v := range pod.Spec.Volumes {
			claim := v.PersistentVolumeClaim
			if claim == nil || claim.ClaimName != claimName {
				continue
			}
			ready := len(pod.Status.ContainerStatuses) == 1 && pod.Status.ContainerStatuses[0].Ready
			pinned := pod.Labels["app.kubernetes.io/name"] == registry && pod.Spec.NodeName == m.local.RegistryNode
			if name != "" || pod.DeletionTimestamp != nil || !pinned || !ready || (readonly && !claim.ReadOnly) {
				return "", fmt.Errorf("unsafe or unexpected consumer of the registry PVC: %s", pod.Name)
			}
			name = pod.Name
		}
	}
	if name == "" {
		return "", errors.New("no registry pod on the source volume")
	}
	return name, nil
}

// A new attempt must not adopt a stray deployment, policy, or secret.
// Only an earlier aborted attempt can have provisioned credentials.
func (m *migration) checkDestination(ctx context.Context) error {
	core := m.Clientset.CoreV1()
	check := func(name string, err error) error {
		if err == nil {
			return fmt.Errorf("unexpected existing migration resource %s", name)
		}
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	_, err := m.Clientset.AppsV1().Deployments(ns).Get(ctx, bundle.RegistryPreview, metav1.GetOptions{})
	if err := check(bundle.RegistryPreview, err); err != nil {
		return err
	}
	_, err = m.Clientset.NetworkingV1().NetworkPolicies(platform.Namespace).Get(ctx, bundle.RegistryPreview, metav1.GetOptions{})
	if err := check(bundle.RegistryPreview, err); err != nil {
		return err
	}
	for _, backend := range []string{layout.RegistryFilesystem, layout.RegistryS3} {
		name := "skali-registry-readonly-" + backend
		_, err := core.ConfigMaps(ns).Get(ctx, name, metav1.GetOptions{})
		if err := check(name, err); err != nil {
			return err
		}
	}
	if m.journal.ID == "" {
		for _, namespace := range []string{platform.Namespace, ns} {
			_, err := core.Secrets(namespace).Get(ctx, registrys3.Secret, metav1.GetOptions{})
			if err := check(namespace+"/"+registrys3.Secret, err); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *migration) destination(ctx context.Context) (bucket, error) {
	secret, err := m.Clientset.CoreV1().Secrets(ns).Get(ctx, registrys3.Secret, metav1.GetOptions{})
	if err != nil {
		return bucket{}, err
	}
	client, err := registrys3.Open(ctx, m.Client, string(secret.Data[registrys3.Access]), string(secret.Data[registrys3.Key]))
	return bucket{client, registrys3.MigrationRoot(m.journal.ID) + "/"}, err
}

func (m *migration) stream(ctx context.Context, consume func(io.Reader) error) error {
	// A retry may open the source twice, once for planning and once
	// for copying. A claim recreated under the same name is a new source.
	uid, err := m.sourceClaim(ctx)
	if err != nil {
		return err
	}
	if uid == "" || uid != m.journal.ClaimUID {
		return errors.New("source claim was replaced before reading the registry")
	}
	pod, err := m.sourcePod(ctx, true)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r, w := io.Pipe()
	defer r.Close()
	go func() {
		err := m.ExecStream(ctx, ns, pod, "registry", []string{"tar", "-C", "/var/lib/registry", "-cf", "-", "."}, kube.ExecStreamOptions{Stdout: w, Stderr: io.Discard})
		w.CloseWithError(err)
	}()
	return consume(r)
}

func (m *migration) copySource(ctx context.Context, dst bucket) (inventory, error) {
	existing, err := dst.list(ctx)
	if err != nil {
		return inventory{}, err
	}
	var plan copyPlan
	if len(existing) > 0 {
		if err := m.report(ctx, "Rechecking copied registry objects and available space. Writes remain paused."); err != nil {
			return inventory{}, err
		}
		err = m.stream(ctx, func(r io.Reader) error {
			var e error
			plan, e = planRetry(ctx, r, dst, existing)
			return e
		})
		if err != nil {
			return inventory{}, err
		}
		if err := m.checkDisks(ctx, (plan.remaining+1023)/1024); err != nil {
			return inventory{}, err
		}
	} else if err := m.checkSourceSpace(ctx); err != nil {
		return inventory{}, err
	}
	if err := m.report(ctx, "Copying registry images to S3. Writes remain paused."); err != nil {
		return inventory{}, err
	}
	var inv inventory
	err = m.stream(ctx, func(r io.Reader) error {
		var e error
		// Count only objects read back and verified, including on a retry.
		// Limit journal writes even when a repository contains many tiny links.
		var last time.Time
		inv, e = copyTree(ctx, r, dst, plan.reuse, func(n int, size int64) error {
			if m.claim == nil || time.Since(last) < 5*time.Second {
				return ctx.Err()
			}
			last = time.Now()
			if n == 1 {
				return m.report(ctx, "Copying registry images to S3. Verified the first object. Writes remain paused.")
			}
			return m.report(ctx, fmt.Sprintf("Copying registry images to S3. Verified %d objects (%.1f MiB). Writes remain paused.", n, float64(size)/(1<<20)))
		})
		return e
	})
	return inv, err
}

func (m *migration) checkStore(ctx context.Context) error {
	sw := seaweed.NewClient(m.Client, platform.Namespace)
	code := seaweed.ReplicationForNodes(m.storageNodes)
	health, err := sw.VolumeHealth(ctx, code)
	if err != nil {
		return err
	}
	if health.UnderReplicated != 0 || health.Unconfigured != 0 {
		return fmt.Errorf("unhealthy object store: %d under-replicated, %d misconfigured volumes", health.UnderReplicated, health.Unconfigured)
	}
	slots, err := sw.Slots(ctx)
	if err != nil {
		return err
	}
	if len(slots.Servers) != m.storageNodes || m.storageNodes == 0 || !sw.FilerAlive(ctx) {
		return errors.New("object storage servers or filer metadata unavailable")
	}
	return nil
}

func (m *migration) checkSourceSpace(ctx context.Context) error {
	size, err := m.ExecInPod(ctx, ns, selector+registry, "registry", []string{"du", "-sk", "/var/lib/registry"})
	if err != nil {
		return err
	}
	usage := strings.Fields(size)
	if len(usage) == 0 {
		return errors.New("source disk usage unavailable")
	}
	kib, err := strconv.ParseInt(usage[0], 10, 64)
	if err != nil {
		return fmt.Errorf("source usage: %w", err)
	}
	return m.checkDisks(ctx, kib)
}

// Allow room for a temporary copy of all remaining bytes on every
// storage disk. Replicas can land on any eligible volume server, including the smallest one.
func checkDiskSpace(node string, free, kib int64) error {
	if kib < 0 || free < 65536 || kib > (free-65536)/2 {
		return fmt.Errorf("insufficient free space on %s: %d KiB available, need %d KiB for %d KiB remaining", node, free, 2*kib+65536, kib)
	}
	return nil
}

func (m *migration) checkDisks(ctx context.Context, kib int64) error {
	pods, err := m.Clientset.CoreV1().Pods(platform.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + seaweed.VolumeApp})
	if err != nil {
		return err
	}
	if len(pods.Items) != m.storageNodes {
		return errors.New("object storage is rolling out, wait and retry")
	}
	for _, p := range pods.Items {
		var buf strings.Builder
		err = m.ExecStream(ctx, platform.Namespace, p.Name, "volume", []string{"df", "-Pk", "/data"}, kube.ExecStreamOptions{Stdout: &buf, Stderr: io.Discard})
		if err != nil {
			return err
		}
		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		fields := strings.Fields(lines[len(lines)-1])
		if len(fields) < 6 {
			return fmt.Errorf("no disk capacity for %s", p.Name)
		}
		free, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil {
			return fmt.Errorf("read capacity on %s: %w", p.Spec.NodeName, err)
		}
		if err := checkDiskSpace(p.Spec.NodeName, free, kib); err != nil {
			return err
		}
	}
	fmt.Fprintf(m.out, "Remaining %d KiB, storage servers %d\n", kib, m.storageNodes)
	return nil
}

func (m *migration) nodeToken(ctx context.Context) func(string) (string, error) {
	return func(repo string) (string, error) {
		addr, err := m.ServiceAddress(ctx, ns, "skalid", 7070)
		if err != nil {
			return "", err
		}
		req, err := http.NewRequestWithContext(ctx, "GET", "http://"+addr+"/token?service="+registrytoken.Service+"&scope="+url.QueryEscape("repository:"+repo+":pull"), nil)
		if err != nil {
			return "", err
		}
		req.SetBasicAuth(registrytoken.NodeUser, m.profile.Production.NodePullSecret)
		resp, err := web.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		var body struct{ Token string }
		if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&body) != nil || body.Token == "" {
			return "", fmt.Errorf("node pull authorization failed: %s", resp.Status)
		}
		return body.Token, nil
	}
}

func (m *migration) previewPolicy(ctx context.Context) error {
	port := intstr.FromInt32(platform.S3Port)
	policy := &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{Name: bundle.RegistryPreview, Namespace: platform.Namespace},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": seaweed.FilerService}},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{
				Ports: []networkingv1.NetworkPolicyPort{{Port: &port}},
				From: []networkingv1.NetworkPolicyPeer{{
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": ns}},
					PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": bundle.RegistryPreview}},
				}},
			}},
		}}
	_, err := m.ApplyAs(ctx, policy, kube.FieldManagerInstaller, true)
	return err
}

func (m *migration) cleanup(ctx context.Context) error {
	del := metav1.DeleteOptions{}
	for _, err := range []error{
		m.Clientset.AppsV1().Deployments(ns).Delete(ctx, bundle.RegistryPreview, del),
		m.Clientset.NetworkingV1().NetworkPolicies(platform.Namespace).Delete(ctx, bundle.RegistryPreview, del),
		m.Clientset.CoreV1().ConfigMaps(ns).Delete(ctx, "skali-registry-readonly-"+layout.RegistryFilesystem, del),
		m.Clientset.CoreV1().ConfigMaps(ns).Delete(ctx, "skali-registry-readonly-"+layout.RegistryS3, del),
	} {
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// Wait for terminating pods too. Deployment status can report a completed
// rollout before an old writer has actually closed its last connection.
func (m *migration) waitPods(ctx context.Context, name string) error {
	return wait.PollUntilContextTimeout(ctx, time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		list, err := m.Clientset.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: selector + name})
		if err != nil {
			return false, err
		}
		for _, p := range list.Items {
			if p.DeletionTimestamp != nil || len(p.Status.ContainerStatuses) != 1 || !p.Status.ContainerStatuses[0].Ready {
				return false, nil
			}
		}
		return len(list.Items) > 0, nil
	})
}
