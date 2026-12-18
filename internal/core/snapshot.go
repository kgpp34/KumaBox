package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"github.com/kumabox/kumabox/internal/admission"
	"github.com/kumabox/kumabox/internal/config"
	"github.com/kumabox/kumabox/internal/errdefs"
	filelock "github.com/kumabox/kumabox/internal/lock/flock"
	"github.com/kumabox/kumabox/internal/snapshot"
	"github.com/kumabox/kumabox/internal/storage"
	"github.com/kumabox/kumabox/internal/timing"
	"github.com/kumabox/kumabox/internal/types"
	"github.com/kumabox/kumabox/internal/vmm"
)

// SaveSnapshotRequest contains operator labels for one live sandbox capture.
type SaveSnapshotRequest = types.SaveSnapshotRequest

// SnapshotReporter receives capture stages without controlling the workflow.
type SnapshotReporter interface {
	Status(string) error
	Committed(types.Snapshot) error
}

type snapshotCatalog interface {
	Reserve(context.Context, types.Snapshot) error
	Commit(context.Context, types.SnapshotID, int64, time.Time) (types.Snapshot, error)
	Touch(context.Context, types.SnapshotID, time.Time) (types.Snapshot, error)
	Forget(context.Context, types.SnapshotID) error
	Resolve(context.Context, string) (types.Snapshot, error)
	List(context.Context) ([]types.Snapshot, error)
	BeginDelete(context.Context, string) (types.Snapshot, error)
	FinalizeDelete(context.Context, types.SnapshotID) error
	Pin(context.Context, string, string, string, time.Time) (types.SnapshotPin, error)
	Unpin(context.Context, string, string) error
	PinsFor(context.Context, types.SnapshotID) ([]types.SnapshotPin, error)
	ListPins(context.Context) ([]types.SnapshotPin, error)
}

// SnapshotService coordinates sandbox locking, VMM capture, artifact
// publication, and snapshot metadata.
type SnapshotService struct {
	*applicationState
	reporter SnapshotReporter
	newID    func() (types.SnapshotID, error)
}

// OpenSnapshots assembles the local snapshot service. The caller must close it.
func OpenSnapshots(ctx context.Context, configuration config.Config, reporter SnapshotReporter) (*SnapshotService, error) {
	application, err := OpenApplication(ctx, configuration, reporter)
	if err != nil {
		return nil, err
	}
	return application.Snapshots, nil
}

// Close releases the shared metadata engine.
func (s *SnapshotService) Close() error {
	if s == nil {
		return nil
	}
	return s.close()
}

// Save captures native VMM state and the writable COW disk at one paused point.
// The source resumes before artifact publication and metadata commit.
//
//	Running -> lock -> reserve -> stage -> pause/capture/resume -> publish -> ready
//	                              \--- failure: clean stage + reservation ---/
func (s *SnapshotService) Save(ctx context.Context, request SaveSnapshotRequest) (types.Snapshot, error) {
	return s.capture(ctx, request, false)
}

// Hibernate captures and persists a running sandbox while it remains paused,
// then stops its VMM before committing Stopped. Restore resumes that snapshot.
func (s *SnapshotService) Hibernate(ctx context.Context, request SaveSnapshotRequest) (types.Snapshot, error) {
	return s.capture(ctx, request, true)
}

