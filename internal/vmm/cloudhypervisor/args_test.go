package cloudhypervisor

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/kumabox/kumabox/internal/errdefs"
	"github.com/kumabox/kumabox/internal/types"
	"github.com/kumabox/kumabox/internal/vmm"
)

func TestQueryStateRequiresUnixSocketAndDecodesRunning(t *testing.T) {
	directory, err := os.MkdirTemp("/tmp", "kumabox-ch-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(directory); err != nil {
			t.Error(err)
		}
	})
	socket := filepath.Join(directory, "api.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch {
		case request.Method == http.MethodGet && request.URL.Path == "/api/v1/vm.info":
			_, _ = writer.Write([]byte(`{"state":"Running","config":{"console":{"mode":"Pty","file":"/dev/pts/7"}}}`))
		default:
			http.NotFound(writer, request)
		}
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		if err := server.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	driver := &Driver{}
	state, err := driver.queryState(t.Context(), socket)
	if err != nil {
		t.Fatal(err)
	}
	if state != "Running" {
		t.Fatalf("state = %q", state)
	}
	info, err := driver.queryInfo(t.Context(), socket)
	if err != nil {
		t.Fatal(err)
	}
	if info.Config.Console.Mode != "Pty" || info.Config.Console.File != "/dev/pts/7" {
		t.Fatalf("console info = %+v", info.Config.Console)
	}

	regular := filepath.Join(t.TempDir(), "not-a-socket")
	if err := os.WriteFile(regular, []byte("invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := driver.queryState(t.Context(), regular); err == nil {
		t.Fatal("accepted a regular file as the VMM API socket")
	} else if code, ok := errdefs.CodeOf(err); !ok || code != errdefs.CodeArtifactCorrupt {
		t.Fatalf("regular socket error = %v", err)
	}
}

func TestObserveProcessWaitsForVMCreation(t *testing.T) {
	directory, err := os.MkdirTemp("/tmp", "kumabox-ch-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(directory); err != nil {
			t.Error(err)
		}
	})
	socket := filepath.Join(directory, "api.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var status atomic.Int32
	var probes atomic.Int32
	status.Store(http.StatusNotFound)
	server := &http.Server{Handler: http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		probes.Add(1)
		if code := int(status.Load()); code != http.StatusOK {
			writer.WriteHeader(code)
			return
		}
		_, _ = writer.Write([]byte(`{"state":"Running","memory_actual_size":805306368,"config":{"memory":{"size":1073741824},"balloon":{"size":268435456}}}`))
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		if err := server.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})

	driver := &Driver{}
	process := vmm.Process{APISocket: socket}
	observation, err := driver.observeProcess(t.Context(), process)
	if err != nil || observation.State != vmm.ProcessStarting {
		t.Fatalf("404 observation = %+v, %v; want Starting", observation, err)
	}
	status.Store(http.StatusInternalServerError)
	if _, err := driver.observeProcess(t.Context(), process); err == nil {
		t.Fatal("500 response was accepted as a startup transition")
	}
	status.Store(http.StatusOK)
	observation, err = driver.observeProcess(t.Context(), process)
	if err != nil || observation.State != vmm.ProcessRunning {
		t.Fatalf("Running observation = %+v, %v", observation, err)
	}
	if observation.Balloon == nil || observation.Balloon.Actual == nil || *observation.Balloon.Actual != 256<<20 || probes.Load() != 3 {
		t.Fatalf("balloon observation = %+v, API requests = %d", observation.Balloon, probes.Load())
	}
}

