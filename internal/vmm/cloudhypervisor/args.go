package cloudhypervisor

import (
	"fmt"
	"runtime"
	"strings"

	"github.com/kumabox/kumabox/internal/types"
	"github.com/kumabox/kumabox/internal/vmm"
)

const defaultDiskQueueSize = 512

type argsOptions struct {
	queueCPUs     []int
	noWatchdog    bool
	diskQueueSize int
}

// buildArgs renders one direct-boot Cloud Hypervisor command with default options.
func buildArgs(plan vmm.LaunchPlan, apiSocket, vsock string) []string {
	return buildArgsWithOptions(plan, apiSocket, vsock, argsOptions{diskQueueSize: defaultDiskQueueSize})
}

// buildArgsWithOptions renders one direct-boot Cloud Hypervisor command. Disk
// attachment order remains base-to-top, COW, then data disks; only the
// initramfs cmdline reverses immutable layers. Read-only EROFS layers use a
// single virtio queue to avoid spawning redundant worker threads per layer.
func buildArgsWithOptions(plan vmm.LaunchPlan, apiSocket, vsock string, opts argsOptions) []string {
	queueSize := opts.diskQueueSize
	if queueSize <= 0 {
		queueSize = defaultDiskQueueSize
	}
	maximumCPUs := max(runtime.NumCPU(), int(plan.CPUs))
	memory := fmt.Sprintf("size=%d", plan.Memory)
	if plan.SharedMemory {
		memory += ",shared=on"
	}
	if plan.HugePages {
		memory += ",hugepages=on"
	}
	if plan.Mergeable {
		memory += ",mergeable=on"
	}
	args := []string{
		"--api-socket", apiSocket,
		"--cpus", fmt.Sprintf("boot=%d,max=%d", plan.CPUs, maximumCPUs),
		"--memory", memory,
		"--disk",
	}
	for _, disk := range plan.Disks {
		numQueues := plan.CPUs
		if disk.ReadOnly {
			numQueues = 1
		}
		parts := []string{
			"path=" + disk.Path,
			"image_type=raw",
			fmt.Sprintf("num_queues=%d", numQueues),
			fmt.Sprintf("queue_size=%d", queueSize),
			"serial=" + disk.Serial,
		}
		if disk.ReadOnly {
			parts = append(parts, "readonly=on")
		} else {
			if disk.DirectIO == nil || *disk.DirectIO {
				parts = append(parts, "direct=on")
			}
			parts = append(parts, "sparse=on")
			if pins := queueArgument(int(numQueues), opts.queueCPUs); pins != "" {
				parts = append(parts, pins)
			}
		}
		args = append(args, strings.Join(parts, ","))
	}
	if len(plan.Network.Interfaces) > 0 {
		args = append(args, "--net")
		for _, networkInterface := range plan.Network.Interfaces {
			args = append(args, strings.Join([]string{
				"tap=" + networkInterface.TAP,
				"mac=" + networkInterface.MAC,
				fmt.Sprintf("num_queues=%d", networkInterface.Queues),
				fmt.Sprintf("queue_size=%d", networkInterface.QueueSize),
				"offload_tso=on",
				"offload_ufo=on",
				"offload_csum=on",
			}, ","))
		}
	}
	args = append(args,
		"--kernel", plan.Kernel,
		"--initramfs", plan.Initrd,
		"--cmdline", plan.Cmdline,
		"--rng", "src=/dev/urandom",
	)
	if !opts.noWatchdog {
		args = append(args, "--watchdog")
	}
	if !plan.NoBalloon {
		args = append(args, "--balloon", fmt.Sprintf("size=%d,deflate_on_oom=on,free_page_reporting=on", types.DefaultBalloonSize(plan.Memory)))
	}
	args = append(args,
		"--vsock", fmt.Sprintf("cid=%d,socket=%s", vmm.VsockGuestCID, vsock),
		"--seccomp", "true",
		"--serial", "off",
		"--console", "pty",
	)
	return args
}
