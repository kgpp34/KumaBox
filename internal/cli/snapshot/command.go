// Package snapshot exposes snapshot lifecycle commands through Cobra.
package snapshot

import (
	"errors"

	"github.com/spf13/cobra"

	"github.com/kumabox/kumabox/internal/client"
	"github.com/kumabox/kumabox/internal/config"
	"github.com/kumabox/kumabox/internal/errdefs"
	"github.com/kumabox/kumabox/internal/types"
)

type configProvider func() config.Config

// NewCommand builds the snapshot command group.
func NewCommand(configuration configProvider) *cobra.Command {
	command := &cobra.Command{Use: "snapshot", Short: "manage sandbox snapshots"}
	command.AddCommand(
		newSaveCommand(configuration), newListCommand(configuration), newInspectCommand(configuration),
		newRemoveCommand(configuration), newPinCommand(configuration), newUnpinCommand(configuration),
		newPinsCommand(configuration), newExportCommand(configuration), newImportCommand(configuration),
	)
	return command
}

func newSaveCommand(configuration configProvider) *cobra.Command {
	var name, description string
	var asJSON, filesystemOnly, incremental bool
	command := &cobra.Command{
		Use:   "save SANDBOX",
		Short: "save a live or filesystem-only snapshot of a sandbox",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) (returnErr error) {
			progress, err := newProgress(command, args[0])
			if err != nil {
				return err
			}
			defer func() { returnErr = errors.Join(returnErr, progress.Finish(returnErr)) }()
			service, err := client.OpenSnapshots(command.Context(), configuration(), progress)
			if err != nil {
				return err
			}
			committed := false
			defer func() {
				returnErr = errors.Join(returnErr, errdefs.WithContext(service.Close(), errdefs.ContextInfo{
					Operation: "save snapshot",
					Entity:    args[0],
					Phase:     "close client",
					Action:    "inspect the snapshot before retrying",
					Committed: committed,
				}))
			}()
			record, err := service.Save(command.Context(), types.SaveSnapshotRequest{
				SandboxReference: args[0], Name: name, Description: description, FilesystemOnly: filesystemOnly, Incremental: incremental,
			})
			if err != nil {
				return err
			}
			committed = true
			return writeResult(progress.Output(command.OutOrStdout()), record, asJSON)
		},
	}
	command.Flags().StringVar(&name, "name", "", "optional unique snapshot name")
	command.Flags().StringVar(&description, "description", "", "optional snapshot description")
	command.Flags().BoolVar(&incremental, "incremental", false, "request CoW capture after mmap restore (Cloud Hypervisor v55+ or configured Delta extension)")
	command.Flags().BoolVar(&filesystemOnly, "filesystem-only", false, "capture only writable disks without dumping VMM memory (allows stopped sandboxes)")
	command.MarkFlagsMutuallyExclusive("incremental", "filesystem-only")
	command.Flags().BoolVar(&asJSON, "json", false, "print the saved snapshot as indented JSON")
	return command
}

