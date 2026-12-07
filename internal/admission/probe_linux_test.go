//go:build linux

package admission

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseMemInfoAndPSI(t *testing.T) {
	dir := t.TempDir()
	memPath := filepath.Join(dir, "meminfo")
	memContent := "MemTotal:       16384000 kB\nMemFree:         2048000 kB\nMemAvailable:    8192000 kB\n"
	if err := os.WriteFile(memPath, []byte(memContent), 0o600); err != nil {
		t.Fatal(err)
	}
	total, avail, err := readMemInfo(memPath)
	if err != nil {
		t.Fatalf("readMemInfo() failed: %v", err)
	}
	if total != 16384000*1024 || avail != 8192000*1024 {
		t.Fatalf("meminfo = (%d, %d)", total, avail)
	}

	psiPath := filepath.Join(dir, "memory.psi")
	psiContent := "some avg10=12.34 avg60=5.00 avg300=1.20 total=100\nfull avg10=2.50 avg60=1.00 avg300=0.50 total=20\n"
	if err := os.WriteFile(psiPath, []byte(psiContent), 0o600); err != nil {
		t.Fatal(err)
	}
	some, ok, err := readPSIAvg10(psiPath, "some")
	if err != nil || !ok || some != 12.34 {
		t.Fatalf("readPSIAvg10(some) = (%v, %t, %v)", some, ok, err)
	}
	full, ok, err := readPSIAvg10(psiPath, "full")
	if err != nil || !ok || full != 2.50 {
		t.Fatalf("readPSIAvg10(full) = (%v, %t, %v)", full, ok, err)
	}
	_, ok, err = readPSIAvg10(filepath.Join(dir, "missing"), "some")
	if err != nil || ok {
		t.Fatalf("missing PSI should degrade gracefully: (%t, %v)", ok, err)
	}
}
