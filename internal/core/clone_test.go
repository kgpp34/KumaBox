package core

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/kumabox/kumabox/internal/agent"
	"github.com/kumabox/kumabox/internal/config"
	"github.com/kumabox/kumabox/internal/errdefs"
	"github.com/kumabox/kumabox/internal/storage"
	"github.com/kumabox/kumabox/internal/types"
	"github.com/kumabox/kumabox/internal/vmm"
)

func TestClonePullUsesSnapshotDigestAfterTagMoves(t *testing.T) {
	service, _, _ := newTestSnapshotService(t)
	base := t.TempDir()
	converter := filepath.Join(base, "mkfs.erofs")
	script := "#!/bin/sh\nif [ \"$1\" = --version ]; then printf 'mkfs.erofs 1.8.10\\n'; exit 0; fi\nfor output do :; done\n/bin/cat > \"$output\"\n"
	if err := os.WriteFile(converter, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	configuration := config.Default()
	configuration.Paths = storage.Roots{Data: filepath.Join(base, "data"), Run: filepath.Join(base, "run"), Log: filepath.Join(base, "log")}
	configuration.Images.EROFSBinary = converter
	service.configuration = configuration

	server := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	defer server.Close()
	ref, err := name.NewTag(strings.TrimPrefix(server.URL, "http://")+"/guest:v1", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := layout.FromPath("../../testdata/oci-layout")
	if err != nil {
		t.Fatal(err)
	}
	index, err := fixture.ImageIndex()
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := index.IndexManifest()
	if err != nil {
		t.Fatal(err)
	}
	image, err := fixture.Image(manifest.Manifests[0].Digest)
	if err != nil {
		t.Fatal(err)
	}
	imageConfig, err := image.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	imageConfig.Architecture = runtime.GOARCH
	image, err = mutate.ConfigFile(image, imageConfig)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, image, remote.WithContext(t.Context())); err != nil {
		t.Fatal(err)
	}
	identity, err := image.Digest()
	if err != nil {
		t.Fatal(err)
	}
	digest, err := types.ParseDigest(identity.String())
	if err != nil {
		t.Fatal(err)
	}
	moved := mutate.Annotations(image, map[string]string{"revision": "next"}).(v1.Image)
	if err := remote.Write(ref, moved, remote.WithContext(t.Context())); err != nil {
		t.Fatal(err)
	}
	guard := service.lifecycle.dependencies.images.(fakeGuard)
	guard.afterUse = errdefs.New(errdefs.ClassNotFound, errdefs.CodeNotFound, errors.New("target image is absent"))
	service.lifecycle.dependencies.images = guard
	service.images = guard
	capture := types.Snapshot{ImageDigest: digest, RegistryReference: ref.String()}
	if err := service.ensureCloneImage(t.Context(), capture); err != nil {
		t.Fatal(err)
	}
	store, err := OpenImages(t.Context(), configuration)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close() //nolint:errcheck // test cleanup
	stored, err := store.Catalog.Resolve(t.Context(), digest.String())
	if err != nil || stored.ManifestDigest != digest {
		t.Fatalf("pulled image = %+v, %v", stored, err)
	}
}

func TestCloneGuestNetworkUsesNewIdentityAndAddress(t *testing.T) {
	record := types.Sandbox{
		Config: types.SandboxConfig{Name: "clone-box", CPUs: 2, Memory: types.DefaultSandboxMemory, Storage: types.DefaultSandboxStorage, NICs: 1, NetworkName: "test"},
		Network: types.NetworkSetup{Interfaces: []types.NetworkInterface{{
			Index: 0, Name: "eth0", TAP: "new-tap", MAC: "02:00:00:00:00:02",
			Queues: 4, QueueSize: 512, Network: "test",
			IPv4: &types.IPv4Config{Address: "10.0.0.3", Gateway: "10.0.0.1", Prefix: 24},
		}}},
	}
	configuration, err := guestNetworkConfig(record, []string{"1.1.1.1"})
	if err != nil {
		t.Fatal(err)
	}
	if configuration.Hostname != "clone-box" || len(configuration.Interfaces) != 1 ||
		configuration.Interfaces[0].MAC != "02:00:00:00:00:02" || configuration.Interfaces[0].Address != "10.0.0.3" ||
		configuration.Interfaces[0].Gateway != "10.0.0.1" || len(configuration.DNSServers) != 1 || configuration.DNSServers[0] != "1.1.1.1" {
		t.Fatalf("guest configuration = %+v", configuration)
	}
}

type waitingGuestRuntime struct{ *fakeRuntime }

func (*waitingGuestRuntime) DialVsock(ctx context.Context, _ vmm.Process, _ uint32) (io.ReadWriteCloser, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestCloneGuestConnectDeadlineBoundsBlockedHandshake(t *testing.T) {
	service, _, _ := newTestSnapshotService(t)
	service.configuration.Network.GuestAgentTimeout = 10 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	record := types.Sandbox{Config: types.SandboxConfig{
		Name: "box", CPUs: 1, Memory: types.DefaultSandboxMemory, Storage: types.DefaultSandboxStorage,
	}}
	err := service.configureCloneGuest(ctx, &waitingGuestRuntime{fakeRuntime: &fakeRuntime{}}, vmm.Process{}, record)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("connect = %v, want connection deadline", err)
	}
	if ctx.Err() != nil {
		t.Fatalf("handshake exhausted caller deadline instead of connection deadline: %v", ctx.Err())
	}
}

func TestCloneSkipsRedundantRecoverNetwork(t *testing.T) {
	service, sandboxService, steps := newTestSnapshotService(t)
	sandboxService.dependencies.disks = &fakeCloneDisk{fakeDisk: fakeDisk{steps: steps}}
	capture, err := service.Save(t.Context(), SaveSnapshotRequest{SandboxReference: "box", Name: "golden"})
	if err != nil {
		t.Fatal(err)
	}
	directory, err := service.paths.Dir(capture.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(filepath.Join(directory, "cow.raw"), capture.Config.Storage); err != nil {
		t.Fatal(err)
	}
	if provider, err := sandboxService.dependencies.networks.Provider(types.NetworkBackendEBPF); err == nil {
		if fake, ok := provider.(*fakeNetwork); ok {
			fake.recoverErr = errors.New("unexpected redundant recover")
		}
	}
	*steps = nil
	nics := 1
	if _, err := service.CloneWithOptions(t.Context(), "golden", CloneOptions{Name: "clone-fast", NICs: &nics, SkipReseed: true}); err != nil {
		t.Fatalf("CloneWithOptions error = %v", err)
	}
	if !slices.Contains(*steps, "network-add") {
		t.Fatalf("expected network-add during clone, steps = %v", *steps)
	}
	if slices.Contains(*steps, "network-recover") {
		t.Fatalf("unexpected redundant network-recover during fresh clone, steps = %v", *steps)
	}
}

type scriptedGuestRuntime struct {
	*fakeRuntime
	mu       sync.Mutex
	dials    int
	requests []string
	handler  func(agent.Message) agent.Message
}

func (r *scriptedGuestRuntime) DialVsock(_ context.Context, _ vmm.Process, _ uint32) (io.ReadWriteCloser, error) {
	r.mu.Lock()
	r.dials++
	r.mu.Unlock()
	host, guest := net.Pipe()
	go func() {
		defer guest.Close() //nolint:errcheck
		message, err := agent.NewDecoder(guest).Decode()
		if err != nil {
			return
		}
		r.mu.Lock()
		r.requests = append(r.requests, message.Type)
		r.mu.Unlock()
		_ = agent.NewEncoder(guest).Encode(r.handler(message))
	}()
	return host, nil
}

func TestInitializeClonedGuestUsesSingleRoundTripAndFallsBackForOldAgent(t *testing.T) {
	record := types.Sandbox{
		Config: types.SandboxConfig{Name: "clone-box", CPUs: 1, Memory: types.DefaultSandboxMemory, Storage: types.DefaultSandboxStorage},
	}
	t.Run("combined init uses one dial", func(t *testing.T) {
		service, _, _ := newTestSnapshotService(t)
		rt := &scriptedGuestRuntime{
			fakeRuntime: &fakeRuntime{},
			handler: func(message agent.Message) agent.Message {
				if message.Type != agent.MessageInitGuest || message.Network == nil || !message.RegenMachineID {
					return agent.Message{Type: agent.MessageError, Message: "unexpected request"}
				}
				return agent.Message{Type: agent.MessageExit}
			},
		}
		reseedErr, err := service.initializeClonedGuest(t.Context(), rt, vmm.Process{}, record, agent.ReseedOptions{RegenerateMachineID: true})
		if err != nil || reseedErr != nil {
			t.Fatalf("initializeClonedGuest() = (%v, %v), want (nil, nil)", reseedErr, err)
		}
		if rt.dials != 1 || !slices.Equal(rt.requests, []string{agent.MessageInitGuest}) {
			t.Fatalf("dials=%d requests=%v, want 1 [init_guest]", rt.dials, rt.requests)
		}
	})
	t.Run("old agent falls back to reseed and configure_network", func(t *testing.T) {
		service, _, _ := newTestSnapshotService(t)
		rt := &scriptedGuestRuntime{
			fakeRuntime: &fakeRuntime{},
			handler: func(message agent.Message) agent.Message {
				switch message.Type {
				case agent.MessageInitGuest:
					return agent.Message{Type: agent.MessageError, Message: `expected first frame type "exec", got "init_guest"`}
				case agent.MessageReseed, agent.MessageConfigureNetwork:
					return agent.Message{Type: agent.MessageExit}
				default:
					return agent.Message{Type: agent.MessageError, Message: "unexpected type"}
				}
			},
		}
		reseedErr, err := service.initializeClonedGuest(t.Context(), rt, vmm.Process{}, record, agent.ReseedOptions{RegenerateMachineID: true})
		if err != nil || reseedErr != nil {
			t.Fatalf("fallback initializeClonedGuest() = (%v, %v), want (nil, nil)", reseedErr, err)
		}
		want := []string{agent.MessageInitGuest, agent.MessageReseed, agent.MessageConfigureNetwork}
		if rt.dials != 3 || !slices.Equal(rt.requests, want) {
			t.Fatalf("dials=%d requests=%v, want 3 %v", rt.dials, rt.requests, want)
		}
	})
}
