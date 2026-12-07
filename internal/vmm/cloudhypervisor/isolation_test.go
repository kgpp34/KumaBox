package cloudhypervisor

import (
	"os/exec"
	"slices"
	"testing"
)

func TestIsolationValidation(t *testing.T) {
	if err := (Isolation{}).Validate(); err != nil {
		t.Fatalf("disabled isolation failed validation: %v", err)
	}
	if err := (Isolation{Enabled: true, UID: 0, GID: 1000}).Validate(); err == nil {
		t.Fatal("accepted zero UID for unprivileged isolation")
	}
	if err := (Isolation{Enabled: true, UID: 1000, GID: 0}).Validate(); err == nil {
		t.Fatal("accepted zero GID for unprivileged isolation")
	}
	if err := (Isolation{Enabled: true, UID: 1000, GID: 1000}).Validate(); err != nil {
		t.Fatalf("valid unprivileged isolation rejected: %v", err)
	}
}

func TestApplyProcessIsolationSanitizesEnvironment(t *testing.T) {
	cmd := exec.Command("cloud-hypervisor")
	cmd.Env = []string{"SECRET_TOKEN=should-not-leak", "PATH=/custom"}
	if err := applyProcessIsolation(cmd, Isolation{}); err != nil {
		t.Fatalf("applyProcessIsolation() failed: %v", err)
	}
	if !slices.Equal(cmd.Env, sanitizedVMMEnv) {
		t.Fatalf("cmd.Env = %v, want %v", cmd.Env, sanitizedVMMEnv)
	}
}