// capture owns the shared reservation and publication contract. The optional
// hibernate tail moves publication inside the VMM pause window.
func (s *SnapshotService) capture(ctx context.Context, request SaveSnapshotRequest, hibernate bool) (result types.Snapshot, returnErr error) {
	if s == nil || s.applicationState == nil || s.lifecycle == nil || s.images == nil || s.sandboxes == nil || s.snapshots == nil || s.runtimes == nil || s.reporter == nil || s.newID == nil || s.now == nil {
		return types.Snapshot{}, errors.New("snapshot service is not configured")
	}
	if request.Incremental && request.FilesystemOnly {
		return types.Snapshot{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, errors.New("incremental and filesystem-only snapshots are mutually exclusive"))
	}
	if request.SandboxReference == "" {
		return types.Snapshot{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, errors.New("SANDBOX must not be empty"))
	}
	operation := "save snapshot"
	if hibernate {
		operation = "hibernate sandbox"
	}
	if s.configuration.Timings {
		started := time.Now()
		ctx = timing.WithTrace(ctx)
		defer func() {
			slog.InfoContext(ctx, "snapshot timings", "operation", operation, "sandbox", request.SandboxReference, "snapshot_id", result.ID.String(), "failed", returnErr != nil, "incremental", request.Incremental, "filesystem_only", request.FilesystemOnly, "total", time.Since(started), timing.Phases(ctx))
		}()
	}
	if err := s.reporter.Status("resolving sandbox"); err != nil {
		return types.Snapshot{}, err
	}
	record, err := s.sandboxes.Resolve(ctx, request.SandboxReference)
	if err != nil {
		return types.Snapshot{}, err
	}
	lockPath, err := s.sandboxPaths.Lock(record.ID)
	if err != nil {
		return types.Snapshot{}, err
	}
	if err := s.reporter.Status("waiting for sandbox operation lock"); err != nil {
		return types.Snapshot{}, err
	}
	lock := filelock.New(lockPath)
	acquired := timing.Begin(ctx, "sandbox_lock")
	err = lock.Lock(ctx)
	acquired()
	if err != nil {
		return types.Snapshot{}, errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: operation,
			Entity:    request.SandboxReference,
			Phase:     "lock",
			Action:    "retry the snapshot",
		})
	}
	defer func() {
		returnErr = errors.Join(returnErr, errdefs.WithContext(lock.Unlock(context.WithoutCancel(ctx)), errdefs.ContextInfo{
			Operation: operation,
			Entity:    request.SandboxReference,
			Phase:     "unlock",
			Action:    "inspect the snapshot before retrying",
			Committed: result.ID != "",
		}))
	}()

	record, err = s.sandboxes.Resolve(ctx, record.ID.String())
	if err != nil {
		return types.Snapshot{}, err
	}
	s.lifecycle.dependencies.execPool.drop(record.ID, nil)
	stoppedFilesystemOnly := request.FilesystemOnly && !hibernate && record.State == types.SandboxStateStopped
	if !stoppedFilesystemOnly && (record.State != types.SandboxStateRunning || record.Generation < 2) {
		return types.Snapshot{}, errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, fmt.Errorf("sandbox %s in state %s cannot be snapshotted", record.ID, record.State))
	}
	backend, err := s.runtimes.Backend(record.VMM)
	if err != nil {
		return types.Snapshot{}, err
	}
	var hibernator vmm.Hibernator
	var snapshotter vmm.Snapshotter
	var observation vmm.Observation
	if !stoppedFilesystemOnly {
		if hibernate {
			var ok bool
			hibernator, ok = backend.(vmm.Hibernator)
			if !ok {
				return types.Snapshot{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeHostIncompatible, fmt.Errorf("VMM backend %q does not support hibernate", record.VMM))
			}
		} else {
			var ok bool
			snapshotter, ok = backend.(vmm.Snapshotter)
			if !ok {
				return types.Snapshot{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeHostIncompatible, fmt.Errorf("VMM backend %q does not support snapshots", record.VMM))
			}
		}
		if _, err := recoverRuntimeCapture(ctx, backend, record.ID, record.Generation-1); err != nil {
			return types.Snapshot{}, err
		}
		observation, err = backend.Observe(ctx, record.ID, record.Generation-1)
		if err != nil {
			return types.Snapshot{}, err
		}
		if observation.State != vmm.ProcessRunning {
			return types.Snapshot{}, errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, errors.New("sandbox has no ready VMM process to snapshot"))
		}
	}
	admissionDiskBytes := record.Config.Memory
	if request.FilesystemOnly {
		admissionDiskBytes = 0
	}
	admissionLease, err := s.lifecycle.admit(ctx, admission.Request{
		Operation: operation, DiskBytes: admissionDiskBytes,
	})
	if err != nil {
		return types.Snapshot{}, err
	}
	defer admissionLease.Release()
	image, err := s.images.WithAvailable(ctx, record.ImageDigest.String(), func(image types.Image) error {
		if image.ManifestDigest != record.ImageDigest {
			return errors.New("snapshot image differs from the sandbox pin")
		}
		return nil
	})
	if err != nil {
		return types.Snapshot{}, errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: operation,
			Entity:    request.SandboxReference,
			Phase:     "image",
			Action:    "restore the pinned image before snapshotting",
		})
	}
	id, err := s.newID()
	if err != nil {
		return types.Snapshot{}, err
	}
	kind := types.SnapshotKindFull
	if request.FilesystemOnly {
		kind = types.SnapshotKindFilesystem
	}
	pending := types.Snapshot{
		ID: id, Name: request.Name, Kind: kind, Description: request.Description,
		SandboxID: record.ID, SourceGeneration: record.Generation,
		ImageDigest: record.ImageDigest, RegistryReference: image.RegistryReference,
		VMM: record.VMM, Config: record.Config,
		CreatedAt: s.now().UTC(),
	}
	if err := pending.Validate(); err != nil {
		return types.Snapshot{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
	}
	snapshotLockPath, err := s.paths.Lock(id)
	if err != nil {
		return types.Snapshot{}, err
	}
	snapshotLock := filelock.New(snapshotLockPath)
	if err := snapshotLock.Lock(ctx); err != nil {
		return types.Snapshot{}, errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: operation,
			Entity:    id.String(),
			Phase:     "lock snapshot",
			Action:    "retry the snapshot",
		})
	}
	defer func() {
		returnErr = errors.Join(returnErr, snapshotLock.Unlock(context.WithoutCancel(ctx)))
	}()
	if err := s.reporter.Status("reserving snapshot identity"); err != nil {
		return types.Snapshot{}, err
	}
	if err := s.snapshots.Reserve(ctx, pending); err != nil {
		return types.Snapshot{}, err
	}
	reserved, published := true, false
	defer func() {
		if returnErr == nil || !reserved || result.ID != "" || errors.Is(returnErr, vmm.ErrCaptureRecoveryPending) {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		// Forget refuses ready records. Only an uncommitted reservation may
		// release its published directory after an uncertain commit error.
		if err := s.snapshots.Forget(cleanupCtx, id); err != nil {
			returnErr = errors.Join(returnErr, err)
			return
		}
		returnErr = errors.Join(returnErr, snapshot.IgnoreAbsence(s.paths.RemoveStage(id)), s.paths.Remove(id))
	}()
	if err := s.paths.PrepareStage(id); err != nil {
		return types.Snapshot{}, err
	}
	cowSource, err := s.sandboxPaths.COW(record.ID)
	if err != nil {
		return types.Snapshot{}, err
	}
	cowDestination, err := s.paths.StageCOW(id)
	if err != nil {
		return types.Snapshot{}, err
	}
	stage, err := s.paths.Stage(id)
	if err != nil {
		return types.Snapshot{}, err
	}
	if err := s.reporter.Status("capturing VMM and writable disk"); err != nil {
		return types.Snapshot{}, err
	}
	plan := vmm.SnapshotPlan{
		Process: observation.Process, Destination: stage,
		WritableFiles:  []vmm.SnapshotFile{{Source: cowSource, Destination: cowDestination}},
		FilesystemOnly: request.FilesystemOnly, Incremental: request.Incremental,
	}
	for _, spec := range record.Config.DataDisks {
		source, err := s.sandboxPaths.DataDisk(record.ID, spec.Name)
		if err != nil {
			return types.Snapshot{}, err
		}
		plan.WritableFiles = append(plan.WritableFiles, vmm.SnapshotFile{
			Source: source, Destination: filepath.Join(stage, types.DataDiskFile(spec.Name)),
		})
	}
	var stopping types.Sandbox
	persist := func() error {
		if err := s.reporter.Status("publishing snapshot artifacts"); err != nil {
			return err
		}
		publishedFiles := timing.Begin(ctx, "publish")
		publishErr := s.paths.Publish(id)
		publishedFiles()
		if err := publishErr; err != nil {
			final, pathErr := s.paths.Dir(id)
			if pathErr == nil {
				_, statErr := os.Stat(final)
				published = statErr == nil
			}
			return errdefs.WithContext(errors.Join(err, pathErr), errdefs.ContextInfo{
				Operation: operation,
				Entity:    request.SandboxReference,
				Phase:     "publish",
				Action:    "inspect snapshot storage before retrying",
				Committed: published,
			})
		}
		published = true
		size, err := s.paths.Size(id)
		if err != nil {
			return errdefs.WithContext(err, errdefs.ContextInfo{
				Operation: operation,
				Entity:    request.SandboxReference,
				Phase:     "measure",
				Action:    "inspect snapshot storage before retrying",
				Committed: true,
			})
		}
		if err := s.reporter.Status("committing snapshot metadata"); err != nil {
			return errdefs.WithContext(err, errdefs.ContextInfo{
				Operation: operation,
				Entity:    request.SandboxReference,
				Phase:     "report",
				Action:    "inspect snapshot storage before retrying",
				Committed: true,
			})
		}
		committed := timing.Begin(ctx, "metadata_commit")
		result, err = s.snapshots.Commit(ctx, id, size, s.now().UTC())
		committed()
		if err != nil {
			result = types.Snapshot{}
			return err
		}
		s.goldenPool().activate(result)
		if hibernate {
			if err := s.reporter.Status("committing stopping state"); err != nil {
				return err
			}
			stopping, err = s.sandboxes.BeginStop(ctx, record.ID, record.Generation, s.now().UTC())
			if err != nil {
				return err
			}
		}
		return nil
	}
	switch {
	case hibernate:
		if err := hibernator.Hibernate(ctx, plan, persist); err != nil {
			return result, errdefs.WithContext(err, errdefs.ContextInfo{
				Operation: operation,
				Entity:    request.SandboxReference,
				Phase:     "capture or stop",
				Action:    "inspect the sandbox and snapshot before retrying",
				Committed: result.ID != "" || stopping.Generation > 0,
			})
		}
		if err := s.reporter.Status("cleaning stopped runtime"); err != nil {
			return result, errdefs.WithContext(err, errdefs.ContextInfo{
				Operation: operation,
				Entity:    request.SandboxReference,
				Phase:     "report",
				Action:    "retry stop to finish cleanup",
				Committed: true,
			})
		}
		if err := backend.Cleanup(ctx, record.ID); err != nil {
			return result, errdefs.WithContext(err, errdefs.ContextInfo{
				Operation: operation,
				Entity:    request.SandboxReference,
				Phase:     "cleanup runtime",
				Action:    "retry stop to finish cleanup",
				Committed: true,
			})
		}
		if err := s.lifecycle.quiesceNetwork(ctx, stopping); err != nil {
			return result, errdefs.WithContext(err, errdefs.ContextInfo{
				Operation: operation,
				Entity:    request.SandboxReference,
				Phase:     "quiesce network",
				Action:    "retry stop to finish cleanup",
				Committed: true,
			})
		}
		if _, err := s.sandboxes.MarkStopped(ctx, record.ID, stopping.Generation, types.SandboxStateStopping, s.now().UTC()); err != nil {
			return result, errdefs.WithContext(err, errdefs.ContextInfo{
				Operation: operation,
				Entity:    request.SandboxReference,
				Phase:     "mark stopped",
				Action:    "retry stop to finish cleanup",
				Committed: true,
			})
		}
	case stoppedFilesystemOnly:
		copied := timing.Begin(ctx, "capture_disks")
		for _, file := range plan.WritableFiles {
			if err := storage.CloneFile(file.Destination, file.Source); err != nil {
				return types.Snapshot{}, errdefs.WithContext(err, errdefs.ContextInfo{
					Operation: operation,
					Entity:    request.SandboxReference,
					Phase:     "capture",
					Action:    "inspect the stopped sandbox disks and retry",
				})
			}
		}
		copied()
		if err := persist(); err != nil {
			return result, err
		}
	default:
		if err := snapshotter.Snapshot(ctx, plan); err != nil {
			return types.Snapshot{}, errdefs.WithContext(err, errdefs.ContextInfo{
				Operation: operation,
				Entity:    request.SandboxReference,
				Phase:     "capture",
				Action:    "inspect the running sandbox and retry",
			})
		}
		if err := persist(); err != nil {
			return result, err
		}
	}
	if err := s.reporter.Committed(result); err != nil {
		return result, errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: operation,
			Entity:    request.SandboxReference,
			Phase:     "report",
			Action:    "snapshot was saved; inspect it before retrying",
			Committed: true,
		})
	}
	return result, nil
}

