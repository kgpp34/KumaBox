// Package config loads and validates one immutable application configuration
// snapshot for each KumaBox invocation. Modules receive their own options from
// core and never read this package or the environment directly.
package config

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/pflag"
	"github.com/spf13/viper"

	"github.com/kumabox/kumabox/internal/storage"
	"github.com/kumabox/kumabox/internal/types"
)

const environmentPrefix = "KUMABOX"

// Config is the validated application configuration shared by one command.
type Config struct {
	// PoolRefillWorkers limits concurrent preparations per disk, golden or cgroup pool.
	PoolRefillWorkers int `mapstructure:"pool_refill_workers"`
	// Timings emits detailed per-operation latency logs in the daemon.
	Timings bool `mapstructure:"timings"`
	// Client selects the local node endpoint; host policy is owned by the daemon.
	Client Client `mapstructure:"client"`

	// Paths contains the three non-overlapping host ownership roots.
	Paths storage.Roots `mapstructure:"paths"`
	// Images controls image conversion tools, concurrency, and input bounds.
	Images Images `mapstructure:"images"`
	// Metadata controls bounded SQLite lock and transaction waits.
	Metadata Metadata `mapstructure:"metadata"`
	// Snapshots controls advisory usage persistence independently of VM state.
	Snapshots Snapshots `mapstructure:"snapshots"`
	// Sandbox controls writable disk preparation and compensation.
	Sandbox Sandbox `mapstructure:"sandbox"`
	// Network controls host TAP/eBPF and bridge networking policy.
	Network Network `mapstructure:"network"`
	// VMM selects and configures process backends.
	VMM VMM `mapstructure:"vmm"`
	// Admission enforces local host memory, disk, concurrency, and PSI watermarks.
	Admission Admission `mapstructure:"admission"`
}

// Client contains invocation-local connection settings.
type Client struct {
	// Socket overrides the Unix socket derived from Paths.Run.
	Socket string `mapstructure:"socket"`
}

// SocketPath returns the local node endpoint without accessing runtime state.
func (c Config) SocketPath() string {
	if c.Client.Socket != "" {
		return c.Client.Socket
	}
	return filepath.Join(c.Paths.Run, "kumabox.sock")
}

// Images contains operator-controlled image import limits.
type Images struct {
	// EROFSBinary is the mkfs.erofs executable name or absolute path.
	EROFSBinary string `mapstructure:"erofs_binary"`
	// Parallelism bounds concurrent layer reuse checks and conversions.
	Parallelism int `mapstructure:"parallelism"`
	// LayerSize caps one compressed source layer in bytes.
	LayerSize int64 `mapstructure:"layer_size"`
	// UnpackedSize caps one decompressed layer tar stream in bytes.
	UnpackedSize int64 `mapstructure:"unpacked_size"`
	// BootSize caps one extracted kernel or initrd in bytes.
	BootSize int64 `mapstructure:"boot_size"`
	// ArchiveSize caps expanded regular-file content in a local archive.
	ArchiveSize int64 `mapstructure:"archive_size"`
}

// Metadata contains SQLite wait budgets.
type Metadata struct {
	// BusyTimeout is one SQLite busy-handler wait.
	BusyTimeout time.Duration `mapstructure:"busy_timeout"`
	// RetryLimit bounds writer acquisition and transaction execution.
	RetryLimit time.Duration `mapstructure:"retry_limit"`
}

// Snapshots contains bounded write-behind policy for usage timestamps.
type Snapshots struct {
	// Golden selects one local snapshot name or ID for disk precloning.
	Golden string `mapstructure:"golden"`
	// GoldenPoolSize caps the number of ready disk sets. Zero disables the worker.
	GoldenPoolSize int `mapstructure:"golden_pool_size"`
	// MetadataCacheSize bounds decoded ready snapshots retained by the daemon.
	MetadataCacheSize int `mapstructure:"metadata_cache_size"`
	// AccessFlushInterval controls periodic commits; zero selects synchronous Touch.
	AccessFlushInterval time.Duration `mapstructure:"access_flush_interval"`
	// AccessBufferSize bounds distinct dirty snapshot IDs, coalescing repeated uses.
	AccessBufferSize int `mapstructure:"access_buffer_size"`
}

