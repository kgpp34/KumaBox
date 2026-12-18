package catalog

import (
	"bytes"
	"container/list"
	"encoding/json"
	"errors"
	"slices"
	"sync"

	"github.com/kumabox/kumabox/internal/types"
)

// A hit requires the exact bytes returned by the current transaction. This
// preserves deletion fences, name rebinding, cross-process writes and GC.
// Buffered access timestamps are overlaid by Resolve after every lookup.
type metadataCache struct {
	mu      sync.Mutex
	limit   int
	entries map[types.SnapshotID]*list.Element
	order   list.List
}
type cachedSnapshot struct {
	raw   []byte
	value types.Snapshot
}

// EnableMetadataCache sets the capacity during construction, before requests start.
func (s *Store) EnableMetadataCache(limit int) {
	if limit > 0 {
		s.cache = &metadataCache{limit: limit, entries: make(map[types.SnapshotID]*list.Element)}
	}
}

func cloneMetadata(value types.Snapshot) types.Snapshot {
	value.Config.NetworkPolicy = value.Config.NetworkPolicy.Clone()
	value.Config.DataDisks = slices.Clone(value.Config.DataDisks)
	for i, d := range value.Config.DataDisks {
		if d.DirectIO != nil {
			direct := *d.DirectIO
			value.Config.DataDisks[i].DirectIO = &direct
		}
	}
	return value
}

func (c *metadataCache) ready(id types.SnapshotID, raw []byte) (types.Snapshot, error) {
	// Large records still resolve normally without expanding the retained budget.
	if c != nil && len(raw) <= 64<<10 {
		c.mu.Lock()
		if e := c.entries[id]; e != nil {
			old := e.Value.(cachedSnapshot)
			if bytes.Equal(old.raw, raw) {
				c.order.MoveToFront(e)
				c.mu.Unlock()
				return cloneMetadata(old.value), nil
			}
		}
		c.mu.Unlock()
	} else {
		c = nil
	}
	var r recordData
	if err := json.Unmarshal(raw, &r); err != nil {
		return types.Snapshot{}, corrupt(err)
	}
	if r.ID != id.String() {
		return types.Snapshot{}, corrupt(errors.New("snapshot record key differs from ID"))
	}
	value, err := decodeSnapshot(r)
	if err != nil {
		return types.Snapshot{}, corrupt(err)
	}
	if !r.Ready || r.Deleting {
		return types.Snapshot{}, notFound(id.String())
	}
	if c != nil {
		entry := cachedSnapshot{raw: bytes.Clone(raw), value: cloneMetadata(value)}
		c.mu.Lock()
		if old := c.entries[id]; old != nil {
			c.order.Remove(old)
		}
		c.entries[id] = c.order.PushFront(entry)
		if c.order.Len() > c.limit {
			tail := c.order.Back()
			delete(c.entries, tail.Value.(cachedSnapshot).value.ID)
			c.order.Remove(tail)
		}
		c.mu.Unlock()
	}
	return value, nil
}
