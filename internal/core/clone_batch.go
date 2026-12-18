package core

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/kumabox/kumabox/internal/errdefs"
	"github.com/kumabox/kumabox/internal/timing"
	"github.com/kumabox/kumabox/internal/types"
)

// CloneBatch stages or locks the source once and joins all workers before
// releasing it. Each sandbox owns its admission, reseed and compensation.
// Shared setup errors abort the request. Item errors stay in input order.
func (s *SnapshotService) CloneBatch(ctx context.Context, ref string, b types.CloneBatchOptions) ([]types.CloneResult, error) {
	if s == nil || s.applicationState == nil || s.lifecycle == nil || s.snapshots == nil || s.runtimes == nil || s.reporter == nil || s.now == nil {
		return nil, errors.New("snapshot clone service is not configured")
	}
	if err := validateBatch(ref, b); err != nil {
		return nil, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	options := b.Options
	options.Name = b.Names[0]
	options.SkipReseed = false
	var results []types.CloneResult
	err := s.withClonePlan(ctx, ref, options, func(plan preparedClone) error {
		if options.Pull {
			if err := s.ensureCloneImage(ctx, plan.capture); err != nil {
				return err
			}
			options.Pull = false
		}
		// Per-item progress must not concurrently write to a shared reporter.
		worker := s.WithReporter(nil)
		results = runCloneBatch(ctx, b.Names, b.Parallelism, func(ctx context.Context, name string) (types.Sandbox, error) {
			item := options
			item.Name = name
			t := cloneTimings{started: time.Now(), detailed: s.configuration.Timings}
			if t.detailed {
				ctx = timing.WithTrace(ctx)
			}
			record, err := worker.clonePrepared(ctx, plan, item, &t)
			t.log(ctx, ref, record.ID, err != nil)
			return record, err
		})
		return nil
	})
	return results, err
}

func validateBatch(ref string, b types.CloneBatchOptions) error {
	if len(b.Names) == 0 || len(b.Names) > types.MaxCloneBatch || b.Parallelism < 1 || b.Parallelism > types.MaxCloneParallelism {
		return fmt.Errorf("expected 1..%d names and parallelism 1..%d", types.MaxCloneBatch, types.MaxCloneParallelism)
	}
	if (ref == "") == (b.Options.SourceDirectory == "") || b.Options.Name != "" {
		return errors.New("provide one snapshot source and set names only in Names")
	}
	if err := b.Options.MemoryMode.Validate(); err != nil {
		return err
	}
	seen := make(map[string]bool, len(b.Names))
	for _, name := range b.Names {
		if seen[name] || !types.ValidSandboxName(name) {
			return fmt.Errorf("invalid or repeated sandbox name %q", name)
		}
		seen[name] = true
	}
	return nil
}

func runCloneBatch(ctx context.Context, names []string, parallelism int, clone func(context.Context, string) (types.Sandbox, error)) []types.CloneResult {
	results := make([]types.CloneResult, len(names))
	jobs := make(chan int, len(names))
	for i := range names {
		jobs <- i
	}
	close(jobs)
	var wg sync.WaitGroup
	for range min(len(names), parallelism) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				item := types.CloneResult{Name: names[i]}
				err := ctx.Err()
				if err == nil {
					var box types.Sandbox
					box, err = clone(ctx, item.Name)
					item.ID = box.ID
				}
				if err != nil {
					code, _ := errdefs.CodeOf(err)
					item.Code, item.Error = string(code), err.Error()
				}
				results[i] = item
			}
		}()
	}
	wg.Wait()
	return results
}
