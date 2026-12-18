package core

import (
	"context"
	"errors"
	"fmt"
	"runtime"

	"github.com/kumabox/kumabox/internal/admission"
	"github.com/kumabox/kumabox/internal/disk"
	"github.com/kumabox/kumabox/internal/errdefs"
	"github.com/kumabox/kumabox/internal/network"
	"github.com/kumabox/kumabox/internal/timing"
	"github.com/kumabox/kumabox/internal/types"
)

// Create reserves identity and image usage before preparing private host
// resources. Only the final generation-fenced transition publishes the
// resolved network handoff and makes the disk startable.
//
//	validate -> reserve -> CNI namespace + NICs -> sparse ext4 COW -> Created
//	                 |               |                         |
//	                 +<------ detached failure cleanup <-------+
func (s *SandboxService) Create(ctx context.Context, request CreateSandboxRequest) (types.Sandbox, error) {
	return s.create(ctx, request, nil)
}

// cloneDiskOrigin identifies the immutable capture and inherited data-disk
// prefix used only by the snapshot clone workflow.
type cloneDiskOrigin struct {
	golden             *resourcePool
	prepared           bool
	cowPath            string
	dataDirectory      string
	inheritedDataCount int
}

func (o cloneDiskOrigin) cloneDisks(ctx context.Context, id types.SandboxID, config types.SandboxConfig, disks disk.Backend, cloner disk.Cloner, data disk.DataStore) error {
	defer timing.Begin(ctx, "clone_disks")()
	if o.prepared {
		if err := disks.Check(ctx, id, config.Storage); err != nil {
			return err
		}
	} else if err := cloner.Clone(ctx, id, config.Storage, o.cowPath); err != nil {
		return err
	}
	if len(config.DataDisks) == 0 {
		return nil
	}
	if o.prepared {
		if err := data.CheckData(ctx, id, config.DataDisks[:o.inheritedDataCount]); err != nil {
			return err
		}
	} else if err := data.CloneData(ctx, id, config.DataDisks[:o.inheritedDataCount], o.dataDirectory); err != nil {
		return fmt.Errorf("clone data disks: %w", err)
	}
	return data.PrepareData(ctx, id, config.DataDisks[o.inheritedDataCount:])
}

func (s *SandboxService) createFromSnapshot(ctx context.Context, request CreateSandboxRequest, origin cloneDiskOrigin) (types.Sandbox, error) {
	if origin.cowPath == "" || origin.dataDirectory == "" || origin.inheritedDataCount < 0 || origin.inheritedDataCount > len(request.Config.DataDisks) {
		return types.Sandbox{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, errors.New("invalid snapshot disk origin"))
	}
	return s.create(ctx, request, &origin)
}