// List returns every ready snapshot.
func (s *SnapshotService) List(ctx context.Context) ([]types.Snapshot, error) {
	if s == nil || s.applicationState == nil || s.snapshots == nil {
		return nil, errors.New("snapshot service is not configured")
	}
	return s.snapshots.List(ctx)
}

// ListForSandbox resolves a sandbox name or ID before filtering ready captures.
func (s *SnapshotService) ListForSandbox(ctx context.Context, sandboxReference string) ([]types.Snapshot, error) {
	if s == nil || s.applicationState == nil || s.sandboxes == nil || s.snapshots == nil {
		return nil, errors.New("snapshot service is not configured")
	}
	owner, err := s.sandboxes.Resolve(ctx, sandboxReference)
	if err != nil {
		return nil, err
	}
	listed, err := s.snapshots.List(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]types.Snapshot, 0)
	for _, capture := range listed {
		if capture.SandboxID == owner.ID {
			result = append(result, capture)
		}
	}
	return result, nil
}

// Inspect resolves one ready snapshot by name or complete ID.
func (s *SnapshotService) Inspect(ctx context.Context, reference string) (types.Snapshot, error) {
	if s == nil || s.applicationState == nil || s.snapshots == nil {
		return types.Snapshot{}, errors.New("snapshot service is not configured")
	}
	return s.snapshots.Resolve(ctx, reference)
}

