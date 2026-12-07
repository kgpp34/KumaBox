package cloudhypervisor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/kumabox/kumabox/internal/types"
	"github.com/kumabox/kumabox/internal/vmm"
)

func TestMemoryModeForVersion(t *testing.T) {
	for _, test := range []struct {
		version string
		want    string
	}{
		{"cloud-hypervisor v52.0", ""},
		{"cloud-hypervisor v53.0", memoryModeOnDemand},
		{"cloud-hypervisor v54.0-dev", memoryModeCopyOnWrite},
		{"cloud-hypervisor v55.0", memoryModeCopyOnWrite},
		{"unknown", ""},
	} {
		if got := memoryModeForVersion(test.version); got != test.want {
			t.Errorf("memoryModeForVersion(%q) = %q, want %q", test.version, got, test.want)
		}
	}
}

func TestMemorySupportProbePrefersHelpCapabilitiesOverVersion(t *testing.T) {
	for _, test := range []struct {
		name   string
		script string
		want   string
	}{
		{
			name:   "unversioned build advertising copyonwrite",
			script: "#!/bin/sh\nif [ \"$1\" = --help ]; then echo '  --restore <restore>  memory_restore_mode=[copy|ondemand|copyonwrite]'; exit 0; fi\necho 'cloud-hypervisor dev'\n",
			want:   memoryModeCopyOnWrite,
		},
		{
			name:   "v54 build without copyonwrite in help stays ondemand",
			script: "#!/bin/sh\nif [ \"$1\" = --help ]; then echo '  --restore <restore>  memory_restore_mode=[copy|ondemand]'; exit 0; fi\necho 'cloud-hypervisor v54.0'\n",
			want:   memoryModeOnDemand,
		},
		{
			name:   "help without restore flag falls back to version",
			script: "#!/bin/sh\nif [ \"$1\" = --help ]; then echo 'Usage: cloud-hypervisor [OPTIONS]'; exit 0; fi\necho 'cloud-hypervisor v55.0'\n",
			want:   memoryModeCopyOnWrite,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			binary := filepath.Join(t.TempDir(), "monitor")
			if err := os.WriteFile(binary, []byte(test.script), 0o700); err != nil {
				t.Fatal(err)
			}
			driver := &Driver{binary: binary}
			got, err := driver.supportedMemoryMode(t.Context())
			if err != nil || got != test.want {
				t.Fatalf("supportedMemoryMode() = %q, %v; want %q", got, err, test.want)
			}
		})
	}
}

func TestCloneMemoryModeRejectsUnsupportedMemoryBacking(t *testing.T) {
	directory := t.TempDir()
	binary := filepath.Join(directory, "monitor")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\necho 'cloud-hypervisor v54.0'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	driver := &Driver{binary: binary}
	for _, test := range []struct {
		name   string
		config string
		want   string
	}{
		{"ordinary", `{"memory":{"size":1073741824}}`, memoryModeCopyOnWrite},
		{"shared", `{"memory":{"size":1073741824,"shared":true}}`, ""},
		{"hugepages", `{"memory":{"size":1073741824,"hugepages":true}}`, ""},
		{"shared zone", `{"memory":{"size":1073741824,"zones":[{"shared":true}]}}`, ""},
		{"missing size", `{"memory":{}}`, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(directory, "config.json")
			if err := os.WriteFile(path, []byte(test.config), 0o600); err != nil {
				t.Fatal(err)
			}
			if got, err := driver.restoreMemoryMode(t.Context(), path, types.MemoryRestoreAuto); err != nil || got != test.want {
				t.Fatalf("restoreMemoryMode() = %q, %v; want %q", got, err, test.want)
			}
		})
	}
}

