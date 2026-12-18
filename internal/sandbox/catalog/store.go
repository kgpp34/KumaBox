// Package catalog persists sandbox records, names, and image usage in shared metadata.
// It owns encoding and transaction rules; application orchestration and disk I/O
// remain in their dedicated packages.
package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kumabox/kumabox/internal/errdefs"
	"github.com/kumabox/kumabox/internal/metadata"
	"github.com/kumabox/kumabox/internal/types"
)

const (
	// CollectionSandboxes stores one aggregate per immutable sandbox ID.
	CollectionSandboxes metadata.Collection = "sandboxes"
	// CollectionNames maps a user-facing name to one sandbox ID.
	CollectionNames metadata.Collection = "sandbox_names"
)

// Collections declares the record sets required by this adapter.
func Collections() []metadata.Collection {
	return []metadata.Collection{CollectionSandboxes, CollectionNames}
}

// ImageReader resolves an image inside the caller's metadata transaction.
// Implementations must use reader directly and must not open a nested transaction.
type ImageReader interface {
	Resolve(context.Context, metadata.Reader, string) (types.Image, error)
}

// Store adapts a shared metadata engine to sandbox persistence operations.
// It neither owns the engine nor modifies sandbox files.
type Store struct {
	// store supplies atomic writes spanning sandbox and image collections.
	store metadata.Store
	// images rechecks an image binding within the reservation transaction.
	images ImageReader
}

// New constructs a sandbox catalog over an existing shared store.
func New(store metadata.Store, imageReader ImageReader) *Store {
	return &Store{store: store, images: imageReader}
}

// recordData is the stable adapter-owned JSON representation of a sandbox aggregate.
type recordData struct {
	// ID must equal the CollectionSandboxes key.
	ID string `json:"id"`
	// Name is the immutable user-facing sandbox name.
	Name string `json:"name"`
	// CPUs is the requested virtual CPU count.
	CPUs uint32 `json:"cpus"`
	// Memory is guest memory in bytes.
	Memory int64 `json:"memory"`
	// SharedMemory enables runtime virtio-fs on the captured VM shape.
	SharedMemory bool `json:"shared_memory,omitempty"`
	// CPUPolicy records host scheduling policy separately from guest shape.
	CPUPolicy types.CPUPolicy `json:"cpu_policy,omitzero"`
	// IOPolicy records host block I/O ceilings separately from guest disks.
	IOPolicy types.IOPolicy `json:"io_policy,omitzero"`
	// HugePages selects hugetlb-backed guest memory.
	HugePages bool `json:"hugepages,omitempty"`
	// Mergeable opts private guest memory into host KSM.
	Mergeable bool `json:"mergeable,omitempty"`
	// NoBalloon omits the default balloon device.
	NoBalloon bool `json:"no_balloon,omitempty"`
	// Storage is logical COW capacity in bytes.
	Storage int64 `json:"storage"`
	// COWIOMode persists host cache policy independently of the raw disk contents.
	COWIOMode types.DiskIOMode `json:"cow_io_mode,omitempty"`
	// DataDisks are managed writable disks in attachment order.
	DataDisks []types.DataDiskSpec `json:"data_disks,omitempty"`
	// NICs is the current network interface count.
	NICs int `json:"nics,omitempty"`
	// NetworkName is the resolved CNI conflist or bridge device name.
	NetworkName string `json:"network_name,omitempty"`
	// NetworkBackend is the requested provider for a newly created sandbox.
	NetworkBackend types.NetworkBackend `json:"network_backend,omitempty"`
	// BridgeStatic selects host-side static IPAM for bridge mode.
	BridgeStatic bool `json:"bridge_static,omitempty"`
	// NetworkPolicy stores optional per-sandbox eBPF egress rules.
	NetworkPolicy *types.NetworkPolicy `json:"network_policy,omitempty"`
	// Network is the resolved provider-to-VMM handoff.
	Network *networkData `json:"network,omitempty"`
	// ImageDigest pins the canonical manifest record.
	ImageDigest string `json:"image_digest"`
	// VMM identifies the backend that owns runtime artifacts. Empty legacy
	// records are decoded as cloud-hypervisor.
	VMM string `json:"vmm,omitempty"`
	// State is explicitly mapped back into the domain enum.
	State string `json:"state"`
	// Generation fences stale state transitions.
	Generation uint64 `json:"generation"`
	// Failure retains incomplete cleanup diagnostics only in Error state.
	Failure *failureData `json:"failure,omitempty"`
	// CreatedAt records initial reservation time.
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt records the latest transition time.
	UpdatedAt time.Time `json:"updated_at"`
}

