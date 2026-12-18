package timing

import (
	"context"
	"sync"
	"testing"
)

func TestParallelPhases(t *testing.T) {
	t.Parallel()
	ctx := WithTrace(t.Context())
	var wg sync.WaitGroup
	for _, name := range []string{"disk", "network"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer Begin(ctx, name)()
			Label(ctx, name+"_path", "test")
		}()
	}
	wg.Wait()
	fields := Phases(context.WithoutCancel(ctx)).Value.Group()
	if len(fields) != 4 || len(Phases(t.Context()).Value.Group()) != 0 {
		t.Fatal(fields)
	}
	for _, f := range fields {
		if f.Key == "disk" || f.Key == "network" {
			if f.Value.Duration() < 0 {
				t.Fatal(f)
			}
		}
	}
}
