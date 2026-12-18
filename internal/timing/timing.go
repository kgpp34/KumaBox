// Package timing collects opt-in, request-local phase measurements.
package timing

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"
)

type (
	key   struct{}
	trace struct {
		mu     sync.Mutex
		fields []slog.Attr
	}
)

// WithTrace shares one trace across the concurrent disk and network workers.
func WithTrace(ctx context.Context) context.Context {
	return context.WithValue(ctx, key{}, &trace{})
}

// Begin returns a completion callback. Durations may overlap and are not additive.
func Begin(ctx context.Context, name string) func() {
	t, _ := ctx.Value(key{}).(*trace)
	if t == nil {
		return func() {}
	}
	start := time.Now()
	return func() { t.add(slog.Duration(name, time.Since(start))) }
}

// Label records the selected path, including fallbacks and pool hits.
func Label(ctx context.Context, name, value string) {
	if t, ok := ctx.Value(key{}).(*trace); ok {
		t.add(slog.String(name, value))
	}
}

func (t *trace) add(a slog.Attr) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.fields = append(t.fields, a)
}

// Phases snapshots the trace for one structured log record.
func Phases(ctx context.Context) slog.Attr {
	t, _ := ctx.Value(key{}).(*trace)
	if t == nil {
		return slog.Group("phases")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return slog.Attr{Key: "phases", Value: slog.GroupValue(slices.Clone(t.fields)...)}
}