// failureData keeps diagnostic operation failure facts out of stable error codes.
type failureData struct {
	// Phase locates the failed operation step.
	Phase string `json:"phase"`
	// Message preserves operator diagnostics without becoming a stable code.
	Message string `json:"message"`
}

// networkData is the stable persisted form of one resolved network setup.
type networkData struct {
	Backend    string                 `json:"backend"`
	Namespace  string                 `json:"namespace"`
	Interfaces []networkInterfaceData `json:"interfaces"`
}

// networkInterfaceData stores one NIC without exposing adapter encoding tags
// through the shared types package.
type networkInterfaceData struct {
	Index       int               `json:"index"`
	Name        string            `json:"name"`
	TAP         string            `json:"tap"`
	MAC         string            `json:"mac"`
	Queues      int               `json:"queues"`
	QueueSize   int               `json:"queue_size"`
	Network     string            `json:"network"`
	IPv4        *ipv4Data         `json:"ipv4,omitempty"`
	AddressMode types.AddressMode `json:"address_mode,omitempty"`
	HostAddress string            `json:"host_address,omitempty"`
}

// ipv4Data stores the optional guest-visible IPv4 assignment.
type ipv4Data struct {
	Address string `json:"address"`
	Gateway string `json:"gateway,omitempty"`
	Prefix  int    `json:"prefix"`
}

// nameData is deliberately small so names can be checked without decoding aggregates.
type nameData struct {
	// ID is the owner in CollectionSandboxes.
	ID string `json:"id"`
}

// Reserve atomically rechecks the image, claims the name, and writes a Creating record.
// expected protects against an alias rebound while image artifact locks were acquired.
func (c *Store) Reserve(ctx context.Context, imageReference string, expected types.Digest, record types.Sandbox) error {
	if c == nil || c.store == nil || c.images == nil {
		return errors.New("sandbox catalog is not configured")
	}
	if err := record.Validate(); err != nil {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
	}
	if record.State != types.SandboxStateCreating || record.Generation != 1 || record.ImageDigest != expected {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, errors.New("reservation must be generation-one Creating state for the expected image"))
	}
	err := c.updateGrouped(ctx, func(writer metadata.Writer) error {
		image, err := c.images.Resolve(ctx, writer, imageReference)
		if err != nil {
			return err
		}
		if image.ManifestDigest != expected {
			return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, errors.New("image binding changed while reserving sandbox; retry"))
		}
		if _, exists, err := writer.Get(ctx, CollectionSandboxes, record.ID.String()); err != nil {
			return err
		} else if exists {
			return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, fmt.Errorf("sandbox ID %s already exists", record.ID))
		}
		if raw, exists, err := writer.Get(ctx, CollectionNames, record.Config.Name); err != nil {
			return err
		} else if exists {
			var current nameData
			if err := json.Unmarshal(raw, &current); err != nil {
				return corrupt("sandbox name", err)
			}
			return errdefs.New(errdefs.ClassConflict, errdefs.CodeNameTaken, fmt.Errorf("sandbox name %q is already used by %s", record.Config.Name, current.ID))
		}
		if err := putJSON(ctx, writer, CollectionSandboxes, record.ID.String(), encode(record)); err != nil {
			return err
		}
		return putJSON(ctx, writer, CollectionNames, record.Config.Name, nameData{ID: record.ID.String()})
	})
	return errdefs.WithContext(err, errdefs.ContextInfo{
		Operation: "reserve sandbox",
		Entity:    record.Config.Name,
		Phase:     "metadata",
		Action:    "choose another name or retry",
	})
}

