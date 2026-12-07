package sandbox

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/kumabox/kumabox/internal/client"
	"github.com/kumabox/kumabox/internal/errdefs"
	"github.com/kumabox/kumabox/internal/types"
)

// NewNetCommand resizes NICs or applies the recorded network inside a guest.
func NewNetCommand(configuration configProvider) *cobra.Command {
	var nics int
	var configure bool
	var asJSON bool
	command := &cobra.Command{
		Use:   "net SANDBOX (--nics N | --configure)",
		Short: "resize NICs or configure a running sandbox's guest network",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) (returnErr error) {
			if command.Flags().Changed("nics") == configure {
				return invalidFlag("nics", errors.New("specify exactly one of --nics or --configure"))
			}
			if !configure && (nics < 0 || nics > types.MaxSandboxNICs) {
				return invalidFlag("nics", fmt.Errorf("must be between 0 and %d", types.MaxSandboxNICs))
			}
			service, err := client.OpenSandbox(command.Context(), configuration(), nil)
			if err != nil {
				return err
			}
			defer func() {
				returnErr = errors.Join(returnErr, errdefs.WithContext(service.Close(), errdefs.ContextInfo{
					Operation: "resize sandbox network",
					Entity:    args[0],
					Phase:     "close client",
					Action:    "inspect the sandbox",
				}))
			}()
			var record types.Sandbox
			if configure {
				record, err = service.NetConfigure(command.Context(), args[0])
			} else {
				record, err = service.NetResize(command.Context(), args[0], nics)
			}
			if err != nil {
				return err
			}
			return writeSandboxResult(command.OutOrStdout(), record, asJSON)
		},
	}
	command.Flags().IntVar(&nics, "nics", 0, "target number of network interfaces, including zero")
	command.Flags().BoolVar(&configure, "configure", false, "apply the recorded hostname and NIC settings inside the guest")
	command.Flags().BoolVar(&asJSON, "json", false, "print the updated sandbox as indented JSON")
	command.AddCommand(newNetPolicyCommand(configuration))
	return command
}

func newNetPolicyCommand(configuration configProvider) *cobra.Command {
	policyCmd := &cobra.Command{
		Use:   "policy",
		Short: "manage per-sandbox eBPF IPv4 egress network policy",
	}
	var flags networkPolicyFlags
	var clearPolicy bool
	var asJSON bool
	setCmd := &cobra.Command{
		Use:   "set SANDBOX",
		Short: "replace or clear a sandbox's eBPF IPv4 egress network policy",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) (returnErr error) {
			var policy *types.NetworkPolicy
			if !clearPolicy {
				var err error
				policy, err = flags.build()
				if err != nil {
					return err
				}
				if policy == nil {
					return invalidFlag("net-allow-out", errors.New("specify at least one policy flag or --clear"))
				}
			}
			service, err := client.OpenSandbox(command.Context(), configuration(), nil)
			if err != nil {
				return err
			}
			defer func() {
				returnErr = errors.Join(returnErr, errdefs.WithContext(service.Close(), errdefs.ContextInfo{
					Operation: "update sandbox network policy",
					Entity:    args[0],
					Phase:     "close client",
					Action:    "inspect the sandbox",
				}))
			}()
			record, err := service.SetNetworkPolicy(command.Context(), args[0], policy)
			if err != nil {
				return err
			}
			return writeSandboxResult(command.OutOrStdout(), record, asJSON)
		},
	}
	flags.addFlags(setCmd)
	setCmd.Flags().BoolVar(&clearPolicy, "clear", false, "remove all custom egress rules and restore default eBPF isolation")
	setCmd.Flags().BoolVar(&asJSON, "json", false, "print the updated sandbox as indented JSON")
	policyCmd.AddCommand(setCmd)
	return policyCmd
}
