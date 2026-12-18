package cli

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kumabox/kumabox/internal/config"
	"github.com/kumabox/kumabox/internal/storage"
	"github.com/kumabox/kumabox/internal/types"
)

func TestPoolsRPC(t *testing.T) {
	base := shortTempDir(t)
	cfg := config.Default()
	cfg.Paths = storage.Roots{Data: filepath.Join(base, "data"), Run: filepath.Join(base, "run"), Log: filepath.Join(base, "log")}
	startTestNode(t, cfg)
	args := []string{"--run-dir", cfg.Paths.Run, "pools"}
	var out bytes.Buffer
	if err := Execute(t.Context(), append(args, "--json"), &out, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	var rows []types.PoolStats
	if err := json.Unmarshal(out.Bytes(), &rows); err != nil || len(rows) < 3 || rows[0].Name != "disk" || rows[1].Name != "cgroup" {
		t.Fatalf("%v %s", err, out.String())
	}
	out.Reset()
	if err := Execute(t.Context(), args, &out, &bytes.Buffer{}); err != nil || !strings.Contains(out.String(), "tap") {
		t.Fatalf("%v %s", err, out.String())
	}
}