// MarkCreated atomically publishes resolved network state and the Created
// transition only when state and generation still match.
func (c *Store) MarkCreated(ctx context.Context, id types.SandboxID, expected uint64, setup types.NetworkSetup, updated time.Time) (types.Sandbox, error) {
	if err := setup.Validate(); err != nil {
		return types.Sandbox{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
	}
	var result types.Sandbox
	err := c.updateGrouped(ctx, func(writer metadata.Writer) error {
		record, err := load(ctx, writer, id)
		if err != nil {
			return err
		}
		if record.Generation != expected || record.State != types.SandboxStateCreating {
			return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, fmt.Errorf("sandbox %s changed from expected Creating generation %d", id, expected))
		}
		if record.Config.NICs == 0 {
			if len(setup.Interfaces) != 0 {
				return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, errors.New("sandbox without NICs cannot commit network interfaces"))
			}
		} else {
			if setup.Backend == "" || len(setup.Interfaces) != record.Config.NICs {
				return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, errors.New("networked sandbox requires one resolved interface per requested NIC"))
			}
			resolved := setup.Interfaces[0].Network
			if record.Config.NetworkName != "" && record.Config.NetworkName != resolved {
				return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, errors.New("resolved network differs from the requested network"))
			}
			record.Config.NetworkName = resolved
		}
		record.Network = setup
		record.State = types.SandboxStateCreated
		record.Generation++
		record.UpdatedAt = updated
		if err := record.Validate(); err != nil {
			return corrupt("sandbox create transition", err)
		}
		if err := putJSON(ctx, writer, CollectionSandboxes, id.String(), encode(record)); err != nil {
			return err
		}
		result = record
		return nil
	})
	return result, errdefs.WithContext(err, errdefs.ContextInfo{
		Operation: "create sandbox",
		Entity:    id.String(),
		Phase:     "mark created",
		Action:    "inspect the sandbox state before retrying",
	})
}

// MarkError retains ownership and diagnostics when create cleanup cannot finish.
func (c *Store) MarkError(ctx context.Context, id types.SandboxID, expected uint64, failure types.SandboxFailure, updated time.Time) (types.Sandbox, error) {
	if failure.Phase == "" || failure.Message == "" {
		return types.Sandbox{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, errors.New("error transition requires phase and message"))
	}
	return c.transition(ctx, id, expected, types.SandboxStateCreating, types.SandboxStateError, &failure, updated)
}

// BeginStart records launch ownership before runtime files or a VMM process are
// created. Retrying an unchanged Starting generation resumes that operation.
func (c *Store) BeginStart(ctx context.Context, id types.SandboxID, expected uint64, updated time.Time) (types.Sandbox, error) {
	var result types.Sandbox
	err := c.updateGrouped(ctx, func(writer metadata.Writer) error {
		record, err := load(ctx, writer, id)
		if err != nil {
			return err
		}
		if record.Generation != expected {
			return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, fmt.Errorf("sandbox %s changed from expected generation %d", id, expected))
		}
		if record.State == types.SandboxStateStarting {
			result = record
			return nil
		}
		switch record.State {
		case types.SandboxStateCreated, types.SandboxStateStopped, types.SandboxStateError:
		default:
			return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, fmt.Errorf("sandbox %s in state %s cannot start", id, record.State))
		}
		record.State = types.SandboxStateStarting
		record.Generation++
		record.Failure = nil
		record.UpdatedAt = updated
		if err := record.Validate(); err != nil {
			return corrupt("sandbox start transition", err)
		}
		if err := putJSON(ctx, writer, CollectionSandboxes, id.String(), encode(record)); err != nil {
			return err
		}
		result = record
		return nil
	})
	return result, errdefs.WithContext(err, errdefs.ContextInfo{
		Operation: "start sandbox",
		Entity:    id.String(),
		Phase:     "mark starting",
		Action:    "inspect the sandbox state before retrying",
	})
}

// MarkRunning commits readiness only for the Starting generation that launched
// the observed process.
func (c *Store) MarkRunning(ctx context.Context, id types.SandboxID, expected uint64, updated time.Time) (types.Sandbox, error) {
	return c.transition(ctx, id, expected, types.SandboxStateStarting, types.SandboxStateRunning, nil, updated)
}

