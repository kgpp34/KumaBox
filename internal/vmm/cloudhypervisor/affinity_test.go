package cloudhypervisor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kumabox/kumabox/internal/storage"
	"github.com/kumabox/kumabox/internal/vmm"
)

func TestQueuePlacement(t *testing.T) {
	t.Parallel()
	plan := vmm.LaunchPlan{CPUs: 3, Disks: []vmm.Disk{{Path: "ro", ReadOnly: true}, {Path: "rw"}}}
	args := buildArgsWithOptions(plan, "api", "vsock", argsOptions{queueCPUs: []int{2, 5}})
	line := strings.Join(args, " ")
	if strings.Count(line, "queue_affinity") != 1 || !strings.Contains(line, "queue_affinity=[0@[2],1@[5],2@[2]]") {
		t.Fatal(line)
	}
	raw := []byte(`{"foo":true,"disks":[{"readonly":true,"num_queues":2,"queue_affinity":[{}]},{"num_queues":3,"serial":"data"}]}`)
	patched, err := rebindQueues(raw, []int{2, 5})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Foo   bool
		Disks []struct {
			Pins   []queuePin `json:"queue_affinity"`
			Serial string
		}
	}
	if err := json.Unmarshal(patched, &got); err != nil {
		t.Fatal(err)
	}
	if !got.Foo || len(got.Disks) != 2 || len(got.Disks[0].Pins) != 0 || got.Disks[1].Serial != "data" || len(got.Disks[1].Pins) != 3 || !slices.Equal(got.Disks[1].Pins[2].CPUs, []int{2}) {
		t.Fatal(string(patched))
	}
	unpinned, err := rebindQueues(patched, nil)
	if err != nil || strings.Contains(string(unpinned), "queue_affinity") {
		t.Fatalf("stale pins: %s %v", unpinned, err)
	}
}

func TestRestoreQueueRebindingUsesPrivateState(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	paths, err := vmm.NewPaths(storage.Roots{Data: filepath.Join(root, "data"), Run: filepath.Join(root, "run"), Log: filepath.Join(root, "log")})
	if err != nil {
		t.Fatal(err)
	}
	d := Driver{paths: paths}
	src := t.TempDir()
	plan := vmm.RestorePlan{SandboxID: "123e4567-e89b-42d3-a456-426614174000", SnapshotDir: src}
	raw := []byte(`{"disks":[{"num_queues":2,"queue_affinity":null}]}`)
	for _, name := range []string{"config.json", "state.json", "memory-ranges"} {
		if err := os.WriteFile(filepath.Join(src, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.placeRestoreQueues(&plan, raw, nil); err != nil || plan.SnapshotDir != src {
		t.Fatalf("copied state without placement: %v %s", err, plan.SnapshotDir)
	}
	if err := d.placeRestoreQueues(&plan, raw, []int{7, 8}); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(filepath.Join(src, "config.json"))
	if err != nil || string(original) != string(raw) {
		t.Fatal("source changed", err)
	}
	private, err := os.ReadFile(filepath.Join(plan.SnapshotDir, "config.json"))
	if err != nil || !strings.Contains(string(private), `"host_cpus":[8]`) {
		t.Fatalf("missing private pins: %s %v", private, err)
	}
}