// Sandbox contains host disk and compensation policy.
type Sandbox struct {
	// ExecIdleTimeout enables one idle non-interactive connection per guest.
	ExecIdleTimeout time.Duration `mapstructure:"exec_idle_timeout"`
	// DiskPoolSize preformats one-use default-size ext4 roots for cold creates.
	DiskPoolSize int `mapstructure:"disk_pool_size"`
	// Ext4Binary is the mkfs.ext4 executable name or absolute path.
	Ext4Binary string `mapstructure:"ext4_binary"`
	// CleanupTimeout bounds failure compensation after caller cancellation.
	CleanupTimeout time.Duration `mapstructure:"cleanup_timeout"`
	// StopTimeout is the default guest shutdown window before force termination.
	StopTimeout time.Duration `mapstructure:"stop_timeout"`
	// MachineIDSync waits for the cloned guest identity to reach stable storage.
	// False still waits for the identity write and kernel random-state refresh.
	MachineIDSync bool `mapstructure:"machine_id_sync"`
}

// Network contains host networking policy shared by provider implementations.
type Network struct {
	// EBPF configures fixed guest identities on isolated host TAPs.
	EBPF EBPF `mapstructure:"ebpf"`
	// DNS is a comma- or semicolon-separated list injected into guest network
	// configuration by the boot protocol.
	DNS string `mapstructure:"dns"`
	// Scope is an optional two-character installation identifier used to isolate
	// host TAP device prefixes.
	Scope string `mapstructure:"scope"`
	// CleanupTimeout bounds detached compensation after caller cancellation.
	CleanupTimeout time.Duration `mapstructure:"cleanup_timeout"`
	// GuestAgentTimeout bounds clone's wait for a restored guest agent.
	GuestAgentTimeout time.Duration `mapstructure:"guest_agent_timeout"`
}

// EBPF contains installation-wide eBPF networking settings.
type EBPF struct {
	// Subnet reserves unique host endpoints; guests retain template-local IPs.
	Subnet string `mapstructure:"subnet"`
	// PinDir holds kernel objects across CLI invocations; empty derives a root-specific path.
	PinDir string `mapstructure:"pin_dir"`
	// TAPPoolSize prebuilds idle devices per primary queue shape. Zero disables
	// the pool without changing the number of sandboxes the node can run.
	TAPPoolSize int `mapstructure:"tap_pool_size"`
	// TAPPoolQueues selects prebuilt total RX/TX queue counts (default 2, 4).
	TAPPoolQueues []int `mapstructure:"tap_pool_queues"`
}

// DNSServers parses and validates the configured guest DNS server list.
func (n Network) DNSServers() ([]string, error) {
	if strings.TrimSpace(n.DNS) == "" {
		return nil, nil
	}
	var result []string
	for value := range strings.SplitSeq(strings.ReplaceAll(n.DNS, ";", ","), ",") {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if net.ParseIP(value) == nil {
			return nil, fmt.Errorf("invalid DNS server %q", value)
		}
		result = append(result, value)
	}
	return result, nil
}

// NamespacePrefix returns the installation-specific prefix for named network
// namespaces. An empty scope preserves the readable product default.
func (n Network) NamespacePrefix() string {
	if n.Scope == "" {
		return "kumabox-"
	}
	return n.Scope + "-"
}

