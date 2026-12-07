// Package admission enforces node-local physical resource watermarks before
// allocating sandboxes, starting VMMs, or writing snapshots.
//
// It combines real-time host memory, disk, and PSI probes with an in-process
// in-flight reservation ledger so concurrent bursts cannot overshoot host
// capacity before VMM processes allocate memory or dirty disk blocks.
package admission

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/kumabox/kumabox/internal/errdefs"
)

const defaultProbeInterval = 100 * time.Millisecond

// Policy defines node-local admission watermarks. Zero values disable their
// corresponding check so existing minimal installations keep working by default.
type Policy struct {
	// MinFreeMemory reserves at least this many bytes of MemAvailable.
	MinFreeMemory int64
	// MinFreeDisk reserves at least this many available bytes on the data root.
	MinFreeDisk int64
	// MinFreeInodes requires at least this many free inodes on the data root.
	MinFreeInodes uint64
	// MaxRunning caps concurrent starting/running sandboxes on this host.
	MaxRunning int
	// MaxMemoryPSI rejects work when /proc/pressure/memory some avg10 exceeds this percentage.
	MaxMemoryPSI float64
	// MaxIOPSI rejects work when /proc/pressure/io full avg10 exceeds this percentage.
	MaxIOPSI float64
	// ProbeInterval bounds how long host probe samples are cached.
	ProbeInterval time.Duration
}

// Validate rejects nonsensical thresholds before constructing a guard.
func (p Policy) Validate() error {
	if p.MinFreeMemory < 0 || p.MinFreeDisk < 0 || p.MaxRunning < 0 {
		return errors.New("admission memory, disk, and max_running thresholds must be nonnegative")
	}
	if p.MaxMemoryPSI < 0 || p.MaxMemoryPSI > 100 || p.MaxIOPSI < 0 || p.MaxIOPSI > 100 {
		return errors.New("admission PSI thresholds must be between 0 and 100")
	}
	if p.ProbeInterval < 0 {
		return errors.New("admission probe interval must not be negative")
	}
	return nil
}

// Enabled reports whether at least one watermark check is configured.
func (p Policy) Enabled() bool {
	return p.MinFreeMemory > 0 || p.MinFreeDisk > 0 || p.MinFreeInodes > 0 ||
		p.MaxRunning > 0 || p.MaxMemoryPSI > 0 || p.MaxIOPSI > 0
}

// HostPressure is one point-in-time snapshot of local host headroom.
type HostPressure struct {
	MemTotalBytes      int64
	MemAvailableBytes  int64
	DiskTotalBytes     int64
	DiskAvailableBytes int64
	DiskInodesFree     uint64
	MemoryPSISomeAvg10 float64
	IOPSIFileAvailable bool
	MemoryPSIRead      bool
	IOPSIFullAvg10     float64
	ObservedAt         time.Time
}

// Request describes the transient physical budget required by one operation.
type Request struct {
	Operation      string
	MemoryBytes    int64
	DiskBytes      int64
	NeedsRunningVM bool
}

// Lease tracks an in-flight admission reservation until the operation commits
// or rolls back. Release is idempotent and safe to defer unconditionally.
type Lease interface {
	Release()
}

// Guard serializes admission decisions with an in-flight reservation ledger.
type Guard interface {
	Admit(ctx context.Context, req Request) (Lease, error)
	Snapshot(ctx context.Context) (HostPressure, error)
}

// HostProbe samples real-time host memory, disk, and PSI pressure.
type HostProbe func(ctx context.Context) (HostPressure, error)

// RunningCounter reports the durable count of currently active sandboxes.
type RunningCounter func(ctx context.Context) (int, error)

// LocalGuard enforces Policy on a single host with bounded probe caching.
type LocalGuard struct {
	policy  Policy
	probe   HostProbe
	running RunningCounter
	now     func() time.Time

	mu           sync.Mutex
	cached       HostPressure
	hasCached    bool
	inFlightMem  int64
	inFlightDisk int64
	inFlightVMs  int
}

// New constructs a node-local admission guard. When policy has no checks enabled,
// Admit becomes a fast zero-allocation no-op.
func New(policy Policy, dataPath string, running RunningCounter) (*LocalGuard, error) {
	return NewWithProbe(policy, defaultHostProbe(dataPath), running)
}

// NewWithProbe constructs a guard with an injectable host probe for deterministic tests.
func NewWithProbe(policy Policy, probe HostProbe, running RunningCounter) (*LocalGuard, error) {
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	if policy.ProbeInterval == 0 {
		policy.ProbeInterval = defaultProbeInterval
	}
	return &LocalGuard{
		policy:  policy,
		probe:   probe,
		running: running,
		now:     time.Now,
	}, nil
}

type noopLease struct{}

func (noopLease) Release() {}

type activeLease struct {
	guard *LocalGuard
	mem   int64
	disk  int64
	vm    int
	once  sync.Once
}

func (l *activeLease) Release() {
	l.once.Do(func() {
		l.guard.mu.Lock()
		l.guard.inFlightMem -= l.mem
		l.guard.inFlightDisk -= l.disk
		l.guard.inFlightVMs -= l.vm
		l.guard.mu.Unlock()
	})
}

