package core

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/kumabox/kumabox/internal/admission"
	"github.com/kumabox/kumabox/internal/agent"
	"github.com/kumabox/kumabox/internal/errdefs"
	"github.com/kumabox/kumabox/internal/images"
	"github.com/kumabox/kumabox/internal/images/source"
	filelock "github.com/kumabox/kumabox/internal/lock/flock"
	"github.com/kumabox/kumabox/internal/snapshot"
	"github.com/kumabox/kumabox/internal/timing"
	"github.com/kumabox/kumabox/internal/types"
	"github.com/kumabox/kumabox/internal/vmm"
)

const slowCloneWarn = 500 * time.Millisecond

type cloneTimings struct {
	detailed    bool
	started     time.Time
	resolve     time.Duration
	create      time.Duration
	beginStart  time.Duration
	prepare     time.Duration
	vmmClone    time.Duration
	guestInit   time.Duration
	markRunning time.Duration
	touch       time.Duration
}

func (t cloneTimings) log(ctx context.Context, snapshotRef string, sandboxID types.SandboxID, failed bool) {
	total := time.Since(t.started)
	slow := total > slowCloneWarn
	if !slow && !t.detailed && !slog.Default().Enabled(ctx, slog.LevelDebug) {
		return
	}
	attrs := []any{
		"snapshot", snapshotRef,
		"sandbox_id", sandboxID.String(),
		"failed", failed,
		"total", total,
		"resolve", t.resolve,
		"create", t.create,
		"begin_start", t.beginStart,
		"prepare", t.prepare,
		"vmm_clone", t.vmmClone,
		"guest_init", t.guestInit,
		"mark_running", t.markRunning,
		"touch", t.touch,
	}
	if t.detailed {
		attrs = append(attrs, timing.Phases(ctx))
		if !slow {
			slog.InfoContext(ctx, "sandbox clone timings", attrs...)
			return
		}
	}
	if slow {
		slog.WarnContext(ctx, "slow sandbox clone", attrs...)
		return
	}
	slog.DebugContext(ctx, "sandbox clone timings", attrs...)
}

// CloneOptions selects the capture source and permitted target network overrides.
type CloneOptions = types.CloneOptions

// Clone preserves the ordinary local-image workflow for callers without options.
func (s *SnapshotService) Clone(ctx context.Context, snapshotReference, name string) (types.Sandbox, error) {
	return s.CloneWithOptions(ctx, snapshotReference, CloneOptions{Name: name})
}

