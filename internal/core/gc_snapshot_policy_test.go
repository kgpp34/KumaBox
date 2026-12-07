package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kumabox/kumabox/internal/config"
	"github.com/kumabox/kumabox/internal/errdefs"
	"github.com/kumabox/kumabox/internal/metadata"
	"github.com/kumabox/kumabox/internal/snapshot"
	snapshotcatalog "github.com/kumabox/kumabox/internal/snapshot/catalog"
	"github.com/kumabox/kumabox/internal/types"
)

func TestCollectWithPolicyPreviewsThenEvictsReadySnapshot(t *testing.T) {
	configuration := config.Default()
	configuration.Paths = gcTestRoots(t)
	// The production adapter requires a cgroup path; this unique absent parent
	// keeps discovery isolated without creating host resources.
	configuration.VMM.CgroupParent = filepath.Join("/sys/fs/cgroup", "kumabox-test-"+filepath.Base(filepath.Dir(t.TempDir())))
	service, err := OpenMaintenance(t.Context(), configuration)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = service.Close() }()
	digest, err := types.ParseDigest("sha256:" + strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	id := types.SnapshotID("223e4567-e89b-42d3-a456-426614174000")
	created := time.Now().Add(-time.Hour).UTC()
	if err := service.snapshots.Reserve(t.Context(), types.Snapshot{
		ID: id, SandboxID: fixedID, SourceGeneration: 4, ImageDigest: digest,
		VMM:       types.VMMCloudHypervisor,
		Config:    types.SandboxConfig{Name: "box", CPUs: 2, Memory: types.DefaultSandboxMemory, Storage: types.DefaultSandboxStorage},
		CreatedAt: created,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.snapshots.Commit(t.Context(), id, 20, created); err != nil {
		t.Fatal(err)
	}
	directory, err := service.paths.Dir(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	preview, err := service.CollectWithPolicy(t.Context(), SnapshotEvictionPolicy{Enabled: true, DryRun: true})
	if err != nil || len(preview.Actions) != 1 || preview.Actions[0].Action != "would-evict:lru-all" {
		t.Fatalf("preview = %+v, %v", preview, err)
	}
	if _, err := os.Stat(directory); err != nil {
		t.Fatalf("preview deleted snapshot: %v", err)
	}
	collected, err := service.CollectWithPolicy(t.Context(), SnapshotEvictionPolicy{Enabled: true})
	if err != nil || len(collected.Actions) != 1 || collected.Actions[0].Action != "evicted:lru-all" {
		t.Fatalf("eviction = %+v, %v", collected, err)
	}
	if _, err := os.Stat(directory); !os.IsNotExist(err) {
		t.Fatalf("snapshot directory remains: %v", err)
	}
}

func TestPickSnapshotEvictionsCombinesLimits(t *testing.T) {
	now := time.Date(2026, 9, 29, 0, 0, 0, 0, time.UTC)
	records := []types.Snapshot{
		{ID: "123e4567-e89b-42d3-a456-426614174000", LastAccessedAt: now.Add(-72 * time.Hour), Size: 40},
		{ID: "223e4567-e89b-42d3-a456-426614174000", LastAccessedAt: now.Add(-2 * time.Hour), Size: 30},
		{ID: "323e4567-e89b-42d3-a456-426614174000", LastAccessedAt: now.Add(-time.Hour), Size: 50},
	}
	selected := pickSnapshotEvictions(records, nil, SnapshotEvictionPolicy{
		Enabled: true, KeepLast: 1, MaxAge: 24 * time.Hour, MaxSize: 60,
	}, now)
	if len(selected) != 2 || selected[0].reason != "lru-age+lru-keep+lru-size" || selected[1].reason != "lru-keep+lru-size" {
		t.Fatalf("selected snapshots = %+v", selected)
	}
	all := pickSnapshotEvictions(records, nil, SnapshotEvictionPolicy{Enabled: true}, now)
	if len(all) != 3 || all[0].reason != "lru-all" {
		t.Fatalf("unlimited eviction = %+v", all)
	}
	// Pinned oldest snapshot is never evicted, but its bytes still count toward MaxSize.
	pinned := map[types.SnapshotID]bool{records[0].ID: true}
	withPin := pickSnapshotEvictions(records, pinned, SnapshotEvictionPolicy{
		Enabled: true, KeepLast: 1, MaxAge: 24 * time.Hour, MaxSize: 60,
	}, now)
	if len(withPin) != 2 || withPin[0].snapshot.ID != records[1].ID || withPin[1].snapshot.ID != records[2].ID {
		t.Fatalf("pinned MaxSize selection = %+v, want records[1] and records[2] evicted", withPin)
	}
	allWithPin := pickSnapshotEvictions(records, pinned, SnapshotEvictionPolicy{Enabled: true}, now)
	if len(allWithPin) != 2 || allWithPin[0].snapshot.ID != records[1].ID || allWithPin[1].snapshot.ID != records[2].ID {
		t.Fatalf("unlimited eviction with pin = %+v", allWithPin)
	}
}

func TestEvictSnapshotRechecksAccessAndSupportsDryRun(t *testing.T) {
	roots := gcTestRoots(t)
	paths, err := snapshot.NewPaths(roots)
	if err != nil {
		t.Fatal(err)
	}
	if err := paths.Ensure(); err != nil {
		t.Fatal(err)
	}
	store, err := metadata.NewMemory(snapshotcatalog.Collections())
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := snapshotcatalog.NewBuffered(store, 8)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := types.ParseDigest("sha256:" + strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	id := types.SnapshotID("223e4567-e89b-42d3-a456-426614174000")
	created := time.Date(2026, 9, 22, 0, 0, 0, 0, time.UTC)
	if err := catalog.Reserve(t.Context(), types.Snapshot{
		ID: id, SandboxID: fixedID, SourceGeneration: 4, ImageDigest: digest,
		VMM:       types.VMMCloudHypervisor,
		Config:    types.SandboxConfig{Name: "box", CPUs: 2, Memory: types.DefaultSandboxMemory, Storage: types.DefaultSandboxStorage},
		CreatedAt: created,
	}); err != nil {
		t.Fatal(err)
	}
	selected, err := catalog.Commit(t.Context(), id, 20, created)
	if err != nil {
		t.Fatal(err)
	}
	directory, err := paths.Dir(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	service := testMaintenance(paths, store, catalog)
	if acted, busy, err := service.evictSnapshot(t.Context(), selected, true); err != nil || busy || !acted {
		t.Fatalf("dry-run = %t, %t, %v", acted, busy, err)
	}
	if _, err := os.Stat(directory); err != nil {
		t.Fatalf("dry-run deleted snapshot: %v", err)
	}
	updated, err := catalog.Touch(t.Context(), id, created.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if acted, busy, err := service.evictSnapshot(t.Context(), selected, false); err != nil || busy || acted {
		t.Fatalf("stale selection = %t, %t, %v", acted, busy, err)
	}
	if acted, busy, err := service.evictSnapshot(t.Context(), updated, false); err != nil || busy || !acted {
		t.Fatalf("current selection = %t, %t, %v", acted, busy, err)
	}
	if _, found, err := catalog.State(t.Context(), id); err != nil || found {
		t.Fatalf("evicted snapshot record remains: found=%t error=%v", found, err)
	}
}

func TestSnapshotEvictionOrdersByUnflushedAccess(t *testing.T) {
	configuration := config.Default()
	configuration.Paths = gcTestRoots(t)
	configuration.VMM.CgroupParent = filepath.Join("/sys/fs/cgroup", "kumabox-test-access-"+filepath.Base(t.TempDir()))
	app, err := OpenApplication(t.Context(), configuration, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.Close() }()
	now := time.Now().UTC()
	first := applicationSnapshot(t, app, "223e4567-e89b-42d3-a456-426614174000", now.Add(-2*time.Hour))
	second := applicationSnapshot(t, app, "323e4567-e89b-42d3-a456-426614174000", now.Add(-time.Hour))
	for _, record := range []types.Snapshot{first, second} {
		directory, err := app.state.paths.Dir(record.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := app.state.snapshots.Touch(t.Context(), first.ID, now); err != nil {
		t.Fatal(err)
	}
	report, err := app.Maintenance.CollectWithPolicy(t.Context(), SnapshotEvictionPolicy{Enabled: true, KeepLast: 1})
	if err != nil || len(report.Actions) != 1 || report.Actions[0].ID != second.ID.String() {
		t.Fatalf("pending usage did not control LRU: %+v %v", report, err)
	}
	if _, err := app.Snapshots.Inspect(t.Context(), first.ID.String()); err != nil {
		t.Fatalf("recent snapshot was evicted: %v", err)
	}
}

func TestSnapshotPinsSurviveRestartAndBlockRemovalAndEviction(t *testing.T) {
	configuration := config.Default()
	configuration.Paths = gcTestRoots(t)
	configuration.VMM.CgroupParent = filepath.Join("/sys/fs/cgroup", "kumabox-test-pin-"+filepath.Base(t.TempDir()))

	app, err := OpenApplication(t.Context(), configuration, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	golden := applicationSnapshot(t, app, "223e4567-e89b-42d3-a456-426614174000", now.Add(-2*time.Hour))
	ephemeral := applicationSnapshot(t, app, "323e4567-e89b-42d3-a456-426614174000", now.Add(-time.Hour))
	for _, record := range []types.Snapshot{golden, ephemeral} {
		directory, err := app.state.paths.Dir(record.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	pin, err := app.Snapshots.Pin(t.Context(), golden.ID.String(), types.SnapshotPinOptions{
		Holder: "template:python-3.12",
		Reason: "warm pool golden",
	})
	if err != nil || pin.SnapshotID != golden.ID || pin.Holder != "template:python-3.12" {
		t.Fatalf("Pin = %+v, %v", pin, err)
	}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen metadata store to verify durability across daemon restarts.
	reopened, err := OpenApplication(t.Context(), configuration, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()

	pins, err := reopened.Snapshots.ListPins(t.Context(), "")
	if err != nil || len(pins) != 1 || pins[0].SnapshotID != golden.ID || pins[0].Holder != "template:python-3.12" {
		t.Fatalf("ListPins after restart = %+v, %v", pins, err)
	}
	if _, err := reopened.Snapshots.Remove(t.Context(), golden.ID.String()); err == nil {
		t.Fatal("Remove succeeded on pinned golden snapshot")
	} else if code, _ := errdefs.CodeOf(err); code != errdefs.CodeReferenced {
		t.Fatalf("Remove pinned error code = %s (%v), want %s", code, err, errdefs.CodeReferenced)
	}

	// Dry-run and real eviction both skip the pinned golden and reclaim the unpinned one.
	preview, err := reopened.Maintenance.CollectWithPolicy(t.Context(), SnapshotEvictionPolicy{Enabled: true, DryRun: true})
	if err != nil || len(preview.Actions) != 1 || preview.Actions[0].ID != ephemeral.ID.String() {
		t.Fatalf("dry-run with pin = %+v, %v", preview, err)
	}
	report, err := reopened.Maintenance.CollectWithPolicy(t.Context(), SnapshotEvictionPolicy{Enabled: true})
	if err != nil || len(report.Actions) != 1 || report.Actions[0].ID != ephemeral.ID.String() {
		t.Fatalf("eviction with pin = %+v, %v", report, err)
	}
	if _, err := reopened.Snapshots.Inspect(t.Context(), golden.ID.String()); err != nil {
		t.Fatalf("pinned golden was evicted: %v", err)
	}

	// Even if a snapshot is pinned after candidate selection, evictSnapshot re-checks under lock.
	if acted, busy, err := reopened.Maintenance.evictSnapshot(t.Context(), golden, false); err != nil || busy || acted {
		t.Fatalf("evictSnapshot on raced pin = acted:%t busy:%t err:%v", acted, busy, err)
	}

	// Unpinning allows ordinary removal and idempotent repeat unpinning.
	if err := reopened.Snapshots.Unpin(t.Context(), golden.ID.String(), "template:python-3.12"); err != nil {
		t.Fatalf("Unpin: %v", err)
	}
	if _, err := reopened.Snapshots.Remove(t.Context(), golden.ID.String()); err != nil {
		t.Fatalf("Remove after Unpin: %v", err)
	}
	if err := reopened.Snapshots.Unpin(t.Context(), golden.ID.String(), "template:python-3.12"); err != nil {
		t.Fatalf("post-remove idempotent Unpin: %v", err)
	}
}