// Pin durably binds an external holder to a ready snapshot under the snapshot's
// shared read lock so removal and LRU eviction cannot reclaim it while pinned.
func (s *SnapshotService) Pin(ctx context.Context, reference string, options types.SnapshotPinOptions) (result types.SnapshotPin, returnErr error) {
	if s == nil || s.applicationState == nil || s.snapshots == nil || s.now == nil {
		return types.SnapshotPin{}, errors.New("snapshot service is not configured")
	}
	if err := options.Validate(); err != nil {
		return types.SnapshotPin{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
	}
	record, err := s.snapshots.Resolve(ctx, reference)
	if err != nil {
		return types.SnapshotPin{}, err
	}
	lockPath, err := s.paths.Lock(record.ID)
	if err != nil {
		return types.SnapshotPin{}, err
	}
	lock := filelock.New(lockPath)
	if err := lock.RLock(ctx); err != nil {
		return types.SnapshotPin{}, errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: "pin snapshot",
			Entity:    reference,
			Phase:     "lock",
			Action:    "retry pinning the snapshot",
		})
	}
	defer func() { returnErr = errors.Join(returnErr, lock.Unlock(context.WithoutCancel(ctx))) }()
	return s.snapshots.Pin(ctx, record.ID.String(), options.Holder, options.Reason, s.now().UTC())
}

// Unpin idempotently releases a holder's durable pin on a snapshot.
func (s *SnapshotService) Unpin(ctx context.Context, reference, holder string) (returnErr error) {
	if s == nil || s.applicationState == nil || s.snapshots == nil {
		return errors.New("snapshot service is not configured")
	}
	if err := types.ValidateSnapshotPinHolder(holder); err != nil {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
	}
	record, err := s.snapshots.Resolve(ctx, reference)
	if err != nil {
		if code, ok := errdefs.CodeOf(err); ok && code == errdefs.CodeNotFound {
			if _, parseErr := types.ParseSnapshotID(reference); parseErr == nil {
				return s.snapshots.Unpin(ctx, reference, holder)
			}
		}
		return err
	}
	lockPath, err := s.paths.Lock(record.ID)
	if err != nil {
		return err
	}
	lock := filelock.New(lockPath)
	if err := lock.RLock(ctx); err != nil {
		return errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: "unpin snapshot",
			Entity:    reference,
			Phase:     "lock",
			Action:    "retry unpinning the snapshot",
		})
	}
	defer func() { returnErr = errors.Join(returnErr, lock.Unlock(context.WithoutCancel(ctx))) }()
	return s.snapshots.Unpin(ctx, record.ID.String(), holder)
}

// ListPins lists durable pins for one snapshot, or across all snapshots when
// reference is empty.
func (s *SnapshotService) ListPins(ctx context.Context, reference string) ([]types.SnapshotPin, error) {
	if s == nil || s.applicationState == nil || s.snapshots == nil {
		return nil, errors.New("snapshot service is not configured")
	}
	if reference == "" {
		return s.snapshots.ListPins(ctx)
	}
	record, err := s.snapshots.Resolve(ctx, reference)
	if err != nil {
		return nil, err
	}
	return s.snapshots.PinsFor(ctx, record.ID)
}

