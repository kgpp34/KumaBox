package types

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// CPUPolicy is host scheduling policy, independent of the guest's vCPU count.
// Zero values derive a quota and weight from the vCPU count and permit one
// period of burst credit. A clone supplies its own policy; restore keeps the
// target policy. Snapshots never assign source-host CPUs to another machine.
type CPUPolicy struct {
	// Weight is the relative share under contention; zero uses the vCPU count.
	Weight uint32 `json:"weight,omitempty"`
	// QuotaUS is the CPU-time budget per period; zero uses vCPUs * PeriodUS.
	QuotaUS int64 `json:"quota_us,omitempty"`
	// PeriodUS is the bandwidth window; zero selects the kernel's 100ms default.
	PeriodUS int64 `json:"period_us,omitempty"`
	// BurstUS is saved burst credit: zero derives quota, -1 disables bursting.
	BurstUS int64 `json:"burst_us,omitempty"`
	// CPUSet is a Linux CPU list, or auto for cache-local placement. Empty inherits placement.
	CPUSet string `json:"cpuset_cpus,omitempty"`
}

// Resolve derives defaults and validates kernel ranges without consulting a
// host. BurstUS remains -1 when disabled so resolving again is idempotent.
func (p CPUPolicy) Resolve(cpus uint32) (CPUPolicy, error) {
	if cpus == 0 {
		return CPUPolicy{}, errors.New("CPU count must be positive")
	}
	if p.Weight == 0 {
		p.Weight = min(cpus, 10_000)
	}
	if p.PeriodUS == 0 {
		p.PeriodUS = 100_000
	}
	if p.Weight > 10_000 || p.PeriodUS < 1_000 || p.PeriodUS > 1_000_000 {
		return CPUPolicy{}, errors.New("cpu-weight must be 1..10000 and cpu-period-us must be 1000..1000000 (or zero for defaults)")
	}
	if p.QuotaUS == 0 {
		p.QuotaUS = int64(cpus) * p.PeriodUS
	}
	if p.BurstUS == 0 {
		p.BurstUS = p.QuotaUS
	}
	if p.QuotaUS < 1_000 || p.BurstUS < -1 || p.BurstUS > p.QuotaUS {
		return CPUPolicy{}, errors.New("cpu-quota-us must be at least 1000; cpu-burst-us must be -1, zero for the default, or at most quota")
	}
	if p.CPUSet != "auto" {
		if err := ValidateCPUSet(p.CPUSet); err != nil {
			return CPUPolicy{}, fmt.Errorf("cpuset-cpus: %w", err)
		}
	}
	return p, nil
}

type cpuRange struct{ first, last uint64 }

// cpuRanges normalizes intervals rather than expanding CPU IDs. An invalid
// request such as 0-4294967295 must not allocate billions of entries.
func cpuRanges(value string) ([]cpuRange, error) {
	if value == "" {
		return nil, nil
	}
	var ranges []cpuRange
	for part := range strings.SplitSeq(value, ",") {
		lo, hi, interval := strings.Cut(part, "-")
		first, err := strconv.ParseUint(lo, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("invalid CPU list %q", value)
		}
		last := first
		if interval {
			last, err = strconv.ParseUint(hi, 10, 32)
			if err != nil || last < first {
				return nil, fmt.Errorf("invalid CPU list %q", value)
			}
		}
		ranges = append(ranges, cpuRange{first, last})
	}
	slices.SortFunc(ranges, func(a, b cpuRange) int {
		switch {
		case a.first < b.first:
			return -1
		case a.first > b.first:
			return 1
		default:
			return 0
		}
	})
	merged := ranges[:0]
	for _, next := range ranges {
		if len(merged) > 0 && next.first <= merged[len(merged)-1].last+1 {
			merged[len(merged)-1].last = max(merged[len(merged)-1].last, next.last)
		} else {
			merged = append(merged, next)
		}
	}
	return merged, nil
}

// HostCPUs expands a kernel CPU list with a bound on user-controlled ranges.
func HostCPUs(value string) ([]int, error) {
	ranges, err := cpuRanges(value)
	if err != nil {
		return nil, err
	}
	var result []int
	for _, r := range ranges {
		if r.last-r.first+1 > 65536-uint64(len(result)) {
			return nil, errors.New("CPU list exceeds host topology limits")
		}
		for n := r.first; n <= r.last; n++ {
			if n > 1<<20 {
				return nil, errors.New("CPU ID exceeds host topology limits")
			}
			result = append(result, int(n))
		}
	}
	return result, nil
}