// UpdateNetwork replaces the live NIC handoff under the same process generation.
// A network edit does not advance Generation because that value also identifies
// the Running VMM launched by the preceding Starting transition.
func (c *Store) UpdateNetwork(ctx context.Context, id types.SandboxID, expected uint64, setup types.NetworkSetup, networkName string, updated time.Time) (types.Sandbox, error) {
	if err := setup.Validate(); err != nil {
		return types.Sandbox{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
	}
	var result types.Sandbox
	err := c.store.Update(ctx, func(writer metadata.Writer) error {
		record, err := load(ctx, writer, id)
		if err != nil {
			return err
		}
		if record.State != types.SandboxStateRunning || record.Generation != expected {
			return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, fmt.Errorf("sandbox %s changed during network resize", id))
		}
		if record.Network.Backend != setup.Backend || record.Network.Namespace != setup.Namespace {
			return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, errors.New("network owner or namespace changed during resize"))
		}
		if record.Config.NetworkName != "" && record.Config.NetworkName != networkName {
			return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, errors.New("network name changed during resize"))
		}
		record.Network = setup
		record.Config.NICs = len(setup.Interfaces)
		record.Config.NetworkName = networkName
		record.UpdatedAt = updated
		if err := record.Validate(); err != nil {
			return corrupt("sandbox network resize", err)
		}
		if err := putJSON(ctx, writer, CollectionSandboxes, id.String(), encode(record)); err != nil {
			return err
		}
		result = record
		return nil
	})
	return result, errdefs.WithContext(err, errdefs.ContextInfo{
		Operation: "resize sandbox network",
		Entity:    id.String(),
		Phase:     "persist network",
		Action:    "inspect the sandbox and retry",
	})
}

// UpdateNetworkPolicy persists a sandbox's eBPF egress policy while fencing
// concurrent lifecycle state changes by generation.
func (c *Store) UpdateNetworkPolicy(ctx context.Context, id types.SandboxID, expected uint64, policy *types.NetworkPolicy, updated time.Time) (types.Sandbox, error) {
	if err := policy.Validate(); err != nil {
		return types.Sandbox{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
	}
	var result types.Sandbox
	err := c.store.Update(ctx, func(writer metadata.Writer) error {
		record, err := load(ctx, writer, id)
		if err != nil {
			return err
		}
		if record.Generation != expected {
			return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, fmt.Errorf("sandbox %s changed during network policy update", id))
		}
		switch record.State {
		case types.SandboxStateCreated, types.SandboxStateRunning, types.SandboxStateStopped:
		default:
			return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, fmt.Errorf("sandbox %s in state %s cannot update network policy", id, record.State))
		}
		if policy.IsEmpty() {
			record.Config.NetworkPolicy = nil
		} else {
			record.Config.NetworkPolicy = policy.Clone()
		}
		record.UpdatedAt = updated
		if err := record.Validate(); err != nil {
			return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
		}
		if err := putJSON(ctx, writer, CollectionSandboxes, id.String(), encode(record)); err != nil {
			return err
		}
		result = record
		return nil
	})
	return result, errdefs.WithContext(err, errdefs.ContextInfo{
		Operation: "update sandbox network policy",
		Entity:    id.String(),
		Phase:     "persist network policy",
		Action:    "inspect the sandbox and retry",
	})
}

// MarkStartError retains launch diagnostics and ownership after cleanup was
// attempted for one Starting generation.
func (c *Store) MarkStartError(ctx context.Context, id types.SandboxID, expected uint64, failure types.SandboxFailure, updated time.Time) (types.Sandbox, error) {
	if failure.Phase == "" || failure.Message == "" {
		return types.Sandbox{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, errors.New("start error transition requires phase and message"))
	}
	return c.transition(ctx, id, expected, types.SandboxStateStarting, types.SandboxStateError, &failure, updated)
}

// BeginStop records shutdown ownership before signalling the VMM. Retrying an
// unchanged Stopping generation resumes the same operation.
func (c *Store) BeginStop(ctx context.Context, id types.SandboxID, expected uint64, updated time.Time) (types.Sandbox, error) {
	var result types.Sandbox
	err := c.store.Update(ctx, func(writer metadata.Writer) error {
		record, err := load(ctx, writer, id)
		if err != nil {
			return err
		}
		if record.Generation != expected {
			return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, fmt.Errorf("sandbox %s changed from expected generation %d", id, expected))
		}
		if record.State == types.SandboxStateStopping {
			result = record
			return nil
		}
		if record.State != types.SandboxStateRunning {
			return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, fmt.Errorf("sandbox %s in state %s cannot begin stopping", id, record.State))
		}
		record.State = types.SandboxStateStopping
		record.Generation++
		record.Failure = nil
		record.UpdatedAt = updated
		if err := record.Validate(); err != nil {
			return corrupt("sandbox stop transition", err)
		}
		if err := putJSON(ctx, writer, CollectionSandboxes, id.String(), encode(record)); err != nil {
			return err
		}
		result = record
		return nil
	})
	return result, errdefs.WithContext(err, errdefs.ContextInfo{
		Operation: "stop sandbox",
		Entity:    id.String(),
		Phase:     "mark stopping",
		Action:    "inspect the sandbox state before retrying",
	})
}

