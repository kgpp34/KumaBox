package cloudhypervisor

import "errors"

// sanitizedVMMEnv strips all inherited daemon environment variables (such as
// API tokens or cloud credentials) before executing Cloud Hypervisor.
var sanitizedVMMEnv = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}

// Isolation configures host-side non-root privilege drop and file ownership
// boundaries for Cloud Hypervisor processes.
type Isolation struct {
	// Enabled drops the VMM child process to UID/GID with zero Linux capabilities.
	Enabled bool
	// UID is the non-root owner of sandbox-private disks, sockets, and capture staging.
	UID uint32
	// GID is the non-root group granted read-only access to shared image/snapshot artifacts.
	GID uint32
	// KVMGroup is an optional supplementary group name for /dev/kvm (default "kvm").
	KVMGroup string
}

// Validate rejects unsafe or incomplete isolation policy before constructing a driver.
func (i Isolation) Validate() error {
	if !i.Enabled {
		return nil
	}
	if i.UID == 0 || i.GID == 0 {
		return errors.New("unprivileged VMM isolation requires non-zero UID and GID")
	}
	return nil
}
