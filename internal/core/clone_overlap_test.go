package core

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/kumabox/kumabox/internal/network"
	"github.com/kumabox/kumabox/internal/types"
)

type overlappingDisk struct {
	fakeDisk
	started, release, finished chan struct{}
}

func (d *overlappingDisk) Clone(ctx context.Context, _ types.SandboxID, _ int64, _ string) error {
	close(d.started)
	defer close(d.finished)
	select {
	case <-d.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *overlappingDisk) Remove(ctx context.Context, id types.SandboxID) error {
	select {
	case <-d.finished:
		return d.fakeDisk.Remove(ctx, id)
	default:
		return errors.New("late disk write after compensation")
	}
}

type overlappingNetwork struct {
	*resizeNetwork
	disk *overlappingDisk
	once sync.Once
}

func (n *overlappingNetwork) Prepare(ctx context.Context, _ types.SandboxID) (string, error) {
	defer n.once.Do(func() { close(n.disk.release) })
	select {
	case <-n.disk.started:
		return "", errNetworkOverlap
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

var errNetworkOverlap = errors.New("injected network failure")

func TestCloneOverlapsDiskAndNetworkAndJoinsBeforeCleanup(t *testing.T) {
	t.Parallel()
	t.Run("namespace only", func(t *testing.T) { checkCloneOverlap(t, 0) })
	t.Run("with NIC", func(t *testing.T) { checkCloneOverlap(t, 1) })
}

func checkCloneOverlap(t *testing.T, nics int) {
	t.Helper()
	s, steps := newTestSandboxService(t, nil)
	d := &overlappingDisk{fakeDisk: fakeDisk{steps: steps}, started: make(chan struct{}), release: make(chan struct{}), finished: make(chan struct{})}
	n := &overlappingNetwork{resizeNetwork: &resizeNetwork{fakeNetwork: testNetwork(t, s)}, disk: d}
	registry, err := network.NewRegistry(n)
	if err != nil {
		t.Fatal(err)
	}
	s.dependencies.networks = registry
	s.dependencies.disks = d
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err = s.createFromSnapshot(ctx, CreateSandboxRequest{ImageReference: "demo", Config: types.SandboxConfig{Name: "box", NICs: nics, CPUs: 1, Memory: types.DefaultSandboxMemory, Storage: types.DefaultSandboxStorage}}, cloneDiskOrigin{cowPath: "/tmp/snap/cow.raw", dataDirectory: "/tmp/snap"})
	if !errors.Is(err, errNetworkOverlap) {
		t.Fatalf("missing injected failure: %v", err)
	}
	select {
	case <-d.finished:
	default:
		t.Fatal("disk operation did not finish")
	}
}