func TestExplicitMemoryRestoreModesRequireCompatibleMonitorAndBacking(t *testing.T) {
	for _, test := range []struct {
		name    string
		version string
		mode    types.MemoryRestoreMode
		shared  bool
		want    string
		wantErr bool
	}{
		{"copy on old monitor", "v52.0", types.MemoryRestoreCopy, false, "", false},
		{"v53 auto prepays memory", "v53.0", types.MemoryRestoreAuto, false, "", false},
		{"v54 auto shares pages", "v54.0-dev", types.MemoryRestoreAuto, false, memoryModeCopyOnWrite, false},
		{"lazy on v53", "v53.0", types.MemoryRestoreOnDemand, false, memoryModeOnDemand, false},
		{"mmap on v53", "v53.0", types.MemoryRestoreMmap, false, "", true},
		{"mmap on v54", "v54.0-dev", types.MemoryRestoreMmap, false, memoryModeCopyOnWrite, false},
		{"lazy on unknown monitor", "unknown", types.MemoryRestoreOnDemand, false, "", true},
		{"auto on unknown monitor", "unknown", types.MemoryRestoreAuto, false, "", false},
		{"shared auto", "v54.0", types.MemoryRestoreAuto, true, "", false},
		{"shared explicit mmap falls back", "v54.0", types.MemoryRestoreMmap, true, "", false},
		{"shared explicit lazy", "v54.0", types.MemoryRestoreOnDemand, true, "", true},
		{"invalid mode", "v54.0", "invalid", false, "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			binary := filepath.Join(directory, "monitor")
			if err := os.WriteFile(binary, []byte("#!/bin/sh\necho 'cloud-hypervisor "+test.version+"'\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(directory, "config.json")
			config := `{"memory":{"size":1073741824,"shared":false}}`
			if test.shared {
				config = `{"memory":{"size":1073741824,"shared":true}}`
			}
			if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
				t.Fatal(err)
			}
			driver := &Driver{binary: binary}
			got, err := driver.restoreMemoryMode(t.Context(), path, test.mode)
			if (err != nil) != test.wantErr || got != test.want {
				t.Fatalf("restoreMemoryMode() = %q, %v; want %q, error=%v", got, err, test.want, test.wantErr)
			}
		})
	}
}

func TestMemorySupportProbeCachesSuccessButRetriesFailureAndCancellation(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "monitor")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	driver := &Driver{binary: binary}
	if _, err := driver.supportedMemoryMode(t.Context()); err == nil {
		t.Fatal("failed monitor probe was accepted")
	}
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nprintf x >> \"$0.calls\"\necho 'cloud-hypervisor v54.0'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := driver.supportedMemoryMode(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled capability probe = %v", err)
	}
	var callers sync.WaitGroup
	for range 8 {
		callers.Add(1)
		go func() {
			defer callers.Done()
			mode, err := driver.supportedMemoryMode(t.Context())
			if err != nil || mode != memoryModeCopyOnWrite {
				t.Errorf("capability retry = %q, %v", mode, err)
			}
		}()
	}
	callers.Wait()
	data, err := os.ReadFile(binary + ".calls")
	if err != nil || string(data) != "x" {
		t.Fatalf("successful probe executed repeatedly: %q, %v", data, err)
	}
}

func TestHugepageRestorePreservesBackingByCopy(t *testing.T) {
	for _, backing := range []string{`{"size":536870912,"hugepages":true}`, `{"size":536870912,"zones":[{"hugepages":true}]}`} {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, []byte(`{"memory":`+backing+`}`), 0o600); err != nil {
			t.Fatal(err)
		}
		driver := &Driver{binary: "/not-needed-for-copy-fallback"}
		for _, mode := range []types.MemoryRestoreMode{types.MemoryRestoreAuto, types.MemoryRestoreMmap, types.MemoryRestoreCopy} {
			if got, err := driver.restoreMemoryMode(t.Context(), path, mode); err != nil || got != "" {
				t.Fatalf("%s=%q, %v", mode, got, err)
			}
		}
		if _, err := driver.restoreMemoryMode(t.Context(), path, types.MemoryRestoreOnDemand); err == nil {
			t.Fatal("hugetlb accepted demand paging")
		}
	}
}

func TestBalloonWaitSkipsSettledGuestAndHonorsCancellation(t *testing.T) {
	driver := &Driver{}
	var info vmInfo
	info.Config.Memory.Size = 512 << 20
	info.Config.Balloon = &struct {
		Size int64 `json:"size"`
	}{Size: 128 << 20}
	info.MemoryActualSize = 384 << 20
	if err := driver.waitBalloonSettled(t.Context(), vmm.Process{}, info); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	info.MemoryActualSize = 512 << 20
	if err := driver.waitBalloonSettled(ctx, vmm.Process{}, info); !errors.Is(err, context.Canceled) {
		t.Fatalf("pending reclaim cancellation=%v", err)
	}
	info.Config.Balloon = nil
	if err := driver.waitBalloonSettled(ctx, vmm.Process{}, info); err != nil {
		t.Fatalf("disabled balloon queried VMM: %v", err)
	}
}