func (s *SandboxService) create(ctx context.Context, request CreateSandboxRequest, origin *cloneDiskOrigin) (result types.Sandbox, returnErr error) {
	if s == nil || s.dependencies.images == nil || s.dependencies.catalog == nil || s.dependencies.disks == nil || s.dependencies.networks == nil || s.dependencies.runtimes.Len() == 0 || s.dependencies.reporter == nil || s.dependencies.newID == nil || s.dependencies.now == nil || s.dependencies.cleanupTimeout <= 0 {
		return types.Sandbox{}, errors.New("sandbox service is not configured")
	}
	if request.ImageReference == "" {
		return types.Sandbox{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, errors.New("IMAGE must not be empty"))
	}
	if err := request.Config.Validate(); err != nil {
		return types.Sandbox{}, err
	}
	if request.Config.NICs == 0 && request.Config.NetworkName != "" && request.Config.NetworkBackend != types.NetworkBackendBridge && request.Config.NetworkBackend != types.NetworkBackendEBPF {
		return types.Sandbox{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, errors.New("network name requires at least one NIC when creating a sandbox"))
	}
	if request.VMM == "" {
		request.VMM = s.dependencies.defaultVMM
	}
	var cloner disk.Cloner
	if origin != nil {
		var ok bool
		cloner, ok = s.dependencies.disks.(disk.Cloner)
		if !ok {
			return types.Sandbox{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeHostIncompatible, errors.New("disk backend does not support snapshot cloning"))
		}
	}
	var dataStore disk.DataStore
	if len(request.Config.DataDisks) > 0 {
		var ok bool
		dataStore, ok = s.dependencies.disks.(disk.DataStore)
		if !ok {
			return types.Sandbox{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeHostIncompatible, errors.New("disk backend does not support managed data disks"))
		}
	}
	if _, err := s.dependencies.runtimes.Backend(request.VMM); err != nil {
		return types.Sandbox{}, err
	}
	var networkProvider network.Provider
	backend := s.dependencies.defaultNetwork
	if request.Config.NetworkBackend != "" {
		backend = request.Config.NetworkBackend
	}
	request.Config.NetworkBackend = backend
	if request.Config.NICs > 0 {
		var providerErr error
		networkProvider, providerErr = s.dependencies.networks.Provider(backend)
		if providerErr != nil {
			return types.Sandbox{}, providerErr
		}
	} else {
		// An available provider gives even an initially offline sandbox a
		// namespace that its running VMM can use for later hotplug.
		networkProvider, _ = s.dependencies.networks.Provider(backend)
	}
	if int(request.Config.CPUs) > runtime.NumCPU() { //nolint:gosec // Config validation bounds CPUs to a small positive value
		return types.Sandbox{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeHostIncompatible, fmt.Errorf("requested %d vCPUs exceeds available host CPUs (%d)", request.Config.CPUs, runtime.NumCPU()))
	}
	if origin == nil {
		const createDiskHeadroom int64 = 64 << 20
		lease, admitErr := s.admit(ctx, admission.Request{Operation: "create sandbox", DiskBytes: createDiskHeadroom})
		if admitErr != nil {
			return types.Sandbox{}, admitErr
		}
		defer lease.Release()
	}
	if err := s.dependencies.reporter.Status("resolving and checking image"); err != nil {
		return types.Sandbox{}, err
	}
	var pool *resourcePool
	if origin != nil {
		pool = origin.golden
	} else if request.Config.Storage == types.DefaultSandboxStorage {
		pool = s.dependencies.diskPool
	}
	item, pooled := pool.take()
	if origin != nil {
		origin.prepared = pooled
		if pooled {
			timing.Label(ctx, "disk_path", "golden")
		} else {
			timing.Label(ctx, "disk_path", "foreground")
			pool = s.dependencies.scopePool
			item, pooled = pool.take()
		}
	}
	if !pooled {
		var err error
		item, err = s.lockFreshID(ctx)
		if err != nil {
			return types.Sandbox{}, errdefs.WithContext(err, errdefs.ContextInfo{
				Operation: "create sandbox", Entity: request.Config.Name, Phase: "lock", Action: "retry the create",
			})
		}
	}
	id, lock := item.id, item.lock
	defer func() {
		unlockErr := lock.Unlock(context.WithoutCancel(ctx))
		if unlockErr != nil {
			committed := result.State == types.SandboxStateCreated
			returnErr = errdefs.WithContext(errors.Join(returnErr, unlockErr), errdefs.ContextInfo{
				Operation: "create sandbox",
				Entity:    request.Config.Name,
				Phase:     "unlock",
				Action:    "inspect the sandbox before retrying",
				Committed: committed,
			})
		}
	}()

	createdAt := s.dependencies.now().UTC()
	record := types.Sandbox{}
	reserved := false
	if pooled {
		defer func() {
			// Once reserved the normal compensation path owns the writable disk.
			if !reserved || (origin != nil && !origin.prepared && returnErr != nil && result.State != types.SandboxStateCreated) {
				returnErr = errors.Join(returnErr, pool.remove(context.WithoutCancel(ctx), id))
			}
		}()
	}
	_, err := s.dependencies.images.WithAvailable(ctx, request.ImageReference, func(image types.Image) error {
		record = types.Sandbox{
			ID: id, Config: request.Config, ImageDigest: image.ManifestDigest,
			VMM:   request.VMM,
			State: types.SandboxStateCreating, Generation: 1,
			CreatedAt: createdAt, UpdatedAt: createdAt,
		}
		if err := s.dependencies.catalog.Reserve(ctx, request.ImageReference, image.ManifestDigest, record); err != nil {
			return err
		}
		reserved = true
		return nil
	})
	if err != nil {
		if reserved {
			return types.Sandbox{}, s.compensate(ctx, record, "image unlock", err)
		}
		return types.Sandbox{}, errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: "create sandbox",
			Entity:    request.Config.Name,
			Phase:     "reserve",
			Action:    "check the image and sandbox name",
		})
	}
	// The UUID, image reference and cleanup intent are durable. Prepare the
	// independent COW while NICs are provisioned. Join before any rollback,
	// even on cancellation, so a late disk write cannot resurrect a sandbox.
	_, hotplug := networkProvider.(network.Resizer)
	parallel := origin != nil && (request.Config.NICs > 0 || hotplug)
	var copyDone chan error
	var cancelCopy context.CancelFunc
	if parallel {
		if err := s.dependencies.reporter.Status("cloning snapshot disks and preparing network"); err != nil {
			return types.Sandbox{}, s.compensate(ctx, record, "report", err)
		}
		var copyCtx context.Context
		copyCtx, cancelCopy = context.WithCancel(ctx)
		defer cancelCopy()
		copyDone = make(chan error, 1)
		go func() {
			copyDone <- origin.cloneDisks(copyCtx, id, request.Config, s.dependencies.disks, cloner, dataStore)
		}()
	}
	finishNetwork := timing.Begin(ctx, "network")
	phase, networkErr := s.prepareNetwork(ctx, request, networkProvider, &record)
	finishNetwork()
	var diskErr error
	if parallel {
		if networkErr != nil {
			cancelCopy()
		}
		diskErr = <-copyDone
	}
	if networkErr != nil {
		return types.Sandbox{}, s.compensate(ctx, record, phase, errors.Join(networkErr, diskErr))
	}
	setup := record.Network
	if !parallel {
		status := "creating sparse ext4 disk"
		switch {
		case origin != nil:
			status = "cloning snapshot writable disk"
		case pooled:
			status = "checking preformatted sandbox disk"
		}
		if err := s.dependencies.reporter.Status(status); err != nil {
			return types.Sandbox{}, s.compensate(ctx, record, "report", err)
		}
		switch {
		case origin != nil:
			diskErr = origin.cloneDisks(ctx, id, request.Config, s.dependencies.disks, cloner, dataStore)
		case pooled:
			diskErr = s.dependencies.disks.Check(ctx, id, request.Config.Storage)
		default:
			diskErr = s.dependencies.disks.Prepare(ctx, id, request.Config.Storage)
		}
	}
	if diskErr != nil {
		return types.Sandbox{}, s.compensate(ctx, record, "disk", diskErr)
	}
	if origin == nil && len(request.Config.DataDisks) > 0 {
		if err := dataStore.PrepareData(ctx, id, request.Config.DataDisks); err != nil {
			return types.Sandbox{}, s.compensate(ctx, record, "data disks", err)
		}
	}
	if err := s.dependencies.reporter.Status("committing created state"); err != nil {
		return types.Sandbox{}, s.compensate(ctx, record, "report", err)
	}
	created, err := s.dependencies.catalog.MarkCreated(ctx, id, record.Generation, setup, s.dependencies.now().UTC())
	if err != nil {
		return types.Sandbox{}, s.compensate(ctx, record, "commit", err)
	}
	result = created
	if err := s.dependencies.reporter.Committed(created); err != nil {
		return created, errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: "create sandbox",
			Entity:    request.Config.Name,
			Phase:     "report",
			Action:    "sandbox was created; inspect it before retrying",
			Committed: true,
		})
	}
	return created, nil
}

