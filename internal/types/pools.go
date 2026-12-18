package types

// PoolStats reports one daemon's counters since startup. HitRate is a
// fraction of eligible lookups. Refill timings cover successful preparations.
type PoolStats struct {
	SnapshotID   SnapshotID `json:"snapshot_id,omitempty"`
	Name         string     `json:"name"`
	Capacity     int        `json:"capacity"`
	Ready        int        `json:"ready"`
	Hits         uint64     `json:"hits"`
	Misses       uint64     `json:"misses"`
	HitRate      float64    `json:"hit_rate"`
	Refills      uint64     `json:"refills"`
	Failures     uint64     `json:"refill_failures"`
	MeanRefillMS float64    `json:"mean_refill_ms"`
	LastRefillMS float64    `json:"last_refill_ms"`
}
