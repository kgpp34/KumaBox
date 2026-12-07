//go:build !linux

package admission

import (
	"context"
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

func defaultHostProbe(dataPath string) HostProbe {
	return func(ctx context.Context) (HostPressure, error) {
		if err := ctx.Err(); err != nil {
			return HostPressure{}, err
		}
		pressure := HostPressure{ObservedAt: time.Now()}
		if dataPath != "" {
			var stat unix.Statfs_t
			if err := unix.Statfs(dataPath, &stat); err != nil {
				return HostPressure{}, fmt.Errorf("statfs %s: %w", dataPath, err)
			}
			blockSize := uint64(max(int64(1), int64(stat.Bsize))) //nolint:gosec // filesystem block size is positive
			pressure.DiskTotalBytes = clampInt64(stat.Blocks * blockSize)
			pressure.DiskAvailableBytes = clampInt64(stat.Bavail * blockSize)
			pressure.DiskInodesFree = stat.Ffree
		}
		return pressure, nil
	}
}

func clampInt64(value uint64) int64 {
	const maxInt64 = 1<<63 - 1
	if value > maxInt64 {
		return maxInt64
	}
	return int64(value)
}
