package types

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

var (
	validSnapshotName      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,62}$`)
	validSnapshotPinHolder = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/@-]{0,127}$`)
)

// MemoryRestoreMode selects how a VMM loads captured guest RAM. It is launch
// policy, not snapshot identity, and is never inherited from the source VM.
type MemoryRestoreMode string

const (
	// MemoryRestoreAuto selects a compatible mode for the captured memory.
	MemoryRestoreAuto MemoryRestoreMode = "auto"
	// MemoryRestoreCopy loads all captured RAM before resuming the guest.
	MemoryRestoreCopy MemoryRestoreMode = "copy"
	// MemoryRestoreOnDemand loads pages on their first guest access.
	MemoryRestoreOnDemand MemoryRestoreMode = "ondemand"
	// MemoryRestoreMmap shares clean snapshot pages through private mappings.
	MemoryRestoreMmap MemoryRestoreMode = "mmap"
)

// Validate accepts the zero value as automatic selection for existing callers.
func (m MemoryRestoreMode) Validate() error {
	switch m {
	case "", MemoryRestoreAuto, MemoryRestoreCopy, MemoryRestoreOnDemand, MemoryRestoreMmap:
		return nil
	default:
		return fmt.Errorf("invalid memory restore mode %q: use auto, copy, ondemand, or mmap", m)
	}
}

// SnapshotKind distinguishes full memory+disk captures from disk-only captures.
type SnapshotKind string

const (
	// SnapshotKindFull captures both VMM memory/device state and writable disks.
	SnapshotKindFull SnapshotKind = "full"
	// SnapshotKindFilesystem captures only writable COW and data disks without
	// dumping guest RAM. Restores and clones cold-boot from those disks.
	SnapshotKindFilesystem SnapshotKind = "filesystem"
)

// Validate accepts empty (normalized to full), full, or filesystem.
func (k SnapshotKind) Validate() error {
	switch k {
	case "", SnapshotKindFull, SnapshotKindFilesystem:
		return nil
	default:
		return fmt.Errorf("invalid snapshot kind %q: use full or filesystem", k)
	}
}

// SnapshotID is the immutable UUIDv4 identity of one captured sandbox state.
type SnapshotID string

// NewSnapshotID generates a snapshot identity from the same cryptographic UUID
// source used for sandboxes.
func NewSnapshotID() (SnapshotID, error) {
	id, err := NewSandboxID()
	return SnapshotID(id), err
}

// ParseSnapshotID validates the canonical UUIDv4 representation.
func ParseSnapshotID(value string) (SnapshotID, error) {
	if _, err := ParseSandboxID(value); err != nil {
		return "", fmt.Errorf("invalid snapshot ID %q", value)
	}
	return SnapshotID(value), nil
}

// String returns the canonical snapshot identifier.
func (id SnapshotID) String() string { return string(id) }

// Snapshot is the durable description of one complete VMM and writable-disk
// capture. Immutable image layers remain pinned by ImageDigest.
type Snapshot struct {
	// ID is the immutable metadata and artifact directory identity.
	ID SnapshotID
	// Name is an optional human-readable lookup key.
	Name string
	// Kind distinguishes full memory+disk captures from filesystem-only captures.
	// Empty defaults to SnapshotKindFull for backward compatibility.
	Kind SnapshotKind `json:"kind,omitempty"`
	// Description is optional operator context.
	Description string
	// SandboxID identifies the source lineage accepted by restore.
	SandboxID SandboxID
	// SourceGeneration is the Running generation captured by this snapshot.
	SourceGeneration uint64
	// ImageDigest pins the immutable image layers required by the sandbox.
	ImageDigest Digest
	// RegistryReference records a known OCI pull source for another host.
	// The recorded digest, rather than a mutable tag, is used when pulling.
	RegistryReference string
	// VMM selects the adapter capable of restoring the native snapshot.
	VMM VMMType
	// Config is the source sandbox resource and network request.
	Config SandboxConfig
	// Size is the allocated snapshot artifact size in bytes.
	Size int64
	// CreatedAt records when capture was requested.
	CreatedAt time.Time
	// LastAccessedAt records the latest successful restore, clone, or export.
	// Older records default to CreatedAt when decoded from metadata.
	LastAccessedAt time.Time
}