// CloneWithOptions creates a new running sandbox from an immutable native snapshot. It
// inherits the source resource shape while assigning a fresh identity, disks,
// network allocation, and VMM process. Source artifacts stay read-only.
//
//	shared snapshot lease -> validate -> Create -> private writable disks
//	                      -> rebind VMM -> guest network -> Running
//
// The read lease lasts through VMM restore so deletion cannot remove source
// memory files before the clone has opened its private snapshot state.
func (s *SnapshotService) CloneWithOptions(ctx context.Context, snapshotReference string, options CloneOptions) (result types.Sandbox, returnErr error) {
	if s == nil || s.applicationState == nil || s.lifecycle == nil || s.snapshots == nil || s.runtimes == nil || s.reporter == nil || s.now == nil {
		return types.Sandbox{}, errors.New("snapshot clone service is not configured")
	}
	if options.Name == "" || (snapshotReference == "") == (options.SourceDirectory == "") {
		return types.Sandbox{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, errors.New("exactly one of SNAPSHOT or --from-dir, plus --name, is required"))
	}
	if err := options.MemoryMode.Validate(); err != nil {
		return types.Sandbox{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
	}
	timings := cloneTimings{started: time.Now(), detailed: s.configuration.Timings}
	if timings.detailed {
		ctx = timing.WithTrace(ctx)
	}
	defer func() { timings.log(ctx, snapshotReference, result.ID, returnErr != nil) }()
	returnErr = s.withClonePlan(ctx, snapshotReference, options, func(plan preparedClone) error {
		var err error
		result, err = s.clonePrepared(ctx, plan, options, &timings)
		return err
	})
	return result, returnErr
}

// preparedClone is valid only while withClonePlan holds the snapshot read
// lease (or owns the private staging directory).
type preparedClone struct {
	capture types.Snapshot
	config  types.SandboxConfig
	dir     string
	backend vmm.Backend
	cloner  vmm.Cloner
}

func (s *SnapshotService) withClonePlan(ctx context.Context, snapshotReference string, options CloneOptions, run func(preparedClone) error) (returnErr error) {
	var capture types.Snapshot
	var snapshotDir string
	if options.SourceDirectory != "" {
		if err := s.reporter.Status("staging snapshot directory"); err != nil {
			return err
		}
		stage, err := os.MkdirTemp(s.paths.StagingDir(), "clone-*")
		if err != nil {
			return err
		}
		defer func() { returnErr = errors.Join(returnErr, os.RemoveAll(stage)) }()
		capture, err = snapshot.StageDirectory(ctx, options.SourceDirectory, stage)
		if err != nil {
			return err
		}
		snapshotDir = stage
	} else {
		if err := s.reporter.Status("resolving snapshot"); err != nil {
			return err
		}
		var err error
		capture, err = s.snapshots.Resolve(ctx, snapshotReference)
		if err != nil {
			return err
		}
		lockPath, err := s.paths.Lock(capture.ID)
		if err != nil {
			return err
		}
		lock := filelock.New(lockPath)
		acquired := timing.Begin(ctx, "snapshot_lock")
		err = lock.RLock(ctx)
		acquired()
		if err != nil {
			return err
		}
		defer func() { returnErr = errors.Join(returnErr, lock.Unlock(context.WithoutCancel(ctx))) }()
		capture, err = s.snapshots.Resolve(ctx, capture.ID.String())
		if err != nil {
			return err
		}
		snapshotDir, err = s.paths.Dir(capture.ID)
		if err != nil {
			return err
		}
	}
	config := capture.Config
	config.Name = options.Name
	config.CPUPolicy = options.CPUPolicy
	config.IOPolicy = options.IOPolicy
	if options.COWIOMode != "" {
		config.COWIOMode = options.COWIOMode
	}
	var err error
	config.DataDisks, err = types.ResolveDataDisks(capture.Config.DataDisks, options.DataDisks)
	if err != nil {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
	}
	if options.NICs != nil {
		config.NICs = *options.NICs
	}
	if options.NetworkName != "" {
		config.NetworkName = options.NetworkName
	} else if config.NICs == 0 && config.NetworkBackend != types.NetworkBackendBridge && config.NetworkBackend != types.NetworkBackendEBPF {
		config.NetworkName = ""
	}
	if options.NetworkPolicy != nil {
		if options.NetworkPolicy.IsEmpty() {
			config.NetworkPolicy = nil
		} else {
			config.NetworkPolicy = options.NetworkPolicy.Clone()
		}
	}
	if err := config.Validate(); err != nil {
		return err
	}
	backend, err := s.runtimes.Backend(capture.VMM)
	if err != nil {
		return err
	}
	fsOnly := capture.IsFilesystemOnly()
	cloner, ok := backend.(vmm.Cloner)
	if !fsOnly && !ok {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeHostIncompatible, fmt.Errorf("VMM backend %q does not support clone", capture.VMM))
	}
	snapshotCOW := filepath.Join(snapshotDir, "cow.raw")
	if info, err := os.Lstat(snapshotCOW); err != nil {
		return errdefs.New(errdefs.ClassUnavailable, errdefs.CodeArtifactUnavailable, err)
	} else if !info.Mode().IsRegular() || info.Size() != config.Storage {
		return errdefs.New(errdefs.ClassCorrupt, errdefs.CodeArtifactCorrupt, errors.New("snapshot COW size or file type is invalid"))
	}
	if err := validateCapturedDataDisks(snapshotDir, capture.Config.DataDisks); err != nil {
		return errdefs.New(errdefs.ClassCorrupt, errdefs.CodeArtifactCorrupt, err)
	}
	if !fsOnly {
		if validator, ok := backend.(vmm.RestoreValidator); ok {
			if err := validator.ValidateRestore(ctx, snapshotDir, options.MemoryMode); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if _, classified := errdefs.CodeOf(err); classified {
					return err
				}
				return errdefs.New(errdefs.ClassCorrupt, errdefs.CodeArtifactCorrupt, err)
			}
		}
	}
	if err := backend.Preflight(); err != nil {
		return err
	}
	return run(preparedClone{capture: capture, config: config, dir: snapshotDir, backend: backend, cloner: cloner})
}