// ValidateCPUSet checks that value is empty or a valid Linux CPU list without
// expanding large intervals into memory.
func ValidateCPUSet(value string) error {
	_, err := cpuRanges(value)
	return err
}

// CPUSetContains reports whether available grants every requested CPU. It
// compares ranges, so validation remains bounded even for a very large list.
func CPUSetContains(available, requested string) (bool, error) {
	granted, err := cpuRanges(available)
	if err != nil {
		return false, err
	}
	wanted, err := cpuRanges(requested)
	if err != nil {
		return false, err
	}
	index := 0
	for _, interval := range wanted {
		for index < len(granted) && granted[index].last < interval.first {
			index++
		}
		if index == len(granted) || granted[index].first > interval.first || granted[index].last < interval.last {
			return false, nil
		}
	}
	return true, nil
}

// IOPolicy controls host cgroup v2 io.max block I/O limits independently of
// guest disk shape. Zero inherits node defaults, -1 disables a limit, and
// positive values enforce the exact bytes/s or IOPS ceiling.
type IOPolicy struct {
	// ReadBPS is the read bandwidth ceiling in bytes per second.
	ReadBPS int64 `json:"read_bps,omitempty"`
	// WriteBPS is the write bandwidth ceiling in bytes per second.
	WriteBPS int64 `json:"write_bps,omitempty"`
	// ReadIOPS is the read operations per second ceiling.
	ReadIOPS int64 `json:"read_iops,omitempty"`
	// WriteIOPS is the write operations per second ceiling.
	WriteIOPS int64 `json:"write_iops,omitempty"`
}

// Validate rejects negative values other than -1 (explicitly unlimited).
func (p IOPolicy) Validate() error {
	for _, field := range []struct {
		name  string
		value int64
	}{
		{"io-read-bps", p.ReadBPS},
		{"io-write-bps", p.WriteBPS},
		{"io-read-iops", p.ReadIOPS},
		{"io-write-iops", p.WriteIOPS},
	} {
		if field.value < -1 {
			return fmt.Errorf("%s must be -1 (unlimited), 0 (inherit default), or positive", field.name)
		}
	}
	return nil
}

// IsZero reports whether every field inherits host defaults.
func (p IOPolicy) IsZero() bool {
	return p.ReadBPS == 0 && p.WriteBPS == 0 && p.ReadIOPS == 0 && p.WriteIOPS == 0
}

// HasLimits reports whether any resolved field enforces a positive ceiling.
func (p IOPolicy) HasLimits() bool {
	return p.ReadBPS > 0 || p.WriteBPS > 0 || p.ReadIOPS > 0 || p.WriteIOPS > 0
}

// Resolve merges sandbox overrides on top of host defaults. Explicit -1
// overrides clear a host default to unlimited (0 in the resolved result).
func (p IOPolicy) Resolve(defaults IOPolicy) (IOPolicy, error) {
	if err := p.Validate(); err != nil {
		return IOPolicy{}, err
	}
	if err := defaults.Validate(); err != nil {
		return IOPolicy{}, err
	}
	return IOPolicy{
		ReadBPS:   resolveIOLimit(p.ReadBPS, defaults.ReadBPS),
		WriteBPS:  resolveIOLimit(p.WriteBPS, defaults.WriteBPS),
		ReadIOPS:  resolveIOLimit(p.ReadIOPS, defaults.ReadIOPS),
		WriteIOPS: resolveIOLimit(p.WriteIOPS, defaults.WriteIOPS),
	}, nil
}

func resolveIOLimit(override, fallback int64) int64 {
	if override < 0 {
		return 0
	}
	if override > 0 {
		return override
	}
	if fallback > 0 {
		return fallback
	}
	return 0
}

// ValidateIODevice checks that value is empty or a canonical "<major>:<minor>"
// Linux block device identifier.
func ValidateIODevice(value string) error {
	if value == "" {
		return nil
	}
	major, minor, ok := strings.Cut(value, ":")
	if !ok || major == "" || minor == "" || strings.Contains(minor, ":") {
		return fmt.Errorf("invalid block device %q: use <major>:<minor>", value)
	}
	if _, err := strconv.ParseUint(major, 10, 32); err != nil {
		return fmt.Errorf("invalid block device major %q", value)
	}
	if _, err := strconv.ParseUint(minor, 10, 32); err != nil {
		return fmt.Errorf("invalid block device minor %q", value)
	}
	return nil
}