// Remove records deletion intent before removing artifacts, then releases the
// metadata name. A failure after intent is retryable with the same reference.
func (s *SnapshotService) Remove(ctx context.Context, reference string) (result types.Snapshot, returnErr error) {
	if s == nil || s.applicationState == nil || s.snapshots == nil {
		return types.Snapshot{}, errors.New("snapshot service is not configured")
	}
	record, err := s.snapshots.BeginDelete(ctx, reference)
	if err != nil {
		return types.Snapshot{}, err
	}
	lockPath, err := s.paths.Lock(record.ID)
	if err != nil {
		return record, err
	}
	lock := filelock.New(lockPath)
	if err := lock.Lock(ctx); err != nil {
		return record, errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: "remove snapshot",
			Entity:    reference,
			Phase:     "lock",
			Action:    "retry snapshot removal",
			Committed: true,
		})
	}
	defer func() {
		returnErr = errors.Join(returnErr, errdefs.WithContext(lock.Unlock(context.WithoutCancel(ctx)), errdefs.ContextInfo{
			Operation: "remove snapshot",
			Entity:    reference,
			Phase:     "unlock",
			Action:    "retry snapshot removal",
			Committed: true,
		}))
	}()
	if err := s.goldenPool().stop(record.ID); err != nil {
		return record, fmt.Errorf("drain golden pool: %w", err)
	}
	if err := snapshot.IgnoreAbsence(s.paths.Remove(record.ID)); err != nil {
		return record, errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: "remove snapshot",
			Entity:    reference,
			Phase:     "remove artifacts",
			Action:    "retry snapshot removal",
			Committed: true,
		})
	}
	if err := s.snapshots.FinalizeDelete(ctx, record.ID); err != nil {
		return record, err
	}
	return record, nil
}

// RestoreOptions selects an external capture and whether a different source
// sandbox identity may be restored into the target.
type RestoreOptions = types.RestoreOptions

// Restore replaces a stopped sandbox's writable disks and launches its native
// VMM snapshot. A live or retained-error source is cleaned through the normal
// stop lifecycle before replacement.
//
//	snapshot lock -> validate + stage disks -> stop -> sandbox lock -> Starting
//	                                                               -> disk replace
//	                                                              -> VMM restore -> Running
func (s *SnapshotService) Restore(ctx context.Context, sandboxReference, snapshotReference string) (result types.Sandbox, returnErr error) {
	return s.RestoreWithOptions(ctx, sandboxReference, snapshotReference, RestoreOptions{})
}

