package core

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/kumabox/kumabox/internal/admission"
	"github.com/kumabox/kumabox/internal/cgroup"
	"github.com/kumabox/kumabox/internal/config"
	filelock "github.com/kumabox/kumabox/internal/lock/flock"
	"github.com/kumabox/kumabox/internal/poolstats"
	"github.com/kumabox/kumabox/internal/types"
)

// Idle resources have fresh UUIDs. Holding the ordinary operation lock from
// before preparation through Reserve excludes GC without a second ownership
// index. After a crash the locks go away and ordinary orphan GC can reclaim
// the resources. Used disks and charged cgroups never re-enter the pool.
type preparedResource struct {
	id   types.SandboxID
	lock *filelock.Lock
}

type resourcePool struct {
	stats    poolstats.Counters
	ready    chan preparedResource
	refill   chan struct{}
	cancel   context.CancelFunc
	workers  sync.WaitGroup
	remove   func(context.Context, types.SandboxID) error
	once     sync.Once
	closeErr error
}

func (s *SandboxService) startResourcePools(ctx context.Context, c config.Config) error {
	if c.VMM.CgroupPoolSize > 0 {
		scopes, err := cgroup.New(c.VMM.CgroupParent)
		if err != nil {
			return err
		}
		s.dependencies.scopePool = s.newPool(ctx, "scope", c.VMM.CgroupPoolSize, c.PoolRefillWorkers, scopes.Precreate, scopes.Remove)
	}
	if c.Sandbox.DiskPoolSize > 0 {
		s.dependencies.diskPool = s.newPool(ctx, "disk", c.Sandbox.DiskPoolSize, c.PoolRefillWorkers, func(ctx context.Context, id types.SandboxID) error {
			lease, err := s.admit(ctx, admission.Request{Operation: "preformat sandbox disk", DiskBytes: 64 << 20})
			if err != nil {
				return err
			}
			defer lease.Release()
			if err := s.dependencies.disks.Prepare(ctx, id, types.DefaultSandboxStorage); err != nil {
				return errors.Join(err, s.dependencies.disks.Remove(context.WithoutCancel(ctx), id))
			}
			return nil
		}, s.dependencies.disks.Remove)
	}
	return nil
}

func (s *SandboxService) lockFreshID(ctx context.Context) (preparedResource, error) {
	id, err := s.dependencies.newID()
	if err != nil {
		return preparedResource{}, err
	}
	path, err := s.dependencies.paths.Lock(id)
	if err != nil {
		return preparedResource{}, err
	}
	lock := filelock.New(path)
	if err := lock.Lock(ctx); err != nil {
		return preparedResource{}, err
	}
	return preparedResource{id: id, lock: lock}, nil
}

// Each claimed entry releases exactly one refill token. A miss never queues a
// request behind the worker or expands the configured inventory.
func (s *SandboxService) newPool(parent context.Context, kind string, size, workers int, prepare, remove func(context.Context, types.SandboxID) error) *resourcePool {
	ctx, cancel := context.WithCancel(parent)
	p := &resourcePool{ready: make(chan preparedResource, size), refill: make(chan struct{}, size), cancel: cancel, remove: remove}
	for range size {
		p.refill <- struct{}{}
	}
	// Each token corresponds to one vacant slot, including in-flight work.
	for range min(size, max(1, workers)) {
		p.workers.Add(1)
		go func() {
			defer p.workers.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case <-p.refill:
				}
				retry := 5 * time.Second
				for ctx.Err() == nil {
					start := time.Now()
					item, err := s.lockFreshID(ctx)
					if err == nil {
						err = prepare(ctx, item.id)
						if err == nil {
							p.stats.Refilled(start)
							p.ready <- item
							break
						}
						err = errors.Join(err, item.lock.Unlock(context.WithoutCancel(ctx)))
					}
					if ctx.Err() != nil {
						return
					}
					p.stats.Failures.Add(1)
					slog.WarnContext(ctx, "sandbox resource pool refill failed", "pool", kind, "error", err)
					select {
					case <-ctx.Done():
						return
					case <-time.After(retry):
						retry = min(2*retry, 5*time.Minute)
					}
				}
			}
		}()
	}
	return p
}

func (p *resourcePool) take() (preparedResource, bool) {
	if p != nil {
		select {
		case item, ok := <-p.ready:
			if !ok {
				return preparedResource{}, false
			}
			p.stats.Hits.Add(1)
			p.refill <- struct{}{}
			return item, true
		default:
			p.stats.Misses.Add(1)
		}
	}
	return preparedResource{}, false
}

func (p *resourcePool) close() error {
	if p == nil {
		return nil
	}
	p.once.Do(func() {
		p.cancel()
		p.workers.Wait()
		close(p.ready)
		for item := range p.ready {
			ctx := context.Background()
			p.closeErr = errors.Join(p.closeErr, p.remove(ctx, item.id), item.lock.Unlock(ctx))
		}
	})
	return p.closeErr
}

func (p *resourcePool) report(name string) types.PoolStats {
	if p == nil {
		return types.PoolStats{Name: name}
	}
	return p.stats.Stats(name, cap(p.ready), len(p.ready))
}

// Pools collects current host inventory without touching the guest or disk.
func (s *SandboxService) Pools() []types.PoolStats {
	rows := []types.PoolStats{s.dependencies.diskPool.report("disk"), s.dependencies.scopePool.report("cgroup"), s.dependencies.golden.report()}
	for _, provider := range s.dependencies.networks.Providers() {
		if p, ok := provider.(interface{ PoolStats() types.PoolStats }); ok {
			rows = append(rows, p.PoolStats())
		}
	}
	return rows
}
