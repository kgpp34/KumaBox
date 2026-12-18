// Package types defines data contracts shared across KumaBox modules.
// It contains resource models and value objects, not service interfaces,
// persistence encodings, or command presentation types.
package types

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/kumabox/kumabox/internal/errdefs"
)

const (
	// DefaultStopTimeout is the guest's normal shutdown window before force termination.
	DefaultStopTimeout = 30 * time.Second
	// DefaultSandboxCPUs is the default virtual CPU count.
	DefaultSandboxCPUs uint32 = 2
	// DefaultSandboxMemory is one gibibyte.
	DefaultSandboxMemory int64 = 1 << 30
	// DefaultSandboxStorage is a ten-gibibyte logical sparse COW disk.
	DefaultSandboxStorage int64 = 10 << 30
	// MinSandboxMemory rejects guests too small for the supported boot path.
	MinSandboxMemory int64 = 512 << 20
	// MinSandboxStorage is the minimum supported COW capacity.
	MinSandboxStorage int64 = 10 << 30
	// MaxSandboxCPUs bounds conversion to host-native integer APIs and unreasonable shapes.
	MaxSandboxCPUs uint32 = 1024
	// MaxSandboxNICs bounds host resource allocation from one create request.
	MaxSandboxNICs = 64
	// MinDataDiskSize is the smallest supported managed data disk.
	MinDataDiskSize int64 = 16 << 20
	// MaxDataDisks bounds devices and snapshot artifacts per sandbox.
	MaxDataDisks = 32
)

// RemoveOptions controls cleanup of a sandbox and its private host resources.
type RemoveOptions struct {
	// Force terminates the owned VMM before removing disks, network and metadata.
	Force bool
}

// StopOptions separates guest shutdown policy from host process termination.
// Zero Timeout uses configured policy; Force skips the guest shutdown window.
type StopOptions struct {
	// Force skips guest shutdown and immediately begins identity-checked termination.
	Force bool
	// Timeout bounds guest shutdown only, not lock acquisition or runtime cleanup.
	Timeout time.Duration
}

// Validate rejects invalid policy before a stop operation changes durable state.
func (o StopOptions) Validate() error {
	if o.Timeout < 0 {
		return errors.New("stop timeout must not be negative")
	}
	return nil
}