// VMM contains backend selection and host process policy.
type VMM struct {
	// Default selects the backend for newly created sandboxes.
	Default types.VMMType `mapstructure:"default"`
	// CgroupPoolSize prepares unused UUID-bound scopes for snapshot clones.
	CgroupPoolSize int `mapstructure:"cgroup_pool_size"`
	// CgroupParent contains per-sandbox VMM scopes.
	CgroupParent string `mapstructure:"cgroup_parent"`
	// CgroupCPUs optionally fences the parent cgroup slice to a host CPU list,
	// leaving the remaining cores reserved for the host control plane.
	CgroupCPUs string `mapstructure:"cgroup_cpus"`
	// MemoryOverhead is host cgroup memory.max headroom above guest RAM in bytes
	// (0 uses the 256MiB default; -1 disables memory.max containment).
	MemoryOverhead int64 `mapstructure:"memory_overhead"`
	// MaxPIDs is the minimum per-sandbox cgroup pids.max cap (0 uses 256; -1 disables).
	MaxPIDs int64 `mapstructure:"max_pids"`
	// IODevice optionally pins cgroup v2 io.max to a specific "<major>:<minor>" block device.
	// Empty resolves the backing whole-disk device of Paths.Data automatically.
	IODevice string `mapstructure:"io_device"`
	// Default per-sandbox cgroup v2 io.max ceilings (0 disables; positive enforces).
	IOReadBPS   int64 `mapstructure:"io_read_bps"`
	IOWriteBPS  int64 `mapstructure:"io_write_bps"`
	IOReadIOPS  int64 `mapstructure:"io_read_iops"`
	IOWriteIOPS int64 `mapstructure:"io_write_iops"`
	// Isolation controls host-side VMM privilege drop and file ownership containment.
	Isolation VMMIsolation `mapstructure:"isolation"`
	// CloudHypervisor configures the Cloud Hypervisor adapter.
	CloudHypervisor CloudHypervisor `mapstructure:"cloud_hypervisor"`
}

// VMMIsolationMode selects host-side VMM privilege containment.
type VMMIsolationMode string

const (
	// VMMIsolationOff runs the VMM with the daemon's host identity (default for compatibility).
	VMMIsolationOff VMMIsolationMode = "off"
	// VMMIsolationUnprivileged drops the VMM to a dedicated non-root UID/GID with zero capabilities.
	VMMIsolationUnprivileged VMMIsolationMode = "unprivileged"
)

// VMMIsolation configures host privilege drop for launched VMM processes.
type VMMIsolation struct {
	// Mode selects off (default) or unprivileged.
	Mode VMMIsolationMode `mapstructure:"mode"`
	// UID is the non-root numeric UID used by the VMM when Mode is unprivileged.
	UID uint32 `mapstructure:"uid"`
	// GID is the non-root numeric GID owning shared read-only runtime artifacts.
	GID uint32 `mapstructure:"gid"`
	// KVMGroup is the optional supplementary group name granting /dev/kvm access (default "kvm").
	KVMGroup string `mapstructure:"kvm_group"`
}

// Enabled reports whether unprivileged VMM containment is active.
func (i VMMIsolation) Enabled() bool {
	return i.Mode == VMMIsolationUnprivileged
}

// DefaultIOPolicy projects VMM default block I/O ceilings into a shared value object.
func (v VMM) DefaultIOPolicy() types.IOPolicy {
	return types.IOPolicy{
		ReadBPS:   v.IOReadBPS,
		WriteBPS:  v.IOWriteBPS,
		ReadIOPS:  v.IOReadIOPS,
		WriteIOPS: v.IOWriteIOPS,
	}
}

// Admission configures real-time host resource watermarks enforced before
// creating, starting, cloning, restoring, or snapshotting sandboxes.
type Admission struct {
	// MinFreeMemory reserves at least this many bytes of MemAvailable (0 disables).
	MinFreeMemory int64 `mapstructure:"min_free_memory"`
	// MinFreeDisk reserves at least this many available bytes on Paths.Data (0 disables).
	MinFreeDisk int64 `mapstructure:"min_free_disk"`
	// MinFreeInodes requires at least this many free inodes on Paths.Data (0 disables).
	MinFreeInodes uint64 `mapstructure:"min_free_inodes"`
	// MaxRunning caps concurrent starting/running sandboxes on this node (0 unlimited).
	MaxRunning int `mapstructure:"max_running"`
	// MaxMemoryPSI rejects new work when /proc/pressure/memory some avg10 exceeds this percent (0 disables).
	MaxMemoryPSI float64 `mapstructure:"max_memory_psi"`
	// MaxIOPSI rejects new work when /proc/pressure/io full avg10 exceeds this percent (0 disables).
	MaxIOPSI float64 `mapstructure:"max_io_psi"`
	// ProbeInterval bounds how long host memory/disk/PSI samples are cached (default 100ms).
	ProbeInterval time.Duration `mapstructure:"probe_interval"`
}

