//go:build linux

package cloudhypervisor

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"

	"github.com/kumabox/kumabox/internal/errdefs"
	"github.com/kumabox/kumabox/internal/vmm"
)

func (i Isolation) kvmGroupName() string {
	if i.KVMGroup == "" {
		return "kvm"
	}
	return i.KVMGroup
}

func (i Isolation) resolveSupplementaryGroups() ([]uint32, error) {
	if !i.Enabled {
		return nil, nil
	}
	var groups []uint32
	groupName := i.kvmGroupName()
	if grp, err := user.LookupGroup(groupName); err == nil {
		if gid, parseErr := strconv.ParseUint(grp.Gid, 10, 32); parseErr == nil {
			gid32 := uint32(gid)
			if gid32 != i.GID {
				groups = append(groups, gid32)
			}
		}
	}
	return groups, nil
}

func (i Isolation) preflight() error {
	if err := i.Validate(); err != nil {
		return err
	}
	if !i.Enabled {
		return nil
	}
	groups, err := i.resolveSupplementaryGroups()
	if err != nil {
		return err
	}
	for _, device := range []string{"/dev/kvm", "/dev/net/tun"} {
		if err := checkPathAccess(device, i.UID, i.GID, groups, true); err != nil {
			return fmt.Errorf("unprivileged VMM (uid=%d gid=%d) cannot access %s: %w", i.UID, i.GID, device, err)
		}
	}
	return nil
}

// applyProcessIsolation strips inherited environment variables and, when
// unprivileged mode is enabled, drops credentials to UID/GID with zero capabilities.
func applyProcessIsolation(command *exec.Cmd, iso Isolation) error {
	command.Env = slices.Clone(sanitizedVMMEnv)
	if !iso.Enabled {
		return nil
	}
	groups, err := iso.resolveSupplementaryGroups()
	if err != nil {
		return err
	}
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.Credential = &syscall.Credential{
		Uid:    iso.UID,
		Gid:    iso.GID,
		Groups: groups,
	}
	command.SysProcAttr.AmbientCaps = nil
	return nil
}

// prepareLaunchOwnership aligns sandbox-private runtime directories and writable
// disks to the unprivileged VMM UID/GID while keeping shared artifacts read-only.
func (d *Driver) prepareLaunchOwnership(plan vmm.LaunchPlan) error {
	if !d.isolation.Enabled {
		return nil
	}
	runDir, err := d.paths.RunDir(plan.SandboxID)
	if err != nil {
		return err
	}
	if err := ensureOwnedDir(runDir, d.isolation.UID, d.isolation.GID, 0o700); err != nil {
		return err
	}
	for _, disk := range plan.Disks {
		if disk.ReadOnly {
			if err := ensureReadableArtifact(disk.Path, d.isolation.GID); err != nil {
				return err
			}
			continue
		}
		if err := ensureOwnedFile(disk.Path, d.isolation.UID, d.isolation.GID, 0o600); err != nil {
			return err
		}
	}
	if err := ensureReadableArtifact(plan.Kernel, d.isolation.GID); err != nil {
		return err
	}
	return ensureReadableArtifact(plan.Initrd, d.isolation.GID)
}

// prepareRestoreOwnership aligns the runtime socket directory and private
// snapshot/clone state so an unprivileged VMM can read state and map memory RO.
func (d *Driver) prepareRestoreOwnership(plan vmm.RestorePlan) error {
	if !d.isolation.Enabled {
		return nil
	}
	runDir, err := d.paths.RunDir(plan.SandboxID)
	if err != nil {
		return err
	}
	if err := ensureOwnedDir(runDir, d.isolation.UID, d.isolation.GID, 0o700); err != nil {
		return err
	}
	return ensureReadableTree(plan.SnapshotDir, d.isolation.GID)
}

