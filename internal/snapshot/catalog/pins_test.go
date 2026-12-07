package catalog

import (
	"strings"
	"testing"
	"time"

	"github.com/kumabox/kumabox/internal/errdefs"
	"github.com/kumabox/kumabox/internal/metadata"
	"github.com/kumabox/kumabox/internal/types"
)

func sampleSnapshot(t *testing.T, name string) types.Snapshot {
	t.Helper()
	digest, err := types.ParseDigest("sha256:" + strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	return types.Snapshot{
		ID:               "223e4567-e89b-42d3-a456-426614174000",
		Name:             name,
		SandboxID:        "123e4567-e89b-42d3-a456-426614174000",
		SourceGeneration: 4,
		ImageDigest:      digest,
		VMM:              types.VMMCloudHypervisor,
		Config:           types.SandboxConfig{Name: "box", CPUs: 2, Memory: types.DefaultSandboxMemory, Storage: types.DefaultSandboxStorage},
		CreatedAt:        time.Date(2026, 9, 22, 12, 0, 0, 0, time.UTC),
	}
}

func TestSnapshotPinsBlockDeletionAndSupportIdempotentLifecycle(t *testing.T) {
	memory, err := metadata.NewMemory(Collections())
	if err != nil {
		t.Fatal(err)
	}
	store := New(memory)
	record := sampleSnapshot(t, "golden")
	if err := store.Reserve(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	// Pending (uncommitted) snapshots cannot be pinned.
	if _, err := store.Pin(t.Context(), record.ID.String(), "template:py312", "active template", record.CreatedAt); err == nil {
		t.Fatal("pending snapshot was pinned")
	}
	if _, err := store.Commit(t.Context(), record.ID, 42, record.CreatedAt); err != nil {
		t.Fatal(err)
	}

	t1 := record.CreatedAt.Add(time.Minute)
	pin, err := store.Pin(t.Context(), "golden", "template:py312", "active template", t1)
	if err != nil {
		t.Fatalf("Pin: %v", err)
	}
	if pin.SnapshotID != record.ID || pin.Holder != "template:py312" || !pin.CreatedAt.Equal(t1) {
		t.Fatalf("Pin = %+v", pin)
	}
	// Idempotent re-pin preserves CreatedAt and updates reason when supplied.
	repeat, err := store.Pin(t.Context(), record.ID.String(), "template:py312", "pool:warm", t1.Add(time.Hour))
	if err != nil {
		t.Fatalf("repeat Pin: %v", err)
	}
	if !repeat.CreatedAt.Equal(t1) || repeat.Reason != "pool:warm" {
		t.Fatalf("repeat Pin = %+v", repeat)
	}
	if _, err := store.Pin(t.Context(), "golden", "operator:hold", "", t1.Add(2*time.Minute)); err != nil {
		t.Fatalf("second holder Pin: %v", err)
	}

	// Deletion must fail with CodeReferenced while any pin remains.
	if _, err := store.BeginDelete(t.Context(), "golden"); err == nil {
		t.Fatal("BeginDelete succeeded for pinned snapshot")
	} else if code, _ := errdefs.CodeOf(err); code != errdefs.CodeReferenced {
		t.Fatalf("BeginDelete error code = %s (%v), want %s", code, err, errdefs.CodeReferenced)
	}

	pins, err := store.PinsFor(t.Context(), record.ID)
	if err != nil || len(pins) != 2 || pins[0].Holder != "operator:hold" || pins[1].Holder != "template:py312" {
		t.Fatalf("PinsFor = %+v, %v", pins, err)
	}

	// Removing only one pin keeps protection active.
	if err := store.Unpin(t.Context(), "golden", "template:py312"); err != nil {
		t.Fatalf("Unpin first: %v", err)
	}
	// Repeated Unpin is idempotent.
	if err := store.Unpin(t.Context(), "golden", "template:py312"); err != nil {
		t.Fatalf("repeat Unpin: %v", err)
	}
	if _, err := store.BeginDelete(t.Context(), "golden"); err == nil {
		t.Fatal("BeginDelete succeeded while second pin remained")
	}

	// Removing the last pin permits BeginDelete, after which Pin is rejected.
	if err := store.Unpin(t.Context(), "golden", "operator:hold"); err != nil {
		t.Fatalf("Unpin last: %v", err)
	}
	if _, err := store.BeginDelete(t.Context(), "golden"); err != nil {
		t.Fatalf("BeginDelete after unpin: %v", err)
	}
	if _, err := store.Pin(t.Context(), record.ID.String(), "template:late", "", t1.Add(time.Hour)); err == nil {
		t.Fatal("Pin succeeded on deleting snapshot")
	}
	if err := store.FinalizeDelete(t.Context(), record.ID); err != nil {
		t.Fatalf("FinalizeDelete: %v", err)
	}
	// Idempotent Unpin by immutable ID after deletion succeeds.
	if err := store.Unpin(t.Context(), record.ID.String(), "template:py312"); err != nil {
		t.Fatalf("post-delete Unpin by ID: %v", err)
	}
	// Unknown non-ID name still returns NotFound.
	if err := store.Unpin(t.Context(), "no-such-name", "template:py312"); err == nil {
		t.Fatal("Unpin accepted unknown snapshot name")
	} else if code, _ := errdefs.CodeOf(err); code != errdefs.CodeNotFound {
		t.Fatalf("unknown Unpin code = %s, want %s", code, errdefs.CodeNotFound)
	}
}

func TestSnapshotPinValidation(t *testing.T) {
	memory, err := metadata.NewMemory(Collections())
	if err != nil {
		t.Fatal(err)
	}
	store := New(memory)
	now := time.Now().UTC()
	for _, holder := range []string{"", " ", "../escape", "bad|holder", "a..b"} {
		if _, err := store.Pin(t.Context(), "golden", holder, "", now); err == nil {
			t.Fatalf("Pin accepted invalid holder %q", holder)
		}
		if err := store.Unpin(t.Context(), "golden", holder); err == nil {
			t.Fatalf("Unpin accepted invalid holder %q", holder)
		}
	}
	if _, err := store.Pin(t.Context(), "golden", "template:ok", "bad\nreason", now); err == nil {
		t.Fatal("Pin accepted invalid reason")
	}
	var bad types.SnapshotPin
	if err := bad.Validate(); err == nil {
		t.Fatal("zero SnapshotPin validated")
	}
}