// CloudHypervisor contains executable and bounded lifecycle waits.
type CloudHypervisor struct {
	// SnapshotDelta selects the optional CH_DELTA extension for incremental requests.
	SnapshotDelta bool `mapstructure:"snapshot_delta"`
	// Binary is the cloud-hypervisor executable name or absolute path.
	Binary string `mapstructure:"binary"`
	// StartupTimeout bounds process and API readiness.
	StartupTimeout time.Duration `mapstructure:"startup_timeout"`
	// StopGrace bounds the identity-checked SIGTERM to SIGKILL window.
	StopGrace time.Duration `mapstructure:"stop_grace"`
	// AbortGrace bounds failed-launch process termination.
	AbortGrace time.Duration `mapstructure:"abort_grace"`
	// NoWatchdog omits --watchdog to avoid periodic idle wakeups in dense fleets.
	NoWatchdog bool `mapstructure:"no_watchdog"`
	// DiskQueueSize sets the virtio-blk ring depth (power of two in 16..1024; 0 uses 512).
	DiskQueueSize int `mapstructure:"disk_queue_size"`
}

// Default returns the operational defaults used when no higher-precedence
// source supplies a value.
func Default() Config {
	return Config{
		PoolRefillWorkers: 1,
		Paths:             storage.DefaultRoots(),
		Images: Images{
			EROFSBinary: "mkfs.erofs", Parallelism: min(4, max(1, runtime.NumCPU())),
			LayerSize: 8 << 30, UnpackedSize: 16 << 30, BootSize: 512 << 20, ArchiveSize: 32 << 30,
		},
		Metadata:  Metadata{BusyTimeout: 50 * time.Millisecond, RetryLimit: 5 * time.Second},
		Snapshots: Snapshots{AccessFlushInterval: 250 * time.Millisecond, AccessBufferSize: 4096},
		Sandbox:   Sandbox{Ext4Binary: "mkfs.ext4", CleanupTimeout: 10 * time.Second, StopTimeout: types.DefaultStopTimeout, MachineIDSync: true},
		Network: Network{
			EBPF: EBPF{Subnet: "10.89.0.0/16"},
			DNS:  "8.8.8.8,1.1.1.1", CleanupTimeout: 30 * time.Second, GuestAgentTimeout: 20 * time.Second,
		},
		VMM: VMM{
			Default: types.VMMCloudHypervisor, CgroupParent: "/sys/fs/cgroup/kumabox.slice",
			MemoryOverhead: 256 << 20, MaxPIDs: 256,
			Isolation: VMMIsolation{Mode: VMMIsolationOff, KVMGroup: "kvm"},
			CloudHypervisor: CloudHypervisor{
				Binary: "cloud-hypervisor", StartupTimeout: 10 * time.Second,
				StopGrace: 35 * time.Second, AbortGrace: 3 * time.Second,
				DiskQueueSize: 512,
			},
		},
		Admission: Admission{
			ProbeInterval: 100 * time.Millisecond,
		},
	}
}

