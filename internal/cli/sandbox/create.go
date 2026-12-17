// Package sandbox exposes sandbox lifecycle commands through Cobra.
// It owns argument parsing and terminal presentation while core owns application
// ordering and assembles concrete adapters.
package sandbox

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/kumabox/kumabox/internal/client"
	"github.com/kumabox/kumabox/internal/config"
	"github.com/kumabox/kumabox/internal/errdefs"
	"github.com/kumabox/kumabox/internal/types"
)

// configProvider reads immutable configuration only after Cobra parses flags.
type configProvider func() config.Config

// createOptions contains the resource flags shared by create and run. Keeping
// parsing here gives both commands one validation contract and one set of
// defaults.
type createOptions struct {
	name           string
	cpus           uint32
	cpuPolicy      types.CPUPolicy
	ioPolicy       types.IOPolicy
	memory         string
	sharedMemory   bool
	hugePages      bool
	mergeable      bool
	noBalloon      bool
	storageSize    string
	cowIOMode      string
	nics           int
	networkName    string
	bridgeName     string
	bridgeStatic   bool
	networkBackend string
	netPolicyFlags networkPolicyFlags
	dataDisks      []string
}

type networkPolicyFlags struct {
	allowOut     []string
	denyOut      []string
	blockPrivate bool
	allowDNS     bool
	egressRules  []string
}

func (f *networkPolicyFlags) addFlags(command *cobra.Command) {
	command.Flags().StringArrayVar(&f.allowOut, "net-allow-out", nil, "allowed egress IPv4 CIDR (repeatable, eBPF only)")
	command.Flags().StringArrayVar(&f.denyOut, "net-deny-out", nil, "denied egress IPv4 CIDR (repeatable, eBPF only)")
	command.Flags().BoolVar(&f.blockPrivate, "net-block-private", false, "block egress to private RFC1918, link-local/metadata, CGNAT, and loopback CIDRs (eBPF only)")
	command.Flags().BoolVar(&f.allowDNS, "net-allow-dns", false, "allow UDP/TCP port 53 to configured DNS servers (eBPF only)")
	command.Flags().StringArrayVar(&f.egressRules, "net-egress-rule", nil, "egress L4 rule <allow|deny>:<cidr>[:<proto>[:<port[-port]>]] (repeatable, eBPF only)")
}

func (f networkPolicyFlags) build() (*types.NetworkPolicy, error) {
	if len(f.allowOut) == 0 && len(f.denyOut) == 0 && !f.blockPrivate && !f.allowDNS && len(f.egressRules) == 0 {
		return nil, nil
	}
	policy := &types.NetworkPolicy{
		AllowOut:     append([]string(nil), f.allowOut...),
		DenyOut:      append([]string(nil), f.denyOut...),
		BlockPrivate: f.blockPrivate,
		AllowDNS:     f.allowDNS,
	}
	for _, raw := range f.egressRules {
		rule, err := types.ParseNetworkPolicyRule(raw)
		if err != nil {
			return nil, invalidFlag("net-egress-rule", err)
		}
		policy.EgressRules = append(policy.EgressRules, rule)
	}
	if err := policy.Validate(); err != nil {
		return nil, invalidFlag("net-allow-out", err)
	}
	return policy, nil
}

// defaultCreateOptions returns the public resource defaults for a new sandbox.
func defaultCreateOptions() createOptions {
	return createOptions{
		cpus: types.DefaultSandboxCPUs, memory: "1GiB", storageSize: "10GiB", nics: 1,
	}
}