// Admit checks host headroom atomically against in-flight reservations and
// returns a Lease that the caller must Release once the operation finishes.
func (g *LocalGuard) Admit(ctx context.Context, req Request) (Lease, error) {
	if g == nil || !g.policy.Enabled() {
		return noopLease{}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	memNeeded := max(int64(0), req.MemoryBytes)
	diskNeeded := max(int64(0), req.DiskBytes)
	vmDelta := 0
	if req.NeedsRunningVM {
		vmDelta = 1
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	if g.policy.MaxRunning > 0 && vmDelta > 0 {
		if g.running == nil {
			return nil, errdefs.New(errdefs.ClassInternal, errdefs.CodeInternal, errors.New("admission max_running requires a running sandbox counter"))
		}
		active, err := g.running(ctx)
		if err != nil {
			return nil, err
		}
		if active+g.inFlightVMs+vmDelta > g.policy.MaxRunning {
			return nil, exhausted(req.Operation, fmt.Sprintf("running sandboxes (%d active + %d in-flight) would exceed max_running (%d)", active, g.inFlightVMs, g.policy.MaxRunning))
		}
	}

	needProbe := g.policy.MinFreeMemory > 0 || g.policy.MinFreeDisk > 0 || g.policy.MinFreeInodes > 0 || g.policy.MaxMemoryPSI > 0 || g.policy.MaxIOPSI > 0
	if needProbe {
		pressure, err := g.sampleLocked(ctx)
		if err != nil {
			return nil, err
		}
		if g.policy.MinFreeMemory > 0 && pressure.MemTotalBytes > 0 {
			projected := pressure.MemAvailableBytes - g.inFlightMem - memNeeded
			if projected < g.policy.MinFreeMemory {
				return nil, exhausted(req.Operation, fmt.Sprintf("host available memory %d MiB minus %d MiB reserved/requested falls below min_free_memory %d MiB",
					pressure.MemAvailableBytes>>20, (g.inFlightMem+memNeeded)>>20, g.policy.MinFreeMemory>>20))
			}
		}
		if g.policy.MinFreeDisk > 0 && pressure.DiskTotalBytes > 0 {
			projected := pressure.DiskAvailableBytes - g.inFlightDisk - diskNeeded
			if projected < g.policy.MinFreeDisk {
				return nil, exhausted(req.Operation, fmt.Sprintf("host available disk %d MiB minus %d MiB reserved/requested falls below min_free_disk %d MiB",
					pressure.DiskAvailableBytes>>20, (g.inFlightDisk+diskNeeded)>>20, g.policy.MinFreeDisk>>20))
			}
		}
		if g.policy.MinFreeInodes > 0 && pressure.DiskTotalBytes > 0 && pressure.DiskInodesFree < g.policy.MinFreeInodes {
			return nil, exhausted(req.Operation, fmt.Sprintf("host free inodes %d is below min_free_inodes %d",
				pressure.DiskInodesFree, g.policy.MinFreeInodes))
		}
		if g.policy.MaxMemoryPSI > 0 && pressure.MemoryPSIRead && pressure.MemoryPSISomeAvg10 > g.policy.MaxMemoryPSI {
			return nil, exhausted(req.Operation, fmt.Sprintf("host memory PSI some avg10 %.2f%% exceeds max_memory_psi %.2f%%",
				pressure.MemoryPSISomeAvg10, g.policy.MaxMemoryPSI))
		}
		if g.policy.MaxIOPSI > 0 && pressure.IOPSIFileAvailable && pressure.IOPSIFullAvg10 > g.policy.MaxIOPSI {
			return nil, exhausted(req.Operation, fmt.Sprintf("host I/O PSI full avg10 %.2f%% exceeds max_io_psi %.2f%%",
				pressure.IOPSIFullAvg10, g.policy.MaxIOPSI))
		}
	}

	g.inFlightMem += memNeeded
	g.inFlightDisk += diskNeeded
	g.inFlightVMs += vmDelta
	return &activeLease{guard: g, mem: memNeeded, disk: diskNeeded, vm: vmDelta}, nil
}

// Snapshot returns a fresh host pressure sample for diagnostics and monitoring.
func (g *LocalGuard) Snapshot(ctx context.Context) (HostPressure, error) {
	if g == nil || g.probe == nil {
		return HostPressure{}, nil
	}
	return g.probe(ctx)
}

func (g *LocalGuard) sampleLocked(ctx context.Context) (HostPressure, error) {
	if g.probe == nil {
		return HostPressure{}, nil
	}
	now := g.now()
	if g.hasCached && now.Sub(g.cached.ObservedAt) < g.policy.ProbeInterval {
		return g.cached, nil
	}
	pressure, err := g.probe(ctx)
	if err != nil {
		return HostPressure{}, err
	}
	if pressure.ObservedAt.IsZero() {
		pressure.ObservedAt = now
	}
	g.cached = pressure
	g.hasCached = true
	return pressure, nil
}

func exhausted(operation, reason string) error {
	return errdefs.WithContext(
		errdefs.New(errdefs.ClassUnavailable, errdefs.CodeResourceExhausted, errors.New(reason)),
		errdefs.ContextInfo{
			Operation: operation,
			Phase:     "admission",
			Action:    "free host memory or disk capacity, or retry later",
		},
	)
}