// Validate normalizes roots and rejects incomplete or unbounded policy before
// any module creates host resources.
func (c *Config) Validate() error {
	if c == nil {
		return errors.New("config is required")
	}
	paths, err := c.Paths.Validate()
	if err != nil {
		return fmt.Errorf("paths: %w", err)
	}
	c.Paths = paths
	if c.Client.Socket != "" && !filepath.IsAbs(c.Client.Socket) {
		return errors.New("client socket must be an absolute path")
	}
	if strings.TrimSpace(c.Images.EROFSBinary) == "" || c.Images.Parallelism <= 0 ||
		!validSize(c.Images.LayerSize) || !validSize(c.Images.UnpackedSize) ||
		!validSize(c.Images.BootSize) || !validSize(c.Images.ArchiveSize) {
		return errors.New("images requires an EROFS binary, positive parallelism, and positive bounded size limits")
	}
	if c.Metadata.BusyTimeout <= 0 || c.Metadata.RetryLimit <= 0 {
		return errors.New("metadata timeouts must be positive")
	}
	if c.PoolRefillWorkers < 1 || c.PoolRefillWorkers > 16 {
		return errors.New("pool_refill_workers must be 1..16")
	}
	if n := c.Snapshots.GoldenPoolSize; n < 0 || n > 64 || (n > 0 && strings.TrimSpace(c.Snapshots.Golden) == "") {
		return errors.New("snapshots.golden_pool_size must be 0..64 and requires snapshots.golden when enabled")
	}
	if c.Snapshots.MetadataCacheSize < 0 || c.Snapshots.MetadataCacheSize > 256 {
		return errors.New("snapshots.metadata_cache_size must be 0..256")
	}
	if c.Snapshots.AccessFlushInterval < 0 || c.Snapshots.AccessBufferSize <= 0 {
		return errors.New("snapshot access interval must be nonnegative and buffer size positive")
	}
	if c.Sandbox.ExecIdleTimeout < 0 {
		return errors.New("sandbox.exec_idle_timeout cannot be negative")
	}
	if c.Sandbox.DiskPoolSize < 0 || c.Sandbox.DiskPoolSize > 64 || c.VMM.CgroupPoolSize < 0 || c.VMM.CgroupPoolSize > 256 {
		return errors.New("sandbox.disk_pool_size must be 0..64 and vmm.cgroup_pool_size must be 0..256")
	}
	if strings.TrimSpace(c.Sandbox.Ext4Binary) == "" || c.Sandbox.CleanupTimeout <= 0 || c.Sandbox.StopTimeout <= 0 {
		return errors.New("sandbox requires an ext4 binary and positive cleanup and stop timeouts")
	}
	if c.Network.CleanupTimeout <= 0 || c.Network.GuestAgentTimeout <= 0 {
		return errors.New("network cleanup and guest agent timeouts must be positive")
	}
	if c.Network.EBPF.PinDir != "" && !filepath.IsAbs(c.Network.EBPF.PinDir) {
		return errors.New("eBPF pin directory must be absolute")
	}
	if c.Network.EBPF.TAPPoolSize < 0 || c.Network.EBPF.TAPPoolSize > 64 {
		return errors.New("eBPF TAP pool size must be between 0 and 64")
	}
	poolQueues := c.Network.EBPF.TAPPoolQueues
	if len(poolQueues) == 0 {
		poolQueues = []int{2, 4}
	}
	seenQueues := make(map[int]bool, len(poolQueues))
	for _, queues := range poolQueues {
		if queues < 2 || queues > 256 || queues%2 != 0 || seenQueues[queues] {
			return errors.New("eBPF TAP pool queue counts must be distinct even values between 2 and 256")
		}
		seenQueues[queues] = true
	}
	if c.Network.EBPF.TAPPoolSize*len(poolQueues) > 256 {
		return errors.New("eBPF TAP pool may retain at most 256 idle devices")
	}
	if _, err := c.Network.DNSServers(); err != nil {
		return fmt.Errorf("network DNS: %w", err)
	}
	if c.Network.Scope != "" {
		if len(c.Network.Scope) != 2 {
			return errors.New("network scope must contain exactly two ASCII letters or digits")
		}
		for _, character := range c.Network.Scope {
			if (character < 'a' || character > 'z') && (character < 'A' || character > 'Z') && (character < '0' || character > '9') {
				return errors.New("network scope must contain exactly two ASCII letters or digits")
			}
		}
	}
	if err := c.VMM.Default.Validate(); err != nil {
		return fmt.Errorf("vmm default: %w", err)
	}
	if strings.TrimSpace(c.VMM.CgroupParent) == "" {
		return errors.New("vmm cgroup parent must not be empty")
	}
	if err := types.ValidateCPUSet(c.VMM.CgroupCPUs); err != nil {
		return fmt.Errorf("vmm cgroup_cpus: %w", err)
	}
	if c.VMM.MemoryOverhead < -1 {
		return errors.New("vmm memory_overhead must be -1 (disabled), 0 (default), or positive")
	}
	if c.VMM.MaxPIDs < -1 {
		return errors.New("vmm max_pids must be -1 (disabled), 0 (default), or positive")
	}
	if err := types.ValidateIODevice(c.VMM.IODevice); err != nil {
		return fmt.Errorf("vmm io_device: %w", err)
	}
	if err := c.VMM.DefaultIOPolicy().Validate(); err != nil {
		return fmt.Errorf("vmm io defaults: %w", err)
	}
	switch c.VMM.Isolation.Mode {
	case "", VMMIsolationOff:
	case VMMIsolationUnprivileged:
		if c.VMM.Isolation.UID == 0 || c.VMM.Isolation.GID == 0 {
			return errors.New("vmm isolation unprivileged mode requires non-zero uid and gid")
		}
	default:
		return fmt.Errorf("unsupported vmm isolation mode %q: use off or unprivileged", c.VMM.Isolation.Mode)
	}
	if c.Admission.MinFreeMemory < 0 || c.Admission.MinFreeDisk < 0 || c.Admission.MaxRunning < 0 {
		return errors.New("admission memory, disk, and max_running limits must be nonnegative")
	}
	if c.Admission.MaxMemoryPSI < 0 || c.Admission.MaxMemoryPSI > 100 || c.Admission.MaxIOPSI < 0 || c.Admission.MaxIOPSI > 100 {
		return errors.New("admission PSI thresholds must be between 0 and 100")
	}
	if c.Admission.ProbeInterval < 0 {
		return errors.New("admission probe_interval must not be negative")
	}
	cloudHypervisor := c.VMM.CloudHypervisor
	if strings.TrimSpace(cloudHypervisor.Binary) == "" || cloudHypervisor.StartupTimeout <= 0 ||
		cloudHypervisor.StopGrace <= 0 || cloudHypervisor.AbortGrace <= 0 {
		return errors.New("cloud hypervisor binary and lifecycle timeouts must be positive")
	}
	if cloudHypervisor.DiskQueueSize != 0 && (cloudHypervisor.DiskQueueSize < 16 || cloudHypervisor.DiskQueueSize > 1024 || cloudHypervisor.DiskQueueSize&(cloudHypervisor.DiskQueueSize-1) != 0) {
		return errors.New("cloud hypervisor disk_queue_size must be a power of two between 16 and 1024")
	}
	return nil
}