// addFlags registers the resource shape accepted by sandbox creation commands.
func (o *createOptions) addFlags(command *cobra.Command) {
	addCPUFlags(command, &o.cpuPolicy)
	addIOFlags(command, &o.ioPolicy)
	command.Flags().StringVar(&o.name, "name", o.name, "required sandbox name")
	command.Flags().Uint32Var(&o.cpus, "cpus", o.cpus, "number of virtual CPUs")
	command.Flags().StringVar(&o.memory, "memory", o.memory, "guest memory (for example 1GiB)")
	command.Flags().BoolVar(&o.sharedMemory, "shared-memory", false, "enable shared guest memory for runtime virtio-fs attachment")
	command.Flags().BoolVar(&o.hugePages, "hugepages", false, "use preallocated host hugetlb pages (snapshot memory restores by copy)")
	command.Flags().BoolVar(&o.mergeable, "mergeable", false, "opt private RAM into host KSM (excludes hugepages and shared-memory)")
	command.Flags().BoolVar(&o.noBalloon, "no-balloon", false, "omit the balloon device instead of reclaiming 25 percent of guest RAM")
	command.Flags().StringVar(&o.storageSize, "storage", o.storageSize, "logical sparse COW size (minimum 10GiB)")
	command.Flags().StringVar(&o.cowIOMode, "cow-io", "auto", "writable root disk I/O: auto, direct, or buffered")
	command.Flags().IntVar(&o.nics, "nics", o.nics, "number of network interfaces (0 disables networking)")
	command.Flags().StringVar(&o.networkName, "network", o.networkName, "network name (empty selects the provider default)")
	command.Flags().StringVar(&o.networkBackend, "network-backend", "", "host network backend: ebpf (default; --bridge selects bridge)")
	command.Flags().StringVar(&o.bridgeName, "bridge", o.bridgeName, "attach TAPs directly to this existing host bridge; guest uses DHCP (excludes --network)")
	command.Flags().BoolVar(&o.bridgeStatic, "bridge-static", false, "allocate a static address from the bridge subnet instead of using DHCP (requires --bridge)")
	o.netPolicyFlags.addFlags(command)
	command.Flags().StringArrayVar(&o.dataDisks, "data-disk", nil, "managed disk: size=20GiB[,name=db][,fstype=ext4|none][,directio=on|off|auto]; repeatable")
}

// addCPUFlags gives creation and cloning the same host-policy contract.
// Guest topology remains fixed in the captured state; these flags never resize it.
func addCPUFlags(command *cobra.Command, policy *types.CPUPolicy) {
	command.Flags().Uint32Var(&policy.Weight, "cpu-weight", 0, "CPU contention weight, 1..10000 (0: vCPU count)")
	command.Flags().Int64Var(&policy.QuotaUS, "cpu-quota-us", 0, "CPU-time budget per period (0: vCPUs times period)")
	command.Flags().Int64Var(&policy.PeriodUS, "cpu-period-us", 0, "CPU bandwidth period in microseconds (0: 100000)")
	command.Flags().Int64Var(&policy.BurstUS, "cpu-burst-us", 0, "burst credit in microseconds (0: quota; -1: disabled)")
	command.Flags().StringVar(&policy.CPUSet, "cpuset-cpus", "", "host CPU list, auto for LLC/NUMA placement, or empty to inherit")
}

// addIOFlags exposes cgroup v2 block I/O limits for sandbox creation and cloning.
func addIOFlags(command *cobra.Command, policy *types.IOPolicy) {
	command.Flags().Int64Var(&policy.ReadBPS, "io-read-bps", 0, "block read bandwidth limit in bytes/sec (0: host default; -1: unlimited)")
	command.Flags().Int64Var(&policy.WriteBPS, "io-write-bps", 0, "block write bandwidth limit in bytes/sec (0: host default; -1: unlimited)")
	command.Flags().Int64Var(&policy.ReadIOPS, "io-read-iops", 0, "block read IOPS limit (0: host default; -1: unlimited)")
	command.Flags().Int64Var(&policy.WriteIOPS, "io-write-iops", 0, "block write IOPS limit (0: host default; -1: unlimited)")
}

