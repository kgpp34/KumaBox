package tap

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kumabox/kumabox/internal/metadata/sqlite"
	"github.com/kumabox/kumabox/internal/network"
	"github.com/kumabox/kumabox/internal/types"
)

func testStoreProvider(t *testing.T) (*Provider, *sqlite.Store) {
	t.Helper()
	root := t.TempDir()
	store, err := sqlite.Open(t.Context(), filepath.Join(root, "metadata.db"), Collections(), sqlite.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	p, err := New(Options{
		StateDir:  filepath.Join(root, "state"),
		PinDir:    filepath.Join(root, "pins"),
		Subnet:    "10.89.0.0/24",
		TAPPrefix: "kt",
		Store:     store,
	})
	if err != nil {
		t.Fatal(err)
	}
	return p, store
}

func TestStoreConcurrentReservationsAreUniqueAndAtomic(t *testing.T) {
	p, _ := testStoreProvider(t)
	const count = 32
	results := make(chan lease, count)
	errs := make(chan error, count)
	var group sync.WaitGroup
	for range count {
		group.Add(1)
		go func() {
			defer group.Done()
			id, err := types.NewSandboxID()
			if err != nil {
				errs <- err
				return
			}
			item, err := p.reserve(t.Context(), id, network.AddSpec{})
			if err != nil {
				errs <- err
				return
			}
			results <- item
		}()
	}
	group.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	seen := make(map[string]bool)
	for item := range results {
		if seen[item.Interface.HostAddress] {
			t.Fatalf("duplicate host address %s", item.Interface.HostAddress)
		}
		seen[item.Interface.HostAddress] = true
		indexed, err := p.readIndexedLease(t.Context(), item.Sandbox, item.Interface.Index)
		if err != nil || indexed.Interface.HostAddress != item.Interface.HostAddress {
			t.Fatalf("indexed lookup mismatch: %+v %v", indexed, err)
		}
	}
	if len(seen) != count {
		t.Fatalf("reserved %d unique addresses, want %d", len(seen), count)
	}
	// No legacy shared-directory files should be created when Store is configured.
	if _, err := os.Stat(p.addressDir()); !os.IsNotExist(err) {
		t.Fatalf("expected no legacy address directory in SQLite mode, err=%v", err)
	}
	scanned, err := p.scanLeases(t.Context())
	if err != nil || len(scanned) != count {
		t.Fatalf("scanLeases = %d, %v; want %d", len(scanned), err, count)
	}
}

func TestStoreCooldownReuseAndOwnerFence(t *testing.T) {
	p, _ := testStoreProvider(t)
	clock := time.Now().UTC()
	p.now = func() time.Time { return clock }

	id, _ := types.NewSandboxID()
	first, err := p.reserve(t.Context(), id, network.AddSpec{})
	if err != nil {
		t.Fatal(err)
	}
	// Wrong owner cannot retire first's address.
	wrong := first
	wrong.Sandbox, _ = types.NewSandboxID()
	if err := p.retireLeaseContext(t.Context(), wrong); err == nil {
		t.Fatal("retired address with mismatched owner")
	}
	if err := p.retireLeaseContext(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	if items, err := p.leases(t.Context(), id); err != nil || len(items) != 0 {
		t.Fatalf("retired lease still listed: %+v %v", items, err)
	}
	// During cooldown, a fresh reservation for the same sandbox gets a different address.
	second, err := p.reserve(t.Context(), id, network.AddSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if second.Interface.HostAddress == first.Interface.HostAddress {
		t.Fatalf("reused cooling address %s before ReuseDelay elapsed", first.Interface.HostAddress)
	}
	if err := p.retireLeaseContext(t.Context(), second); err != nil {
		t.Fatal(err)
	}
	// After ReuseDelay expires, the first address becomes reusable again.
	clock = clock.Add(p.options.ReuseDelay + time.Second)
	reused, err := p.reserve(t.Context(), id, network.AddSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if reused.Interface.HostAddress != first.Interface.HostAddress {
		t.Fatalf("expected expired address %s to be reused, got %s", first.Interface.HostAddress, reused.Interface.HostAddress)
	}
}

func TestStoreMigratesLegacyFileLeasesOnRecover(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	pinDir := filepath.Join(root, "pins")

	legacy, err := New(Options{StateDir: stateDir, PinDir: pinDir, Subnet: "10.89.0.0/24", TAPPrefix: "kt"})
	if err != nil {
		t.Fatal(err)
	}
	id, _ := types.NewSandboxID()
	original, err := legacy.reserve(t.Context(), id, network.AddSpec{})
	if err != nil {
		t.Fatal(err)
	}

	store, err := sqlite.Open(t.Context(), filepath.Join(root, "metadata.db"), Collections(), sqlite.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	upgraded, err := New(Options{StateDir: stateDir, PinDir: pinDir, Subnet: "10.89.0.0/24", TAPPrefix: "kt", Store: store})
	if err != nil {
		t.Fatal(err)
	}
	if err := upgraded.RecoverLeases(t.Context()); err != nil {
		t.Fatal(err)
	}
	items, err := upgraded.leases(t.Context(), id)
	if err != nil || len(items) != 1 || items[0].Interface.HostAddress != original.Interface.HostAddress {
		t.Fatalf("migrated leases = %+v, %v; want %s", items, err, original.Interface.HostAddress)
	}
	// Re-reserving the same sandbox/slot is idempotent and returns the migrated lease.
	again, err := upgraded.reserve(t.Context(), id, network.AddSpec{})
	if err != nil || again.Interface.HostAddress != original.Interface.HostAddress {
		t.Fatalf("idempotent reserve after migration = %+v, %v", again, err)
	}
}
