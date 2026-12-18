package core

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	filelock "github.com/kumabox/kumabox/internal/lock/flock"
	"github.com/kumabox/kumabox/internal/types"
)

func TestResourcePoolExclusiveHandoffAndShutdown(t *testing.T) {
	t.Parallel()
	s, _ := newTestSandboxService(t, nil)
	s.dependencies.newID = types.NewSandboxID
	prepared := make(chan types.SandboxID, 4)
	removed := make(map[types.SandboxID]bool)
	p := s.newPool(t.Context(), "test", 2, 1, func(_ context.Context, id types.SandboxID) error {
		prepared <- id
		return nil
	}, func(_ context.Context, id types.SandboxID) error {
		removed[id] = true
		return nil
	})
	t.Cleanup(func() { _ = p.close() })
	var ids []types.SandboxID
	for range 2 {
		select {
		case id := <-prepared:
			ids = append(ids, id)
		case <-time.After(2 * time.Second):
			t.Fatal("refill timed out")
		}
	}
	path, err := s.dependencies.paths.Lock(ids[0])
	if err != nil {
		t.Fatal(err)
	}
	guard := filelock.New(path)
	if ok, err := guard.TryLock(t.Context()); ok || err != nil {
		t.Fatalf("GC can race the pool: %v %v", ok, err)
	}
	slot, ok := p.take()
	if !ok || slot.id != ids[0] {
		t.Fatalf("missing prepared identity %v", slot.id)
	}
	if err := slot.lock.Unlock(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-prepared:
		ids = append(ids, id)
	case <-time.After(2 * time.Second):
		t.Fatal("no refill")
	}
	if err := p.close(); err != nil {
		t.Fatal(err)
	}
	if stats := p.report("test"); stats.Hits != 1 || stats.Refills != 3 || stats.Ready != 0 {
		t.Fatal(stats)
	}
	if len(removed) != 2 || removed[ids[0]] || !removed[ids[1]] || !removed[ids[2]] {
		t.Fatalf("removed %v", removed)
	}
	if _, ok := p.take(); ok {
		t.Fatal("inventory after close")
	}
}

func TestResourcePoolDoesNotBlockOnEmpty(t *testing.T) {
	t.Parallel()
	s, _ := newTestSandboxService(t, nil)
	s.dependencies.newID = types.NewSandboxID
	started := make(chan struct{})
	p := s.newPool(t.Context(), "test", 1, 1, func(ctx context.Context, _ types.SandboxID) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}, func(context.Context, types.SandboxID) error { return errors.New("failed item was published") })
	<-started
	if _, ok := p.take(); ok {
		t.Fatal("pending resource handed out")
	}
	if p.report("test").Misses != 1 {
		t.Fatal("missing miss counter")
	}
	if err := p.close(); err != nil {
		t.Fatal(err)
	}
}

func TestCreateUsesPooledDiskOnlyForDefaultStorage(t *testing.T) {
	t.Parallel()
	for _, size := range []int64{types.DefaultSandboxStorage, 2 * types.DefaultSandboxStorage} {
		s, steps := newTestSandboxService(t, nil)
		item, err := s.lockFreshID(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		s.dependencies.newID = types.NewSandboxID
		p := &resourcePool{ready: make(chan preparedResource, 1), refill: make(chan struct{}, 1)}
		p.ready <- item
		s.dependencies.diskPool = p
		record, err := s.Create(t.Context(), CreateSandboxRequest{ImageReference: "demo", Config: types.SandboxConfig{
			Name: "box", CPUs: 1, Memory: types.DefaultSandboxMemory, Storage: size,
		}})
		if err != nil {
			t.Fatal(err)
		}
		hit := size == types.DefaultSandboxStorage
		if (record.ID == item.id) != hit || slices.Contains(*steps, "check") != hit || slices.Contains(*steps, "disk") == hit {
			t.Fatalf("size=%d id=%s steps=%v", size, record.ID, *steps)
		}
		if err := item.lock.Unlock(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFailedCloneReleasesUnusedScope(t *testing.T) {
	t.Parallel()
	s, steps := newTestSandboxService(t, nil)
	s.dependencies.disks = &fakeCloneDisk{fakeDisk: fakeDisk{steps: steps}}
	item, err := s.lockFreshID(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	s.dependencies.newID = types.NewSandboxID
	var removed types.SandboxID
	p := &resourcePool{
		ready: make(chan preparedResource, 1), refill: make(chan struct{}, 1),
		remove: func(_ context.Context, id types.SandboxID) error { removed = id; return nil },
	}
	p.ready <- item
	s.dependencies.scopePool = p
	failure := errors.New("network failed")
	testNetwork(t, s).addErr = failure
	_, err = s.createFromSnapshot(t.Context(), CreateSandboxRequest{ImageReference: "demo", Config: types.SandboxConfig{
		Name: "box", CPUs: 1, NICs: 1, Memory: types.DefaultSandboxMemory, Storage: types.DefaultSandboxStorage,
	}}, cloneDiskOrigin{cowPath: "/snap/cow.raw", dataDirectory: "/snap"})
	if !errors.Is(err, failure) || removed != item.id {
		t.Fatalf("err=%v removed=%s want=%s", err, removed, item.id)
	}
}

func TestPoolParallelRefillAndDrain(t *testing.T) {
	s, _ := newTestSandboxService(t, nil)
	s.dependencies.newID = types.NewSandboxID
	started := make(chan types.SandboxID, 4)
	release := make(chan struct{})
	removed := make(map[types.SandboxID]bool)
	p := s.newPool(t.Context(), "test", 4, 2, func(ctx context.Context, id types.SandboxID) error {
		started <- id
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			return nil
		}
	}, func(_ context.Context, id types.SandboxID) error { removed[id] = true; return nil })
	defer func() { _ = p.close() }()
	for range 2 {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("workers did not overlap")
		}
	}
	if _, ok := p.take(); ok {
		t.Fatal("published before prepare returned")
	}
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for len(p.ready) != 4 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if err := p.close(); err != nil || len(removed) != 4 || p.report("test").Refills != 4 {
		t.Fatalf("drain: %v, removed %v", err, removed)
	}
}