// prepareCloneOwnership grants the unprivileged VMM ownership of private clone
// staging files and target writable disks before restore.
func (d *Driver) prepareCloneOwnership(privateDir string, plan vmm.ClonePlan) error {
	if !d.isolation.Enabled {
		return nil
	}
	if err := ensureOwnedDir(privateDir, d.isolation.UID, d.isolation.GID, 0o700); err != nil {
		return err
	}
	for _, name := range []string{"config.json", "state.json"} {
		path := filepath.Join(privateDir, name)
		if _, err := os.Lstat(path); err == nil {
			if err := ensureOwnedFile(path, d.isolation.UID, d.isolation.GID, 0o600); err != nil {
				return err
			}
		}
	}
	if err := ensureOwnedFile(plan.WritableDisk, d.isolation.UID, d.isolation.GID, 0o600); err != nil {
		return err
	}
	for _, disk := range plan.ImageDisks {
		if err := ensureReadableArtifact(disk.Path, d.isolation.GID); err != nil {
			return err
		}
	}
	for _, disk := range append(append([]vmm.Disk(nil), plan.DataDisks...), plan.NewDataDisks...) {
		if err := ensureOwnedFile(disk.Path, d.isolation.UID, d.isolation.GID, 0o600); err != nil {
			return err
		}
	}
	if err := ensureReadableArtifact(plan.Kernel, d.isolation.GID); err != nil {
		return err
	}
	return ensureReadableArtifact(plan.Initrd, d.isolation.GID)
}

// prepareCaptureDirOwnership hands the private capture staging directory to the
// unprivileged VMM so vm.snapshot can write config, state, and memory files.
func (d *Driver) prepareCaptureDirOwnership(destination string) error {
	if !d.isolation.Enabled {
		return nil
	}
	return ensureOwnedDir(destination, d.isolation.UID, d.isolation.GID, 0o700)
}

