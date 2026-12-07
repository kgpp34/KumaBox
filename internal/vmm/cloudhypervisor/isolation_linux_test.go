//go:build linux

package cloudhypervisor

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestApplyProcessIsolationSetsNonRootCredentialAndDropsAmbientCaps(t *testing.T) {
	cmd := exec.Command("cloud-hypervisor")
	iso := Isolation{Enabled: true, UID: 1001, GID: 1002}
	if err := applyProcessIsolation(cmd, iso); err != nil {
		t.Fatalf("applyProcessIsolation() failed: %v", err)
	}
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Credential == nil {
		t.Fatal("expected SysProcAttr.Credential to be configured")
	}
	if cmd.SysProcAttr.Credential.Uid != 1001 || cmd.SysProcAttr.Credential.Gid != 1002 {
		t.Fatalf("credential = %+v, want uid=1001 gid=1002", cmd.SysProcAttr.Credential)
	}
	if len(cmd.SysProcAttr.AmbientCaps) != 0 {
		t.Fatalf("AmbientCaps = %v, want empty", cmd.SysProcAttr.AmbientCaps)
	}
}

func TestCheckPathAccessEnforcesDACBits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "disk.raw")
	if err := os.WriteFile(path, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	uid := uint32(os.Getuid()) //nolint:gosec // POSIX UID fits uint32
	gid := uint32(os.Getgid()) //nolint:gosec // POSIX GID fits uint32
	if err := checkPathAccess(path, uid, gid, nil, true); err != nil {
		t.Fatalf("owner should have rw access: %v", err)
	}
	if err := checkPathAccess(path, uid+1, gid+1, nil, false); err == nil {
		t.Fatal("unrelated non-owner unexpectedly granted read access to 0600 file")
	}
	if err := os.Chmod(path, 0o440); err != nil {
		t.Fatal(err)
	}
	if err := checkPathAccess(path, uid+1, gid, nil, false); err != nil {
		t.Fatalf("group member should have read access to 0440 file: %v", err)
	}
	if err := checkPathAccess(path, uid+1, gid, nil, true); err == nil {
		t.Fatal("group member unexpectedly granted write access to 0440 file")
	}
}
