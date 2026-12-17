package cloudhypervisor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/kumabox/kumabox/internal/storage"
	"github.com/kumabox/kumabox/internal/types"
	"github.com/kumabox/kumabox/internal/vmm"
)

type queuePin struct {
	Index int   `json:"queue_index"`
	CPUs  []int `json:"host_cpus"`
}

func queueCPUs(scope *os.File, policy types.CPUPolicy) ([]int, error) {
	if policy.CPUSet == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(filepath.Join(scope.Name(), "cpuset.cpus.effective"))
	if err != nil {
		return nil, err
	}
	cpus, err := types.HostCPUs(strings.TrimSpace(string(raw)))
	if err != nil || len(cpus) == 0 {
		return nil, errors.Join(errors.New("empty or invalid queue CPU placement"), err)
	}
	return cpus, nil
}

func queuePins(count int, cpus []int) []queuePin {
	if len(cpus) == 0 || count < 2 {
		return nil
	}
	pins := make([]queuePin, count)
	for i := range pins {
		pins[i] = queuePin{Index: i, CPUs: []int{cpus[i%len(cpus)]}}
	}
	return pins
}

func queueArgument(count int, cpus []int) string {
	var parts []string
	for _, pin := range queuePins(count, cpus) {
		parts = append(parts, fmt.Sprintf("%d@[%d]", pin.Index, pin.CPUs[0]))
	}
	if len(parts) == 0 {
		return ""
	}
	return "queue_affinity=[" + strings.Join(parts, ",") + "]"
}

func rebindQueues(raw []byte, cpus []int) ([]byte, error) {
	var config map[string]json.RawMessage
	if err := json.Unmarshal(raw, &config); err != nil {
		return nil, err
	}
	var disks []map[string]json.RawMessage
	if err := json.Unmarshal(config["disks"], &disks); err != nil {
		return nil, err
	}
	changed := false
	for _, disk := range disks {
		if old := disk["queue_affinity"]; old != nil && !bytes.Equal(old, []byte("null")) {
			changed = true
		}
		delete(disk, "queue_affinity")
		var opts struct {
			ReadOnly bool   `json:"readonly"`
			Queues   uint16 `json:"num_queues"`
		}
		if v := disk["readonly"]; v != nil {
			if err := json.Unmarshal(v, &opts.ReadOnly); err != nil {
				return nil, err
			}
		}
		if v := disk["num_queues"]; v != nil {
			if err := json.Unmarshal(v, &opts.Queues); err != nil {
				return nil, err
			}
		}
		if pins := queuePins(int(opts.Queues), cpus); !opts.ReadOnly && pins != nil {
			value, err := json.Marshal(pins)
			if err != nil {
				return nil, err
			}
			disk["queue_affinity"] = value
			changed = true
		}
	}
	if !changed {
		return raw, nil
	}
	data, err := json.Marshal(disks)
	if err != nil {
		return nil, err
	}
	config["disks"] = data
	return json.Marshal(config)
}

// Never write host-specific placement into the immutable source. Clone has
// already created a private tree; ordinary restore only needs one for rebinding.
func (d *Driver) placeRestoreQueues(plan *vmm.RestorePlan, raw []byte, cpus []int) error {
	if len(cpus) == 0 && !bytes.Contains(raw, []byte("queue_affinity")) {
		return nil
	}
	config, err := rebindQueues(raw, cpus)
	if err != nil {
		return err
	}
	if bytes.Equal(config, raw) {
		return nil
	}
	dir, err := d.paths.CloneStateDir(plan.SandboxID)
	if err != nil {
		return err
	}
	if dir != plan.SnapshotDir {
		if err := storage.EnsureDir(filepath.Dir(dir)); err != nil {
			return err
		}
		if err := os.Mkdir(dir, 0o700); err != nil {
			return err
		}
		if err := copyNativeState(plan.SnapshotDir, dir); err != nil {
			return err
		}
		plan.SnapshotDir = dir
	}
	// Replace the private config without following a pre-existing symlink.
	tmp, err := os.CreateTemp(dir, ".queues-*")
	if err != nil {
		return err
	}
	_, writeErr := tmp.Write(config)
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, "config.json"))
}
