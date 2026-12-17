package cloudhypervisor

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kumabox/kumabox/internal/storage"
	"github.com/kumabox/kumabox/internal/vmm"
)

func writeDeltaFixture(t *testing.T, dir string, entries []memoryRange, body string) {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("CH_DELTA")
	for _, v := range []any{uint64(len(entries)), entries} {
		if err := binary.Write(&buf, binary.LittleEndian, v); err != nil {
			t.Fatal(err)
		}
	}
	buf.WriteString(body)
	state := `{"snapshots":{"memory-manager":{"snapshot_data":{"state":"{\"snapshot_mode\":\"Delta\",\"memory_ranges\":{\"data\":[{\"gpa\":0,\"length\":4},{\"gpa\":100,\"length\":4}]},\"extra\":42}"}}},"device":18446744073709551615}`
	for name, data := range map[string][]byte{"memory-ranges-delta": buf.Bytes(), "state.json": []byte(state)} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestIncrementalBaseSurvivesSourceRemoval(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	paths, err := vmm.NewPaths(storage.Roots{Data: filepath.Join(root, "data"), Run: filepath.Join(root, "run"), Log: filepath.Join(root, "log")})
	if err != nil {
		t.Fatal(err)
	}
	d := Driver{paths: paths}
	p := vmm.Process{SandboxID: "123e4567-e89b-42d3-a456-426614174000", Generation: 2}
	src := filepath.Join(root, "memory-ranges")
	if err := os.WriteFile(src, []byte("abcdefgh"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.retainBase(p, root); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	base, err := d.incrementalBase(p)
	if err != nil {
		t.Fatal(err)
	}
	p.Generation++
	if _, err := d.incrementalBase(p); err == nil {
		t.Fatal("stale generation accepted")
	}
	dir := t.TempDir()
	writeDeltaFixture(t, dir, []memoryRange{{1, 2}, {102, 2}}, "XY12")
	if err := materializeDelta(t.Context(), base, dir); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(base); err != nil || string(data) != "abcdefgh" {
		t.Fatalf("base changed: %q %v", data, err)
	}
	if err := paths.Clear(p.SandboxID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(base); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("base not released: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "memory-ranges"))
	if err != nil || string(data) != "aXYdef12" {
		t.Fatalf("merged data %q, %v", data, err)
	}
	state, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil || !json.Valid(state) || !bytes.Contains(state, []byte("Full")) || !bytes.Contains(state, []byte("18446744073709551615")) || bytes.Contains(state, []byte("Delta")) {
		t.Fatalf("unexpected state %s: %v", state, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "memory-ranges-delta")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("delta left in published tree")
	}
}

func TestMaterializeDeltaValidation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		entries []memoryRange
		payload string
		valid   bool
	}{
		{"unchanged", nil, "", true},
		{"gap", []memoryRange{{5, 1}}, "x", false},
		{"crossing", []memoryRange{{3, 2}}, "ab", false},
		{"overflow", []memoryRange{{1, ^uint64(0)}}, "x", false},
		{"zero", []memoryRange{{0, 0}}, "", false},
		{"truncated", []memoryRange{{0, 3}}, "xy", false},
		{"overlap", []memoryRange{{0, 3}, {2, 2}}, "12345", false},
		{"trailing", nil, "x", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			base := filepath.Join(dir, "base")
			if err := os.WriteFile(base, []byte("abcdefgh"), 0o600); err != nil {
				t.Fatal(err)
			}
			writeDeltaFixture(t, dir, tc.entries, tc.payload)
			if err := materializeDelta(t.Context(), base, dir); (err == nil) != tc.valid {
				t.Fatalf("materializeDelta: %v", err)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := materializeDelta(ctx, "", ""); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, _, err := fullMemoryState([]byte(strings.Repeat("{}", 2))); err == nil {
		t.Fatal("invalid state accepted")
	}
}