// NewHibernateCommand builds the top-level atomic snapshot-and-stop command.
func NewHibernateCommand(configuration func() config.Config) *cobra.Command {
	var name, description string
	var asJSON, filesystemOnly, incremental bool
	command := &cobra.Command{
		Use:   "hibernate SANDBOX",
		Short: "save a snapshot and stop the sandbox at the same point",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) (returnErr error) {
			progress, err := newOperationProgress(command, "Hibernate", args[0])
			if err != nil {
				return err
			}
			defer func() { returnErr = errors.Join(returnErr, progress.Finish(returnErr)) }()
			service, err := client.OpenSnapshots(command.Context(), configuration(), progress)
			if err != nil {
				return err
			}
			committed := false
			defer func() {
				returnErr = errors.Join(returnErr, errdefs.WithContext(service.Close(), errdefs.ContextInfo{
					Operation: "hibernate sandbox",
					Entity:    args[0],
					Phase:     "close client",
					Action:    "inspect the sandbox and snapshot before retrying",
					Committed: committed,
				}))
			}()
			record, err := service.Hibernate(command.Context(), types.SaveSnapshotRequest{
				SandboxReference: args[0], Name: name, Description: description, FilesystemOnly: filesystemOnly, Incremental: incremental,
			})
			if err != nil {
				return err
			}
			committed = true
			return writeResult(progress.Output(command.OutOrStdout()), record, asJSON)
		},
	}
	command.Flags().StringVar(&name, "name", "", "optional unique snapshot name")
	command.Flags().StringVar(&description, "description", "", "optional snapshot description")
	command.Flags().BoolVar(&incremental, "incremental", false, "request CoW capture after mmap restore (Cloud Hypervisor v55+ or configured Delta extension)")
	command.Flags().BoolVar(&filesystemOnly, "filesystem-only", false, "capture only writable disks without dumping VMM memory")
	command.MarkFlagsMutuallyExclusive("incremental", "filesystem-only")
	command.Flags().BoolVar(&asJSON, "json", false, "print the saved snapshot as indented JSON")
	return command
}

func newListCommand(configuration configProvider) *cobra.Command {
	var asJSON bool
	var sandboxReference string
	command := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "list snapshots",
		Args:    cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) (returnErr error) {
			service, err := client.OpenSnapshots(command.Context(), configuration(), nil)
			if err != nil {
				return err
			}
			defer func() {
				returnErr = errors.Join(returnErr, errdefs.WithContext(service.Close(), errdefs.ContextInfo{
					Operation: "list snapshots",
					Entity:    "",
					Phase:     "close client",
					Action:    "retry the query",
				}))
			}()
			var records []types.Snapshot
			if sandboxReference == "" {
				records, err = service.List(command.Context())
			} else {
				records, err = service.ListForSandbox(command.Context(), sandboxReference)
			}
			if err != nil {
				return err
			}
			if asJSON {
				return writeListJSON(command.OutOrStdout(), records)
			}
			return writeTable(command.OutOrStdout(), records)
		},
	}
	command.Flags().BoolVar(&asJSON, "json", false, "print snapshots as indented JSON")
	command.Flags().StringVar(&sandboxReference, "sandbox", "", "only show snapshots belonging to this sandbox")
	return command
}

func newInspectCommand(configuration configProvider) *cobra.Command {
	return &cobra.Command{
		Use:   "inspect SNAPSHOT",
		Short: "show detailed snapshot information as JSON",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) (returnErr error) {
			service, err := client.OpenSnapshots(command.Context(), configuration(), nil)
			if err != nil {
				return err
			}
			defer func() {
				returnErr = errors.Join(returnErr, errdefs.WithContext(service.Close(), errdefs.ContextInfo{
					Operation: "inspect snapshot",
					Entity:    args[0],
					Phase:     "close client",
					Action:    "retry the query",
				}))
			}()
			record, err := service.Inspect(command.Context(), args[0])
			if err != nil {
				return err
			}
			return writeJSON(command.OutOrStdout(), record)
		},
	}
}

func newRemoveCommand(configuration configProvider) *cobra.Command {
	var asJSON bool
	command := &cobra.Command{
		Use:   "rm SNAPSHOT...",
		Short: "remove one or more snapshots",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(command *cobra.Command, args []string) (returnErr error) {
			service, err := client.OpenSnapshots(command.Context(), configuration(), nil)
			if err != nil {
				return err
			}
			defer func() {
				returnErr = errors.Join(returnErr, errdefs.WithContext(service.Close(), errdefs.ContextInfo{
					Operation: "remove snapshot",
					Entity:    args[0],
					Phase:     "close client",
					Action:    "retry snapshot removal",
					Committed: true,
				}))
			}()
			removed := make([]types.Snapshot, 0, len(args))
			var failures []error
			for _, reference := range args {
				record, removeErr := service.Remove(command.Context(), reference)
				if removeErr != nil {
					failures = append(failures, removeErr)
					continue
				}
				removed = append(removed, record)
				if !asJSON {
					if err := writeResult(command.OutOrStdout(), record, false); err != nil {
						return errors.Join(errors.Join(failures...), err)
					}
				}
			}
			if asJSON {
				if len(args) == 1 && len(removed) == 1 {
					return errors.Join(errors.Join(failures...), writeJSON(command.OutOrStdout(), removed[0]))
				}
				return errors.Join(errors.Join(failures...), writeListJSON(command.OutOrStdout(), removed))
			}
			return errors.Join(failures...)
		},
	}
	command.Flags().BoolVar(&asJSON, "json", false, "print the removed snapshot as indented JSON")
	return command
}