// MarkStopped commits process absence from a lifecycle state that can own a
// VMM. The caller must prove absence before this generation-fenced transition.
func (c *Store) MarkStopped(ctx context.Context, id types.SandboxID, expected uint64, from types.SandboxState, updated time.Time) (types.Sandbox, error) {
	switch from {
	case types.SandboxStateStarting, types.SandboxStateRunning, types.SandboxStateStopping:
	default:
		return types.Sandbox{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, fmt.Errorf("state %s cannot transition to stopped", from))
	}
	return c.transition(ctx, id, expected, from, types.SandboxStateStopped, nil, updated)
}

// Resolve returns one sandbox by exact name or complete ID. Exact names take
// precedence so UUID-shaped names follow the same lookup rule as image aliases.
func (c *Store) Resolve(ctx context.Context, reference string) (types.Sandbox, error) {
	if c == nil || c.store == nil {
		return types.Sandbox{}, errors.New("sandbox catalog is not configured")
	}
	var result types.Sandbox
	err := c.store.View(ctx, func(reader metadata.Reader) error {
		var err error
		result, err = resolveRecord(ctx, reader, reference)
		return err
	})
	return result, errdefs.WithContext(err, errdefs.ContextInfo{
		Operation: "resolve sandbox",
		Entity:    reference,
		Phase:     "metadata",
		Action:    "check the sandbox name or ID",
	})
}

// List returns one validated snapshot ordered newest first, with ID as the
// deterministic tie-breaker. A malformed record fails the whole query.
func (c *Store) List(ctx context.Context) ([]types.Sandbox, error) {
	if c == nil || c.store == nil {
		return nil, errors.New("sandbox catalog is not configured")
	}
	result := make([]types.Sandbox, 0)
	err := c.store.View(ctx, func(reader metadata.Reader) error {
		return reader.Scan(ctx, CollectionSandboxes, func(id string, raw []byte) error {
			record, err := decode(raw)
			if err != nil {
				return err
			}
			if record.ID.String() != id {
				return corrupt("sandbox ID", errors.New("record key differs from stored ID"))
			}
			result = append(result, record)
			return nil
		})
	})
	slices.SortFunc(result, func(left, right types.Sandbox) int {
		if order := right.CreatedAt.Compare(left.CreatedAt); order != 0 {
			return order
		}
		return strings.Compare(left.ID.String(), right.ID.String())
	})
	return result, errdefs.WithContext(err, errdefs.ContextInfo{
		Operation: "list sandboxes",
		Entity:    "",
		Phase:     "metadata",
		Action:    "inspect the sandbox metadata store",
	})
}

// BeginDelete records durable cleanup intent before any owned file is removed.
// A retained Deleting record resumes without advancing its generation again.
func (c *Store) BeginDelete(ctx context.Context, id types.SandboxID, expected uint64, updated time.Time) (types.Sandbox, error) {
	var result types.Sandbox
	err := c.store.Update(ctx, func(writer metadata.Writer) error {
		record, err := load(ctx, writer, id)
		if err != nil {
			return err
		}
		if record.Generation != expected {
			return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, fmt.Errorf("sandbox %s changed from expected generation %d", id, expected))
		}
		if record.State == types.SandboxStateDeleting {
			result = record
			return nil
		}
		switch record.State {
		case types.SandboxStateCreating, types.SandboxStateCreated, types.SandboxStateStopped, types.SandboxStateError:
		default:
			return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, fmt.Errorf("sandbox %s in state %s cannot be removed without stopping it", id, record.State))
		}
		record.State = types.SandboxStateDeleting
		record.Generation++
		record.Failure = nil
		record.UpdatedAt = updated
		if err := record.Validate(); err != nil {
			return corrupt("sandbox delete transition", err)
		}
		if err := putJSON(ctx, writer, CollectionSandboxes, id.String(), encode(record)); err != nil {
			return err
		}
		result = record
		return nil
	})
	return result, errdefs.WithContext(err, errdefs.ContextInfo{
		Operation: "remove sandbox",
		Entity:    id.String(),
		Phase:     "mark deleting",
		Action:    "stop the sandbox if it is running, then retry",
	})
}