func (s *SnapshotService) clonePrepared(ctx context.Context, plan preparedClone, options CloneOptions, timings *cloneTimings) (result types.Sandbox, returnErr error) {
	phaseStart := timings.started
	capture, snapshotDir, backend, cloner := plan.capture, plan.dir, plan.backend, plan.cloner
	fsOnly := capture.IsFilesystemOnly()
	snapshotCOW := filepath.Join(snapshotDir, "cow.raw")
	config := plan.config
	config.Name = options.Name
	const cloneDiskHeadroom int64 = 16 << 20
	admissionLease, err := s.lifecycle.admit(ctx, admission.Request{
		Operation: "clone sandbox", MemoryBytes: cloneMemoryBudget(config), DiskBytes: cloneDiskHeadroom, NeedsRunningVM: true,
	})
	if err != nil {
		return types.Sandbox{}, err
	}
	defer admissionLease.Release()
	if options.Pull {
		if err := s.ensureCloneImage(ctx, capture); err != nil {
			return types.Sandbox{}, err
		}
	}
	timings.resolve = time.Since(phaseStart)
	phaseStart = time.Now()
	if err := s.reporter.Status("creating clone identity and network"); err != nil {
		return types.Sandbox{}, err
	}
	var golden *resourcePool
	if options.SourceDirectory == "" {
		golden = s.goldenPool().activate(capture)
	}
	created, err := s.lifecycle.createFromSnapshot(ctx, CreateSandboxRequest{
		ImageReference: capture.ImageDigest.String(), Config: config, VMM: capture.VMM,
	}, cloneDiskOrigin{golden: golden, cowPath: snapshotCOW, dataDirectory: snapshotDir, inheritedDataCount: len(capture.Config.DataDisks)})
	timings.create = time.Since(phaseStart)
	if err != nil {
		return created, err
	}
	result = created
	// Before Starting, any failure can cleanly release the newly created owner.
	cleanupCreated := true
	defer func() {
		if !cleanupCreated || returnErr == nil {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_, removeErr := s.lifecycle.Remove(cleanupCtx, created.ID.String())
		returnErr = errors.Join(returnErr, removeErr)
	}()
	phaseStart = time.Now()
	sandboxLockPath, err := s.sandboxPaths.Lock(created.ID)
	if err != nil {
		return created, err
	}
	sandboxLock := filelock.New(sandboxLockPath)
	if err := sandboxLock.Lock(ctx); err != nil {
		return created, err
	}
	defer func() { returnErr = errors.Join(returnErr, sandboxLock.Unlock(context.WithoutCancel(ctx))) }()
	if err := s.reporter.Status("committing clone start"); err != nil {
		return created, err
	}
	starting, err := s.sandboxes.BeginStart(ctx, created.ID, created.Generation, s.now().UTC())
	timings.beginStart = time.Since(phaseStart)
	if err != nil {
		return created, err
	}
	cleanupCreated = false
	result = starting
	// createFromSnapshot just provisioned and enabled this sandbox's network
	// within the same operation; only subsequent Start/GC retries need Recover.
	phaseStart = time.Now()
	image, err := s.images.WithAvailable(ctx, capture.ImageDigest.String(), func(types.Image) error { return nil })
	if err != nil {
		return starting, s.lifecycle.failStart(ctx, backend, starting, "resolve image", err, vmm.Process{})
	}
	launch, err := s.lifecycle.launchPlan(starting, image)
	if err != nil {
		return starting, s.lifecycle.failStart(ctx, backend, starting, "prepare local image layers", err, vmm.Process{})
	}
	liveCOW, err := s.sandboxPaths.COW(created.ID)
	if err != nil {
		return starting, s.lifecycle.failStart(ctx, backend, starting, "resolve disk", err, vmm.Process{})
	}
	var process vmm.Process
	if fsOnly {
		if err := s.reporter.Status("booting cloned filesystem sandbox"); err != nil {
			return starting, s.lifecycle.failStart(ctx, backend, starting, "report", err, vmm.Process{})
		}
		timings.prepare = time.Since(phaseStart)
		phaseStart = time.Now()
		launch.Generation = starting.Generation
		process, err = backend.Launch(ctx, launch)
	} else {
		if err := s.reporter.Status("restoring private VMM state"); err != nil {
			return starting, s.lifecycle.failStart(ctx, backend, starting, "report", err, vmm.Process{})
		}
		imageDisks, dataDisks, bindErr := cloneDiskBindings(launch, len(config.DataDisks))
		timings.prepare = time.Since(phaseStart)
		if bindErr != nil {
			return starting, s.lifecycle.failStart(ctx, backend, starting, "clone disk bindings", bindErr, vmm.Process{})
		}
		inheritedCount := len(capture.Config.DataDisks)
		phaseStart = time.Now()
		process, err = cloner.Clone(ctx, vmm.ClonePlan{
			RestorePlan: vmm.RestorePlan{
				SandboxID: starting.ID, Generation: starting.Generation, CPUs: starting.Config.CPUs, CPUPolicy: starting.Config.CPUPolicy, IOPolicy: starting.Config.IOPolicy,
				Memory: starting.Config.Memory, SnapshotDir: snapshotDir, Network: starting.Network, MemoryMode: options.MemoryMode,
			}, WritableDisk: liveCOW, COWIOMode: starting.Config.COWIOMode, ImageDisks: imageDisks,
			DataDisks: dataDisks[:inheritedCount], NewDataDisks: dataDisks[inheritedCount:],
			Kernel: launch.Kernel, Initrd: launch.Initrd,
		})
	}
	timings.vmmClone = time.Since(phaseStart)
	if err != nil {
		return starting, s.lifecycle.failStart(ctx, backend, starting, "clone VMM", err, process)
	}
	var reseedErr error
	phaseStart = time.Now()
	switch {
	case !options.SkipReseed && options.WaitForNetwork:
		if err := s.reporter.Status("initializing cloned guest identity and network"); err != nil {
			return starting, s.lifecycle.failStart(ctx, backend, starting, "report", err, process)
		}
		reseedErr, err = s.initializeClonedGuest(ctx, backend, process, starting, s.lifecycle.reseedOptions(true))
		if err != nil {
			return starting, s.lifecycle.failStart(ctx, backend, starting, "configure guest", err, process)
		}
	case !options.SkipReseed:
		if err := s.reporter.Status("reseed cloned guest"); err != nil {
			return starting, s.lifecycle.failStart(ctx, backend, starting, "report", err, process)
		}
		reseedErr = reseedProcess(ctx, backend, process, s.lifecycle.reseedOptions(true))
	case options.WaitForNetwork:
		if err := s.reporter.Status("configuring guest identity and network"); err != nil {
			return starting, s.lifecycle.failStart(ctx, backend, starting, "report", err, process)
		}
		if err := s.configureCloneGuest(ctx, backend, process, starting); err != nil {
			return starting, s.lifecycle.failStart(ctx, backend, starting, "configure guest", err, process)
		}
	}
	timings.guestInit = time.Since(phaseStart)
	phaseStart = time.Now()
	running, err := s.sandboxes.MarkRunning(ctx, starting.ID, starting.Generation, s.now().UTC())
	timings.markRunning = time.Since(phaseStart)
	if err != nil {
		return starting, s.lifecycle.failStart(ctx, backend, starting, "commit running", err, process)
	}
	if options.SourceDirectory == "" {
		phaseStart = time.Now()
		_, touchErr := s.snapshots.Touch(ctx, capture.ID, s.now().UTC())
		timings.touch = time.Since(phaseStart)
		if touchErr != nil {
			return running, errdefs.WithContext(touchErr, errdefs.ContextInfo{
				Operation: "clone sandbox",
				Entity:    options.Name,
				Phase:     "record snapshot access",
				Action:    "clone is running; inspect it before retrying",
				Committed: true,
			})
		}
	}
	if reseedErr != nil {
		return running, errdefs.WithContext(reseedErr, errdefs.ContextInfo{
			Operation: "clone sandbox",
			Entity:    options.Name,
			Phase:     "reseed guest",
			Action:    "clone is running; upgrade the guest agent and run kumabox reseed --machine-id",
			Committed: true,
		})
	}
	return running, nil
}

// ensureCloneImage uses only a registry source captured at image pull time.
// Local import aliases cannot be inferred as registry repositories safely.
func (s *SnapshotService) ensureCloneImage(ctx context.Context, capture types.Snapshot) (returnErr error) {
	_, err := s.images.WithAvailable(ctx, capture.ImageDigest.String(), func(types.Image) error { return nil })
	if err == nil {
		return nil
	}
	code, ok := errdefs.CodeOf(err)
	if !ok || (code != errdefs.CodeNotFound && code != errdefs.CodeArtifactUnavailable) {
		return err
	}
	if capture.RegistryReference == "" {
		return errdefs.New(errdefs.ClassUnavailable, errdefs.CodeArtifactUnavailable, errors.New("snapshot has no registry source; import its image on this host before cloning"))
	}
	pinned, err := source.PinnedRegistryReference(capture.RegistryReference, capture.ImageDigest)
	if err != nil {
		return err
	}
	if err := s.reporter.Status("pulling pinned snapshot image"); err != nil {
		return err
	}
	input, alias, err := NewRegistrySource(pinned)
	if err != nil {
		return err
	}
	store, err := OpenImages(ctx, s.configuration)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, store.Close()) }()
	platform := types.Platform{OS: "linux", Architecture: runtime.GOARCH}
	importer, err := NewImageImporter(ctx, store, images.DiscardReporter{}, platform)
	if err != nil {
		return err
	}
	image, err := importer.Import(ctx, alias, platform, input)
	if err != nil {
		return err
	}
	if image.ManifestDigest != capture.ImageDigest {
		return errdefs.New(errdefs.ClassCorrupt, errdefs.CodeDigestMismatch, errors.New("pulled image differs from snapshot digest"))
	}
	return nil
}

