package core

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"sync"

	"github.com/kumabox/kumabox/internal/admission"
	"github.com/kumabox/kumabox/internal/disk"
	filelock "github.com/kumabox/kumabox/internal/lock/flock"
	"github.com/kumabox/kumabox/internal/types"
)

// One configured local snapshot owns a bounded inventory of never-used disk
// sets. Names select a candidate only. A checkout always requires the same
// immutable snapshot ID under the caller's read lease.
type goldenPool struct {
	mu        sync.Mutex
	lifetime  context.Context
	app       *applicationState
	reference string
	capacity  int
	source    types.SnapshotID
	pool      *resourcePool
}

func (a *applicationState) goldenPool() *goldenPool {
	if a.lifecycle == nil {
		return nil
	}
	return a.lifecycle.dependencies.golden
}

func (a *applicationState) startGolden(ctx context.Context) {
	policy := a.configuration.Snapshots
	if policy.GoldenPoolSize == 0 {
		return
	}
	g := &goldenPool{lifetime: ctx, app: a, reference: policy.Golden, capacity: policy.GoldenPoolSize}
	a.lifecycle.dependencies.golden = g
	if capture, err := a.snapshots.Resolve(ctx, g.reference); err == nil {
		g.activate(capture)
	} else if !isNotFound(err) {
		slog.WarnContext(ctx, "resolve golden snapshot", "error", err)
	}
}

// activate runs on startup or under the capture lease on publish and clone.
// A new ID cannot replace an active pool until deletion drains the previous one.
func (g *goldenPool) activate(capture types.Snapshot) *resourcePool {
	if g == nil || (capture.Name != g.reference && capture.ID.String() != g.reference) {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pool != nil {
		if g.source == capture.ID {
			return g.pool
		}
		return nil
	}
	source := capture.ID
	g.source = source
	g.pool = g.app.lifecycle.newPool(g.lifetime, "golden", g.capacity, g.app.configuration.PoolRefillWorkers, func(ctx context.Context, id types.SandboxID) error {
		if err := g.prepare(ctx, source, id); err != nil {
			return errors.Join(err, g.app.disks.Remove(context.WithoutCancel(ctx), id))
		}
		return nil
	}, g.app.disks.Remove)
	return g.pool
}

func (g *goldenPool) prepare(ctx context.Context, source types.SnapshotID, id types.SandboxID) (returnErr error) {
	path, err := g.app.paths.Lock(source)
	if err != nil {
		return err
	}
	lock := filelock.New(path)
	if err := lock.RLock(ctx); err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, lock.Unlock(context.WithoutCancel(ctx))) }()
	current, err := g.app.snapshots.Resolve(ctx, g.reference)
	if err != nil {
		return err
	}
	if current.ID != source {
		return errors.New("golden snapshot binding changed")
	}
	dir, err := g.app.paths.Dir(source)
	if err != nil {
		return err
	}
	lease, err := g.app.lifecycle.admit(ctx, admission.Request{Operation: "preclone golden disks", DiskBytes: max(current.Size, 16<<20)})
	if err != nil {
		return err
	}
	defer lease.Release()
	cloner, ok := g.app.disks.(disk.Cloner)
	if !ok {
		return errors.New("disk backend cannot preclone snapshots")
	}
	if err := cloner.Clone(ctx, id, current.Config.Storage, filepath.Join(dir, "cow.raw")); err != nil {
		return err
	}
	if len(current.Config.DataDisks) == 0 {
		return nil
	}
	data, ok := g.app.disks.(disk.DataStore)
	if !ok {
		return errors.New("disk backend cannot preclone data disks")
	}
	return data.CloneData(ctx, id, current.Config.DataDisks, dir)
}

// stop is called under the snapshot write lease or after all requests drain.
// Canceling a refill interrupts a worker still waiting for its read lease.
func (g *goldenPool) stop(source types.SnapshotID) error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if source != "" && g.source != source {
		return nil
	}
	err := g.pool.close()
	g.pool, g.source = nil, ""
	return err
}

func (g *goldenPool) report() types.PoolStats {
	if g == nil {
		return types.PoolStats{Name: "golden"}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	row := g.pool.report("golden")
	row.Capacity = g.capacity
	row.SnapshotID = g.source
	return row
}
