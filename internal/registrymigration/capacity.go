package registrymigration

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Hinkolas/skali/internal/installer"
	"github.com/Hinkolas/skali/internal/installer/host"
	"github.com/Hinkolas/skali/internal/kube"
	"github.com/Hinkolas/skali/internal/layout"
	"github.com/Hinkolas/skali/internal/platform"
	"github.com/Hinkolas/skali/internal/substrate/seaweed"
	"github.com/Hinkolas/skali/internal/utils"
)

// CheckCapacity runs from the new CLI even when the installed coordinator
// predates migration checks. It only inspects an existing store and source.
func CheckCapacity(ctx context.Context, r host.Runner, out io.Writer) error {
	client, err := installer.KubeClient(ctx, r)
	if err != nil {
		return err
	}
	record, err := installer.InClusterRecord(ctx, client)
	if err != nil {
		return err
	}
	if record == nil || !record.Reconciled() || record.RegistryBackend == layout.RegistryS3 || record.RegistryNode == "" {
		return errors.New("expected a managed filesystem registry")
	}
	_, live, err := installer.LiveProfile(ctx, client, r, record)
	if err != nil {
		return err
	}
	m := migration{Client: client, local: record, out: out, storageNodes: live.Topology().Capable[layout.CapabilityObjectStorage]}
	if _, err := m.sourceClaim(ctx); err != nil {
		return err
	}
	if _, err := m.sourcePod(ctx, false); err != nil {
		return err
	}
	if err := m.checkStore(ctx); err != nil {
		return err
	}
	return m.checkSourceSpace(ctx)
}

func (m *migration) sourceBytes(ctx context.Context) (int64, error) {
	usage, err := m.ExecInPod(ctx, ns, selector+registry, "registry", []string{"du", "-sk", "/var/lib/registry"})
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(usage)
	if len(fields) == 0 {
		return 0, errors.New("source disk usage unavailable")
	}
	kib, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || kib < 0 || kib > math.MaxInt64/1024 {
		return 0, errors.New("invalid registry source usage")
	}
	return kib * 1024, nil
}

func (m *migration) checkSourceSpace(ctx context.Context) error {
	size, err := m.sourceBytes(ctx)
	if err != nil {
		return err
	}
	return m.checkCapacity(ctx, size)
}

type volumeDisk struct {
	node        string
	total, free int64
}

func readDisk(node, df string) (volumeDisk, error) {
	lines := strings.Split(strings.TrimSpace(df), "\n")
	fields := strings.Fields(lines[len(lines)-1])
	if len(fields) < 6 {
		return volumeDisk{}, fmt.Errorf("no disk capacity for %s", node)
	}
	total, e1 := strconv.ParseInt(fields[1], 10, 64)
	free, e2 := strconv.ParseInt(fields[3], 10, 64)
	if e1 != nil || e2 != nil || total <= 0 || total > math.MaxInt64/1024 || free < 0 || free > total {
		return volumeDisk{}, fmt.Errorf("invalid disk capacity for %s", node)
	}
	return volumeDisk{node: node, total: total * 1024, free: free * 1024}, nil
}

// Calculate in whole new volumes. Existing writable volumes can belong
// to other buckets, so reserve their future growth without counting any
// of their unused space as available to the registry.
func migrationHeadroom(slots seaweed.SlotReport, disks map[string]volumeDisk, writable map[string][]int64, copies int, limit int64) (int64, error) {
	if len(slots.Servers) == 0 || len(slots.Servers) != len(disks) || copies < 1 || copies > len(disks) || limit <= 0 {
		return 0, errors.New("incomplete registry storage topology")
	}
	seen := map[string]bool{}
	var usable seaweed.SlotReport
	for _, s := range slots.Servers {
		disk, ok := disks[s.URL]
		if !ok || disk.node == "" || seen[disk.node] || s.Max < 0 || s.Volumes < 0 {
			return 0, errors.New("SeaweedFS volume servers do not match distinct ready storage nodes")
		}
		seen[disk.node] = true
		// Preserve the managed server's low-disk cutoff plus local slack
		// for metadata. Bound the master's slots with a fresh df sample.
		available := disk.free - disk.total/100*seaweed.MinFreeSpacePercent - (64 << 20)
		if available < 0 {
			return 0, fmt.Errorf("insufficient disk reserve on %s for registry migration", disk.node)
		}
		for _, size := range writable[s.URL] {
			if size < 0 {
				return 0, fmt.Errorf("invalid writable volume size on %s", disk.node)
			}
			available = max(0, available-max(0, limit-size))
		}
		n := min(int64(s.Free()), available/limit)
		usable.Servers = append(usable.Servers, seaweed.ServerSlots{Max: int(n)})
	}
	return int64(usable.VolumeHeadroom(copies)) * limit, nil
}