// Remove records cleanup intent before deleting every owned host resource and
// releases the name and image reference only after cleanup succeeds.
//
//	resolve -> sandbox lock -> Deleting -> disk -> network -> logs -> finalize
//	                              |                                |
//	                              +-------- retry resumes ---------+
func (s *SandboxService) Remove(ctx context.Context, reference string) (result types.Sandbox, returnErr error) {
	return s.RemoveWithOptions(ctx, reference, types.RemoveOptions{})
}

// RemoveWithOptions holds the same identity lock from force termination through
// deletion. A failed stop retains ownership and cannot delete writable disks.
//
//	Force -> stopLocked -> Deleting -> disk/network/logs -> finalize
//	             |              |
//	             +--- retry ----+
func (s *SandboxService) RemoveWithOptions(
	ctx context.Context,
	reference string,
	options types.RemoveOptions,
) (result types.Sandbox, returnErr error) {
	if s == nil || s.dependencies.catalog == nil || s.dependencies.disks == nil || s.dependencies.networks == nil || s.dependencies.runtimes.Len() == 0 || s.dependencies.reporter == nil || s.dependencies.now == nil {
		return types.Sandbox{}, errors.New("sandbox service is not configured")
	}
	if reference == "" {
		return types.Sandbox{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, errors.New("SANDBOX must not be empty"))
	}
	if err := s.dependencies.reporter.Status("resolving sandbox"); err != nil {
		return types.Sandbox{}, err
	}
	record, unlock, err := s.lockExistingSandbox(ctx, sandboxLockRequest{
		reference: reference, operation: "remove sandbox", retryHint: "retry the removal", reportWait: true,
	})
	if err != nil {
		return types.Sandbox{}, err
	}
	committed := false
	defer func() {
		unlockErr := unlock()
		if unlockErr != nil {
			returnErr = errdefs.WithContext(errors.Join(returnErr, unlockErr), errdefs.ContextInfo{
				Operation: "remove sandbox",
				Entity:    reference,
				Phase:     "unlock",
				Action:    "inspect the sandbox removal state before retrying",
				Committed: committed,
			})
		}
	}()
	backend, err := s.dependencies.runtimes.Backend(record.VMM)
	if err != nil {
		return record, err
	}
	if options.Force {
		switch record.State {
		case types.SandboxStateDeleting:
			// A tombstone can predate forced removal. Prove process absence
			// before retrying its destructive cleanup.
			committed = true
			if err := backend.Cleanup(ctx, record.ID); err != nil {
				return record, errdefs.WithContext(err, errdefs.ContextInfo{
					Operation: "remove sandbox", Entity: reference,
					Phase: "cleanup runtime", Action: "retry removal after the runtime exits", Committed: committed,
				})
			}
		case types.SandboxStateRunning, types.SandboxStateStarting, types.SandboxStateStopping, types.SandboxStateError:
			stopped, stopErr := s.stopLocked(ctx, record, reference, types.StopOptions{
				Force: true, Timeout: s.dependencies.stopTimeout,
			})
			committed = stopped.Generation != record.Generation
			result, record = stopped, stopped
			if stopErr != nil {
				return stopped, errdefs.WithContext(stopErr, errdefs.ContextInfo{
					Operation: "remove sandbox", Entity: reference,
					Phase: "stop before removal", Action: "retry forced removal to finish stopping the VMM", Committed: committed,
				})
			}
		}
	}
	networkProvider, hasNetwork, err := s.networkProvider(record)
	if err != nil {
		return record, err
	}
	if err := s.dependencies.reporter.Status("marking sandbox for deletion"); err != nil {
		return result, errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: "remove sandbox", Entity: reference,
			Phase: "report", Action: "retry removal to finish cleanup", Committed: committed,
		})
	}
	deleting, err := s.dependencies.catalog.BeginDelete(ctx, record.ID, record.Generation, s.dependencies.now().UTC())
	if err != nil {
		return result, errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: "remove sandbox", Entity: reference,
			Phase: "mark deleting", Action: "inspect the sandbox before retrying", Committed: committed,
		})
	}
	committed = true
	result = deleting
	if err := s.dependencies.reporter.Status("removing sandbox disk"); err != nil {
		return deleting, errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: "remove sandbox",
			Entity:    reference,
			Phase:     "report",
			Action:    "retry removal to finish cleanup",
			Committed: true,
		})
	}
	// A clone can fail after Create but before the VMM claims its empty scope.
	if pool := s.dependencies.scopePool; pool != nil {
		if err := pool.remove(ctx, deleting.ID); err != nil {
			return deleting, errdefs.WithContext(err, errdefs.ContextInfo{
				Operation: "remove sandbox", Entity: reference, Phase: "scope cleanup",
				Action: "retry removal to finish cleanup", Committed: true,
			})
		}
	}
	if err := s.dependencies.disks.Remove(ctx, deleting.ID); err != nil {
		return deleting, errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: "remove sandbox",
			Entity:    reference,
			Phase:     "disk cleanup",
			Action:    "retry removal to finish cleanup",
			Committed: true,
		})
	}
	if hasNetwork {
		if err := s.dependencies.reporter.Status("removing sandbox network"); err != nil {
			return deleting, errdefs.WithContext(err, errdefs.ContextInfo{
				Operation: "remove sandbox",
				Entity:    reference,
				Phase:     "report",
				Action:    "retry removal to finish cleanup",
				Committed: true,
			})
		}
		if err := networkProvider.Delete(ctx, deleting.ID); err != nil {
			return deleting, errdefs.WithContext(err, errdefs.ContextInfo{
				Operation: "remove sandbox",
				Entity:    reference,
				Phase:     "network cleanup",
				Action:    "retry removal to finish cleanup",
				Committed: true,
			})
		}
	}
	if err := s.dependencies.reporter.Status("removing VMM logs"); err != nil {
		return deleting, errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: "remove sandbox",
			Entity:    reference,
			Phase:     "report",
			Action:    "retry removal to finish cleanup",
			Committed: true,
		})
	}
	if err := backend.RemoveLogs(ctx, deleting.ID); err != nil {
		return deleting, errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: "remove sandbox",
			Entity:    reference,
			Phase:     "log cleanup",
			Action:    "retry removal to finish cleanup",
			Committed: true,
		})
	}
	if err := s.dependencies.reporter.Status("releasing metadata and image reference"); err != nil {
		return deleting, errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: "remove sandbox",
			Entity:    reference,
			Phase:     "report",
			Action:    "retry removal to finish cleanup",
			Committed: true,
		})
	}
	if err := s.dependencies.catalog.FinalizeDelete(ctx, deleting.ID, deleting.Generation); err != nil {
		return deleting, errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: "remove sandbox",
			Entity:    reference,
			Phase:     "finalize",
			Action:    "retry removal to finish cleanup",
			Committed: true,
		})
	}
	if err := s.dependencies.reporter.Committed(deleting); err != nil {
		return deleting, errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: "remove sandbox",
			Entity:    reference,
			Phase:     "report",
			Action:    "sandbox was deleted; do not retry",
			Committed: true,
		})
	}
	return deleting, nil
}

