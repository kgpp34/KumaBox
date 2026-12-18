package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/kumabox/kumabox/internal/types"
)

func TestCloneBatchValidatesBeforeMutation(t *testing.T) {
	for _, b := range []types.CloneBatchOptions{
		{Names: []string{"a", "a"}, Parallelism: 1},
		{Names: []string{"a", "../bad"}, Parallelism: 1},
		{Names: []string{"a"}, Parallelism: 17},
		{Names: []string{"a"}, Parallelism: 0},
		{Parallelism: 1},
		{Names: []string{"a"}, Parallelism: 1, Options: CloneOptions{SourceDirectory: "dir"}},
	} {
		if err := validateBatch("golden", b); err == nil {
			t.Fatalf("accepted %+v", b)
		}
	}
}

func TestCloneBatchSharesPreflight(t *testing.T) {
	s, lifecycle, steps := newTestSnapshotService(t)
	lifecycle.dependencies.disks = &fakeCloneDisk{fakeDisk: fakeDisk{steps: steps}}
	capture, err := s.Save(t.Context(), SaveSnapshotRequest{SandboxReference: "box", Name: "golden"})
	if err != nil {
		t.Fatal(err)
	}
	dir, err := s.paths.Dir(capture.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(filepath.Join(dir, "cow.raw"), capture.Config.Storage); err != nil {
		t.Fatal(err)
	}
	*steps = nil
	results, err := s.CloneBatch(t.Context(), "golden", types.CloneBatchOptions{Names: []string{"job-1", "job-2"}, Parallelism: 1})
	if err != nil || len(results) != 2 || results[0].Error != "" || results[1].Error != "" {
		t.Fatalf("batch=%+v err=%v steps=%v", results, err, *steps)
	}
	if !slices.Contains(*steps, "clone") || !slices.Contains(*steps, "vsock") {
		t.Fatalf("missing clone or reseed: %v", *steps)
	}
	n := 0
	for _, v := range *steps {
		if v == "preflight" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("preflights=%d, steps=%v", n, *steps)
	}
}

func TestCloneBatchConcurrencyOrderAndPartialResults(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	started := make(chan string, 3)
	release := make(chan struct{})
	done := make(chan []types.CloneResult, 1)
	go func() {
		done <- runCloneBatch(ctx, []string{"a", "b", "c"}, 2, func(ctx context.Context, name string) (types.Sandbox, error) {
			started <- name
			select {
			case <-release:
			case <-ctx.Done():
				return types.Sandbox{}, ctx.Err()
			}
			if name == "b" {
				return types.Sandbox{ID: fixedID}, errors.New("late error")
			}
			return types.Sandbox{ID: fixedID}, nil
		})
	}()
	for range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("workers failed to overlap")
		}
	}
	close(release)
	r := <-done
	if r[0].Name != "a" || r[0].Error != "" || r[1].Name != "b" || r[1].ID != fixedID || r[1].Error != "late error" || r[2].Name != "c" || r[2].Error != "" {
		t.Fatal(r)
	}
	cancel()
	r = runCloneBatch(ctx, []string{"skip"}, 1, func(context.Context, string) (types.Sandbox, error) {
		t.Error("ran after cancel")
		return types.Sandbox{}, nil
	})
	if r[0].Error == "" {
		t.Fatal("unreported cancellation")
	}
}
