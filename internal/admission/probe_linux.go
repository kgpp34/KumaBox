//go:build linux

package admission

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func defaultHostProbe(dataPath string) HostProbe {
	return func(ctx context.Context) (HostPressure, error) {
		if err := ctx.Err(); err != nil {
			return HostPressure{}, err
		}
		pressure := HostPressure{ObservedAt: time.Now()}
		memTotal, memAvail, err := readMemInfo("/proc/meminfo")
		if err != nil {
			return HostPressure{}, fmt.Errorf("read host memory info: %w", err)
		}
		pressure.MemTotalBytes = memTotal
		pressure.MemAvailableBytes = memAvail

		if dataPath != "" {
			var stat unix.Statfs_t
			if err := unix.Statfs(dataPath, &stat); err != nil {
				return HostPressure{}, fmt.Errorf("statfs %s: %w", dataPath, err)
			}
			blockSize := uint64(max(int64(1), int64(stat.Bsize))) //nolint:gosec // block size is positive on Linux statfs
			pressure.DiskTotalBytes = clampInt64(stat.Blocks * blockSize)
			pressure.DiskAvailableBytes = clampInt64(stat.Bavail * blockSize)
			pressure.DiskInodesFree = stat.Ffree
		}

		if some, ok, err := readPSIAvg10("/proc/pressure/memory", "some"); err == nil && ok {
			pressure.MemoryPSISomeAvg10 = some
			pressure.MemoryPSIRead = true
		}
		if full, ok, err := readPSIAvg10("/proc/pressure/io", "full"); err == nil && ok {
			pressure.IOPSIFullAvg10 = full
			pressure.IOPSIFileAvailable = true
		}
		return pressure, nil
	}
}

func readMemInfo(path string) (totalBytes, availableBytes int64, err error) {
	file, err := os.Open(path) //nolint:gosec // fixed /proc path in production
	if err != nil {
		return 0, 0, err
	}
	defer file.Close() //nolint:errcheck // read-only procfs handle

	var haveTotal, haveAvail bool
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "MemTotal:"):
			totalBytes, err = parseMemInfoKiB(line)
			if err != nil {
				return 0, 0, err
			}
			haveTotal = true
		case strings.HasPrefix(line, "MemAvailable:"):
			availableBytes, err = parseMemInfoKiB(line)
			if err != nil {
				return 0, 0, err
			}
			haveAvail = true
		}
		if haveTotal && haveAvail {
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return 0, 0, err
	}
	if !haveTotal || !haveAvail {
		return 0, 0, errors.New("procfs meminfo missing MemTotal or MemAvailable")
	}
	return totalBytes, availableBytes, nil
}

func parseMemInfoKiB(line string) (int64, error) {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0, fmt.Errorf("malformed meminfo line %q", line)
	}
	kib, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || kib < 0 {
		return 0, fmt.Errorf("invalid meminfo value %q", line)
	}
	return kib * 1024, nil
}

func readPSIAvg10(path, kind string) (float64, bool, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // fixed /proc/pressure path in production
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.EOPNOTSUPP) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != kind {
			continue
		}
		for _, field := range fields[1:] {
			if value, ok := strings.CutPrefix(field, "avg10="); ok {
				parsed, parseErr := strconv.ParseFloat(value, 64)
				if parseErr != nil {
					return 0, false, parseErr
				}
				return parsed, true, nil
			}
		}
	}
	return 0, false, nil
}

func clampInt64(value uint64) int64 {
	const maxInt64 = 1<<63 - 1
	if value > maxInt64 {
		return maxInt64
	}
	return int64(value)
}