const (
	guestAgentConnectInitialRetry = 2 * time.Millisecond
	guestAgentConnectMaxRetry     = 25 * time.Millisecond
)

// initializeClonedGuest performs guest reseed and network configuration over a
// single vsock connection, falling back to separate calls on older guest agents.
func (s *SnapshotService) initializeClonedGuest(ctx context.Context, backend vmm.Backend, process vmm.Process, record types.Sandbox, options agent.ReseedOptions) (reseedErr, err error) {
	configuration, err := guestNetworkConfig(record, s.dnsServers)
	if err != nil {
		return nil, err
	}
	entropy := make([]byte, 32)
	if _, err := rand.Read(entropy); err != nil {
		return nil, fmt.Errorf("generate host entropy: %w", err)
	}
	defer clear(entropy)
	connectCtx, cancel := context.WithTimeout(ctx, s.configuration.Network.GuestAgentTimeout)
	defer cancel()
	delay := guestAgentConnectInitialRetry
	var connection io.ReadWriteCloser
	for {
		connection, err = backend.DialVsock(connectCtx, process, agent.Port)
		if err == nil {
			break
		}
		timer := time.NewTimer(delay)
		select {
		case <-connectCtx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("guest agent unavailable after clone: %w", errors.Join(err, connectCtx.Err()))
		case <-timer.C:
			delay = min(delay*2, guestAgentConnectMaxRetry)
		}
	}
	reseedErr, err = agent.InitGuest(ctx, connection, entropy, options, configuration)
	closeErr := connection.Close()
	if errors.Is(err, agent.ErrInitGuestUnsupported) {
		reseedErr = reseedProcess(ctx, backend, process, options)
		return reseedErr, errors.Join(s.configureCloneGuest(ctx, backend, process, record), closeErr)
	}
	return reseedErr, errors.Join(err, closeErr)
}

// configureCloneGuest applies the new MAC/IP map over vsock, which remains
// available even before the clone has a working guest network.
func (s *SnapshotService) configureCloneGuest(ctx context.Context, backend vmm.Backend, process vmm.Process, record types.Sandbox) error {
	configuration, err := guestNetworkConfig(record, s.dnsServers)
	if err != nil {
		return err
	}
	// The deadline must reach DialVsock: checking a timer only between attempts
	// cannot interrupt a stalled transport handshake.
	connectCtx, cancel := context.WithTimeout(ctx, s.configuration.Network.GuestAgentTimeout)
	defer cancel()
	delay := guestAgentConnectInitialRetry
	for {
		connection, err := backend.DialVsock(connectCtx, process, agent.Port)
		if err == nil {
			return configureGuestNetworkConnection(ctx, backend, process, connection, configuration)
		}
		timer := time.NewTimer(delay)
		select {
		case <-connectCtx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("guest agent unavailable after clone: %w", errors.Join(err, connectCtx.Err()))
		case <-timer.C:
			delay = min(delay*2, guestAgentConnectMaxRetry)
		}
	}
}

func guestExitError(code int) error {
	if code != 0 {
		return fmt.Errorf("guest network configuration exited with status %d", code)
	}
	return nil
}
