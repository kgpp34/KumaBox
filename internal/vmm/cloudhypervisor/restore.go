package cloudhypervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/kumabox/kumabox/internal/cgroup"
	"github.com/kumabox/kumabox/internal/errdefs"
	"github.com/kumabox/kumabox/internal/timing"
	"github.com/kumabox/kumabox/internal/types"
	"github.com/kumabox/kumabox/internal/vmm"
)

var (
	_ vmm.Restorer         = (*Driver)(nil)
	_ vmm.RestoreValidator = (*Driver)(nil)
)

// ValidateRestore checks the native files Cloud Hypervisor requires before a
// caller stops the current sandbox process.
func (d *Driver) ValidateRestore(ctx context.Context, directory string, mode types.MemoryRestoreMode) error {
	for _, name := range []string{"config.json", "state.json"} {
		path := filepath.Join(directory, name)
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("inspect %s: %w", name, err)
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return fmt.Errorf("snapshot %s is not a nonempty regular file", name)
		}
	}
	raw, err := os.ReadFile(filepath.Join(directory, "config.json")) //nolint:gosec // managed snapshot path
	if err != nil {
		return err
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal(raw, &config); err != nil || len(config) == 0 {
		return errors.Join(err, errors.New("snapshot config.json is empty or invalid"))
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "memory-range") {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if info.Mode().IsRegular() && info.Size() > 0 {
				_, err := d.memoryModeFromConfig(ctx, raw, mode)
				return err
			}
		}
	}
	return errors.New("snapshot has no nonempty memory-range file")
}

// Restore launches an API-only process in the target sandbox's cgroup and
// namespace, loads native state, resumes the VM, and proves readiness.
//
//	runtime dirs -> API-only process -> vm.restore -> vm.resume -> Running
func (d *Driver) Restore(ctx context.Context, plan vmm.RestorePlan) (result vmm.Process, returnErr error) {
	return d.restore(ctx, plan, nil)
}