// compensate removes every potentially owned resource before forgetting the
// Creating reservation. If cleanup cannot be proven complete, Error retains
// the resource owner and image pin.
func (s *SandboxService) compensate(ctx context.Context, record types.Sandbox, phase string, cause error) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.dependencies.cleanupTimeout)
	defer cancel()
	cleanupErr := s.dependencies.disks.Remove(cleanupCtx, record.ID)
	if provider, hasNetwork, providerErr := s.networkProvider(record); providerErr != nil {
		cleanupErr = errors.Join(cleanupErr, providerErr)
	} else if hasNetwork {
		cleanupErr = errors.Join(cleanupErr, provider.Delete(cleanupCtx, record.ID))
	}
	if cleanupErr == nil {
		forgetErr := s.dependencies.catalog.Forget(cleanupCtx, record.ID, record.Generation)
		if forgetErr == nil {
			return errdefs.WithContext(cause, errdefs.ContextInfo{
				Operation: "create sandbox",
				Entity:    record.Config.Name,
				Phase:     phase,
				Action:    "fix the failure and retry",
			})
		}
		cleanupErr = forgetErr
	}
	failure := types.SandboxFailure{Phase: phase, Message: errors.Join(cause, cleanupErr).Error()}
	_, markErr := s.dependencies.catalog.MarkError(cleanupCtx, record.ID, record.Generation, failure, s.dependencies.now().UTC())
	return errdefs.WithContext(errors.Join(cause, cleanupErr, markErr), errdefs.ContextInfo{
		Operation: "create sandbox",
		Entity:    record.Config.Name,
		Phase:     phase,
		Action:    "inspect or remove the retained error sandbox",
	})
}