// RestoreWithOptions also accepts an exported directory. Its native state is
// rebound through the VMM cloner so host paths and NICs can differ from the
// machine that produced the snapshot.
func (s *SnapshotService) RestoreWithOptions(ctx context.Context, sandboxReference, snapshotReference string, options RestoreOptions) (result types.Sandbox, returnErr error) {
	if s == nil || s.applicationState == nil || s.lifecycle == nil || s.snapshots == nil || s.runtimes == nil || s.reporter == nil || s.now == nil {
		return types.Sandbox{}, errors.New("snapshot restore service is not configured")
	}
	if sandboxReference == "" || (snapshotReference == "") == (options.SourceDirectory == "") || (options.Force && options.SourceDirectory == "") {
		return types.Sandbox{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, errors.New("provide SANDBOX and exactly one of SNAPSHOT or --from-dir; --force requires --from-dir"))
	}
	if err := options.MemoryMode.Validate(); err != nil {
		return types.Sandbox{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
	}
	if err := s.reporter.Status("resolving snapshot and sandbox"); err != nil {
		return types.Sandbox{}, err
	}
	record, err := s.sandboxes.Resolve(ctx, sandboxReference)
	if err != nil {
		return types.Sandbox{}, err
	}
	var capture types.Snapshot
	var snapshotDir string
	if options.SourceDirectory != "" {
		stage, stageErr := os.MkdirTemp(s.paths.StagingDir(), "restore-*")
		if stageErr != nil {
			return types.Sandbox{}, stageErr
		}
		defer func() { returnErr = errors.Join(returnErr, os.RemoveAll(stage)) }()
		capture, err = snapshot.StageDirectory(ctx, options.SourceDirectory, stage)
		if err != nil {
			return types.Sandbox{}, errdefs.New(errdefs.ClassCorrupt, errdefs.CodeArtifactCorrupt, err)
		}
		snapshotDir = stage
	} else {
		capture, err = s.snapshots.Resolve(ctx, snapshotReference)
		if err != nil {
			return types.Sandbox{}, err
		}
		snapshotLockPath, err := s.paths.Lock(capture.ID)
		if err != nil {
			return types.Sandbox{}, err
		}
		snapshotLock := filelock.New(snapshotLockPath)
		if err := snapshotLock.RLock(ctx); err != nil {
			return types.Sandbox{}, errdefs.WithContext(err, errdefs.ContextInfo{
				Operation: "restore sandbox",
				Entity:    sandboxReference,
				Phase:     "lock snapshot",
				Action:    "retry the restore",
			})
		}
		defer func() {
			returnErr = errors.Join(returnErr, errdefs.WithContext(snapshotLock.Unlock(context.WithoutCancel(ctx)), errdefs.ContextInfo{
				Operation: "restore sandbox",
				Entity:    sandboxReference,
				Phase:     "unlock snapshot",
				Action:    "inspect the sandbox before retrying",
				Committed: result.Generation > 0,
			}))
		}()
		snapshotDir, err = s.paths.Dir(capture.ID)
		if err != nil {
			return types.Sandbox{}, err
		}
	}
	if err := validateRestoreSource(record, capture, options); err != nil {
		return types.Sandbox{}, err
	}
	backend, err := s.runtimes.Backend(record.VMM)
	if err != nil {
		return record, err
	}
	fsOnly := capture.IsFilesystemOnly()
	restorer, canRestore := backend.(vmm.Restorer)
	cloner, canClone := backend.(vmm.Cloner)
	if !fsOnly && ((options.SourceDirectory == "" && !canRestore) || (options.SourceDirectory != "" && !canClone)) {
		return record, errdefs.New(errdefs.ClassInvalid, errdefs.CodeHostIncompatible, fmt.Errorf("VMM backend %q does not support restore", record.VMM))
	}
	if err := s.reporter.Status("validating snapshot artifacts"); err != nil {
		return record, err
	}
	snapshotCOW := filepath.Join(snapshotDir, "cow.raw")
	if info, err := os.Lstat(snapshotCOW); err != nil {
		return record, errdefs.New(errdefs.ClassUnavailable, errdefs.CodeArtifactUnavailable, err)
	} else if !info.Mode().IsRegular() || info.Size() == 0 || (options.SourceDirectory != "" && info.Size() != capture.Config.Storage) {
		return record, errdefs.New(errdefs.ClassCorrupt, errdefs.CodeArtifactCorrupt, errors.New("snapshot COW has an invalid file type or logical size"))
	}
	if err := validateCapturedDataDisks(snapshotDir, capture.Config.DataDisks); err != nil {
		return record, errdefs.New(errdefs.ClassCorrupt, errdefs.CodeArtifactCorrupt, err)
	}
	if !fsOnly {
		if validator, ok := backend.(vmm.RestoreValidator); ok {
			if err := validator.ValidateRestore(ctx, snapshotDir, options.MemoryMode); err != nil {
				if ctx.Err() != nil {
					return record, ctx.Err()
				}
				if _, classified := errdefs.CodeOf(err); classified {
					return record, err
				}
				return record, errdefs.New(errdefs.ClassCorrupt, errdefs.CodeArtifactCorrupt, err)
			}
		}
	}
	if err := s.reporter.Status("checking host runtime"); err != nil {
		return record, err
	}
	if err := backend.Preflight(); err != nil {
		return record, err
	}
	if options.Pull {
		if err := s.ensureCloneImage(ctx, capture); err != nil {
			return record, err
		}
	}
	if options.SourceDirectory != "" || fsOnly {
		if _, err := s.images.WithAvailable(ctx, capture.ImageDigest.String(), func(types.Image) error { return nil }); err != nil {
			return record, errdefs.WithContext(err, errdefs.ContextInfo{
				Operation: "restore sandbox",
				Entity:    sandboxReference,
				Phase:     "resolve image",
				Action:    "import or pull the snapshot image before restoring",
			})
		}
	}
	var stagedCOW string
	if options.SourceDirectory != "" {
		stagedCOW = snapshotDir + "-cow.raw"
	} else {
		stagedCOW, err = s.paths.RestoreCOW(capture.ID, record.ID)
		if err != nil {
			return record, err
		}
	}
	if err := ignoreNotExist(os.Remove(stagedCOW)); err != nil {
		return record, errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: "restore sandbox",
			Entity:    sandboxReference,
			Phase:     "clean staging disk",
			Action:    "inspect snapshot staging storage before retrying",
		})
	}
	defer func() { returnErr = errors.Join(returnErr, ignoreNotExist(os.Remove(stagedCOW))) }()
	if err := s.reporter.Status("staging snapshot writable disk"); err != nil {
		return record, err
	}
	if err := storage.CloneFile(stagedCOW, snapshotCOW); err != nil {
		return record, errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: "restore sandbox",
			Entity:    sandboxReference,
			Phase:     "stage disk",
			Action:    "verify the snapshot and retry",
		})
	}
	// Each writable disk is staged while the old VM can still run. After stop,
	// only target-owned paths are replaced; a failed copy leaves them untouched.
	stagedData := make([]vmm.SnapshotFile, 0, len(capture.Config.DataDisks))
	defer func() {
		for _, file := range stagedData {
			returnErr = errors.Join(returnErr, ignoreNotExist(os.Remove(file.Source)))
		}
	}()
	for _, spec := range capture.Config.DataDisks {
		live, err := s.sandboxPaths.DataDisk(record.ID, spec.Name)
		if err != nil {
			return record, err
		}
		staged := stagedCOW + "-" + types.DataDiskFile(spec.Name)
		if err := ignoreNotExist(os.Remove(staged)); err != nil {
			return record, err
		}
		stagedData = append(stagedData, vmm.SnapshotFile{Source: staged, Destination: live})
		if err := storage.CloneFile(staged, filepath.Join(snapshotDir, types.DataDiskFile(spec.Name))); err != nil {
			return record, errdefs.WithContext(err, errdefs.ContextInfo{
				Operation: "restore sandbox",
				Entity:    sandboxReference,
				Phase:     "stage data disk",
				Action:    "verify the snapshot and retry",
			})
		}
	}
	stoppedForRestore := false
	defer func() {
		if stoppedForRestore && returnErr != nil {
			returnErr = errdefs.WithContext(returnErr, errdefs.ContextInfo{
				Operation: "restore sandbox",
				Entity:    sandboxReference,
				Phase:     "after stop",
				Action:    "inspect the stopped or retained-error sandbox before retrying",
				Committed: true,
			})
		}
	}()
	switch record.State {
	case types.SandboxStateRunning, types.SandboxStateStarting, types.SandboxStateStopping, types.SandboxStateError:
		if err := s.reporter.Status("stopping current sandbox runtime"); err != nil {
			return types.Sandbox{}, err
		}
		if _, err := s.lifecycle.StopWithOptions(ctx, record.ID.String(), types.StopOptions{Force: true}); err != nil {
			return types.Sandbox{}, errdefs.WithContext(err, errdefs.ContextInfo{
				Operation: "restore sandbox",
				Entity:    sandboxReference,
				Phase:     "stop",
				Action:    "inspect the sandbox before retrying",
				Committed: true,
			})
		}
		stoppedForRestore = true
	case types.SandboxStateStopped:
	default:
		return types.Sandbox{}, errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, fmt.Errorf("sandbox %s in state %s cannot be restored", record.ID, record.State))
	}
	sandboxLockPath, err := s.sandboxPaths.Lock(record.ID)
	if err != nil {
		return types.Sandbox{}, err
	}
	if err := s.reporter.Status("waiting for sandbox operation lock"); err != nil {
		return types.Sandbox{}, err
	}
	sandboxLock := filelock.New(sandboxLockPath)
	if err := sandboxLock.Lock(ctx); err != nil {
		return types.Sandbox{}, errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: "restore sandbox",
			Entity:    sandboxReference,
			Phase:     "lock sandbox",
			Action:    "retry the restore",
		})
	}
	committed := false
	defer func() {
		returnErr = errors.Join(returnErr, errdefs.WithContext(sandboxLock.Unlock(context.WithoutCancel(ctx)), errdefs.ContextInfo{
			Operation: "restore sandbox",
			Entity:    sandboxReference,
			Phase:     "unlock sandbox",
			Action:    "inspect the sandbox before retrying",
			Committed: committed,
		}))
	}()
	record, err = s.sandboxes.Resolve(ctx, record.ID.String())
	if err != nil {
		return types.Sandbox{}, err
	}
	if record.State != types.SandboxStateStopped && record.State != types.SandboxStateError {
		return record, errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, fmt.Errorf("sandbox %s changed to state %s before restore", record.ID, record.State))
	}
	if err := validateRestoreSource(record, capture, options); err != nil {
		return record, err
	}
	backupDir, err := s.sandboxPaths.RestoreBackup(record.ID)
	if err != nil {
		return record, err
	}
	livePaths, err := writableDiskPaths(s.sandboxPaths, record.ID, record.Config.DataDisks)
	if err != nil {
		return record, err
	}
	if err := recoverWritableSet(backupDir, livePaths); err != nil {
		return record, errdefs.WithContext(err, errdefs.ContextInfo{
			Operation: "restore sandbox",
			Entity:    sandboxReference,
			Phase:     "recover disks",
			Action:    "inspect retained disk backups before retrying",
		})
	}
	if err := s.reporter.Status("committing starting state"); err != nil {
		return record, err
	}
	admissionLease, err := s.lifecycle.admit(ctx, admission.Request{
		Operation: "restore sandbox", MemoryBytes: cloneMemoryBudget(record.Config), NeedsRunningVM: true,
	})
	if err != nil {
		return record, err
	}
	defer admissionLease.Release()
	starting, err := s.sandboxes.BeginStart(ctx, record.ID, record.Generation, s.now().UTC())
	if err != nil {
		return record, err
	}
	committed = true
	result = starting
	if err := s.lifecycle.recoverNetwork(ctx, starting); err != nil {
		return starting, s.lifecycle.failStart(ctx, backend, starting, "recover network", err, vmm.Process{})
	}
	liveCOW, err := s.sandboxPaths.COW(record.ID)
	if err != nil {
		return starting, s.lifecycle.failStart(ctx, backend, starting, "resolve disk", err, vmm.Process{})
	}
	if err := s.reporter.Status("replacing writable disk"); err != nil {
		return starting, s.lifecycle.failStart(ctx, backend, starting, "report", err, vmm.Process{})
	}
	files := append([]vmm.SnapshotFile{{Source: stagedCOW, Destination: liveCOW}}, stagedData...)
	if err := replaceWritableSet(files, backupDir, storage.Publish); err != nil {
		return starting, s.lifecycle.failStart(ctx, backend, starting, "replace disks", err, vmm.Process{})
	}
	if err := s.reporter.Status("restoring VMM state"); err != nil {
		return starting, s.lifecycle.failStart(ctx, backend, starting, "report", err, vmm.Process{})
	}
	plan := vmm.RestorePlan{
		SandboxID: starting.ID, Generation: starting.Generation, CPUs: starting.Config.CPUs, CPUPolicy: starting.Config.CPUPolicy, IOPolicy: starting.Config.IOPolicy,
		Memory: starting.Config.Memory, SnapshotDir: snapshotDir, Network: starting.Network, MemoryMode: options.MemoryMode,
	}
	var process vmm.Process
	switch {
	case fsOnly:
		var image types.Image
		image, err = s.images.WithAvailable(ctx, capture.ImageDigest.String(), func(types.Image) error { return nil })
		if err == nil {
			var launch vmm.LaunchPlan
			launch, err = s.lifecycle.launchPlan(starting, image)
			if err == nil {
				launch.Generation = starting.Generation
				process, err = backend.Launch(ctx, launch)
			}
		}
	case options.SourceDirectory == "":
		process, err = restorer.Restore(ctx, plan)
	default:
		var image types.Image
		image, err = s.images.WithAvailable(ctx, capture.ImageDigest.String(), func(types.Image) error { return nil })
		if err == nil {
			var launch vmm.LaunchPlan
			launch, err = s.lifecycle.launchPlan(starting, image)
			if err == nil {
				var imageDisks, dataDisks []vmm.Disk
				imageDisks, dataDisks, err = cloneDiskBindings(launch, len(starting.Config.DataDisks))
				if err == nil {
					process, err = cloner.Clone(ctx, vmm.ClonePlan{
						RestorePlan: plan, WritableDisk: liveCOW, COWIOMode: starting.Config.COWIOMode,
						ImageDisks: imageDisks, DataDisks: dataDisks,
						Kernel: launch.Kernel, Initrd: launch.Initrd,
					})
				}
			}
		}
	}
	if err != nil {
		return starting, s.lifecycle.failStart(ctx, backend, starting, "restore VMM", err, process)
	}
	var reseedErr error
	reseedOptions := s.lifecycle.reseedOptions(options.Force && capture.SandboxID != record.ID)
	switch {
	case fsOnly:
		if options.Force && capture.SandboxID != record.ID {
			if err := s.reporter.Status("refreshing guest identity"); err != nil {
				return starting, s.lifecycle.failStart(ctx, backend, starting, "report", err, process)
			}
			reseedErr = reseedProcess(ctx, backend, process, reseedOptions)
		}
	case options.SourceDirectory != "":
		if err := s.reporter.Status("initializing restored guest identity and network"); err != nil {
			return starting, s.lifecycle.failStart(ctx, backend, starting, "report", err, process)
		}
		reseedErr, err = s.initializeClonedGuest(ctx, backend, process, starting, reseedOptions)
		if err != nil {
			return starting, s.lifecycle.failStart(ctx, backend, starting, "configure guest", err, process)
		}
	default:
		if err := s.reporter.Status("refreshing guest random state"); err != nil {
			return starting, s.lifecycle.failStart(ctx, backend, starting, "report", err, process)
		}
		reseedErr = reseedProcess(ctx, backend, process, reseedOptions)
	}
	if err := s.reporter.Status("committing running state"); err != nil {
		return starting, s.lifecycle.failStart(ctx, backend, starting, "report", err, process)
	}
	running, err := s.sandboxes.MarkRunning(ctx, starting.ID, starting.Generation, s.now().UTC())
	if err != nil {
		return starting, s.lifecycle.failStart(ctx, backend, starting, "commit running", err, process)
	}
	if options.SourceDirectory == "" {
		if _, err := s.snapshots.Touch(ctx, capture.ID, s.now().UTC()); err != nil {
			return running, errdefs.WithContext(err, errdefs.ContextInfo{
				Operation: "restore sandbox",
				Entity:    sandboxReference,
				Phase:     "record snapshot access",
				Action:    "sandbox is running; inspect it before retrying",
				Committed: true,
			})
		}
	}
	if reseedErr != nil {
		return running, errdefs.WithContext(reseedErr, errdefs.ContextInfo{
			Operation: "restore sandbox",
			Entity:    sandboxReference,
			Phase:     "reseed guest",
			Action:    "sandbox is running; upgrade the guest agent and run kumabox reseed",
			Committed: true,
		})
	}
	return running, nil
}

