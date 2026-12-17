// Package cgroup owns the minimal cgroup v2 scope used to contain each VMM.
// Normal launches apply a vCPU-sized quota immediately. Snapshot restoration
// defers that quota until memory loading finishes, before the guest resumes.
package cgroup

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/kumabox/kumabox/internal/types"
)

const (
	// Root is the Linux unified cgroup hierarchy.
	Root = "/sys/fs/cgroup"
	// DefaultParent contains KumaBox VMM scopes.
	DefaultParent = "/sys/fs/cgroup/kumabox.slice"
	// DefaultMemoryOverhead reserves host headroom above guest RAM for the VMM
	// process, virtio queues, and clean buffers before cgroup OOM triggers.
	DefaultMemoryOverhead int64 = 256 << 20
	// DefaultMaxPIDs bounds per-sandbox VMM threads and helper processes.
	DefaultMaxPIDs int64 = 256
)

// Options configures host-level cgroup containment applied under one parent.
type Options struct {
	// CPUFence restricts the parent slice's cpuset.cpus so remaining host cores
	// stay dedicated to the control plane. Empty clears any stale parent fence.
	CPUFence string
	// MemoryOverhead is added to guest RAM for memory.max. Zero uses
	// DefaultMemoryOverhead; negative disables memory.max containment.
	MemoryOverhead int64
	// MaxPIDs is the minimum pids.max cap per sandbox scope. Zero uses
	// DefaultMaxPIDs; negative disables pids.max containment.
	MaxPIDs int64
	// IODevice optionally pins io.max to one "<major>:<minor>" block device.
	// Empty resolves the backing whole-disk device for IODataPath automatically.
	IODevice string
	// IODataPath is the host directory (typically Paths.Data) used to resolve
	// the backing block device when IODevice is empty.
	IODataPath string
	// DefaultIO supplies host-wide default block I/O limits when sandbox limits omit them.
	DefaultIO types.IOPolicy
}

// Limits describes the per-sandbox host cgroup containment for one VMM launch.
type Limits struct {
	// CPUs is the sandbox vCPU count used to derive CPU quota and thread floor.
	CPUs uint32
	// CPUPolicy is the sandbox scheduling and placement policy.
	CPUPolicy types.CPUPolicy
	// IOPolicy is the sandbox block I/O ceiling policy.
	IOPolicy types.IOPolicy
	// Memory is guest RAM in bytes; zero leaves memory.max unset.
	Memory int64
}

// Manager prepares and reclaims per-sandbox scopes under one cgroup v2 parent.
type Manager struct {
	// parent is an absolute path below the unified hierarchy.
	parent string
	// options holds host-wide fence and containment budgets.
	options   Options
	placement cpuPlacement
}

// New validates a cgroup parent without touching the host hierarchy.
func New(parent string) (*Manager, error) {
	return NewWithOptions(parent, Options{})
}

// NewWithOptions validates a cgroup parent and host containment policy without
// touching the host hierarchy.
func NewWithOptions(parent string, options Options) (*Manager, error) {
	if parent == "" {
		parent = DefaultParent
	}
	clean := filepath.Clean(parent)
	relative, err := filepath.Rel(Root, clean)
	if err != nil || !filepath.IsAbs(clean) || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("cgroup parent %q must be below %s", parent, Root)
	}
	if err := types.ValidateCPUSet(options.CPUFence); err != nil {
		return nil, fmt.Errorf("cgroup CPU fence: %w", err)
	}
	if options.MemoryOverhead < -1 {
		return nil, errors.New("cgroup memory overhead must be -1 (disabled), 0 (default), or positive")
	}
	if options.MaxPIDs < -1 {
		return nil, errors.New("cgroup max PIDs must be -1 (disabled), 0 (default), or positive")
	}
	if err := types.ValidateIODevice(options.IODevice); err != nil {
		return nil, fmt.Errorf("cgroup IO device: %w", err)
	}
	if err := options.DefaultIO.Validate(); err != nil {
		return nil, fmt.Errorf("cgroup default IO policy: %w", err)
	}
	if options.MemoryOverhead == 0 {
		options.MemoryOverhead = DefaultMemoryOverhead
	}
	if options.MaxPIDs == 0 {
		options.MaxPIDs = DefaultMaxPIDs
	}
	return &Manager{parent: clean, options: options}, nil
}

// Parent returns the configured hierarchy path for diagnostics.
func (m *Manager) Parent() string {
	if m == nil {
		return ""
	}
	return m.parent
}

// Options returns the resolved containment policy for diagnostics.
func (m *Manager) Options() Options {
	if m == nil {
		return Options{}
	}
	return m.options
}
