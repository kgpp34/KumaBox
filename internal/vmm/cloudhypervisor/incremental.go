package cloudhypervisor

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"

	"github.com/kumabox/kumabox/internal/storage"
	"github.com/kumabox/kumabox/internal/timing"
	"github.com/kumabox/kumabox/internal/vmm"
)

// Keep the exact mmap inode alive until Paths.Clear, including across daemon
// restarts and deletion of the source snapshot. Never look up a mutable name.
func (d *Driver) basePath(id vmm.Process) (string, error) {
	dir, err := d.paths.CloneStateDir(id.SandboxID)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(dir), fmt.Sprintf("base-%d-%d-%d", id.Generation, id.PID, id.StartTicks)), nil
}

func (d *Driver) retainBase(process vmm.Process, snapshotDir string) error {
	path, err := d.basePath(process)
	if err != nil {
		return err
	}
	src := filepath.Join(snapshotDir, "memory-ranges")
	if err := regularSnapshotFile(src); err != nil {
		return err
	}
	if err := storage.EnsureDir(filepath.Dir(path)); err != nil {
		return err
	}
	return os.Link(src, path)
}

func (d *Driver) incrementalBase(process vmm.Process) (string, error) {
	path, err := d.basePath(process)
	if err != nil {
		return "", err
	}
	if err := regularSnapshotFile(path); err != nil {
		return "", fmt.Errorf("incremental snapshot requires a retained mmap restore base: %w", err)
	}
	return path, nil
}

func regularSnapshotFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return fmt.Errorf("invalid snapshot file %s", path)
	}
	return nil
}

func (d *Driver) mergeCapture(ctx context.Context, plan vmm.SnapshotPlan) error {
	defer timing.Begin(ctx, "merge_delta")()
	base, err := d.incrementalBase(plan.Process)
	if err != nil {
		return err
	}
	if err := materializeDelta(ctx, base, plan.Destination); err != nil {
		return fmt.Errorf("merge incremental snapshot (requires CH Delta support): %w", err)
	}
	return d.sealCaptureDirOwnership(plan.Destination)
}

type memoryRange struct {
	GPA    uint64 `json:"gpa"`
	Length uint64 `json:"length"`
}

// CH stores the memory manager state as a JSON string inside the snapshot
// tree. Preserve unknown fields (including 64-bit device values) verbatim.
func fullMemoryState(raw []byte) ([]byte, []memoryRange, error) {
	var layout struct {
		Mode      string `json:"snapshot_mode"`
		DiffCount uint64 `json:"diff_count"`
		Ranges    struct {
			Data []memoryRange `json:"data"`
		} `json:"memory_ranges"`
	}
	keys := []string{"snapshots", "memory-manager", "snapshot_data", "state"}
	nodes := make([]map[string]json.RawMessage, len(keys))
	for i, key := range keys {
		if err := json.Unmarshal(raw, &nodes[i]); err != nil {
			return nil, nil, err
		}
		raw = nodes[i][key]
	}
	var state string
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, nil, err
	}
	if err := json.Unmarshal([]byte(state), &layout); err != nil {
		return nil, nil, err
	}
	if layout.Mode != "Delta" || layout.DiffCount != 0 || len(layout.Ranges.Data) == 0 {
		return nil, nil, errors.New("expected CH Delta memory state without diff rounds")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(state), &fields); err != nil {
		return nil, nil, err
	}
	fields["snapshot_mode"] = json.RawMessage(`"Full"`)
	nested, err := json.Marshal(fields)
	if err != nil {
		return nil, nil, err
	}
	raw, err = json.Marshal(string(nested))
	for i := len(keys) - 1; i >= 0 && err == nil; i-- {
		nodes[i][keys[i]] = raw
		raw, err = json.Marshal(nodes[i])
	}
	return raw, layout.Ranges.Data, err
}