// request validates CLI values before any persistent service is opened.
func (o createOptions) request(imageReference string) (types.CreateSandboxRequest, error) {
	if err := types.DiskIOMode(o.cowIOMode).Validate(); err != nil {
		return types.CreateSandboxRequest{}, invalidFlag("cow-io", err)
	}
	if o.cpus == 0 || o.cpus > types.MaxSandboxCPUs {
		return types.CreateSandboxRequest{}, invalidFlag("cpus", fmt.Errorf("must be between 1 and %d", types.MaxSandboxCPUs))
	}
	memoryBytes, err := parseBytes(o.memory)
	if err != nil {
		return types.CreateSandboxRequest{}, invalidFlag("memory", err)
	}
	if memoryBytes < types.MinSandboxMemory {
		return types.CreateSandboxRequest{}, invalidFlag("memory", fmt.Errorf("must be at least %d bytes", types.MinSandboxMemory))
	}
	storageBytes, err := parseBytes(o.storageSize)
	if err != nil {
		return types.CreateSandboxRequest{}, invalidFlag("storage", err)
	}
	if storageBytes < types.MinSandboxStorage {
		return types.CreateSandboxRequest{}, invalidFlag("storage", fmt.Errorf("must be at least %d bytes", types.MinSandboxStorage))
	}
	if o.nics < 0 || o.nics > types.MaxSandboxNICs {
		return types.CreateSandboxRequest{}, invalidFlag("nics", fmt.Errorf("must be between 0 and %d", types.MaxSandboxNICs))
	}
	if o.nics == 0 && o.networkName != "" {
		return types.CreateSandboxRequest{}, invalidFlag("network", errors.New("requires at least one NIC"))
	}
	if o.nics == 0 && o.bridgeName != "" {
		return types.CreateSandboxRequest{}, invalidFlag("bridge", errors.New("requires at least one NIC"))
	}
	if o.bridgeStatic && o.bridgeName == "" {
		return types.CreateSandboxRequest{}, invalidFlag("bridge-static", errors.New("requires --bridge"))
	}
	if o.networkName != "" && o.bridgeName != "" {
		return types.CreateSandboxRequest{}, invalidFlag("bridge", errors.New("excludes --network"))
	}
	backend := types.NetworkBackend(o.networkBackend)
	if backend != "" && backend != types.NetworkBackendEBPF {
		return types.CreateSandboxRequest{}, invalidFlag("network-backend", errors.New("must be ebpf; use --bridge for bridge networking"))
	}
	if o.bridgeName != "" && backend != "" {
		return types.CreateSandboxRequest{}, invalidFlag("network-backend", errors.New("excludes --bridge"))
	}
	networkName := o.networkName
	if o.bridgeName != "" {
		backend = types.NetworkBackendBridge
		networkName = o.bridgeName
	}
	netPolicy, err := o.netPolicyFlags.build()
	if err != nil {
		return types.CreateSandboxRequest{}, err
	}
	sandboxConfig := types.SandboxConfig{
		Name: o.name, CPUs: o.cpus, Memory: memoryBytes, SharedMemory: o.sharedMemory, Storage: storageBytes,
		NICs: o.nics, NetworkName: networkName, NetworkBackend: backend, BridgeStatic: o.bridgeStatic,
		NetworkPolicy: netPolicy,
		CPUPolicy:     o.cpuPolicy, IOPolicy: o.ioPolicy, HugePages: o.hugePages, Mergeable: o.mergeable, NoBalloon: o.noBalloon,
		COWIOMode: types.DiskIOMode(o.cowIOMode),
	}
	requested := make([]types.DataDiskSpec, 0, len(o.dataDisks))
	for _, value := range o.dataDisks {
		disk, err := parseDataDisk(value)
		if err != nil {
			return types.CreateSandboxRequest{}, invalidFlag("data-disk", err)
		}
		requested = append(requested, disk)
	}
	sandboxConfig.DataDisks, err = types.ResolveDataDisks(nil, requested)
	if err != nil {
		return types.CreateSandboxRequest{}, invalidFlag("data-disk", err)
	}
	if err := sandboxConfig.Validate(); err != nil {
		return types.CreateSandboxRequest{}, err
	}
	return types.CreateSandboxRequest{ImageReference: imageReference, Config: sandboxConfig}, nil
}