// FinalizeDelete atomically releases the name and image reference only after
// the caller has removed every resource derived from the sandbox record.
func (c *Store) FinalizeDelete(ctx context.Context, id types.SandboxID, expected uint64) error {
	err := c.store.Update(ctx, func(writer metadata.Writer) error {
		record, err := load(ctx, writer, id)
		if err != nil {
			return err
		}
		if record.Generation != expected || record.State != types.SandboxStateDeleting {
			return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, fmt.Errorf("sandbox %s is no longer the expected Deleting generation %d", id, expected))
		}
		return deleteRecord(ctx, writer, record)
	})
	return errdefs.WithContext(err, errdefs.ContextInfo{
		Operation: "remove sandbox",
		Entity:    id.String(),
		Phase:     "finalize metadata",
		Action:    "retry removal to finish cleanup",
	})
}

// transition applies one generation-fenced state change and returns the committed record.
func (c *Store) transition(ctx context.Context, id types.SandboxID, expected uint64, from, to types.SandboxState, failure *types.SandboxFailure, updated time.Time) (types.Sandbox, error) {
	var result types.Sandbox
	err := c.updateGrouped(ctx, func(writer metadata.Writer) error {
		record, err := load(ctx, writer, id)
		if err != nil {
			return err
		}
		if record.Generation != expected || record.State != from {
			return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, fmt.Errorf("sandbox %s changed from expected %s generation %d", id, from, expected))
		}
		record.State = to
		record.Generation++
		record.Failure = failure
		record.UpdatedAt = updated
		if err := record.Validate(); err != nil {
			return corrupt("sandbox transition", err)
		}
		if err := putJSON(ctx, writer, CollectionSandboxes, id.String(), encode(record)); err != nil {
			return err
		}
		result = record
		return nil
	})
	return result, errdefs.WithContext(err, errdefs.ContextInfo{
		Operation: "transition sandbox",
		Entity:    id.String(),
		Phase:     "metadata",
		Action:    "inspect the sandbox state",
	})
}

// Forget removes a failed Creating reservation only if its generation is unchanged.
// The caller must prove that every resource owned by the record was removed first.
func (c *Store) Forget(ctx context.Context, id types.SandboxID, expected uint64) error {
	err := c.store.Update(ctx, func(writer metadata.Writer) error {
		record, err := load(ctx, writer, id)
		if err != nil {
			return err
		}
		if record.Generation != expected || record.State != types.SandboxStateCreating {
			return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, fmt.Errorf("sandbox %s is no longer the expected Creating reservation", id))
		}
		return deleteRecord(ctx, writer, record)
	})
	return errdefs.WithContext(err, errdefs.ContextInfo{
		Operation: "forget sandbox",
		Entity:    id.String(),
		Phase:     "metadata",
		Action:    "inspect the retained sandbox record",
	})
}

// Usage answers image deletion from the same metadata transaction that removes
// the last image alias. Every retained sandbox record is a live reference.
type Usage struct{}

// InUse reports whether any sandbox pins digest without opening another transaction.
func (Usage) InUse(ctx context.Context, reader metadata.Reader, digest types.Digest) (bool, error) {
	used := false
	err := reader.Scan(ctx, CollectionSandboxes, func(_ string, raw []byte) error {
		record, err := decode(raw)
		if err != nil {
			return err
		}
		if record.ImageDigest == digest {
			used = true
		}
		return nil
	})
	return used, err
}

// load fetches and validates one sandbox aggregate inside the caller's transaction.
func load(ctx context.Context, reader metadata.Reader, id types.SandboxID) (types.Sandbox, error) {
	raw, exists, err := reader.Get(ctx, CollectionSandboxes, id.String())
	if err != nil {
		return types.Sandbox{}, err
	}
	if !exists {
		return types.Sandbox{}, errdefs.New(errdefs.ClassNotFound, errdefs.CodeNotFound, fmt.Errorf("sandbox %s not found", id))
	}
	record, err := decode(raw)
	if err != nil {
		return types.Sandbox{}, err
	}
	if record.ID != id {
		return types.Sandbox{}, corrupt("sandbox ID", errors.New("record key differs from stored ID"))
	}
	return record, nil
}

