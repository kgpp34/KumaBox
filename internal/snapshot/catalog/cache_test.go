package catalog

import (
	"testing"
	"time"

	"github.com/kumabox/kumabox/internal/metadata"
	"github.com/kumabox/kumabox/internal/types"
)

func TestMetadataCacheUsesCurrentRecord(t *testing.T) {
	t.Parallel()
	mem, err := metadata.NewMemory(Collections())
	if err != nil {
		t.Fatal(err)
	}
	s := New(mem)
	s.EnableMetadataCache(1)
	a, b := accessSnapshot(t, s, 1), accessSnapshot(t, s, 2)
	for _, record := range []types.Snapshot{a, a, b, a} {
		got, err := s.Resolve(t.Context(), record.Name)
		if err != nil || got.ID != record.ID || s.cache.order.Len() != 1 {
			t.Fatal(got, err)
		}
	}
	when := a.CreatedAt.Add(time.Hour)
	other := New(mem)
	if _, err := other.Touch(t.Context(), a.ID, when); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Resolve(t.Context(), a.Name); err != nil || !got.LastAccessedAt.Equal(when) {
		t.Fatal(got, err)
	}
	if _, err := other.BeginDelete(t.Context(), a.Name); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Resolve(t.Context(), a.ID.String()); err == nil {
		t.Fatal("cached deleting snapshot")
	}
}

func TestCloneMetadataOwnsDiskPointers(t *testing.T) {
	t.Parallel()
	direct := true
	original := types.Snapshot{Config: types.SandboxConfig{DataDisks: []types.DataDiskSpec{{Name: "data", DirectIO: &direct}}}}
	cloned := cloneMetadata(original)
	*cloned.Config.DataDisks[0].DirectIO = false
	cloned.Config.DataDisks[0].Name = "mutated"
	if !direct || original.Config.DataDisks[0].Name != "data" {
		t.Fatal("cache aliases caller")
	}
}

func BenchmarkGoldenMetadata(b *testing.B) {
	for _, size := range []int{0, 16} {
		label := "uncached"
		if size > 0 {
			label = "cached"
		}
		b.Run(label, func(b *testing.B) {
			mem, err := metadata.NewMemory(Collections())
			if err != nil {
				b.Fatal(err)
			}
			s := New(mem)
			s.EnableMetadataCache(size)
			a := accessSnapshot(b, s, 1)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := s.Resolve(b.Context(), a.Name); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