// Apply CH_DELTA entries to a private reflink. Guest physical addresses
// may have gaps, whereas memory-ranges packs the regions contiguously.
// The table and body use independent readers so memory use stays bounded.
func applyDelta(ctx context.Context, dst, delta *os.File, layout []memoryRange) error {
	base, err := dst.Stat()
	if err != nil {
		return err
	}
	var total, end uint64
	for _, r := range layout {
		if r.Length == 0 || r.GPA < end || r.Length > math.MaxUint64-r.GPA || r.Length > math.MaxInt64-total {
			return errors.New("invalid guest memory layout")
		}
		end = r.GPA + r.Length
		total += r.Length
	}
	if total > math.MaxInt64 || int64(total) != base.Size() {
		return errors.New("delta layout and base size differ")
	}
	info, err := delta.Stat()
	if err != nil {
		return err
	}
	table := bufio.NewReader(io.NewSectionReader(delta, 0, info.Size()))
	var entry [16]byte
	if _, err := io.ReadFull(table, entry[:]); err != nil {
		return err
	}
	count := binary.LittleEndian.Uint64(entry[8:])
	if string(entry[:8]) != "CH_DELTA" || count > (math.MaxInt64-16)/16 {
		return errors.New("invalid CH_DELTA header")
	}
	body := 16 + 16*int64(count)
	if body > info.Size() {
		return errors.New("truncated CH_DELTA table")
	}
	buf := make([]byte, 128<<10)
	var previous, offset uint64
	for range count {
		if _, err := io.ReadFull(table, entry[:]); err != nil {
			return err
		}
		addr, n := binary.LittleEndian.Uint64(entry[:8]), binary.LittleEndian.Uint64(entry[8:])
		for len(layout) > 0 && addr >= layout[0].GPA+layout[0].Length {
			offset += layout[0].Length
			layout = layout[1:]
		}
		if len(layout) == 0 || addr < previous || addr < layout[0].GPA || n == 0 || n > layout[0].Length-(addr-layout[0].GPA) {
			return errors.New("delta entry outside memory layout, unordered or truncated")
		}
		previous = addr + n
		position := offset + (addr - layout[0].GPA)
		if position > math.MaxInt64 || n > math.MaxInt64 || int64(n) > info.Size()-body {
			return errors.New("invalid delta offset or truncated payload")
		}
		pos := int64(position)
		for n > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			chunk := buf[:min(n, uint64(len(buf)))]
			if _, err := delta.ReadAt(chunk, body); err != nil {
				return err
			}
			if _, err := dst.WriteAt(chunk, pos); err != nil {
				return err
			}
			pos += int64(len(chunk))
			body += int64(len(chunk))
			n -= uint64(len(chunk))
		}
	}
	if body != info.Size() {
		return errors.New("unexpected trailing delta payload")
	}
	return ctx.Err()
}

// Only private staging is modified. PublishDir syncs the finished tree
// atomically. No catalog links or delta chains are required at restore time.
func materializeDelta(ctx context.Context, base, dir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	statePath, deltaPath := filepath.Join(dir, "state.json"), filepath.Join(dir, "memory-ranges-delta")
	for _, path := range []string{base, statePath, deltaPath} {
		if err := regularSnapshotFile(path); err != nil {
			return err
		}
	}
	raw, err := os.ReadFile(statePath) //nolint:gosec // fixed filename in sealed capture staging
	if err != nil {
		return err
	}
	state, layout, err := fullMemoryState(raw)
	if err != nil {
		return err
	}
	target := filepath.Join(dir, "memory-ranges")
	if err := storage.CloneFileNoSync(target, base); err != nil {
		return err
	}
	delta, err := os.Open(deltaPath) //nolint:gosec // fixed filename in sealed capture staging
	if err != nil {
		return err
	}
	dst, err := os.OpenFile(target, os.O_WRONLY, 0) //nolint:gosec // newly created private file in sealed staging
	if err != nil {
		return errors.Join(err, delta.Close())
	}
	if err := errors.Join(applyDelta(ctx, dst, delta, layout), dst.Close(), delta.Close()); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".full-state-")
	if err != nil {
		return err
	}
	_, writeErr := tmp.Write(state)
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), statePath); err != nil {
		return err
	}
	return os.Remove(deltaPath)
}
