package admission

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kumabox/kumabox/internal/errdefs"
)

func TestLocalGuardEnforcesWatermarksAndInFlightReservations(t *testing.T) {
	const mib = 1 << 20
	pressure := HostPressure{
		MemTotalBytes:      4096 * mib,
		MemAvailableBytes:  1024 * mib,
		DiskTotalBytes:     10240 * mib,
		DiskAvailableBytes: 2048 * mib,
		DiskInodesFree:     5000,
		MemoryPSIRead:      true,
		MemoryPSISomeAvg10: 10.0,
		IOPSIFileAvailable: true,
		IOPSIFullAvg10:     5.0,
	}
	var probes atomic.Int32
	guard, err := NewWithProbe(Policy{
		MinFreeMemory: 512 * mib,
		MinFreeDisk:   1024 * mib,
		MinFreeInodes: 1000,
		MaxRunning:    2,
		MaxMemoryPSI:  50.0,
		MaxIOPSI:      40.0,
		ProbeInterval: time.Minute,
	}, func(context.Context) (HostPressure, error) {
		probes.Add(1)
		return pressure, nil
	}, func(context.Context) (int, error) {
		return 0, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// First reservation takes 300 MiB memory + 512 MiB disk + 1 VM slot.
	lease1, err := guard.Admit(t.Context(), Request{
		Operation: "start sandbox", MemoryBytes: 300 * mib, DiskBytes: 512 * mib, NeedsRunningVM: true,
	})
	if err != nil {
		t.Fatalf("first Admit() failed: %v", err)
	}
	// Second reservation of 300 MiB memory exceeds 512 MiB headroom (1024 - 300 - 300 = 424 < 512).
	if _, err := guard.Admit(t.Context(), Request{
		Operation: "start sandbox", MemoryBytes: 300 * mib, NeedsRunningVM: true,
	}); err == nil {
		t.Fatal("second Admit() unexpectedly bypassed MinFreeMemory")
	} else if code, ok := errdefs.CodeOf(err); !ok || code != errdefs.CodeResourceExhausted {
		t.Fatalf("error code = (%q, %t), want RESOURCE_EXHAUSTED", code, ok)
	}

	// A smaller reservation fits both memory and MaxRunning=2.
	lease2, err := guard.Admit(t.Context(), Request{
		Operation: "clone sandbox", MemoryBytes: 128 * mib, DiskBytes: 128 * mib, NeedsRunningVM: true,
	})
	if err != nil {
		t.Fatalf("smaller second Admit() failed: %v", err)
	}
	// Third VM hits MaxRunning=2 while both are in-flight.
	if _, err := guard.Admit(t.Context(), Request{
		Operation: "clone sandbox", MemoryBytes: 16 * mib, NeedsRunningVM: true,
	}); err == nil {
		t.Fatal("third Admit() unexpectedly bypassed MaxRunning")
	}

	// Probe result stayed cached within ProbeInterval.
	if got := probes.Load(); got != 1 {
		t.Fatalf("probe count = %d, want 1", got)
	}

	// Releasing lease1 is idempotent and restores budget.
	lease1.Release()
	lease1.Release()
	lease3, err := guard.Admit(t.Context(), Request{
		Operation: "start sandbox", MemoryBytes: 300 * mib, NeedsRunningVM: true,
	})
	if err != nil {
		t.Fatalf("Admit() after release failed: %v", err)
	}
	lease2.Release()
	lease3.Release()
}

func TestLocalGuardRejectsConcurrentBurstOvershoot(t *testing.T) {
	const mib = 1 << 20
	guard, err := NewWithProbe(Policy{
		MinFreeMemory: 512 * mib,
		ProbeInterval: time.Minute,
	}, func(context.Context) (HostPressure, error) {
		return HostPressure{
			MemTotalBytes:     2048 * mib,
			MemAvailableBytes: 1024 * mib, // exactly 512 MiB spendable = 8 * 64 MiB
		}, nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	var admitted atomic.Int32
	var wg sync.WaitGroup
	leases := make(chan Lease, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lease, admitErr := guard.Admit(t.Context(), Request{
				Operation: "clone sandbox", MemoryBytes: 64 * mib, NeedsRunningVM: true,
			})
			if admitErr == nil {
				admitted.Add(1)
				leases <- lease
			}
		}()
	}
	wg.Wait()
	close(leases)
	for lease := range leases {
		lease.Release()
	}
	if got := admitted.Load(); got != 8 {
		t.Fatalf("concurrent admitted = %d, want exactly 8", got)
	}
}

func TestLocalGuardEnforcesPSICeiling(t *testing.T) {
	guard, err := NewWithProbe(Policy{
		MaxMemoryPSI: 25.0,
		MaxIOPSI:     30.0,
	}, func(context.Context) (HostPressure, error) {
		return HostPressure{
			MemoryPSIRead:      true,
			MemoryPSISomeAvg10: 42.5,
			IOPSIFileAvailable: true,
			IOPSIFullAvg10:     10.0,
		}, nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := guard.Admit(t.Context(), Request{Operation: "clone sandbox"}); err == nil {
		t.Fatal("expected memory PSI rejection")
	} else if code, ok := errdefs.CodeOf(err); !ok || code != errdefs.CodeResourceExhausted {
		t.Fatalf("code = (%q, %t), want RESOURCE_EXHAUSTED", code, ok)
	}
}

func TestDisabledPolicyIsNoOp(t *testing.T) {
	guard, err := NewWithProbe(Policy{}, func(context.Context) (HostPressure, error) {
		t.Fatal("probe should not run when admission policy is disabled")
		return HostPressure{}, nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := guard.Admit(t.Context(), Request{Operation: "create sandbox", MemoryBytes: 1 << 30})
	if err != nil {
		t.Fatalf("disabled Admit() failed: %v", err)
	}
	lease.Release()
}