// restore owns the shared process lifecycle. Clone supplies a paused-state
// device swap; ordinary restore resumes the snapshot without changing devices.
func (d *Driver) restore(ctx context.Context, plan vmm.RestorePlan, beforeResume func(context.Context, *http.Client, []int) error) (result vmm.Process, returnErr error) {
	if err := plan.Validate(); err != nil {
		return vmm.Process{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
	}
	if err := d.Preflight(); err != nil {
		return vmm.Process{}, err
	}
	raw, err := os.ReadFile(filepath.Join(plan.SnapshotDir, "config.json"))
	if err != nil {
		return vmm.Process{}, err
	}
	memoryMode, err := d.memoryModeFromConfig(ctx, raw, plan.MemoryMode)
	if err != nil {
		return vmm.Process{}, err
	}
	if plan.MemoryMode == types.MemoryRestoreMmap && memoryMode == "" {
		slog.WarnContext(ctx, "mmap restore requires private memory without hugepages; using eager copy", "sandbox", plan.SandboxID)
	}
	if err := d.paths.Prepare(plan.SandboxID); err != nil {
		return vmm.Process{}, err
	}
	var command *exec.Cmd
	defer func() {
		if returnErr == nil {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d.abortGrace+time.Second)
		defer cancel()
		switch {
		case result.PID > 0:
			returnErr = errors.Join(returnErr, d.Abort(cleanupCtx, result))
		case command != nil && command.Process != nil:
			returnErr = errors.Join(returnErr, command.Process.Kill(), command.Wait(), d.scopes.Remove(cleanupCtx, plan.SandboxID), d.paths.Clear(plan.SandboxID))
		default:
			returnErr = errors.Join(returnErr, d.scopes.Remove(cleanupCtx, plan.SandboxID), d.paths.Clear(plan.SandboxID))
		}
	}()
	apiSocket, _ := d.paths.APISocket(plan.SandboxID)
	args := []string{"--api-socket", apiSocket, "--seccomp", "true"}
	if err := d.paths.WriteCmdline(plan.SandboxID, diagnosticCommand(d.binary, args)); err != nil {
		return vmm.Process{}, err
	}
	placed := timing.Begin(ctx, "cgroup")
	scope, err := d.scopes.PrepareRestore(ctx, plan.SandboxID, cgroup.Limits{
		CPUs: plan.CPUs, CPUPolicy: plan.CPUPolicy, IOPolicy: plan.IOPolicy, Memory: plan.Memory,
	})
	placed()
	if err != nil {
		return vmm.Process{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, scope.Close()) }()
	cpus, err := queueCPUs(scope, plan.CPUPolicy)
	if err != nil {
		return vmm.Process{}, err
	}
	if err := d.placeRestoreQueues(&plan, raw, cpus); err != nil {
		return vmm.Process{}, fmt.Errorf("restore queue placement: %w", err)
	}
	logPath, _ := d.paths.LogFile(plan.SandboxID)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // managed path
	if err != nil {
		return vmm.Process{}, fmt.Errorf("open VMM log: %w", err)
	}
	defer func() { returnErr = errors.Join(returnErr, logFile.Close()) }()
	if err := d.prepareRestoreOwnership(plan); err != nil {
		return vmm.Process{}, fmt.Errorf("prepare restore isolation ownership: %w", err)
	}
	command = exec.Command(d.binary, args...) //nolint:gosec // configured executable, no shell
	command.Stdout, command.Stderr = logFile, logFile
	configureProcess(command, scope)
	if err := applyProcessIsolation(command, d.isolation); err != nil {
		return vmm.Process{}, fmt.Errorf("apply restore isolation: %w", err)
	}
	if err := startProcess(command, plan.Network.Namespace); err != nil {
		return vmm.Process{}, fmt.Errorf("exec cloud-hypervisor restore process: %w", err)
	}
	result, err = captureProcess(command.Process.Pid, plan.SandboxID, plan.Generation, filepath.Base(d.binary), apiSocket)
	if err != nil {
		return result, fmt.Errorf("capture restore process identity: %w", err)
	}
	if memoryMode == memoryModeCopyOnWrite {
		// Other monitor formats and cross-filesystem roots may not support
		// delta capture. An ordinary restore must still work in that case.
		if err := d.retainBase(result, plan.SnapshotDir); err != nil {
			slog.DebugContext(ctx, "incremental snapshot unavailable", "sandbox", plan.SandboxID, "error", err)
		}
	}
	if err := d.paths.WriteProcess(result); err != nil {
		return result, fmt.Errorf("persist restore process identity: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- command.Wait() }()
	socketReady := timing.Begin(ctx, "api_wait")
	err = d.waitAPISocket(ctx, result, exited)
	socketReady()
	if err != nil {
		return result, err
	}
	client, closeClient, err := unixAPIClient(apiSocket)
	if err != nil {
		return result, withProcessExit(fmt.Errorf("connect cloud-hypervisor restore socket: %w", err), exited)
	}
	defer closeClient()
	client.Timeout = 0
	var setup func(context.Context, *http.Client) error
	if beforeResume != nil {
		setup = func(ctx context.Context, client *http.Client) error { return beforeResume(ctx, client, cpus) }
	}
	if err := d.loadAndResumeWithClient(ctx, plan, apiSocket, client, memoryMode, setup); err != nil {
		return result, withProcessExit(err, exited)
	}
	if err := d.waitReadyWithClient(ctx, result, client, exited); err != nil {
		return result, withProcessExit(err, exited)
	}
	return result, nil
}

// loadAndResume keeps the guest paused through memory load and device changes,
// reusing one keep-alive Unix HTTP client across the control sequence.
// The runtime CPU ceiling is mandatory before the first resumed instruction.
//
//	load memory -> rebind devices -> apply CPU limit -> resume
//	                any failure leaves the VM paused for launch cleanup
func (d *Driver) loadAndResume(ctx context.Context, plan vmm.RestorePlan, apiSocket, memoryMode string, beforeResume func(context.Context, *http.Client) error) error {
	client, closeClient, err := unixAPIClient(apiSocket)
	if err != nil {
		return fmt.Errorf("connect cloud-hypervisor restore socket: %w", err)
	}
	defer closeClient()
	client.Timeout = 0
	return d.loadAndResumeWithClient(ctx, plan, apiSocket, client, memoryMode, beforeResume)
}

func (d *Driver) loadAndResumeWithClient(ctx context.Context, plan vmm.RestorePlan, apiSocket string, client *http.Client, memoryMode string, beforeResume func(context.Context, *http.Client) error) error {
	payload, err := restorePayload(plan.SnapshotDir, memoryMode)
	if err != nil {
		return err
	}
	restored := timing.Begin(ctx, "vm.restore")
	err = d.snapshotActionWithClient(ctx, apiSocket, client, "vm.restore", payload, snapshotTimeout)
	restored()
	if err != nil {
		return fmt.Errorf("restore cloud-hypervisor state: %w", err)
	}
	if beforeResume != nil {
		if err := beforeResume(ctx, client); err != nil {
			return fmt.Errorf("replace restored devices: %w", err)
		}
	}
	if err := d.scopes.ApplyLimits(ctx, plan.SandboxID, cgroup.Limits{
		CPUs: plan.CPUs, CPUPolicy: plan.CPUPolicy, IOPolicy: plan.IOPolicy, Memory: plan.Memory,
	}); err != nil {
		return fmt.Errorf("apply restored CPU and I/O limits: %w", err)
	}
	resumed := timing.Begin(ctx, "vm.resume")
	err = d.snapshotActionWithClient(ctx, apiSocket, client, "vm.resume", nil, d.startupTimeout)
	resumed()
	if err != nil {
		return fmt.Errorf("resume restored cloud-hypervisor: %w", err)
	}
	return nil
}

// waitReadyWithClient reuses the restore keep-alive HTTP client for vm.info and
// verifies exact process identity once the monitor reports Running.
func (d *Driver) waitReadyWithClient(ctx context.Context, process vmm.Process, client *http.Client, exited <-chan error) error {
	return waitReadyWithExit(ctx, process, d.startupTimeout, exited, func(ctx context.Context, _ types.SandboxID, _ uint64) (vmm.Observation, error) {
		observation, err := d.observeProcessWithClient(ctx, process, client)
		if err != nil || observation.State != vmm.ProcessRunning {
			return observation, err
		}
		alive, err := verifyProcess(process)
		if errors.Is(err, errProcessIdentityPending) {
			return vmm.Observation{State: vmm.ProcessStarting, Process: process}, nil
		}
		if err != nil {
			return vmm.Observation{}, err
		}
		if !alive {
			return vmm.Observation{State: vmm.ProcessAbsent}, nil
		}
		return observation, nil
	})
}

func restorePayload(directory, memoryMode string) ([]byte, error) {
	request := map[string]string{"source_url": "file://" + directory}
	if memoryMode != "" {
		request["memory_restore_mode"] = memoryMode
	}
	return json.Marshal(request)
}

func (d *Driver) waitAPISocket(ctx context.Context, process vmm.Process, exited <-chan error) error {
	deadline := time.NewTimer(d.startupTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(probeInterval)
	defer ticker.Stop()
	var events <-chan fsnotify.Event
	var watchErrors <-chan error
	dialer := net.Dialer{Timeout: probeInterval}
	for first := true; ; first = false {
		connection, err := dialer.DialContext(ctx, "unix", process.APISocket)
		if err == nil {
			_ = connection.Close()
			return nil
		}
		if exited != nil {
			select {
			case exitErr := <-exited:
				if exitErr == nil {
					return errors.New("cloud-hypervisor restore process exited with status 0 before its API socket became ready")
				}
				return fmt.Errorf("cloud-hypervisor restore process exited before its API socket became ready: %w", exitErr)
			default:
			}
		} else {
			located, exists, locateErr := d.Locate(ctx, process.SandboxID, process.Generation)
			if locateErr != nil && !errors.Is(locateErr, errProcessIdentityPending) {
				return locateErr
			}
			if (locateErr == nil && !exists) || located.PID != process.PID || located.StartTicks != process.StartTicks {
				return errors.New("cloud-hypervisor restore process exited before its API socket became ready")
			}
		}
		// Watch only after a missed fast path. Probe again after registration
		// to cover bind racing Add. A bind can precede listen, so always
		// confirm by dialing and retain the timer for dropped/early events.
		if first {
			if w, err := fsnotify.NewWatcher(); err == nil {
				defer func() { _ = w.Close() }()
				if w.Add(filepath.Dir(process.APISocket)) == nil {
					events, watchErrors = w.Events, w.Errors
					continue
				}
			}
		}
	wait:
		for {
			select {
			case event, ok := <-events:
				if !ok {
					events = nil
				} else if event.Name == process.APISocket && event.Has(fsnotify.Create) {
					break wait
				}
			case _, ok := <-watchErrors:
				if !ok {
					watchErrors = nil
				}
				break wait
			case <-ctx.Done():
				return ctx.Err()
			case exitErr := <-exited:
				if exitErr == nil {
					return errors.New("cloud-hypervisor restore process exited with status 0 before its API socket became ready")
				}
				return fmt.Errorf("cloud-hypervisor restore process exited before its API socket became ready: %w", exitErr)
			case <-deadline.C:
				return errors.New("timed out waiting for cloud-hypervisor restore API socket")
			case <-ticker.C:
				break wait
			}
		}
	}
}
