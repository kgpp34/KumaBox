//go:build linux

package cgroup

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/kumabox/kumabox/internal/types"
)

func TestResolveSysfsWholeDiskMapsPartitionToParent(t *testing.T) {
	sysfs := t.TempDir()
	parentDir := filepath.Join(sysfs, "devices", "pci", "nvme0n1")
	partDir := filepath.Join(parentDir, "nvme0n1p1")
	if err := os.MkdirAll(partDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parentDir, "dev"), []byte("259:0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(partDir, "partition"), []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	devBlock := filepath.Join(sysfs, "dev", "block")
	if err := os.MkdirAll(devBlock, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(partDir, filepath.Join(devBlock, "259:1")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(parentDir, filepath.Join(devBlock, "259:0")); err != nil {
		t.Fatal(err)
	}

	got, found, err := resolveSysfsWholeDisk(sysfs, "259:1")
	if err != nil || !found || got != "259:0" {
		t.Fatalf("partition resolve = (%q, %t, %v), want (259:0, true, nil)", got, found, err)
	}
	got, found, err = resolveSysfsWholeDisk(sysfs, "259:0")
	if err != nil || !found || got != "259:0" {
		t.Fatalf("whole disk resolve = (%q, %t, %v), want (259:0, true, nil)", got, found, err)
	}
	got, found, err = resolveSysfsWholeDisk(sysfs, "8:99")
	if err != nil || found || got != "" {
		t.Fatalf("missing device resolve = (%q, %t, %v), want ('', false, nil)", got, found, err)
	}
}

func TestWriteIOLimitsDefersDuringRestoreAndTightensOnApply(t *testing.T) {
	scope := t.TempDir()
	ioFile := filepath.Join(scope, "io.max")
	if err := os.WriteFile(ioFile, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := Options{
		IODevice:  "259:0",
		DefaultIO: types.IOPolicy{ReadBPS: 100 << 20, WriteIOPS: 2000},
	}
	override := types.IOPolicy{WriteBPS: 50 << 20, WriteIOPS: -1}

	if err := writeIOLimits(scope, override, opts, true, true); err != nil {
		t.Fatalf("restoring writeIOLimits() failed: %v", err)
	}
	got, err := os.ReadFile(ioFile)
	if err != nil || string(got) != "259:0 rbps=max wbps=max riops=max wiops=max" {
		t.Fatalf("restore io.max = %q, %v", got, err)
	}

	if err := writeIOLimits(scope, override, opts, true, false); err != nil {
		t.Fatalf("runtime writeIOLimits() failed: %v", err)
	}
	got, err = os.ReadFile(ioFile)
	want := "259:0 rbps=104857600 wbps=52428800 riops=max wiops=max"
	if err != nil || string(got) != want {
		t.Fatalf("runtime io.max = %q, want %q (%v)", got, want, err)
	}

	// Explicit limits fail closed when io controller is unavailable.
	if err := writeIOLimits(scope, override, opts, false, false); err == nil {
		t.Fatal("expected error when explicit IO limits lack io controller")
	}
	// Host defaults degrade gracefully when io controller is unavailable.
	if err := writeIOLimits(scope, types.IOPolicy{}, opts, false, false); err != nil {
		t.Fatalf("default IO limits should degrade when controller absent: %v", err)
	}
}
