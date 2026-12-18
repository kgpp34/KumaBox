package cloudhypervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kumabox/kumabox/internal/errdefs"
	"github.com/kumabox/kumabox/internal/storage"
	"github.com/kumabox/kumabox/internal/timing"
	"github.com/kumabox/kumabox/internal/types"
	"github.com/kumabox/kumabox/internal/vmm"
)

const (
	snapshotTimeout      = 10 * time.Minute
	balloonPollInterval  = 100 * time.Millisecond
	balloonStallTimeout  = 2 * time.Second
	balloonSettleTimeout = time.Minute
)

var (
	_ vmm.Snapshotter = (*Driver)(nil)
	_ vmm.Hibernator  = (*Driver)(nil)
)

// Snapshot captures native state and writable disks under a journaled pause.
// An uncertain resume retains the intent and artifacts for later recovery.
//
//	verify -> settle balloon -> intent -> pause -> state/disks -> resume -> clear
//	                                       \---- recovery on failure ----/
func (d *Driver) Snapshot(ctx context.Context, plan vmm.SnapshotPlan) (returnErr error) {
	if err := d.pauseForCapture(ctx, plan); err != nil {
		return err
	}
	resumed := timing.Begin(ctx, "pause_to_resume")
	// The dump and writable disks are stable once capturePaused returns.
	// Resume before merging private pages, especially on non-reflink storage.
	defer func() {
		returnErr = errors.Join(returnErr, d.finishCapture(ctx, plan.Process))
		resumed()
		if returnErr == nil && plan.Incremental && d.snapshotDelta {
			returnErr = d.mergeCapture(ctx, plan)
		}
	}()
	return d.capturePaused(ctx, plan)
}

// Hibernate keeps the VM paused until persist has made its capture durable.
// Once termination starts, ownership stays with the caller's Stopping record.
//
//	pause -> capture -> persist -> stop
//	           \--- failure: resume ---/
func (d *Driver) Hibernate(ctx context.Context, plan vmm.SnapshotPlan, persist func() error) (returnErr error) {
	if persist == nil {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, errors.New("hibernate requires a persistence callback"))
	}
	if err := d.pauseForCapture(ctx, plan); err != nil {
		return err
	}
	defer timing.Begin(ctx, "pause_to_stop_or_resume")()
	shouldResume := true
	defer func() {
		if !shouldResume {
			return
		}
		returnErr = errors.Join(returnErr, d.finishCapture(ctx, plan.Process))
	}()
	if err := d.capturePaused(ctx, plan); err != nil {
		return err
	}
	if plan.Incremental && d.snapshotDelta {
		if err := d.mergeCapture(ctx, plan); err != nil {
			return err
		}
	}
	if err := persist(); err != nil {
		return err
	}
	if err := d.paths.WriteCapture(vmm.CaptureIntent{Process: plan.Process, Destination: plan.Destination, Action: vmm.CaptureStop}); err != nil {
		return err
	}
	shouldResume = false
	return d.Stop(ctx, plan.Process, types.StopOptions{Force: true})
}

// Probe the running monitor, which may predate a daemon or binary upgrade.
// CH v55+ uses the ordinary snapshot request to clone its CoW source and
// overlay private pages. The Delta extension has no standard feature bit.
func (d *Driver) checkIncremental(ctx context.Context, process vmm.Process) error {
	if _, err := d.incrementalBase(process); err != nil {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeHostIncompatible, err)
	}
	var ping struct {
		Version string `json:"version"`
		PID     int    `json:"pid"`
	}
	if err := d.monitorGET(ctx, process.APISocket, nil, probeTimeout, "vmm.ping", &ping); err != nil {
		return fmt.Errorf("probe incremental snapshot support: %w", err)
	}
	if ping.PID != process.PID {
		return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, errors.New("monitor changed during snapshot probe"))
	}
	if d.snapshotDelta {
		return nil
	}
	major, _, ok := strings.Cut(strings.TrimPrefix(ping.Version, "v"), ".")
	n, err := strconv.Atoi(major)
	if !ok || err != nil || n < 55 {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeHostIncompatible, fmt.Errorf("incremental capture requires Cloud Hypervisor v55+ or a configured Delta build, got %q", ping.Version))
	}
	return nil
}

func (d *Driver) pauseForCapture(ctx context.Context, plan vmm.SnapshotPlan) error {
	defer timing.Begin(ctx, "preflight_and_pause")()
	if err := plan.Validate(); err != nil {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
	}
	if _, err := d.RecoverCapture(ctx, plan.Process.SandboxID, plan.Process.Generation); err != nil {
		return err
	}
	observation, err := d.Observe(ctx, plan.Process.SandboxID, plan.Process.Generation)
	if err != nil {
		return err
	}
	if observation.State != vmm.ProcessRunning || observation.Process.PID != plan.Process.PID || observation.Process.StartTicks != plan.Process.StartTicks {
		return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, errors.New("sandbox VMM changed before snapshot capture"))
	}
	if plan.Incremental {
		if err := d.checkIncremental(ctx, plan.Process); err != nil {
			return err
		}
	}
	info, err := d.liveInfo(ctx, plan.Process)
	if err != nil {
		return err
	}
	if err := refuseExternalDevices(info); err != nil {
		return err
	}
	if err := d.waitBalloonSettled(ctx, plan.Process, info); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.paths.WriteCapture(vmm.CaptureIntent{Process: plan.Process, Destination: plan.Destination, Action: vmm.CaptureResume}); err != nil {
		return err
	}
	if err := d.captureAction(ctx, plan.Process.APISocket, "vm.pause", nil, probeTimeout); err != nil {
		return errors.Join(fmt.Errorf("pause cloud-hypervisor: %w", err), d.finishCapture(ctx, plan.Process))
	}
	return nil
}

