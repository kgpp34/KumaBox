package sandbox

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/kumabox/kumabox/internal/client"
	"github.com/kumabox/kumabox/internal/errdefs"
	"github.com/kumabox/kumabox/internal/types"
)

// NewCloneCommand builds a running sandbox from a saved native snapshot.
func NewCloneCommand(configuration configProvider) *cobra.Command {
	var name string
	var pull bool
	var fromDir string
	var nics int
	var networkName string
	var dataDiskFlags []string
	var waitNetwork bool
	var asJSON bool
	var memoryMode string
	var cowIOMode string
	var cpuPolicy types.CPUPolicy
	var ioPolicy types.IOPolicy
	var netPolicyFlags networkPolicyFlags
	command := &cobra.Command{
		Use:   "clone [SNAPSHOT] --name NAME",
		Short: "clone a snapshot into a new running sandbox",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, args []string) (returnErr error) {
			if err := types.DiskIOMode(cowIOMode).Validate(); err != nil {
				return invalidFlag("cow-io", err)
			}
			if err := types.MemoryRestoreMode(memoryMode).Validate(); err != nil {
				return invalidFlag("restore-mode", err)
			}
			if name == "" {
				return invalidFlag("name", errors.New("is required"))
			}
			if (len(args) == 0) == (fromDir == "") {
				return invalidFlag("from-dir", errors.New("provide exactly one of SNAPSHOT or --from-dir"))
			}
			reference := ""
			if len(args) == 1 {
				reference = args[0]
			}
			requested := make([]types.DataDiskSpec, 0, len(dataDiskFlags))
			for _, raw := range dataDiskFlags {
				spec, err := parseDataDisk(raw)
				if err != nil {
					return invalidFlag("data-disk", err)
				}
				requested = append(requested, spec)
			}
			progress, err := startCloneProgress(command, name)
			if err != nil {
				return err
			}
			defer func() { returnErr = errors.Join(returnErr, progress.Finish(returnErr)) }()
			settings := configuration()
			service, err := client.OpenSnapshots(command.Context(), settings, progress)
			if err != nil {
				return err
			}
			committed := false
			defer func() {
				returnErr = errors.Join(returnErr, errdefs.WithContext(service.Close(), errdefs.ContextInfo{
					Operation: "clone sandbox",
					Entity:    name,
					Phase:     "close client",
					Action:    "inspect the clone before retrying",
					Committed: committed,
				}))
			}()
			netPolicy, err := netPolicyFlags.build()
			if err != nil {
				return err
			}
			options := types.CloneOptions{
				Name: name, Pull: pull, SourceDirectory: fromDir, NetworkName: networkName,
				NetworkPolicy: netPolicy,
				DataDisks:     requested, WaitForNetwork: waitNetwork, SkipReseed: false,
				MemoryMode: types.MemoryRestoreMode(memoryMode),
				CPUPolicy:  cpuPolicy,
				IOPolicy:   ioPolicy,
				COWIOMode:  types.DiskIOMode(cowIOMode),
			}
			if command.Flags().Changed("nics") {
				options.NICs = &nics
			}
			record, err := service.CloneWithOptions(command.Context(), reference, options)
			if err != nil {
				return err
			}
			committed = true
			if err := writeSandboxResult(progress.Output(command.OutOrStdout()), record, asJSON); err != nil {
				return errdefs.WithContext(err, errdefs.ContextInfo{
					Operation: "clone sandbox",
					Entity:    name,
					Phase:     "output",
					Action:    "clone is running; inspect it",
					Committed: true,
				})
			}
			if !waitNetwork && !asJSON {
				_, _ = fmt.Fprintf(progress.Output(command.ErrOrStderr()), "Configure the clone's guest identity and network: kumabox net %s --configure\n", name)
			}
			return nil
		},
	}
	command.Flags().StringVar(&name, "name", "", "required name for the new sandbox")
	addCPUFlags(command, &cpuPolicy)
	addIOFlags(command, &ioPolicy)
	command.Flags().BoolVar(&pull, "pull", false, "pull the snapshot's pinned registry image if absent")
	command.Flags().StringVar(&fromDir, "from-dir", "", "clone from a portable snapshot directory")
	command.Flags().StringVar(&memoryMode, "restore-mode", "auto", "memory loading: auto, copy, ondemand, or mmap (requires a compatible monitor and private memory)")
	command.Flags().StringVar(&cowIOMode, "cow-io", "", "override root disk I/O: auto, direct, or buffered (default: inherit)")
	command.Flags().IntVar(&nics, "nics", 0, "override the captured NIC count, including zero")
	command.Flags().StringVar(&networkName, "network", "", "override the captured network name (default: inherit)")
	netPolicyFlags.addFlags(command)
	command.Flags().StringArrayVar(&dataDiskFlags, "data-disk", nil, "add a new managed disk: size=20GiB[,name=db][,fstype=ext4|none][,directio=on|off|auto]; repeatable")
	command.Flags().BoolVar(&waitNetwork, "wait-network", false, "configure the guest identity and network before returning")
	command.Flags().BoolVar(&asJSON, "json", false, "print the cloned sandbox as indented JSON")
	return command
}
