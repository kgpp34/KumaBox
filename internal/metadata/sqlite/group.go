package sqlite

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/kumabox/kumabox/internal/metadata"
)

// While a caller waits for BEGIN IMMEDIATE other callers can join it. Detach
// before running any callback. There is no batching timer or background writer.
type writeGroup struct {
	mu      sync.Mutex
	pending []*groupWrite
}

type groupWrite struct {
	ctx     context.Context
	fn      func(metadata.Writer) error
	claimed atomic.Bool
	done    chan struct{}
	err     error
}

const maxGroup = 16

// UpdateGrouped is for short catalog operations with no external side effects.
// A savepoint isolates each operation. Cancellation before release discards its
// writes. Once released the caller waits for the shared FULL commit decision.
func (s *Store) UpdateGrouped(ctx context.Context, fn func(metadata.Writer) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	g := &s.group
	req := &groupWrite{ctx: ctx, fn: fn, done: make(chan struct{})}
	g.mu.Lock()
	if len(g.pending) >= maxGroup {
		g.mu.Unlock()
		return s.Update(ctx, fn)
	}
	leader := len(g.pending) == 0
	g.pending = append(g.pending, req)
	g.mu.Unlock()
	if !leader {
		select {
		case <-req.done:
		case <-ctx.Done():
			// Never return while a callback can still access its caller's state.
			if req.claimed.CompareAndSwap(false, true) {
				return ctx.Err()
			}
			<-req.done
		}
		return req.err
	}

	var batch []*groupWrite
	detach := func() {
		g.mu.Lock()
		batch, g.pending = g.pending, nil
		g.mu.Unlock()
	}
	// The store's normal retry limit bounds the group even if its first
	// caller cancels. One caller's timeout cannot abort another's commit.
	// If a callback panics the transaction context is canceled by Update.
	// Unblock every peer before unwinding the handler.
	err := errors.New("grouped metadata transaction aborted")
	defer func() {
		if batch == nil {
			detach()
		}
		for _, r := range batch {
			if r.err == nil {
				r.err = err
			}
			close(r.done)
		}
	}()
	err = s.Update(context.WithoutCancel(ctx), func(w metadata.Writer) error {
		detach()
		tx := w.(*transaction)
		for _, r := range batch {
			if !r.claimed.CompareAndSwap(false, true) {
				continue
			}
			if r.err = r.ctx.Err(); r.err != nil {
				continue
			}
			if len(batch) == 1 {
				if r.err = r.fn(tx); r.err == nil {
					r.err = r.ctx.Err()
				}
				return r.err
			}
			if err := tx.applyGrouped(r); err != nil {
				return err
			}
		}
		return nil
	})
	if req.err != nil {
		return req.err
	}
	return err
}

func (t *transaction) applyGrouped(r *groupWrite) error {
	if _, err := t.tx.Exec("SAVEPOINT operation"); err != nil {
		return mapError(err)
	}
	r.err = r.fn(t)
	if r.err == nil {
		r.err = r.ctx.Err()
	}
	if r.err != nil {
		if _, err := t.tx.Exec("ROLLBACK TO operation"); err != nil {
			return errors.Join(r.err, mapError(err))
		}
	}
	_, err := t.tx.Exec("RELEASE operation")
	return mapError(err)
}