// parseDataDisk accepts a compact, explicit disk specification without
// allowing unrecognized keys to silently change the requested disk shape.
func parseDataDisk(value string) (types.DataDiskSpec, error) {
	spec := types.DataDiskSpec{FSType: "ext4"}
	seen := make(map[string]bool)
	for part := range strings.SplitSeq(value, ",") {
		key, raw, ok := strings.Cut(part, "=")
		key, raw = strings.TrimSpace(key), strings.TrimSpace(raw)
		if !ok || raw == "" || seen[key] {
			return spec, fmt.Errorf("invalid or duplicate data disk field %q", part)
		}
		seen[key] = true
		switch key {
		case "name":
			spec.Name = raw
		case "size":
			size, err := parseBytes(raw)
			if err != nil {
				return spec, err
			}
			spec.Size = size
		case "fstype":
			spec.FSType = raw
		case "directio":
			switch raw {
			case "on":
				enabled := true
				spec.DirectIO = &enabled
			case "off":
				enabled := false
				spec.DirectIO = &enabled
			case "auto":
				spec.DirectIO = nil
			default:
				return spec, fmt.Errorf("directio must be on, off, or auto")
			}
		default:
			return spec, fmt.Errorf("unknown data disk field %q", key)
		}
	}
	if spec.Size < types.MinDataDiskSize || spec.FSType != "ext4" && spec.FSType != "none" {
		return spec, fmt.Errorf("data disk size must be at least %d bytes and fstype must be ext4 or none", types.MinDataDiskSize)
	}
	if spec.Name != "" {
		return spec, spec.Validate()
	}
	return spec, nil
}

// NewCreateCommand builds the top-level create command.
func NewCreateCommand(configuration configProvider) *cobra.Command {
	options := defaultCreateOptions()
	asJSON := false
	command := &cobra.Command{
		Use:   "create IMAGE",
		Short: "create a sandbox without starting it",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) (returnErr error) {
			request, err := options.request(args[0])
			if err != nil {
				return err
			}
			progress, err := startCreateProgress(command, options.name)
			if err != nil {
				return err
			}
			defer func() { returnErr = errors.Join(returnErr, progress.Finish(returnErr)) }()
			service, err := client.OpenSandbox(command.Context(), configuration(), progress)
			if err != nil {
				return err
			}
			committed := false
			defer func() {
				closeErr := service.Close()
				returnErr = errors.Join(returnErr, errdefs.WithContext(closeErr, errdefs.ContextInfo{
					Operation: "create sandbox",
					Entity:    options.name,
					Phase:     "close client",
					Action:    "inspect the sandbox before retrying",
					Committed: committed,
				}))
			}()
			record, err := service.Create(command.Context(), request)
			if err != nil {
				return err
			}
			committed = true
			if err := writeSandboxResult(progress.Output(command.OutOrStdout()), record, asJSON); err != nil {
				return errdefs.WithContext(err, errdefs.ContextInfo{
					Operation: "create sandbox",
					Entity:    options.name,
					Phase:     "output",
					Action:    "sandbox was created; inspect it before retrying",
					Committed: true,
				})
			}
			return nil
		},
	}
	options.addFlags(command)
	command.Flags().BoolVar(&asJSON, "json", false, "print the created sandbox as indented JSON")
	return command
}

// parseBytes accepts integer bytes or binary IEC units without floating-point rounding.
func parseBytes(value string) (int64, error) {
	return types.ParseByteSize(value)
}

// invalidFlag attaches user-correctable classification to size parsing errors.
func invalidFlag(name string, cause error) error {
	return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, fmt.Errorf("--%s: %w", name, cause))
}
