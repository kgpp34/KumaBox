package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kumabox/kumabox/internal/types"
)

// Model disk identity without formatting the ten-gibibyte guest disk.
type goldenDisks struct {
	fakeDisk
	mu    sync.Mutex
	disks map[types.SandboxID]string
}

func (d *goldenDisks) Clone(_ context.Context, id types.SandboxID, _ int64, src string) error {
	raw, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, exists := d.disks[id]; exists {
		return errors.New("disk was cloned twice")
	}
	d.disks[id] = string(raw)
	return nil
}

func (d *goldenDisks) Check(_ context.Context, id types.SandboxID, _ int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.disks[id]; !ok {
		return errors.New("missing preclone")
	}
	return nil
}

func (d *goldenDisks) Remove(_ context.Context, id types.SandboxID) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.disks, id)
	return nil
}

func waitGolden(t *testing.T, g *goldenPool, source types.SnapshotID) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		row := g.report()
		if row.Ready == 1 && row.SnapshotID == source {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("pool not ready: %+v", g.report())
}

func TestGoldenDiskHandoffDeletionAndNameReuse(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, svc, _ := newTestSnapshotService(t)
	d := &goldenDisks{disks: make(map[types.SandboxID]string)}
	svc.dependencies.disks, s.disks = d, d
	svc.dependencies.newID = types.NewSandboxID
	s.configuration.Snapshots.Golden = "golden"
	s.configuration.Snapshots.GoldenPoolSize = 1
	s.startGolden(ctx)
	g := s.goldenPool()
	t.Cleanup(func() {
		if err := g.stop(""); err != nil {
			t.Error(err)
		}
	})
	old, err := s.Save(ctx, SaveSnapshotRequest{SandboxReference: "box", Name: "golden"})
	if err != nil {
		t.Fatal(err)
	}
	waitGolden(t, g, old.ID)
	dir, err := s.paths.Dir(old.ID)
	if err != nil {
		t.Fatal(err)
	}
	created, err := svc.createFromSnapshot(ctx, CreateSandboxRequest{ImageReference: "demo", Config: old.Config}, cloneDiskOrigin{golden: g.activate(old), cowPath: filepath.Join(dir, "cow.raw"), dataDirectory: dir})
	if err != nil {
		t.Fatal(err)
	}
	waitGolden(t, g, old.ID)
	if row := g.report(); row.Hits != 1 || row.Refills != 2 {
		t.Fatal(row)
	}
	if _, err := s.Remove(ctx, "golden"); err != nil {
		t.Fatal(err)
	}
	if row := g.report(); row.Ready != 0 || row.SnapshotID != "" {
		t.Fatal(row)
	}
	d.mu.Lock()
	preserved := len(d.disks) == 1 && d.disks[created.ID] == "cow"
	d.mu.Unlock()
	if !preserved {
		t.Fatal("deletion removed a claimed disk or left idle disks")
	}
	newer := old
	newer.ID, err = types.NewSnapshotID()
	if err != nil {
		t.Fatal(err)
	}
	newer.Size = 0
	if err := s.snapshots.Reserve(ctx, newer); err != nil {
		t.Fatal(err)
	}
	dir, err = s.paths.Dir(newer.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cow.raw"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.snapshots.Commit(ctx, newer.ID, 3, s.now()); err != nil {
		t.Fatal(err)
	}
	g.activate(newer)
	waitGolden(t, g, newer.ID)
	if g.activate(old) != nil {
		t.Fatal("reused name exposed another snapshot pool")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.disks) != 2 {
		t.Fatal(d.disks)
	}
	for id, value := range d.disks {
		if id != created.ID && value != "new" {
			t.Fatal("stale preclone")
		}
	}
}