func TestOpenConsolePTYRejectsUnmanagedOrRegularPaths(t *testing.T) {
	regular := filepath.Join(t.TempDir(), "7")
	if err := os.WriteFile(regular, []byte("not a PTY"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{regular, "/tmp/7", "/dev/pts/not-a-number", "dev/pts/7"} {
		if _, err := openConsolePTY(path); err == nil {
			t.Fatalf("accepted invalid console path %q", path)
		} else if code, ok := errdefs.CodeOf(err); !ok || code != errdefs.CodeArtifactCorrupt {
			t.Fatalf("console path %q error = %v", path, err)
		}
	}
}

func TestBuildArgsMatchesDirectBootContract(t *testing.T) {
	plan := vmm.LaunchPlan{
		SandboxID: "123e4567-e89b-42d3-a456-426614174000", Generation: 3,
		CPUs: 2, Memory: 1 << 30, BootProfile: types.BootProfileOverlayV1,
		Kernel: "/boot/vmlinuz", Initrd: "/boot/initrd.img", Cmdline: "boot=kumabox-overlay",
		Disks: []vmm.Disk{
			{Path: "/layers/0.erofs", Serial: "kumabox-layer0", ReadOnly: true},
			{Path: "/layers/1.erofs", Serial: "kumabox-layer1", ReadOnly: true},
			{Path: "/sandbox/cow.raw", Serial: vmm.COWSerial},
		},
		Network: types.NetworkSetup{
			Backend: types.NetworkBackendBridge,
			Interfaces: []types.NetworkInterface{{
				Index: 0, Name: "eth0", TAP: "tap12345678-0", MAC: "02:00:00:00:00:01",
				Queues: 4, QueueSize: 512, Network: "bridge",
			}},
		},
	}
	args := buildArgs(plan, "/run/api.sock", "/run/vsock.uds")
	want := []string{
		"--api-socket", "/run/api.sock",
		"--cpus", fmt.Sprintf("boot=2,max=%d", max(runtime.NumCPU(), 2)),
		"--memory", "size=1073741824",
		"--disk",
		"path=/layers/0.erofs,image_type=raw,num_queues=1,queue_size=512,serial=kumabox-layer0,readonly=on",
		"path=/layers/1.erofs,image_type=raw,num_queues=1,queue_size=512,serial=kumabox-layer1,readonly=on",
		"path=/sandbox/cow.raw,image_type=raw,num_queues=2,queue_size=512,serial=kumabox-cow,direct=on,sparse=on",
		"--net",
		"tap=tap12345678-0,mac=02:00:00:00:00:01,num_queues=4,queue_size=512,offload_tso=on,offload_ufo=on,offload_csum=on",
		"--kernel", "/boot/vmlinuz",
		"--initramfs", "/boot/initrd.img",
		"--cmdline", "boot=kumabox-overlay",
		"--rng", "src=/dev/urandom",
		"--watchdog",
		"--balloon", "size=268435456,deflate_on_oom=on,free_page_reporting=on",
		"--vsock", "cid=3,socket=/run/vsock.uds",
		"--seccomp", "true",
		"--serial", "off",
		"--console", "pty",
	}
	if !slices.Equal(args, want) {
		t.Fatalf("buildArgs() =\n%q\nwant\n%q", args, want)
	}
}

func TestBuildArgsHonorsManagedDiskDirectIO(t *testing.T) {
	off := false
	plan := vmm.LaunchPlan{
		SandboxID: "123e4567-e89b-42d3-a456-426614174000", Generation: 3,
		CPUs: 2, Memory: 1 << 30, BootProfile: types.BootProfileOverlayV1,
		Kernel: "/boot/kernel", Initrd: "/boot/initrd", Cmdline: "boot=kumabox-overlay",
		Disks: []vmm.Disk{
			{Path: "/image/base.raw", Serial: "kumabox-layer0", ReadOnly: true},
			{Path: "/sandbox/cow.raw", Serial: vmm.COWSerial},
			{Path: "/sandbox/data-db.raw", Serial: "db", DirectIO: &off},
		},
	}
	if err := plan.Validate(); err != nil {
		t.Fatal(err)
	}
	args := buildArgs(plan, "/run/api", "/run/vsock")
	diskArg := "path=/sandbox/data-db.raw,image_type=raw,num_queues=2,queue_size=512,serial=db,sparse=on"
	if !slices.Contains(args, diskArg) {
		t.Fatalf("directio=off disk argument missing: %q", args)
	}
}

func TestBuildArgsEnablesSharedMemoryOnlyWhenRequested(t *testing.T) {
	plan := vmm.LaunchPlan{Memory: 1 << 30}
	args := buildArgs(plan, "/run/api", "/run/vsock")
	index := slices.Index(args, "--memory")
	if index < 0 || args[index+1] != "size=1073741824" {
		t.Fatalf("private memory argument = %v", args)
	}
	plan.SharedMemory = true
	args = buildArgs(plan, "/run/api", "/run/vsock")
	index = slices.Index(args, "--memory")
	if index < 0 || args[index+1] != "size=1073741824,shared=on" {
		t.Fatalf("shared memory argument = %v", args)
	}
}

func TestMemoryBackingAndBalloonArguments(t *testing.T) {
	for _, test := range []struct {
		name                           string
		huge, merge, shared, noBalloon bool
		memory                         string
	}{
		{name: "hugetlb", huge: true, memory: "size=536870912,hugepages=on"},
		{name: "ksm", merge: true, memory: "size=536870912,mergeable=on"},
		{name: "shared hugetlb", huge: true, shared: true, memory: "size=536870912,shared=on,hugepages=on"},
		{name: "no balloon", noBalloon: true, memory: "size=536870912"},
	} {
		t.Run(test.name, func(t *testing.T) {
			args := buildArgs(vmm.LaunchPlan{CPUs: 2, Memory: 512 << 20, HugePages: test.huge, Mergeable: test.merge, SharedMemory: test.shared, NoBalloon: test.noBalloon}, "/api", "/vsock")
			if index := slices.Index(args, "--memory"); index < 0 || args[index+1] != test.memory {
				t.Fatalf("memory arguments: %v", args)
			}
			if slices.Contains(args, "--balloon") == test.noBalloon {
				t.Fatalf("balloon arguments: %v", args)
			}
		})
	}
}

func TestBuildArgsWithNoWatchdogAndCustomDiskQueueSize(t *testing.T) {
	plan := vmm.LaunchPlan{
		CPUs: 4, Memory: 512 << 20,
		Disks: []vmm.Disk{
			{Path: "/layers/0.erofs", Serial: "kumabox-layer0", ReadOnly: true},
			{Path: "/sandbox/cow.raw", Serial: vmm.COWSerial},
		},
	}
	args := buildArgsWithOptions(plan, "/api", "/vsock", argsOptions{noWatchdog: true, diskQueueSize: 128})
	if slices.Contains(args, "--watchdog") {
		t.Fatalf("no_watchdog still emitted --watchdog: %q", args)
	}
	wantRO := "path=/layers/0.erofs,image_type=raw,num_queues=1,queue_size=128,serial=kumabox-layer0,readonly=on"
	wantRW := "path=/sandbox/cow.raw,image_type=raw,num_queues=4,queue_size=128,serial=kumabox-cow,direct=on,sparse=on"
	if !slices.Contains(args, wantRO) || !slices.Contains(args, wantRW) {
		t.Fatalf("disk args = %q", args)
	}
}
