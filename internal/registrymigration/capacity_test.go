package registrymigration

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Hinkolas/skali/internal/substrate/seaweed"
)

func TestMigrationCapacitySixHosts(t *testing.T) {
	// Uneven free space and existing writable volumes on a 256 MiB pool.
	// No individual disk can accommodate two copies of a 16.2 GiB source.
	const mib = 1 << 20
	const limit = 256 * mib
	var slots seaweed.SlotReport
	disks := map[string]volumeDisk{}
	writable := map[string][]int64{}
	for i, host := range []struct {
		total, free, growth int64
		slots               int
	}{
		{76560, 16356, 0, 61}, {76560, 20423, 2045, 71}, {38105, 19467, 1801, 97},
		{76560, 22642, 2706, 77}, {38105, 18609, 1667, 66}, {76560, 24954, 511, 95},
	} {
		name := fmt.Sprintf("server-%d", i)
		slots.Servers = append(slots.Servers, seaweed.ServerSlots{URL: name, Max: host.slots})
		disks[name] = volumeDisk{name, host.total * mib, host.free * mib}
		for left := host.growth * mib; left > 0; left -= limit {
			writable[name] = append(writable[name], max(0, limit-left))
		}
	}
	room, err := migrationHeadroom(slots, disks, writable, 2, limit)
	require.NoError(t, err)
	require.EqualValues(t, 145*limit, room)
	require.NoError(t, requireCapacity(16589*mib, room))
	require.ErrorContains(t, requireCapacity(19<<30, room), "insufficient S3 capacity")
}

func TestMigrationCapacityPlacement(t *testing.T) {
	const limit = 256 << 20
	a := seaweed.ServerSlots{URL: "a", Max: 40, Volumes: 1}
	b := seaweed.ServerSlots{URL: "b", Max: 8, Volumes: 6}
	disk := volumeDisk{"first", 20 << 30, 14 << 30}
	disks := map[string]volumeDisk{"a": disk}
	slots := seaweed.SlotReport{Servers: []seaweed.ServerSlots{a}}
	room, err := migrationHeadroom(slots, disks, nil, 1, limit)
	require.NoError(t, err)
	require.EqualValues(t, 39*limit, room)
	require.NoError(t, requireCapacity(room/2, room))
	require.Error(t, requireCapacity(room/2+1, room))
	require.Error(t, requireCapacity(0, 0))
	require.Error(t, requireCapacity(-1, room))
	slots.Servers = append(slots.Servers, b)
	_, err = migrationHeadroom(slots, disks, nil, 2, limit)
	require.Error(t, err, "missing server")
	disks["b"] = disk
	_, err = migrationHeadroom(slots, disks, nil, 2, limit)
	require.Error(t, err, "two servers on the same host")
	disks["b"] = volumeDisk{"second", 20 << 30, 14 << 30}
	room, err = migrationHeadroom(slots, disks, nil, 2, limit)
	require.NoError(t, err)
	require.EqualValues(t, 2*limit, room, "a replica cannot use another slot on the same host")
	disks["b"] = volumeDisk{"second", 20 << 30, 2 << 30}
	_, err = migrationHeadroom(slots, disks, nil, 2, limit)
	require.ErrorContains(t, err, "reserve on second")
	disks["b"] = volumeDisk{"second", 20 << 30, (2 << 30) + (64 << 20) + 2*limit}
	room, err = migrationHeadroom(slots, disks, map[string][]int64{"b": {limit / 2, limit * 2}}, 2, limit)
	require.NoError(t, err)
	require.EqualValues(t, limit, room, "round down after reserving writable growth")
	slots.Servers[1].Max = b.Volumes
	room, err = migrationHeadroom(slots, disks, nil, 2, limit)
	require.NoError(t, err)
	require.Zero(t, room)
}

func TestReadMigrationDisk(t *testing.T) {
	d, err := readDisk("one", "Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/vda 123456 100000 23000 82% /data\n")
	require.NoError(t, err)
	require.Equal(t, volumeDisk{"one", 123456 * 1024, 23000 * 1024}, d)
	for _, line := range []string{"", "/dev/vda bad 123 12 0% /data", "/dev/vda 500 100 -10 0% /data", "/dev/vda 500 100 501 0% /data", "disk 9223372036854775807 1 1 0% /data"} {
		_, err := readDisk("one", line)
		require.ErrorContains(t, err, "one")
	}
}

func TestCapacityGuardInterruptsWithinLayer(t *testing.T) {
	ctx := t.Context()
	dst := &memoryBucket{data: map[string][]byte{}}
	lost := errors.New("lost capacity")
	var checks []int64
	guard := capacityGuard{destination: dst, remaining: 100, check: func(_ context.Context, n int64) error {
		checks = append(checks, n)
		if n < 100 {
			return lost
		}
		return nil
	}}
	require.NoError(t, guard.refresh(ctx))
	guard.written = (512 << 20) - 2
	require.ErrorIs(t, guard.put(ctx, "layer", strings.NewReader("abcd"), 4), lost)
	require.Empty(t, dst.data)
	require.Equal(t, []int64{100, 98}, checks)
	guard.written = 0
	guard.last = time.Now().Add(-time.Minute)
	require.ErrorIs(t, guard.put(ctx, "layer", strings.NewReader("abcd"), 4), lost)
	require.Equal(t, []int64{100, 98, 98}, checks)
	require.Empty(t, dst.data)
}

func TestCapacityGuardDoesNotCreditReusedFiles(t *testing.T) {
	ctx := t.Context()
	dst := &memoryBucket{data: map[string][]byte{tree + "old": []byte("verified")}}
	files := map[string]string{tree + "old": "verified", tree + "new": "abc"}
	guard := capacityGuard{destination: dst, remaining: 3, check: func(_ context.Context, n int64) error {
		return requireCapacity(n, 6)
	}}
	require.NoError(t, guard.refresh(ctx))
	_, err := copyTree(ctx, archive(t, files), &guard, map[string]int64{tree + "old": 8}, nil)
	require.NoError(t, err)
	require.EqualValues(t, 3, guard.written)
	require.Zero(t, guard.remaining)
	require.ErrorContains(t, guard.put(ctx, "oversize", strings.NewReader("abcd"), 4), "insufficient")
}
