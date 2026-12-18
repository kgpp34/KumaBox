package core

import (
	"fmt"

	"github.com/kumabox/kumabox/internal/cgroup"
	"github.com/kumabox/kumabox/internal/config"
	"github.com/kumabox/kumabox/internal/vmm"
	"github.com/kumabox/kumabox/internal/vmm/cloudhypervisor"
)

// openVMMRegistry assembles every backend enabled by this binary and freezes
// the routing table before a sandbox workflow can use it. Adding another VMM
// consists of constructing its adapter here and passing it to NewRegistry.
func openVMMRegistry(configuration config.Config) (*vmm.Registry, error) {
	paths, err := vmm.NewPaths(configuration.Paths)
	if err != nil {
		return nil, fmt.Errorf("initialize VMM paths: %w", err)
	}
	scopes, err := cgroup.NewWithOptions(configuration.VMM.CgroupParent, cgroup.Options{
		CPUFence:       configuration.VMM.CgroupCPUs,
		MemoryOverhead: configuration.VMM.MemoryOverhead,
		MaxPIDs:        configuration.VMM.MaxPIDs,
		IODevice:       configuration.VMM.IODevice,
		IODataPath:     configuration.Paths.Data,
		DefaultIO:      configuration.VMM.DefaultIOPolicy(),
	})
	if err != nil {
		return nil, fmt.Errorf("initialize VMM cgroups: %w", err)
	}
	cloudHypervisor, err := cloudhypervisor.New(paths, scopes, cloudhypervisor.Options{
		Binary:         configuration.VMM.CloudHypervisor.Binary,
		StartupTimeout: configuration.VMM.CloudHypervisor.StartupTimeout,
		StopGrace:      configuration.VMM.CloudHypervisor.StopGrace,
		AbortGrace:     configuration.VMM.CloudHypervisor.AbortGrace,
		NoWatchdog:     configuration.VMM.CloudHypervisor.NoWatchdog,
		SnapshotDelta:  configuration.VMM.CloudHypervisor.SnapshotDelta,
		DiskQueueSize:  configuration.VMM.CloudHypervisor.DiskQueueSize,
		Isolation: cloudhypervisor.Isolation{
			Enabled:  configuration.VMM.Isolation.Enabled(),
			UID:      configuration.VMM.Isolation.UID,
			GID:      configuration.VMM.Isolation.GID,
			KVMGroup: configuration.VMM.Isolation.KVMGroup,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("initialize VMM cloud-hypervisor: %w", err)
	}
	registry, err := vmm.NewRegistry(cloudHypervisor)
	if err != nil {
		return nil, fmt.Errorf("initialize VMM registry: %w", err)
	}
	return registry, nil
}