func validSize(value int64) bool { return value > 0 && value < 1<<63-1 }

// Loader resolves defaults, one explicit file, environment variables, and
// bound flags using an invocation-local Viper instance.
type Loader struct {
	resolver *viper.Viper
}

// NewLoader creates an isolated loader. It never searches implicit config
// locations, so privileged commands cannot consume an unrelated working-tree file.
func NewLoader() *Loader {
	resolver := viper.New()
	resolver.SetEnvPrefix(environmentPrefix)
	resolver.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	resolver.AutomaticEnv()
	defaults := Default()
	for key, value := range map[string]any{
		"timings":             defaults.Timings,
		"pool_refill_workers": defaults.PoolRefillWorkers,
		"client.socket":       "",
		"paths.data":          defaults.Paths.Data, "paths.run": defaults.Paths.Run, "paths.log": defaults.Paths.Log,
		"images.erofs_binary": defaults.Images.EROFSBinary, "images.parallelism": defaults.Images.Parallelism,
		"images.layer_size": defaults.Images.LayerSize, "images.unpacked_size": defaults.Images.UnpackedSize,
		"images.boot_size": defaults.Images.BootSize, "images.archive_size": defaults.Images.ArchiveSize,
		"metadata.busy_timeout": defaults.Metadata.BusyTimeout, "metadata.retry_limit": defaults.Metadata.RetryLimit,
		"snapshots.golden": defaults.Snapshots.Golden, "snapshots.golden_pool_size": defaults.Snapshots.GoldenPoolSize,
		"snapshots.metadata_cache_size":   defaults.Snapshots.MetadataCacheSize,
		"snapshots.access_flush_interval": defaults.Snapshots.AccessFlushInterval,
		"snapshots.access_buffer_size":    defaults.Snapshots.AccessBufferSize,
		"sandbox.disk_pool_size":          defaults.Sandbox.DiskPoolSize,
		"vmm.cgroup_pool_size":            defaults.VMM.CgroupPoolSize,
		"sandbox.ext4_binary":             defaults.Sandbox.Ext4Binary, "sandbox.cleanup_timeout": defaults.Sandbox.CleanupTimeout,
		"sandbox.stop_timeout":      defaults.Sandbox.StopTimeout,
		"sandbox.exec_idle_timeout": defaults.Sandbox.ExecIdleTimeout,
		"sandbox.machine_id_sync":   defaults.Sandbox.MachineIDSync,
		"network.ebpf.subnet":       defaults.Network.EBPF.Subnet, "network.ebpf.pin_dir": defaults.Network.EBPF.PinDir,
		"network.ebpf.tap_pool_size":   defaults.Network.EBPF.TAPPoolSize,
		"network.ebpf.tap_pool_queues": []int{2, 4},
		"network.dns":                  defaults.Network.DNS, "network.scope": defaults.Network.Scope,
		"network.cleanup_timeout": defaults.Network.CleanupTimeout, "network.guest_agent_timeout": defaults.Network.GuestAgentTimeout,
		"vmm.default": defaults.VMM.Default, "vmm.cgroup_parent": defaults.VMM.CgroupParent,
		"vmm.cgroup_cpus": defaults.VMM.CgroupCPUs, "vmm.memory_overhead": defaults.VMM.MemoryOverhead, "vmm.max_pids": defaults.VMM.MaxPIDs,
		"vmm.io_device": defaults.VMM.IODevice, "vmm.io_read_bps": defaults.VMM.IOReadBPS, "vmm.io_write_bps": defaults.VMM.IOWriteBPS,
		"vmm.io_read_iops": defaults.VMM.IOReadIOPS, "vmm.io_write_iops": defaults.VMM.IOWriteIOPS,
		"vmm.isolation.mode": defaults.VMM.Isolation.Mode, "vmm.isolation.uid": defaults.VMM.Isolation.UID,
		"vmm.isolation.gid": defaults.VMM.Isolation.GID, "vmm.isolation.kvm_group": defaults.VMM.Isolation.KVMGroup,
		"vmm.cloud_hypervisor.binary":          defaults.VMM.CloudHypervisor.Binary,
		"vmm.cloud_hypervisor.startup_timeout": defaults.VMM.CloudHypervisor.StartupTimeout,
		"vmm.cloud_hypervisor.stop_grace":      defaults.VMM.CloudHypervisor.StopGrace,
		"vmm.cloud_hypervisor.abort_grace":     defaults.VMM.CloudHypervisor.AbortGrace,
		"vmm.cloud_hypervisor.no_watchdog":     defaults.VMM.CloudHypervisor.NoWatchdog,
		"vmm.cloud_hypervisor.snapshot_delta":  defaults.VMM.CloudHypervisor.SnapshotDelta,
		"vmm.cloud_hypervisor.disk_queue_size": defaults.VMM.CloudHypervisor.DiskQueueSize,
		"admission.min_free_memory":            defaults.Admission.MinFreeMemory,
		"admission.min_free_disk":              defaults.Admission.MinFreeDisk,
		"admission.min_free_inodes":            defaults.Admission.MinFreeInodes,
		"admission.max_running":                defaults.Admission.MaxRunning,
		"admission.max_memory_psi":             defaults.Admission.MaxMemoryPSI,
		"admission.max_io_psi":                 defaults.Admission.MaxIOPSI,
		"admission.probe_interval":             defaults.Admission.ProbeInterval,
	} {
		resolver.SetDefault(key, value)
	}
	return &Loader{resolver: resolver}
}

// BindFlag gives one Cobra flag precedence over environment, file, and default
// values. Bindings must be completed before Load is called.
func (l *Loader) BindFlag(key string, flag *pflag.Flag) error {
	if l == nil || l.resolver == nil {
		return errors.New("config loader is not initialized")
	}
	if flag == nil {
		return fmt.Errorf("bind config key %q: flag is missing", key)
	}
	return l.resolver.BindPFlag(key, flag)
}

// Load reads one explicitly requested config file and resolves all registered
// sources. An empty path deliberately skips filesystem config discovery.
func (l *Loader) Load(path string) (Config, error) {
	if l == nil || l.resolver == nil {
		return Config{}, errors.New("config loader is not initialized")
	}
	if path != "" {
		l.resolver.SetConfigFile(path)
		if err := l.resolver.ReadInConfig(); err != nil {
			return Config{}, fmt.Errorf("read config %s: %w", path, err)
		}
	}
	var result Config
	if err := l.resolver.UnmarshalExact(&result); err != nil {
		return Config{}, fmt.Errorf("decode config: %w", err)
	}
	if err := result.Validate(); err != nil {
		return Config{}, fmt.Errorf("validate config: %w", err)
	}
	return result, nil
}
