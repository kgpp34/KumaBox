package sandbox

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kumabox/kumabox/internal/config"
	"github.com/kumabox/kumabox/internal/errdefs"
	"github.com/kumabox/kumabox/internal/types"
)

func TestCloneRequiresNameBeforeOpeningService(t *testing.T) {
	command := NewCloneCommand(func() config.Config {
		t.Fatal("clone opened service without a target name")
		return config.Config{}
	})
	command.SetArgs([]string{"checkpoint"})
	command.SilenceUsage = true
	command.SilenceErrors = true
	err := command.ExecuteContext(t.Context())
	if err == nil || !strings.Contains(err.Error(), "--name") {
		t.Fatalf("clone error = %v", err)
	}
	if code, ok := errdefs.CodeOf(err); !ok || code != errdefs.CodeInvalidArgument {
		t.Fatalf("clone error code = %q, %v", code, ok)
	}
}

func TestCloneValidatesNewDataDiskBeforeOpeningService(t *testing.T) {
	command := NewCloneCommand(func() config.Config {
		t.Fatal("invalid clone data disk opened service")
		return config.Config{}
	})
	command.SetArgs([]string{"checkpoint", "--name", "copy", "--data-disk", "size=16MiB,directio=maybe"})
	command.SilenceUsage, command.SilenceErrors = true, true
	if err := command.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "--data-disk") {
		t.Fatalf("clone data disk error = %v", err)
	}
}

func TestCloneRejectsInvalidRestoreModeBeforeOpeningService(t *testing.T) {
	command := NewCloneCommand(func() config.Config {
		t.Fatal("invalid memory mode opened service")
		return config.Config{}
	})
	command.SetArgs([]string{"checkpoint", "--name", "copy", "--restore-mode", "invalid"})
	command.SilenceUsage, command.SilenceErrors = true, true
	if err := command.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "--restore-mode") {
		t.Fatalf("clone memory mode error = %v", err)
	}
}

func TestCloneBatchRejectsInvalidFlagsBeforeOpening(t *testing.T) {
	for _, args := range [][]string{
		{"--count", "65"}, {"--count", "0"}, {"--count", "2", "--parallelism", "17"}, {"--parallelism", "1"}, {"--count", "2", "--name", strings.Repeat("x", 62)},
	} {
		c := NewCloneCommand(func() config.Config { t.Fatal("opened client"); return config.Config{} })
		c.SetArgs(append([]string{"golden", "--name", "job"}, args...))
		c.SilenceErrors = true
		c.SilenceUsage = true
		if err := c.ExecuteContext(t.Context()); err == nil {
			t.Fatal(args)
		}
	}
}

func TestCloneBatchReportsPartialSuccess(t *testing.T) {
	rows := []types.CloneResult{{Name: "job-1", ID: "one"}, {Name: "job-2", Error: "name conflict"}}
	var out strings.Builder
	if err := writeCloneBatch(&out, rows, true); err == nil {
		t.Fatal("partial failure should return nonzero")
	}
	var got []types.CloneResult
	if err := json.Unmarshal([]byte(out.String()), &got); err != nil || len(got) != 2 || got[0] != rows[0] || got[1] != rows[1] {
		t.Fatalf("output=%s err=%v", out.String(), err)
	}
}
