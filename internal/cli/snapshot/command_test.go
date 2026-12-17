package snapshot

import (
	"strings"
	"testing"

	"github.com/kumabox/kumabox/internal/config"
)

func TestIncrementalExcludesFilesystemOnly(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"save", "hibernate"} {
		cmd := newSaveCommand(config.Default)
		if command == "hibernate" {
			cmd = NewHibernateCommand(config.Default)
		}
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs([]string{"box", "--incremental", "--filesystem-only"})
		if err := cmd.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "incremental") || !strings.Contains(err.Error(), "filesystem-only") {
			t.Errorf("%s accepted incompatible capture flags: %v", command, err)
		}
	}
}
