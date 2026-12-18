// Package poolstats keeps process-local counters without retaining operation history.
package poolstats

import (
	"sync/atomic"
	"time"

	"github.com/kumabox/kumabox/internal/types"
)

// Counters must not be copied once used. Taking a sample never waits for I/O.
type Counters struct {
	Hits, Misses, Failures atomic.Uint64
	refills                atomic.Uint64
	total, last            atomic.Int64
}

// Refilled records a successful background preparation.
func (c *Counters) Refilled(start time.Time) {
	ns := time.Since(start).Nanoseconds()
	c.last.Store(ns)
	c.total.Add(ns)
	c.refills.Add(1)
}

// Stats returns a best-effort sample. Inventory can change during collection.
func (c *Counters) Stats(name string, capacity, ready int) types.PoolStats {
	s := types.PoolStats{Name: name, Capacity: capacity, Ready: ready, Hits: c.Hits.Load(), Misses: c.Misses.Load(), Refills: c.refills.Load(), Failures: c.Failures.Load()}
	if n := s.Hits + s.Misses; n > 0 {
		s.HitRate = float64(s.Hits) / float64(n)
	}
	if s.Refills > 0 {
		s.MeanRefillMS = float64(c.total.Load()) / float64(time.Millisecond) / float64(s.Refills)
		s.LastRefillMS = float64(c.last.Load()) / float64(time.Millisecond)
	}
	return s
}