// resolveRecord prefers an exact name and otherwise accepts a complete ID.
func resolveRecord(ctx context.Context, reader metadata.Reader, reference string) (types.Sandbox, error) {
	raw, exists, err := reader.Get(ctx, CollectionNames, reference)
	if err != nil {
		return types.Sandbox{}, err
	}
	if exists {
		var binding nameData
		if err := json.Unmarshal(raw, &binding); err != nil {
			return types.Sandbox{}, corrupt("sandbox name", err)
		}
		id, err := types.ParseSandboxID(binding.ID)
		if err != nil {
			return types.Sandbox{}, corrupt("sandbox name owner", err)
		}
		record, err := load(ctx, reader, id)
		if code, ok := errdefs.CodeOf(err); ok && code == errdefs.CodeNotFound {
			return types.Sandbox{}, corrupt("sandbox name owner", errors.New("sandbox record is missing"))
		}
		return record, err
	}
	id, err := types.ParseSandboxID(reference)
	if err != nil {
		return types.Sandbox{}, errdefs.New(errdefs.ClassNotFound, errdefs.CodeNotFound, fmt.Errorf("sandbox %q not found", reference))
	}
	return load(ctx, reader, id)
}

// deleteRecord verifies name ownership and removes both indexes in one transaction.
func deleteRecord(ctx context.Context, writer metadata.Writer, record types.Sandbox) error {
	raw, exists, err := writer.Get(ctx, CollectionNames, record.Config.Name)
	if err != nil {
		return err
	}
	if !exists {
		return corrupt("sandbox name", errors.New("name binding is missing"))
	}
	var name nameData
	if err := json.Unmarshal(raw, &name); err != nil {
		return corrupt("sandbox name", err)
	}
	if name.ID != record.ID.String() {
		return corrupt("sandbox name", errors.New("name binding points to another sandbox"))
	}
	if err := writer.Delete(ctx, CollectionNames, record.Config.Name); err != nil {
		return err
	}
	return writer.Delete(ctx, CollectionSandboxes, record.ID.String())
}

// encode maps the domain aggregate to stable adapter-owned storage fields.
func encode(record types.Sandbox) recordData {
	data := recordData{
		ID: record.ID.String(), Name: record.Config.Name, CPUs: record.Config.CPUs,
		Memory: record.Config.Memory, SharedMemory: record.Config.SharedMemory, CPUPolicy: record.Config.CPUPolicy, IOPolicy: record.Config.IOPolicy, HugePages: record.Config.HugePages, Mergeable: record.Config.Mergeable, NoBalloon: record.Config.NoBalloon, Storage: record.Config.Storage, COWIOMode: record.Config.COWIOMode, DataDisks: record.Config.DataDisks, NICs: record.Config.NICs,
		NetworkName: record.Config.NetworkName, NetworkBackend: record.Config.NetworkBackend, BridgeStatic: record.Config.BridgeStatic,
		NetworkPolicy: record.Config.NetworkPolicy.Clone(),
		ImageDigest:   record.ImageDigest.String(), VMM: string(record.VMM), State: string(record.State),
		Generation: record.Generation, CreatedAt: record.CreatedAt, UpdatedAt: record.UpdatedAt,
	}
	if record.Network.Backend != "" {
		data.Network = encodeNetwork(record.Network)
	}
	if record.Failure != nil {
		data.Failure = &failureData{Phase: record.Failure.Phase, Message: record.Failure.Message}
	}
	return data
}

