package poolstats

import (
	"testing"
	"time"
)

func TestSample(t *testing.T) {
	t.Parallel()
	var c Counters
	if s := c.Stats("disk", 2, 0); s.HitRate != 0 || s.MeanRefillMS != 0 {
		t.Fatal(s)
	}
	c.Hits.Add(3)
	c.Misses.Add(1)
	c.Failures.Add(1)
	c.Refilled(time.Now().Add(-time.Millisecond))
	s := c.Stats("disk", 2, 1)
	if s.HitRate != 0.75 || s.Ready != 1 || s.Refills != 1 || s.Failures != 1 || s.LastRefillMS < 1 || s.MeanRefillMS != s.LastRefillMS {
		t.Fatal(s)
	}
}
