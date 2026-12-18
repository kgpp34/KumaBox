package daemon

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kumabox/kumabox/internal/client"
	"github.com/kumabox/kumabox/internal/config"
	"github.com/kumabox/kumabox/internal/core"
	"github.com/kumabox/kumabox/internal/errdefs"
	"github.com/kumabox/kumabox/internal/metadata/sqlite"
	"github.com/kumabox/kumabox/internal/snapshot"
	snapshotcatalog "github.com/kumabox/kumabox/internal/snapshot/catalog"
	"github.com/kumabox/kumabox/internal/storage"
	"github.com/kumabox/kumabox/internal/types"
)

func nodeConfig(t *testing.T) config.Config {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "kb-daemon-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	cfg := config.Default()
	cfg.Paths = storage.Roots{Data: filepath.Join(dir, "data"), Run: filepath.Join(dir, "run"), Log: filepath.Join(dir, "log")}
	return cfg
}

func runningNode(t *testing.T, cfg config.Config) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, cfg, Options{Ready: func(string) error { close(ready); return nil }}, io.Discard)
	}()
	select {
	case <-ready:
	case err := <-done:
		cancel()
		t.Fatalf("start node: %v", err)
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("start timed out")
	}
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("stop timed out")
		}
	}
	t.Cleanup(stop)
	return stop
}

func TestRunOwnsDataRootAndRestarts(t *testing.T) {
	cfg := nodeConfig(t)
	stop := runningNode(t, cfg)
	info, err := os.Stat(cfg.SocketPath())
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("socket permissions=%v %v", info, err)
	}
	images, err := client.OpenImages(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = images.Close() }()
	if records, err := images.List(t.Context()); err != nil || len(records) != 0 {
		t.Fatalf("list=%v %v", records, err)
	}
	second := cfg
	second.Client.Socket = filepath.Join(cfg.Paths.Run, "second.sock")
	if err := Run(t.Context(), second, Options{}, io.Discard); err == nil {
		t.Fatal("second writer accepted")
	}
	stop()
	if _, err := os.Lstat(cfg.SocketPath()); !os.IsNotExist(err) {
		t.Fatalf("socket remained after shutdown: %v", err)
	}
	runningNode(t, cfg)
	if _, err := images.List(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestRunPreservesNonSocketPaths(t *testing.T) {
	cfg := nodeConfig(t)
	if err := os.MkdirAll(cfg.Paths.Run, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.SocketPath(), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), cfg, Options{}, io.Discard); err == nil {
		t.Fatal("regular file overwritten")
	}
	data, err := os.ReadFile(cfg.SocketPath())
	if err != nil || string(data) != "keep" {
		t.Fatalf("file changed: %q %v", data, err)
	}
}

func TestNotifyReadyUsesSystemdEndpoint(t *testing.T) {
	cfg := nodeConfig(t)
	address := filepath.Join(filepath.Dir(cfg.Paths.Data), "notify")
	connection, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: address, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = connection.Close() }()
	if err := notifyReady(address); err != nil {
		t.Fatal(err)
	}
	if err := connection.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	message := make([]byte, 1024)
	n, err := connection.Read(message)
	if err != nil || !strings.HasPrefix(string(message[:n]), "READY=1\n") {
		t.Fatalf("readiness=%q %v", message[:n], err)
	}
}

func TestSnapshotPinRPCLifecycle(t *testing.T) {
	cfg := nodeConfig(t)
	// Seed one ready snapshot before starting the daemon so the full RPC path
	// (pin -> pins -> remove blocked -> unpin -> remove succeeds) is exercised.
	app, err := core.OpenApplication(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(t.Context(), filepath.Join(cfg.Paths.Data, "meta", "meta.db"), snapshotcatalog.Collections(), sqlite.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	catalog := snapshotcatalog.New(store)
	digest, err := types.ParseDigest("sha256:" + strings.Repeat("b", 64))
	if err != nil {
		t.Fatal(err)
	}
	snapID := types.SnapshotID("423e4567-e89b-42d3-a456-426614174000")
	now := time.Now().UTC()
	if err := catalog.Reserve(t.Context(), types.Snapshot{
		ID:               snapID,
		Name:             "golden-rpc",
		SandboxID:        types.SandboxID("123e4567-e89b-42d3-a456-426614174000"),
		SourceGeneration: 2,
		ImageDigest:      digest,
		VMM:              types.VMMCloudHypervisor,
		Config:           types.SandboxConfig{Name: "box", CPUs: 1, Memory: types.DefaultSandboxMemory, Storage: types.DefaultSandboxStorage},
		CreatedAt:        now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.Commit(t.Context(), snapID, 64, now); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	paths, err := snapshot.NewPaths(cfg.Paths)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := paths.Dir(snapID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	runningNode(t, cfg)
	snapshots, err := client.OpenSnapshots(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = snapshots.Close() }()

	pin, err := snapshots.Pin(t.Context(), "golden-rpc", types.SnapshotPinOptions{
		Holder: "template:web",
		Reason: "registered template",
	})
	if err != nil || pin.SnapshotID != snapID || pin.Holder != "template:web" {
		t.Fatalf("RPC Pin = %+v, %v", pin, err)
	}
	pins, err := snapshots.ListPins(t.Context(), "golden-rpc")
	if err != nil || len(pins) != 1 || pins[0].Holder != "template:web" {
		t.Fatalf("RPC ListPins = %+v, %v", pins, err)
	}
	if _, err := snapshots.Remove(t.Context(), "golden-rpc"); err == nil {
		t.Fatal("RPC Remove succeeded on pinned snapshot")
	} else if code, _ := errdefs.CodeOf(err); code != errdefs.CodeReferenced {
		t.Fatalf("RPC Remove pinned code = %s (%v), want %s", code, err, errdefs.CodeReferenced)
	}
	if err := snapshots.Unpin(t.Context(), "golden-rpc", "template:web"); err != nil {
		t.Fatalf("RPC Unpin: %v", err)
	}
	if _, err := snapshots.Remove(t.Context(), "golden-rpc"); err != nil {
		t.Fatalf("RPC Remove after unpin: %v", err)
	}
	remaining, err := snapshots.ListPins(t.Context(), "")
	if err != nil || len(remaining) != 0 {
		t.Fatalf("RPC remaining pins = %+v, %v", remaining, err)
	}
}

func TestCloneBatchRPCRejectsDuplicateNames(t *testing.T) {
	cfg := nodeConfig(t)
	runningNode(t, cfg)
	service, err := client.OpenSnapshots(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = service.Close() }()
	_, err = service.CloneBatch(t.Context(), "golden", types.CloneBatchOptions{Names: []string{"a", "a"}, Parallelism: 2})
	if code, _ := errdefs.CodeOf(err); code != errdefs.CodeInvalidArgument {
		t.Fatalf("unexpected RPC error: %v", err)
	}
}