// decode validates persisted JSON before exposing it to application consumers.
func decode(raw []byte) (types.Sandbox, error) {
	var data recordData
	if err := json.Unmarshal(raw, &data); err != nil {
		return types.Sandbox{}, corrupt("sandbox", err)
	}
	id, err := types.ParseSandboxID(data.ID)
	if err != nil {
		return types.Sandbox{}, corrupt("sandbox ID", err)
	}
	digest, err := types.ParseDigest(data.ImageDigest)
	if err != nil {
		return types.Sandbox{}, corrupt("sandbox image", err)
	}
	if data.VMM == "" {
		data.VMM = string(types.VMMCloudHypervisor)
	}
	record := types.Sandbox{
		ID: id, Config: types.SandboxConfig{
			Name: data.Name, CPUs: data.CPUs, Memory: data.Memory, SharedMemory: data.SharedMemory, CPUPolicy: data.CPUPolicy, IOPolicy: data.IOPolicy, HugePages: data.HugePages, Mergeable: data.Mergeable, NoBalloon: data.NoBalloon, Storage: data.Storage, COWIOMode: data.COWIOMode, DataDisks: data.DataDisks,
			NICs: data.NICs, NetworkName: data.NetworkName, NetworkBackend: data.NetworkBackend, BridgeStatic: data.BridgeStatic, NetworkPolicy: data.NetworkPolicy.Clone(),
		},
		ImageDigest: digest, VMM: types.VMMType(data.VMM), State: types.SandboxState(data.State), Generation: data.Generation,
		CreatedAt: data.CreatedAt, UpdatedAt: data.UpdatedAt,
	}
	if data.Network != nil {
		record.Network = decodeNetwork(*data.Network)
	}
	if data.Failure != nil {
		record.Failure = &types.SandboxFailure{Phase: data.Failure.Phase, Message: data.Failure.Message}
	}
	if err := record.Validate(); err != nil {
		return types.Sandbox{}, corrupt("sandbox", err)
	}
	return record, nil
}

func encodeNetwork(setup types.NetworkSetup) *networkData {
	result := &networkData{
		Backend: string(setup.Backend), Namespace: setup.Namespace,
		Interfaces: make([]networkInterfaceData, 0, len(setup.Interfaces)),
	}
	for _, networkInterface := range setup.Interfaces {
		data := networkInterfaceData{
			Index: networkInterface.Index, Name: networkInterface.Name, TAP: networkInterface.TAP,
			MAC: networkInterface.MAC, Queues: networkInterface.Queues, QueueSize: networkInterface.QueueSize,
			Network: networkInterface.Network, AddressMode: networkInterface.AddressMode, HostAddress: networkInterface.HostAddress,
		}
		if networkInterface.IPv4 != nil {
			data.IPv4 = &ipv4Data{
				Address: networkInterface.IPv4.Address, Gateway: networkInterface.IPv4.Gateway,
				Prefix: networkInterface.IPv4.Prefix,
			}
		}
		result.Interfaces = append(result.Interfaces, data)
	}
	return result
}

func decodeNetwork(data networkData) types.NetworkSetup {
	result := types.NetworkSetup{
		Backend: types.NetworkBackend(data.Backend), Namespace: data.Namespace,
		Interfaces: make([]types.NetworkInterface, 0, len(data.Interfaces)),
	}
	for _, item := range data.Interfaces {
		networkInterface := types.NetworkInterface{
			Index: item.Index, Name: item.Name, TAP: item.TAP, MAC: item.MAC,
			Queues: item.Queues, QueueSize: item.QueueSize, Network: item.Network,
			AddressMode: item.AddressMode, HostAddress: item.HostAddress,
		}
		if item.IPv4 != nil {
			networkInterface.IPv4 = &types.IPv4Config{
				Address: item.IPv4.Address, Gateway: item.IPv4.Gateway, Prefix: item.IPv4.Prefix,
			}
		}
		result.Interfaces = append(result.Interfaces, networkInterface)
	}
	return result
}

// putJSON keeps all record writes consistently encoded.
func putJSON(ctx context.Context, writer metadata.Writer, collection metadata.Collection, key string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return writer.Put(ctx, collection, key, raw)
}

// corrupt classifies malformed persisted data independently of caller operations.
func corrupt(entity string, cause error) error {
	return errdefs.WithContext(errdefs.New(errdefs.ClassCorrupt, errdefs.CodeArtifactCorrupt, cause), errdefs.ContextInfo{
		Operation: "read sandbox metadata",
		Entity:    entity,
		Phase:     "decode",
		Action:    "restore metadata from a trusted backup",
	})
}

// Only short lifecycle transactions can share a durable commit. Catalog
// callbacks run once and never publish results before the commit succeeds.
func (c *Store) updateGrouped(ctx context.Context, fn func(metadata.Writer) error) error {
	if g, ok := c.store.(interface {
		UpdateGrouped(context.Context, func(metadata.Writer) error) error
	}); ok {
		return g.UpdateGrouped(ctx, fn)
	}
	return c.store.Update(ctx, fn)
}