func (m *migration) checkCapacity(ctx context.Context, remaining int64) error {
	apps := m.Clientset.AppsV1()
	masters, err := apps.StatefulSets(platform.Namespace).Get(ctx, seaweed.MasterService, metav1.GetOptions{})
	if err != nil {
		return err
	}
	replication, mb := seaweed.MasterSettings(masters.Spec.Template.Spec.Containers)
	if replication != seaweed.ReplicationForNodes(m.storageNodes) || seaweed.ValidateVolumeSizeLimitMB(mb) != nil ||
		masters.Status.ObservedGeneration < masters.Generation || masters.Status.CurrentRevision != masters.Status.UpdateRevision ||
		int(masters.Status.ReadyReplicas) != seaweed.MastersForNodes(m.storageNodes) {
		return errors.New("SeaweedFS master configuration or replication is not ready for registry migration")
	}
	sw := seaweed.NewClient(m.Client, platform.Namespace)
	slots, err := sw.Slots(ctx)
	if err != nil {
		return err
	}
	writable, err := sw.WritableVolumeSizes(ctx)
	if err != nil {
		return err
	}
	pods, err := m.Clientset.CoreV1().Pods(platform.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + seaweed.VolumeApp})
	if err != nil {
		return err
	}
	if len(pods.Items) != m.storageNodes || len(slots.Servers) != m.storageNodes {
		return errors.New("object storage is rolling out, wait and retry")
	}
	disks := map[string]volumeDisk{}
	for _, p := range pods.Items {
		if p.DeletionTimestamp != nil || p.Status.PodIP == "" || len(p.Status.ContainerStatuses) != 1 || !p.Status.ContainerStatuses[0].Ready {
			return fmt.Errorf("storage pod %s is not ready", p.Name)
		}
		var buf strings.Builder
		if err := m.ExecStream(ctx, platform.Namespace, p.Name, "volume", []string{"df", "-Pk", "/data"}, kube.ExecStreamOptions{Stdout: &buf, Stderr: io.Discard}); err != nil {
			return err
		}
		disk, err := readDisk(p.Spec.NodeName, buf.String())
		if err != nil {
			return err
		}
		disks[net.JoinHostPort(p.Status.PodIP, strconv.Itoa(seaweed.VolumePort))] = disk
	}
	copies := seaweed.ReplicationCopies(replication)
	room, err := migrationHeadroom(slots, disks, writable, copies, int64(mb)<<20)
	if err != nil {
		return err
	}
	fmt.Fprintf(m.out, "Registry data remaining %s, usable S3 capacity %s across %d servers (%d copies per volume)\n", utils.FormatBytes(remaining), utils.FormatBytes(room), m.storageNodes, copies)
	return requireCapacity(remaining, room)
}

// VolumeHeadroom already accounts for all replicas. Keep a second
// logical copy available for temporary writes and uneven placement.
func requireCapacity(remaining, room int64) error {
	if remaining < 0 || room <= 0 || remaining > room/2 {
		return fmt.Errorf("insufficient S3 capacity for registry migration: %s usable after replication and reserves, need twice the remaining %s and at least one new volume", utils.FormatBytes(room), utils.FormatBytes(remaining))
	}
	return nil
}

// Only count bytes sent to S3. Re-reading a verified object on retry
// must never reduce the budget for files still needing a write.
type capacityGuard struct {
	destination
	remaining, written int64
	last               time.Time
	check              func(context.Context, int64) error
}

func (g *capacityGuard) refresh(ctx context.Context) error {
	if err := g.check(ctx, g.remaining); err != nil {
		return err
	}
	g.written, g.last = 0, time.Now()
	return nil
}

func (g *capacityGuard) put(ctx context.Context, key string, src io.Reader, size int64) error {
	if size > g.remaining {
		g.remaining = size
		if err := g.refresh(ctx); err != nil {
			return err
		}
	}
	return g.destination.put(ctx, key, &guardedReader{ctx, g, src}, size)
}

// Checking at the reader boundary covers a single large multipart layer.
type guardedReader struct {
	ctx   context.Context
	guard *capacityGuard
	src   io.Reader
}

func (r *guardedReader) Read(p []byte) (int, error) {
	const interval = 512 << 20
	g := r.guard
	if g.written >= interval || time.Since(g.last) >= 30*time.Second {
		if err := g.refresh(r.ctx); err != nil {
			return 0, err
		}
	}
	n, err := r.src.Read(p[:min(int64(len(p)), interval-g.written)])
	g.written += int64(n)
	g.remaining -= int64(n)
	return n, err
}
