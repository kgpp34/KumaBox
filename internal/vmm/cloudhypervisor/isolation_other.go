//go:build !linux

package cloudhypervisor

import (
	"os/exec"
	"slices"

	"github.com/kumabox/kumabox/internal/vmm"
)

func (i Isolation) preflight() error {
	return i.Validate()
}

func applyProcessIsolation(command *exec.Cmd, _ Isolation) error {
	command.Env = slices.Clone(sanitizedVMMEnv)
	return nil
}

func (*Driver) prepareLaunchOwnership(vmm.LaunchPlan) error       { return nil }
func (*Driver) prepareRestoreOwnership(vmm.RestorePlan) error     { return nil }
func (*Driver) prepareCloneOwnership(string, vmm.ClonePlan) error { return nil }
func (*Driver) prepareCaptureDirOwnership(string) error           { return nil }
func (*Driver) sealCaptureDirOwnership(string) error              { return nil }
func (*Driver) checkHotplugPathAccess(string, bool) error         { return nil }
func (*Driver) checkVFIOAccess(string) error                      { return nil }