// sealCaptureDirOwnership reclaims captured files back to root:<vmmGID> read-only
// before snapshot publication so no VMM can mutate an immutable snapshot.
// Operations stay confined to destination via os.OpenRoot to block symlink escapes.
func (d *Driver) sealCaptureDirOwnership(destination string) error {
	if !d.isolation.Enabled {
		return nil
	}
	root, err := os.OpenRoot(destination)
	if err != nil {
		return fmt.Errorf("open capture root %s: %w", destination, err)
	}
	defer root.Close() //nolint:errcheck // primary error takes precedence
	var dirs []string
	err = fs.WalkDir(root.FS(), ".", func(rel string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("refuse symlink in capture directory: %s", rel)
		}
		if entry.IsDir() {
			if rel != "." {
				dirs = append(dirs, rel)
			}
			return nil
		}
		if err := chownChmodInRoot(root, rel, 0, int(d.isolation.GID), 0o440); err != nil {
			return fmt.Errorf("seal snapshot file %s: %w", rel, err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, rel := range slices.Backward(dirs) {
		if err := chownChmodInRoot(root, rel, 0, int(d.isolation.GID), 0o550); err != nil {
			return fmt.Errorf("seal snapshot dir %s: %w", rel, err)
		}
	}
	if err := os.Chown(destination, 0, int(d.isolation.GID)); err != nil {
		return fmt.Errorf("seal snapshot root ownership %s: %w", destination, err)
	}
	if err := os.Chmod(destination, 0o550); err != nil { //nolint:gosec // immutable snapshot directory requires owner/group read and traversal
		return fmt.Errorf("seal snapshot root mode %s: %w", destination, err)
	}
	return nil
}

// checkHotplugPathAccess verifies an unprivileged VMM can open an external
// disk, virtio-fs socket, or VFIO device before sending the hotplug API call.
func (d *Driver) checkHotplugPathAccess(path string, needWrite bool) error {
	if !d.isolation.Enabled {
		return nil
	}
	groups, err := d.isolation.resolveSupplementaryGroups()
	if err != nil {
		return err
	}
	if err := checkPathAccess(path, d.isolation.UID, d.isolation.GID, groups, needWrite); err != nil {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeHostIncompatible,
			fmt.Errorf("unprivileged VMM (uid=%d gid=%d) cannot access %s: %w", d.isolation.UID, d.isolation.GID, path, err))
	}
	return nil
}

func (d *Driver) checkVFIOAccess(sysfsDevicePath string) error {
	if !d.isolation.Enabled {
		return nil
	}
	if err := d.checkHotplugPathAccess("/dev/vfio/vfio", true); err != nil {
		return fmt.Errorf("VFIO passthrough in unprivileged mode requires vfio device group permissions or vmm.isolation.mode=off: %w", err)
	}
	groupLink, err := os.Readlink(filepath.Join(sysfsDevicePath, "iommu_group"))
	if err != nil {
		return nil
	}
	groupDev := filepath.Join("/dev/vfio", filepath.Base(groupLink))
	return d.checkHotplugPathAccess(groupDev, true)
}

func ensureOwnedDir(path string, uid, gid uint32, mode os.FileMode) error {
	if err := os.Chown(path, int(uid), int(gid)); err != nil {
		return fmt.Errorf("chown directory %s: %w", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		return fmt.Errorf("chmod directory %s: %w", path, err)
	}
	return ensureParentTraversable(filepath.Dir(path), gid)
}

func ensureOwnedFile(path string, uid, gid uint32, mode os.FileMode) error {
	if err := os.Chown(path, int(uid), int(gid)); err != nil {
		return fmt.Errorf("chown file %s: %w", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		return fmt.Errorf("chmod file %s: %w", path, err)
	}
	return ensureParentTraversable(filepath.Dir(path), gid)
}

func ensureReadableArtifact(path string, gid uint32) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0o004 != 0 {
		return ensureParentTraversable(filepath.Dir(path), gid)
	}
	if err := os.Chown(path, 0, int(gid)); err != nil {
		return fmt.Errorf("grant group read ownership on %s: %w", path, err)
	}
	if err := os.Chmod(path, info.Mode().Perm()|0o040); err != nil {
		return fmt.Errorf("grant group read mode on %s: %w", path, err)
	}
	return ensureParentTraversable(filepath.Dir(path), gid)
}

func ensureReadableTree(treeRoot string, gid uint32) error {
	if err := ensureParentTraversable(filepath.Dir(treeRoot), gid); err != nil {
		return err
	}
	rootInfo, err := os.Stat(treeRoot)
	if err != nil {
		return err
	}
	if rootInfo.Mode().Perm()&0o005 != 0o005 {
		if err := os.Chown(treeRoot, 0, int(gid)); err != nil {
			return err
		}
		if err := os.Chmod(treeRoot, rootInfo.Mode().Perm()|0o050); err != nil {
			return err
		}
	}
	root, err := os.OpenRoot(treeRoot)
	if err != nil {
		return err
	}
	defer root.Close() //nolint:errcheck // primary error takes precedence
	return fs.WalkDir(root.FS(), ".", func(rel string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || rel == "." {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("refuse symlink in snapshot tree: %s", rel)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if info.Mode().Perm()&0o005 == 0o005 {
				return nil
			}
			return chownChmodInRoot(root, rel, 0, int(gid), info.Mode().Perm()|0o050)
		}
		if info.Mode().Perm()&0o004 != 0 {
			return nil
		}
		return chownChmodInRoot(root, rel, 0, int(gid), info.Mode().Perm()|0o040)
	})
}

func chownChmodInRoot(root *os.Root, rel string, uid, gid int, mode os.FileMode) error {
	file, err := root.Open(rel)
	if err != nil {
		return err
	}
	err = errors.Join(file.Chown(uid, gid), file.Chmod(mode))
	return errors.Join(err, file.Close())
}

func ensureParentTraversable(dir string, gid uint32) error {
	info, err := os.Stat(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	perm := info.Mode().Perm()
	if perm&0o001 != 0 {
		return nil
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Gid == gid && perm&0o010 != 0 {
		return nil
	}
	if err := os.Chown(dir, 0, int(gid)); err != nil {
		return fmt.Errorf("grant traversal group on %s: %w", dir, err)
	}
	return os.Chmod(dir, perm|0o010)
}

// checkPathAccess evaluates standard POSIX DAC permission bits for (uid, gid, groups).
func checkPathAccess(path string, uid, gid uint32, groups []uint32, needWrite bool) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	perm := info.Mode().Perm()
	var readBit, writeBit os.FileMode
	switch {
	case st.Uid == uid:
		readBit, writeBit = 0o400, 0o200
	case st.Gid == gid || slices.Contains(groups, st.Gid):
		readBit, writeBit = 0o040, 0o020
	default:
		readBit, writeBit = 0o004, 0o002
	}
	if perm&readBit == 0 {
		return fmt.Errorf("missing read permission (mode %04o owner %d:%d)", perm, st.Uid, st.Gid)
	}
	if needWrite && perm&writeBit == 0 {
		return fmt.Errorf("missing write permission (mode %04o owner %d:%d)", perm, st.Uid, st.Gid)
	}
	return nil
}