// waitBalloonSettled lets guest reclaim finish before pausing it. A stalled
// guest still has a valid snapshot: after two seconds without progress (or a
// minute overall), capture the actual RAM rather than blocking indefinitely.
func (d *Driver) waitBalloonSettled(ctx context.Context, process vmm.Process, info vmInfo) error {
	if info.Config.Balloon == nil || info.MemoryActualSize == 0 {
		return nil
	}
	target := info.Config.Memory.Size - info.Config.Balloon.Size
	started, progress := time.Now(), time.Now()
	ticker := time.NewTicker(balloonPollInterval)
	defer ticker.Stop()
	for actual := info.MemoryActualSize; actual > target; {
		if time.Since(progress) >= balloonStallTimeout || time.Since(started) >= balloonSettleTimeout {
			slog.WarnContext(ctx, "balloon reclaim has not reached its target; capturing current memory", "sandbox", process.SandboxID, "actual", actual, "target", target)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		current, err := d.liveInfo(ctx, process)
		if err != nil {
			return err
		}
		if current.MemoryActualSize < actual {
			progress = time.Now()
		}
		actual = current.MemoryActualSize
	}
	return nil
}

// refuseExternalDevices keeps captures independent of host-owned resources
// that are neither copied into the snapshot nor guaranteed after restart.
func refuseExternalDevices(info vmInfo) error {
	if len(info.Config.FS) > 0 || len(info.Config.Devices) > 0 {
		return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, errors.New("detach runtime file shares and PCI devices before snapshot or hibernate"))
	}
	if disks := runtimeDisks(info); len(disks) > 0 {
		return errdefs.New(errdefs.ClassConflict, errdefs.CodeStateConflict, fmt.Errorf("detach external disk %q before snapshot or hibernate", disks[0].Name))
	}
	return nil
}

func (d *Driver) capturePaused(ctx context.Context, plan vmm.SnapshotPlan) error {
	if !plan.FilesystemOnly {
		request := map[string]string{"destination_url": "file://" + plan.Destination}
		path := "standard"
		if plan.Incremental && d.snapshotDelta {
			request["mode"] = "Delta"
			path = "delta"
		} else if plan.Incremental {
			path = "native_cow_or_full"
		}
		timing.Label(ctx, "capture_path", path)
		payload, err := json.Marshal(request)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := d.prepareCaptureDirOwnership(plan.Destination); err != nil {
			return fmt.Errorf("prepare capture directory ownership: %w", err)
		}
		// Once submitted, the monitor dump must finish before artifacts can be reclaimed.
		if err := d.captureAction(ctx, plan.Process.APISocket, "vm.snapshot", payload, snapshotTimeout); err != nil {
			return fmt.Errorf("capture cloud-hypervisor state: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if plan.Incremental && !d.snapshotDelta {
		for _, name := range []string{"config.json", "state.json", "memory-ranges"} {
			if err := regularSnapshotFile(filepath.Join(plan.Destination, name)); err != nil {
				return fmt.Errorf("incomplete native CoW snapshot: %w", err)
			}
		}
	}
	copied := timing.Begin(ctx, "capture_disks")
	for _, file := range plan.WritableFiles {
		if err := storage.CloneFile(file.Destination, file.Source); err != nil {
			return fmt.Errorf("capture writable disk: %w", err)
		}
	}
	copied()
	if !plan.FilesystemOnly {
		if err := d.sealCaptureDirOwnership(plan.Destination); err != nil {
			return fmt.Errorf("seal snapshot directory ownership: %w", err)
		}
	}
	return nil
}

func (d *Driver) snapshotAction(ctx context.Context, socket, endpoint string, payload []byte, timeout time.Duration) error {
	return d.snapshotActionWithClient(ctx, socket, nil, endpoint, payload, timeout)
}

func (d *Driver) snapshotActionWithClient(ctx context.Context, socket string, client *http.Client, endpoint string, payload []byte, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	release, err := d.acquireAPI(ctx, socket)
	if err != nil {
		return err
	}
	defer release()
	return sendActionWithClient(ctx, client, socket, endpoint, payload, timeout)
}

// captureAction honors cancellation while queued, then waits for the submitted
// operation before releasing the API gate or recovering the paused guest.
func (d *Driver) captureAction(ctx context.Context, socket, endpoint string, payload []byte, timeout time.Duration) error {
	defer timing.Begin(ctx, endpoint)()
	waitingCtx, cancelWait := context.WithTimeout(ctx, timeout)
	defer cancelWait()
	release, err := d.acquireAPI(waitingCtx, socket)
	if err != nil {
		return err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return err
	}
	operationCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	return errors.Join(sendAction(operationCtx, socket, endpoint, payload, timeout), ctx.Err())
}

// sendAction performs one already serialized control operation.
func sendAction(ctx context.Context, socket, endpoint string, payload []byte, timeout time.Duration) error {
	return sendActionWithClient(ctx, nil, socket, endpoint, payload, timeout)
}

func sendActionWithClient(ctx context.Context, client *http.Client, socket, endpoint string, payload []byte, timeout time.Duration) error {
	if client == nil {
		var closeClient func()
		var err error
		client, closeClient, err = unixAPIClient(socket)
		if err != nil {
			return err
		}
		defer closeClient()
		client.Timeout = timeout
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://localhost/api/v1/"+endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	if len(payload) > 0 {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close() //nolint:errcheck // status and bounded body are authoritative
	body, readErr := io.ReadAll(io.LimitReader(response.Body, maxAPIResponse))
	if readErr != nil {
		return readErr
	}
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusNoContent {
		return fmt.Errorf("cloud hypervisor %s returned HTTP %d: %s", endpoint, response.StatusCode, bytes.TrimSpace(body))
	}
	return nil
}