func newPinCommand(configuration configProvider) *cobra.Command {
	var holder, reason string
	var asJSON bool
	command := &cobra.Command{
		Use:   "pin SNAPSHOT",
		Short: "protect a snapshot from removal and LRU eviction with a durable holder pin",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) (returnErr error) {
			service, err := client.OpenSnapshots(command.Context(), configuration(), nil)
			if err != nil {
				return err
			}
			defer func() {
				returnErr = errors.Join(returnErr, errdefs.WithContext(service.Close(), errdefs.ContextInfo{
					Operation: "pin snapshot",
					Entity:    args[0],
					Phase:     "close client",
					Action:    "retry pinning the snapshot",
				}))
			}()
			pin, err := service.Pin(command.Context(), args[0], types.SnapshotPinOptions{Holder: holder, Reason: reason})
			if err != nil {
				return err
			}
			if asJSON {
				return writePinJSON(command.OutOrStdout(), pin)
			}
			return writePinTable(command.OutOrStdout(), []types.SnapshotPin{pin})
		},
	}
	command.Flags().StringVar(&holder, "holder", "", "unique external owner identifier (for example template:python-3.12)")
	command.Flags().StringVar(&reason, "reason", "", "optional operator note recorded with the pin")
	command.Flags().BoolVar(&asJSON, "json", false, "print the pin as indented JSON")
	_ = command.MarkFlagRequired("holder")
	return command
}

func newUnpinCommand(configuration configProvider) *cobra.Command {
	var holder string
	command := &cobra.Command{
		Use:   "unpin SNAPSHOT",
		Short: "release a holder's durable pin on a snapshot",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) (returnErr error) {
			service, err := client.OpenSnapshots(command.Context(), configuration(), nil)
			if err != nil {
				return err
			}
			defer func() {
				returnErr = errors.Join(returnErr, errdefs.WithContext(service.Close(), errdefs.ContextInfo{
					Operation: "unpin snapshot",
					Entity:    args[0],
					Phase:     "close client",
					Action:    "retry unpinning the snapshot",
				}))
			}()
			return service.Unpin(command.Context(), args[0], holder)
		},
	}
	command.Flags().StringVar(&holder, "holder", "", "unique external owner identifier to release")
	_ = command.MarkFlagRequired("holder")
	return command
}

func newPinsCommand(configuration configProvider) *cobra.Command {
	var asJSON bool
	command := &cobra.Command{
		Use:   "pins [SNAPSHOT]",
		Short: "list durable pins protecting snapshots",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, args []string) (returnErr error) {
			reference := ""
			if len(args) == 1 {
				reference = args[0]
			}
			service, err := client.OpenSnapshots(command.Context(), configuration(), nil)
			if err != nil {
				return err
			}
			defer func() {
				returnErr = errors.Join(returnErr, errdefs.WithContext(service.Close(), errdefs.ContextInfo{
					Operation: "list snapshot pins",
					Entity:    reference,
					Phase:     "close client",
					Action:    "retry the query",
				}))
			}()
			pins, err := service.ListPins(command.Context(), reference)
			if err != nil {
				return err
			}
			if asJSON {
				return writePinListJSON(command.OutOrStdout(), pins)
			}
			return writePinTable(command.OutOrStdout(), pins)
		},
	}
	command.Flags().BoolVar(&asJSON, "json", false, "print pins as indented JSON")
	return command
}