var (
	validSandboxName  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)
	validNetworkName  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)
	validDataDiskName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,19}$`)
)

// DiskIOMode controls the host cache policy of a sandbox's writable root disk.
// Automatic selection retains direct I/O for existing sandboxes and snapshots.
type DiskIOMode string

const (
	// DiskIOAuto retains the established writable-root policy.
	DiskIOAuto DiskIOMode = "auto"
	// DiskIODirect bypasses the host page cache for root-disk reads and writes.
	DiskIODirect DiskIOMode = "direct"
	// DiskIOBuffered uses the host page cache without disabling guest flushes.
	DiskIOBuffered DiskIOMode = "buffered"
)

// Validate accepts the zero value for backward-compatible automatic selection.
func (m DiskIOMode) Validate() error {
	switch m {
	case "", DiskIOAuto, DiskIODirect, DiskIOBuffered:
		return nil
	default:
		return fmt.Errorf("invalid disk I/O mode %q: use auto, direct, or buffered", m)
	}
}

// DirectIO resolves the current host cache policy after validation.
func (m DiskIOMode) DirectIO() bool { return m != DiskIOBuffered }

// DataDiskSpec describes a sandbox-owned writable disk. The name is its stable
// guest serial and the only user-controlled part of its backing filename.
type DataDiskSpec struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	FSType string `json:"fstype"`
	// DirectIO overrides the default direct-I/O policy. Nil means automatic.
	DirectIO *bool `json:"direct_io,omitempty"`
}

// Validate rejects unsafe names and unsupported initial filesystem formats.
func (d DataDiskSpec) Validate() error {
	if !validDataDiskName.MatchString(d.Name) || strings.HasPrefix(d.Name, "kumabox-") {
		return fmt.Errorf("invalid data disk name %q", d.Name)
	}
	if d.Size < MinDataDiskSize {
		return fmt.Errorf("data disk %q must be at least %d bytes", d.Name, MinDataDiskSize)
	}
	if d.FSType != "ext4" && d.FSType != "none" {
		return fmt.Errorf("data disk %q filesystem must be ext4 or none", d.Name)
	}
	return nil
}

// DataDiskFile returns the canonical managed backing filename.
func DataDiskFile(name string) string { return "data-" + name + ".raw" }

// DataDiskSerial returns the stable guest-visible disk identity. Keeping the
// serial within 20 bytes preserves the virtio block identification limit.
func DataDiskSerial(name string) string { return name }

// ResolveDataDisks appends new disks to an inherited set, assigning stable
// dataN names only after explicit names have reserved their identities.
func ResolveDataDisks(inherited, additions []DataDiskSpec) ([]DataDiskSpec, error) {
	if len(inherited)+len(additions) > MaxDataDisks {
		return nil, fmt.Errorf("at most %d data disks are supported", MaxDataDisks)
	}
	result := make([]DataDiskSpec, 0, len(inherited)+len(additions))
	used := make(map[string]bool, len(inherited)+len(additions))
	for _, spec := range inherited {
		if err := spec.Validate(); err != nil {
			return nil, fmt.Errorf("invalid inherited data disk %q: %w", spec.Name, err)
		}
		if used[spec.Name] {
			return nil, fmt.Errorf("duplicate inherited data disk %q", spec.Name)
		}
		used[spec.Name] = true
		result = append(result, spec)
	}
	for _, spec := range additions {
		if spec.Name != "" {
			if err := spec.Validate(); err != nil {
				return nil, err
			}
			if used[spec.Name] {
				return nil, fmt.Errorf("duplicate data disk %q", spec.Name)
			}
			used[spec.Name] = true
		}
	}
	index := 1
	for _, spec := range additions {
		if spec.Name == "" {
			for {
				candidate := fmt.Sprintf("data%d", index)
				index++
				if !used[candidate] {
					spec.Name = candidate
					used[candidate] = true
					break
				}
			}
		}
		if err := spec.Validate(); err != nil {
			return nil, err
		}
		result = append(result, spec)
	}
	return result, nil
}

// VMMType identifies the virtual machine monitor that owns a sandbox's
// runtime. It is persisted so every later lifecycle operation selects the same
// backend that created the sandbox.
type VMMType string

const (
	// VMMCloudHypervisor selects the Cloud Hypervisor process adapter.
	VMMCloudHypervisor VMMType = "cloud-hypervisor"
	// VMMFirecracker reserves the stable identity for the future Firecracker adapter.
	VMMFirecracker VMMType = "firecracker"
)

// Validate rejects unknown VMM identities before they reach backend routing.
func (v VMMType) Validate() error {
	switch v {
	case VMMCloudHypervisor, VMMFirecracker:
		return nil
	default:
		return fmt.Errorf("unsupported VMM %q", v)
	}
}

// SandboxState records a durable lifecycle fact. Its zero value is invalid so
// omitted metadata cannot be mistaken for a usable sandbox.
type SandboxState string

const (
	// SandboxStateCreating owns the name, image reference, and any partially prepared disk.
	SandboxStateCreating SandboxState = "creating"
	// SandboxStateCreated means persistent resources are ready and have never been started.
	SandboxStateCreated SandboxState = "created"
	// SandboxStateStarting means a start operation owns runtime preparation.
	SandboxStateStarting SandboxState = "starting"
	// SandboxStateRunning means the owned VMM process passed runtime validation.
	SandboxStateRunning SandboxState = "running"
	// SandboxStateStopping means a stop operation is driving the process toward exit.
	SandboxStateStopping SandboxState = "stopping"
	// SandboxStateStopped means a previously started sandbox has exited.
	SandboxStateStopped SandboxState = "stopped"
	// SandboxStateError retains ownership when cleanup or a lifecycle transition is incomplete.
	SandboxStateError SandboxState = "error"
	// SandboxStateDeleting retains image and resource ownership until removal finishes.
	SandboxStateDeleting SandboxState = "deleting"
)

// SandboxID is a canonical lowercase UUIDv4 used for metadata keys and managed paths.
type SandboxID string

// NewSandboxID generates a UUIDv4 from the operating system's cryptographic random source.
func NewSandboxID() (SandboxID, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate sandbox ID: %w", err)
	}
	value[6] = value[6]&0x0f | 0x40
	value[8] = value[8]&0x3f | 0x80
	encoded := make([]byte, 36)
	hex.Encode(encoded[0:8], value[0:4])
	encoded[8] = '-'
	hex.Encode(encoded[9:13], value[4:6])
	encoded[13] = '-'
	hex.Encode(encoded[14:18], value[6:8])
	encoded[18] = '-'
	hex.Encode(encoded[19:23], value[8:10])
	encoded[23] = '-'
	hex.Encode(encoded[24:36], value[10:16])
	return SandboxID(encoded), nil
}

// ParseSandboxID validates the canonical UUIDv4 representation used by managed paths.
func ParseSandboxID(value string) (SandboxID, error) {
	if len(value) != 36 || value[8] != '-' || value[13] != '-' || value[18] != '-' || value[23] != '-' || value[14] != '4' {
		return "", fmt.Errorf("invalid sandbox ID %q", value)
	}
	compact := value[0:8] + value[9:13] + value[14:18] + value[19:23] + value[24:36]
	decoded, err := hex.DecodeString(compact)
	if err != nil || len(decoded) != 16 || decoded[8]&0xc0 != 0x80 {
		return "", fmt.Errorf("invalid sandbox ID %q", value)
	}
	for _, char := range value {
		if char >= 'A' && char <= 'F' {
			return "", fmt.Errorf("invalid sandbox ID %q", value)
		}
	}
	return SandboxID(value), nil
}

// String returns the canonical identifier.
func (id SandboxID) String() string { return string(id) }

// SandboxConfig is the immutable resource request stored with a sandbox.
type SandboxConfig struct {
	// Name is the human-readable lookup key and is never used as a path component.
	Name string
	// CPUs is the number of virtual CPUs exposed to the guest.
	CPUs uint32
	// CPUPolicy controls host CPU scheduling independently of the guest topology.
	CPUPolicy CPUPolicy
	// IOPolicy controls host cgroup v2 block I/O ceilings independently of guest disks.
	IOPolicy IOPolicy
	// Memory is guest memory in bytes.
	Memory int64
	// SharedMemory enables host-backed guest RAM required by runtime virtio-fs.
	// It is fixed for the lifetime of the sandbox and inherited by snapshots.
	SharedMemory bool
	// HugePages uses host hugetlb pages; captured memory restores by eager copy.
	HugePages bool
	// Mergeable opts private guest RAM into host KSM; the host owns KSM tuning.
	Mergeable bool
	// NoBalloon omits the balloon device; otherwise its initial target is 25% of RAM.
	NoBalloon bool
	// Storage is the logical size of the sparse ext4 COW disk in bytes.
	Storage int64
	// COWIOMode is inherited by snapshots and clones, including later cold starts.
	COWIOMode DiskIOMode
	// NICs is the current network interface count; zero disables networking.
	NICs int
	// NetworkName selects one CNI conflist or the bridge device when
	// NetworkBackend is bridge. Empty selects the provider default and is
	// replaced by the resolved name when creation commits.
	NetworkName string
	// NetworkBackend selects the provider for a newly created sandbox. Empty
	// uses the service default and is replaced by the selected backend when
	// creation commits.
	NetworkBackend NetworkBackend
	// BridgeStatic opts a bridge sandbox into host-side static IPAM. The default
	// bridge mode uses DHCP from the bridge, matching Cocoon.
	BridgeStatic bool
	// NetworkPolicy defines optional per-sandbox IPv4 egress rules enforced by the eBPF backend.
	NetworkPolicy *NetworkPolicy
	// DataDisks are additional sandbox-owned writable disks in attachment order.
	DataDisks []DataDiskSpec
}

// SameGuest compares persisted guest shape and identity while ignoring host
// scheduling policy. Restoring memory must not reapply a source-host CPU set.
func (c SandboxConfig) SameGuest(other SandboxConfig) bool {
	if c.Name != other.Name || c.CPUs != other.CPUs || c.Memory != other.Memory ||
		c.SharedMemory != other.SharedMemory || c.HugePages != other.HugePages ||
		c.Mergeable != other.Mergeable || c.NoBalloon != other.NoBalloon ||
		c.Storage != other.Storage || c.COWIOMode.DirectIO() != other.COWIOMode.DirectIO() ||
		c.NICs != other.NICs || c.NetworkName != other.NetworkName ||
		c.effectiveNetworkBackend() != other.effectiveNetworkBackend() || c.BridgeStatic != other.BridgeStatic || len(c.DataDisks) != len(other.DataDisks) {
		return false
	}
	for index, disk := range c.DataDisks {
		right := other.DataDisks[index]
		if disk.Name != right.Name || disk.Size != right.Size || disk.FSType != right.FSType ||
			(disk.DirectIO == nil) != (right.DirectIO == nil) {
			return false
		}
		if disk.DirectIO != nil && *disk.DirectIO != *right.DirectIO {
			return false
		}
	}
	return true
}

// effectiveNetworkBackend resolves an omitted backend selector to the default
// host eBPF backend.
func (c SandboxConfig) effectiveNetworkBackend() NetworkBackend {
	if c.NetworkBackend == "" {
		return NetworkBackendEBPF
	}
	return c.NetworkBackend
}

// ValidSandboxName checks the same name syntax for single and batch reservations.
func ValidSandboxName(name string) bool { return validSandboxName.MatchString(name) }

// Validate enforces the resource and naming contract before any persistent change.
func (c SandboxConfig) Validate() error {
	if err := c.COWIOMode.Validate(); err != nil {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
	}
	if !ValidSandboxName(c.Name) {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, fmt.Errorf("sandbox name %q must match %s", c.Name, validSandboxName))
	}
	if c.CPUs == 0 || c.CPUs > MaxSandboxCPUs {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, fmt.Errorf("CPU count must be between 1 and %d", MaxSandboxCPUs))
	}
	if _, err := c.CPUPolicy.Resolve(c.CPUs); err != nil {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
	}
	if err := c.IOPolicy.Validate(); err != nil {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
	}
	if c.Mergeable && (c.HugePages || c.SharedMemory) {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, errors.New("mergeable requires private memory without hugepages or shared-memory"))
	}
	if c.Memory < MinSandboxMemory {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, fmt.Errorf("memory must be at least %d bytes", MinSandboxMemory))
	}
	if c.Storage < MinSandboxStorage {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, fmt.Errorf("storage must be at least %d bytes", MinSandboxStorage))
	}
	if c.NICs < 0 || c.NICs > MaxSandboxNICs {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, fmt.Errorf("NIC count must be between 0 and %d", MaxSandboxNICs))
	}
	if c.NetworkBackend != "" {
		if err := c.NetworkBackend.Validate(); err != nil {
			return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
		}
	}
	if c.NetworkBackend == NetworkBackendBridge {
		// The bridge policy survives an offline clone or a resize to zero NICs
		// so later hotplug can use the same backend and segment.
		if c.NetworkName == "" {
			return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, errors.New("bridge networking requires a bridge device"))
		}
		if len(c.NetworkName) > 15 {
			return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, fmt.Errorf("bridge device %q exceeds the Linux interface name limit", c.NetworkName))
		}
	}
	if c.NetworkName != "" && !validNetworkName.MatchString(c.NetworkName) {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, fmt.Errorf("network name %q must match %s", c.NetworkName, validNetworkName))
	}
	if err := c.NetworkPolicy.Validate(); err != nil {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
	}
	if !c.NetworkPolicy.IsEmpty() && c.NetworkBackend == NetworkBackendBridge {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, errors.New("network policy requires the ebpf network backend"))
	}
	if len(c.DataDisks) > MaxDataDisks {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, fmt.Errorf("at most %d data disks are supported", MaxDataDisks))
	}
	seenDisks := make(map[string]bool, len(c.DataDisks))
	for _, disk := range c.DataDisks {
		if err := disk.Validate(); err != nil {
			return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
		}
		if seenDisks[disk.Name] {
			return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, fmt.Errorf("duplicate data disk %q", disk.Name))
		}
		seenDisks[disk.Name] = true
	}
	return nil
}

// Command describes one process invocation inside a running sandbox. It is a
// shared value object rather than a guest-agent frame or CLI input model.
type Command struct {
	// Args contains the executable followed by its arguments. KumaBox never
	// inserts a shell between this list and the guest process.
	Args []string
	// Env contains caller-provided environment overrides by variable name.
	Env map[string]string
	// Cwd selects an absolute guest working directory. Empty inherits the agent's directory.
	Cwd string
	// User selects an existing guest username or numeric UID. Empty inherits the agent identity.
	User string
	// PTY allocates a Linux pseudoterminal for a detached/interactive process.
	PTY bool
	// Cols and Rows configure the initial PTY dimensions when PTY is true (default 80x24).
	Cols uint16
	Rows uint16
	// Stdin keeps a writable stdin pipe open for a detached process.
	// PTY processes always accept stdin via the PTY master.
	Stdin bool
}

// Validate rejects malformed commands before a guest-agent connection opens.
func (c Command) Validate() error {
	if !c.PTY && (c.Cols != 0 || c.Rows != 0) {
		return errors.New("terminal cols and rows require pty mode")
	}
	if c.Cwd != "" && (!filepath.IsAbs(c.Cwd) || strings.IndexByte(c.Cwd, 0) >= 0) {
		return errors.New("working directory must be an absolute path without NUL bytes")
	}
	if strings.ContainsAny(c.User, ":\x00\r\n") {
		return errors.New("user must be a guest username or UID without ':' or control characters")
	}
	if len(c.Args) == 0 || c.Args[0] == "" {
		return errors.New("COMMAND must not be empty")
	}
	for _, argument := range c.Args {
		if strings.IndexByte(argument, 0) >= 0 {
			return errors.New("command arguments must not contain NUL bytes")
		}
	}
	for key, value := range c.Env {
		if key == "" {
			return errors.New("environment variable name must not be empty")
		}
		if strings.ContainsAny(key, "=\x00") {
			return fmt.Errorf("environment variable name %q must not contain '=' or NUL bytes", key)
		}
		if strings.IndexByte(value, 0) >= 0 {
			return fmt.Errorf("environment variable %q must not contain NUL bytes", key)
		}
	}
	return nil
}

// SandboxFailure records why an intermediate sandbox still owns resources and needs inspection.
type SandboxFailure struct {
	// Phase locates the failed operation step.
	Phase string
	// Message is diagnostic text for operators and is not a stable error code.
	Message string
}

// Sandbox is the durable resource aggregate guarded by a generation compare-and-swap.
type Sandbox struct {
	// ID is the immutable metadata and filesystem identity.
	ID SandboxID
	// Config is the immutable requested guest shape.
	Config SandboxConfig
	// ImageDigest pins the exact manifest independently of a mutable local alias.
	ImageDigest Digest
	// VMM selects the backend that owns this sandbox's runtime artifacts.
	VMM VMMType
	// Network is the resolved provider-to-VMM handoff. It remains empty while a
	// networked sandbox is still Creating and cleanup may be incomplete.
	Network NetworkSetup
	// State controls which operations may consume owned resources.
	State SandboxState
	// Generation increments on every state transition and fences stale operations.
	Generation uint64
	// Failure is present only when SandboxStateError retains incomplete work.
	Failure *SandboxFailure
	// CreatedAt is the first successful identity reservation time.
	CreatedAt time.Time
	// UpdatedAt is the latest committed transition time.
	UpdatedAt time.Time
}

// Validate rejects incomplete sandbox data before adapters persist or return it.
func (s Sandbox) Validate() error {
	if _, err := ParseSandboxID(s.ID.String()); err != nil {
		return err
	}
	if err := s.Config.Validate(); err != nil {
		return err
	}
	if s.ImageDigest.IsZero() || s.Generation == 0 || s.CreatedAt.IsZero() || s.UpdatedAt.IsZero() {
		return errors.New("sandbox image, generation, and timestamps must be set")
	}
	if err := s.VMM.Validate(); err != nil {
		return err
	}
	if err := s.Network.Validate(); err != nil {
		return err
	}
	// A zero-NIC sandbox may retain an empty namespace so a running VMM can
	// attach its first NIC without moving the process between namespaces.
	if s.Config.NICs == 0 && len(s.Network.Interfaces) != 0 {
		return errors.New("sandbox without NICs must not contain interfaces")
	}
	// Creating reserves the requested network policy before host resources
	// exist. Later states must retain an actual owner even at zero NICs.
	if s.State != SandboxStateCreating && s.Config.NICs == 0 && s.Network.Backend == "" && s.Config.NetworkName != "" {
		return errors.New("sandbox without a network owner must not retain a network name")
	}
	if s.Network.Backend != "" {
		if s.Config.NetworkBackend != "" && s.Network.Backend != s.Config.NetworkBackend {
			return errors.New("sandbox network backend differs from the requested backend")
		}
		if len(s.Network.Interfaces) != s.Config.NICs {
			return fmt.Errorf("sandbox has %d network interfaces, expected %d", len(s.Network.Interfaces), s.Config.NICs)
		}
		for _, networkInterface := range s.Network.Interfaces {
			if networkInterface.Network != s.Config.NetworkName {
				return errors.New("sandbox network interface differs from the resolved network name")
			}
		}
	} else if s.Config.NICs > 0 {
		switch s.State {
		case SandboxStateCreating, SandboxStateError, SandboxStateDeleting:
		default:
			return errors.New("networked sandbox state requires resolved network setup")
		}
	}
	switch s.State {
	case SandboxStateCreating, SandboxStateCreated, SandboxStateStarting, SandboxStateRunning,
		SandboxStateStopping, SandboxStateStopped, SandboxStateError, SandboxStateDeleting:
	default:
		return fmt.Errorf("invalid sandbox state %q", s.State)
	}
	if (s.State == SandboxStateError) != (s.Failure != nil) {
		return errors.New("sandbox failure must be present only in error state")
	}
	return nil
}
