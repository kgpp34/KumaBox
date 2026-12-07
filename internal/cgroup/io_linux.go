//go:build linux

package cgroup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/kumabox/kumabox/internal/errdefs"
	"github.com/kumabox/kumabox/internal/types"
)

const defaultSysfsRoot = "/sys"

// resolveBlockDevice maps an explicit "<major>:<minor>" or a host directory to
// the whole-disk block device expected by cgroup v2 io.max. Partitions resolve
// to their parent disk via sysfs because kernels reject partition numbers in io.max.
func resolveBlockDevice(sysfsRoot, dataPath, explicit string) (string, bool, error) {
	if explicit != "" {
		if err := types.ValidateIODevice(explicit); err != nil {
			return "", false, err
		}
		return explicit, true, nil
	}
	if dataPath == "" {
		return "", false, nil
	}
	var stat unix.Stat_t
	if err := unix.Stat(dataPath, &stat); err != nil {
		return "", false, fmt.Errorf("stat IO data path %s: %w", dataPath, err)
	}
	major := unix.Major(stat.Dev)
	minor := unix.Minor(stat.Dev)
	if major == 0 {
		// Virtual filesystems such as tmpfs/overlayfs have major 0 and no block device.
		return "", false, nil
	}
	return resolveSysfsWholeDisk(sysfsRoot, fmt.Sprintf("%d:%d", major, minor))
}

func resolveSysfsWholeDisk(sysfsRoot, devID string) (string, bool, error) {
	blockDir := filepath.Join(sysfsRoot, "dev", "block", devID)
	resolved, err := filepath.EvalSymlinks(blockDir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("resolve sysfs block device %s: %w", devID, err)
	}
	if _, err := os.Stat(filepath.Join(resolved, "partition")); err == nil {
		parentRaw, err := os.ReadFile(filepath.Join(filepath.Dir(resolved), "dev")) //nolint:gosec // sysfs path under validated root
		if err != nil {
			return "", false, fmt.Errorf("read parent block device for %s: %w", devID, err)
		}
		parent := strings.TrimSpace(string(parentRaw))
		if err := types.ValidateIODevice(parent); err != nil {
			return "", false, fmt.Errorf("invalid parent block device %q for %s: %w", parent, devID, err)
		}
		return parent, true, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", false, err
	}
	return devID, true, nil
}

// formatIOMax renders one cgroup v2 io.max control line for a resolved policy.
func formatIOMax(device string, policy types.IOPolicy) string {
	return fmt.Sprintf("%s rbps=%s wbps=%s riops=%s wiops=%s",
		device,
		formatIOLimitValue(policy.ReadBPS),
		formatIOLimitValue(policy.WriteBPS),
		formatIOLimitValue(policy.ReadIOPS),
		formatIOLimitValue(policy.WriteIOPS),
	)
}

func formatIOLimitValue(value int64) string {
	if value <= 0 {
		return "max"
	}
	return strconv.FormatInt(value, 10)
}

// writeIOLimits applies or clears cgroup v2 io.max for one sandbox scope.
// During restore provisioning, limits stay unlimited so snapshot loading is not
// throttled before ApplyLimits tightens them ahead of vm.resume.
func writeIOLimits(directory string, policy types.IOPolicy, options Options, activeIO, restoring bool) error {
	resolved, err := policy.Resolve(options.DefaultIO)
	if err != nil {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
	}
	explicitRequired := policy.HasLimits()
	if !resolved.HasLimits() && !restoring {
		// Clear stale limits on reused scopes when the io.max file exists and a
		// device is known; missing controller or virtual FS is harmless here.
		return resetIOLimitsIfPresent(directory, options)
	}
	if !activeIO {
		if explicitRequired {
			return errdefs.New(errdefs.ClassInvalid, errdefs.CodeHostIncompatible, errors.New("cgroup v2 io controller is unavailable for requested IO limits"))
		}
		return nil
	}
	ioPath := filepath.Join(directory, "io.max")
	if _, err := os.Stat(ioPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if explicitRequired {
				return errdefs.New(errdefs.ClassInvalid, errdefs.CodeHostIncompatible, errors.New("cgroup scope does not expose io.max"))
			}
			return nil
		}
		return err
	}
	device, found, err := resolveBlockDevice(defaultSysfsRoot, options.IODataPath, options.IODevice)
	if err != nil {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeHostIncompatible, err)
	}
	if !found {
		if explicitRequired {
			return errdefs.New(errdefs.ClassInvalid, errdefs.CodeHostIncompatible, errors.New("cannot resolve backing block device for requested IO limits; configure vmm.io_device"))
		}
		return nil
	}
	if restoring {
		return writeControl(directory, "io.max", formatIOMax(device, types.IOPolicy{}))
	}
	return writeControl(directory, "io.max", formatIOMax(device, resolved))
}

func resetIOLimitsIfPresent(directory string, options Options) error {
	if _, err := os.Stat(filepath.Join(directory, "io.max")); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	device, found, err := resolveBlockDevice(defaultSysfsRoot, options.IODataPath, options.IODevice)
	if err != nil || !found {
		return nil
	}
	return writeControl(directory, "io.max", formatIOMax(device, types.IOPolicy{}))
}