func validateRestoreLineage(sandbox types.Sandbox, capture types.Snapshot) error {
	if capture.SandboxID != sandbox.ID {
		return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, errors.New("snapshot belongs to another sandbox"))
	}
	if capture.VMM != sandbox.VMM || capture.ImageDigest != sandbox.ImageDigest || !capture.Config.SameGuest(sandbox.Config) {
		return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, errors.New("snapshot runtime configuration differs from the target sandbox"))
	}
	return nil
}

func validateRestoreSource(sandbox types.Sandbox, capture types.Snapshot, options RestoreOptions) error {
	if options.Force && options.SourceDirectory != "" {
		if capture.VMM != sandbox.VMM || capture.ImageDigest != sandbox.ImageDigest || capture.Config.CPUs != sandbox.Config.CPUs ||
			capture.Config.Memory != sandbox.Config.Memory || capture.Config.SharedMemory != sandbox.Config.SharedMemory ||
			capture.Config.HugePages != sandbox.Config.HugePages || capture.Config.Mergeable != sandbox.Config.Mergeable || capture.Config.NoBalloon != sandbox.Config.NoBalloon ||
			capture.Config.Storage != sandbox.Config.Storage || capture.Config.NICs != sandbox.Config.NICs ||
			!reflect.DeepEqual(capture.Config.DataDisks, sandbox.Config.DataDisks) {
			return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, errors.New("snapshot VMM, image, or resource shape differs from the target sandbox"))
		}
		return nil
	}
	if options.SourceDirectory != "" && capture.SandboxID == sandbox.ID {
		return validateRestoreSource(sandbox, capture, RestoreOptions{SourceDirectory: options.SourceDirectory, Force: true})
	}
	return validateRestoreLineage(sandbox, capture)
}

func ignoreNotExist(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

type discardSnapshotReporter struct{}

func (discardSnapshotReporter) Status(string) error            { return nil }
func (discardSnapshotReporter) Committed(types.Snapshot) error { return nil }