func (s *SandboxService) prepareNetwork(ctx context.Context, request CreateSandboxRequest, networkProvider network.Provider, record *types.Sandbox) (string, error) {
	id, backend := record.ID, request.Config.NetworkBackend
	setup := types.NetworkSetup{}
	if _, hotpluggable := networkProvider.(network.Resizer); request.Config.NICs == 0 && hotpluggable {
		namespace, prepareErr := networkProvider.Prepare(ctx, id)
		if prepareErr != nil {
			return "network prepare", prepareErr
		}
		if namespace != "" || networkProvider.Type() == types.NetworkBackendBridge || networkProvider.Type() == types.NetworkBackendEBPF {
			setup = types.NetworkSetup{Backend: networkProvider.Type(), Namespace: namespace, Interfaces: []types.NetworkInterface{}}
			record.Network = setup
		}
	}
	if request.Config.NICs > 0 {
		if err := s.dependencies.reporter.Status("preparing sandbox network"); err != nil {
			return "report", err
		}
		namespace, err := networkProvider.Prepare(ctx, id)
		if err != nil {
			return "network prepare", err
		}
		if err := s.dependencies.reporter.Status("allocating sandbox network interfaces"); err != nil {
			return "report", err
		}
		specs := network.AddRange(0, request.Config.NICs)
		queues := network.QueueCount(request.Config.CPUs)
		for index := range specs {
			specs[index].Queues = queues
			specs[index].DHCP = backend == types.NetworkBackendBridge && !request.Config.BridgeStatic
			specs[index].Policy = request.Config.NetworkPolicy
		}
		interfaces, err := networkProvider.Add(ctx, id, request.Config.NetworkName, specs...)
		if err != nil {
			return "network add", err
		}
		setup = types.NetworkSetup{Backend: networkProvider.Type(), Namespace: namespace, Interfaces: interfaces}
		if err := setup.Validate(); err != nil {
			return "network result", err
		}
		if len(interfaces) != request.Config.NICs {
			return "network result", fmt.Errorf("network provider returned %d interfaces, expected %d", len(interfaces), request.Config.NICs)
		}
		record.Network = setup
		record.Config.NetworkName = interfaces[0].Network
		// Links stay up after CNI ADD. Start unquiesces retained plumbing before
		// launch, while Stop quiesces it after the VMM is gone. Quiescing here
		// only to unquiesce again in Start added a full network round trip to
		// every create/run and clone.
	}
	return "", nil
}