// EffectiveKind returns the normalized snapshot kind (defaulting empty to full).
func (s Snapshot) EffectiveKind() SnapshotKind {
	if s.Kind == SnapshotKindFilesystem {
		return SnapshotKindFilesystem
	}
	return SnapshotKindFull
}

// IsFilesystemOnly reports whether this snapshot captures disks without VMM RAM.
func (s Snapshot) IsFilesystemOnly() bool {
	return s.Kind == SnapshotKindFilesystem
}

// Validate rejects snapshot facts that cannot safely drive lookup or restore.
func (s Snapshot) Validate() error {
	if _, err := ParseSnapshotID(s.ID.String()); err != nil {
		return err
	}
	if err := s.Kind.Validate(); err != nil {
		return err
	}
	if s.Name != "" && !validSnapshotName.MatchString(s.Name) {
		return fmt.Errorf("snapshot name %q must match %s", s.Name, validSnapshotName)
	}
	if _, err := ParseSandboxID(s.SandboxID.String()); err != nil {
		return err
	}
	if s.SourceGeneration == 0 {
		return errors.New("snapshot source generation must be positive")
	}
	if _, err := ParseDigest(s.ImageDigest.String()); err != nil {
		return err
	}
	if len(s.RegistryReference) > 512 || strings.ContainsAny(s.RegistryReference, "\x00\r\n\t") {
		return errors.New("snapshot registry reference is invalid")
	}
	if err := s.VMM.Validate(); err != nil {
		return err
	}
	if err := s.Config.Validate(); err != nil {
		return err
	}
	if s.Size < 0 || s.CreatedAt.IsZero() {
		return errors.New("snapshot size must be non-negative and creation time must be set")
	}
	return nil
}

// SnapshotPinOptions describes one durable external pin applied to a snapshot.
type SnapshotPinOptions struct {
	// Holder uniquely identifies the external reference owner within a snapshot
	// (for example "template:python-3.12"). Repeated Pin/Unpin calls with the
	// same holder are idempotent.
	Holder string `json:"holder"`
	// Reason is optional operator context recorded alongside the pin.
	Reason string `json:"reason,omitempty"`
}

// Validate checks the pin request fields before touching metadata.
func (o SnapshotPinOptions) Validate() error {
	if err := ValidateSnapshotPinHolder(o.Holder); err != nil {
		return err
	}
	return ValidateSnapshotPinReason(o.Reason)
}

// SnapshotPin records one durable external reference that prevents a snapshot
// from being removed or evicted by LRU GC until explicitly released.
type SnapshotPin struct {
	SnapshotID SnapshotID `json:"snapshot_id"`
	Holder     string     `json:"holder"`
	Reason     string     `json:"reason,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
}

// Validate rejects malformed pin metadata before persistence or display.
func (p SnapshotPin) Validate() error {
	if _, err := ParseSnapshotID(p.SnapshotID.String()); err != nil {
		return err
	}
	if err := ValidateSnapshotPinHolder(p.Holder); err != nil {
		return err
	}
	if err := ValidateSnapshotPinReason(p.Reason); err != nil {
		return err
	}
	if p.CreatedAt.IsZero() {
		return errors.New("snapshot pin creation time must be set")
	}
	return nil
}

// ValidateSnapshotPinHolder enforces a bounded, URL- and key-safe holder ID.
func ValidateSnapshotPinHolder(holder string) error {
	if !validSnapshotPinHolder.MatchString(holder) || strings.Contains(holder, "..") {
		return fmt.Errorf("snapshot pin holder %q must match %s and must not contain '..'", holder, validSnapshotPinHolder)
	}
	return nil
}

// ValidateSnapshotPinReason bounds optional operator metadata.
func ValidateSnapshotPinReason(reason string) error {
	if len(reason) > 256 || strings.ContainsAny(reason, "\x00\r\n\t") {
		return errors.New("snapshot pin reason is invalid")
	}
	return nil
}
