package snapshot

import (
	"encoding/json"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/kumabox/kumabox/internal/types"
)

type output struct {
	ID                string       `json:"id"`
	Name              string       `json:"name,omitempty"`
	Kind              string       `json:"kind"`
	Description       string       `json:"description,omitempty"`
	SandboxID         string       `json:"sandbox_id"`
	SourceGeneration  uint64       `json:"source_generation"`
	ImageDigest       string       `json:"image_digest"`
	RegistryReference string       `json:"registry_reference,omitempty"`
	VMM               string       `json:"vmm"`
	Config            configOutput `json:"config"`
	Size              int64        `json:"size"`
	CreatedAt         time.Time    `json:"created_at"`
	LastAccessedAt    time.Time    `json:"last_accessed_at"`
}

type configOutput struct {
	Name         string `json:"name"`
	CPUs         uint32 `json:"cpus"`
	Memory       int64  `json:"memory"`
	SharedMemory bool   `json:"shared_memory"`
	// CPUPolicy records host scheduling policy separately from guest shape.
	CPUPolicy types.CPUPolicy `json:"cpu_policy,omitzero"`
	// IOPolicy records host block I/O limits separately from guest disks.
	IOPolicy types.IOPolicy `json:"io_policy,omitzero"`
	// HugePages selects hugetlb-backed guest memory.
	HugePages bool `json:"hugepages,omitempty"`
	// Mergeable opts private guest memory into host KSM.
	Mergeable bool `json:"mergeable,omitempty"`
	// NoBalloon omits the default balloon device.
	NoBalloon bool  `json:"no_balloon,omitempty"`
	Storage   int64 `json:"storage"`
	// COWIOMode is inherited by clones unless explicitly overridden.
	COWIOMode     types.DiskIOMode     `json:"cow_io_mode,omitempty"`
	DataDisks     []types.DataDiskSpec `json:"data_disks,omitempty"`
	NICs          int                  `json:"nics"`
	NetworkName   string               `json:"network_name,omitempty"`
	NetworkPolicy *types.NetworkPolicy `json:"network_policy,omitempty"`
}

func result(snapshot types.Snapshot) output {
	lastAccessed := snapshot.LastAccessedAt
	if lastAccessed.IsZero() {
		lastAccessed = snapshot.CreatedAt
	}
	return output{
		ID: snapshot.ID.String(), Name: snapshot.Name, Kind: string(snapshot.EffectiveKind()), Description: snapshot.Description,
		SandboxID: snapshot.SandboxID.String(), SourceGeneration: snapshot.SourceGeneration,
		ImageDigest: snapshot.ImageDigest.String(), RegistryReference: snapshot.RegistryReference,
		VMM: string(snapshot.VMM),
		Config: configOutput{
			Name: snapshot.Config.Name, CPUs: snapshot.Config.CPUs, Memory: snapshot.Config.Memory, SharedMemory: snapshot.Config.SharedMemory, CPUPolicy: snapshot.Config.CPUPolicy, IOPolicy: snapshot.Config.IOPolicy, HugePages: snapshot.Config.HugePages, Mergeable: snapshot.Config.Mergeable, NoBalloon: snapshot.Config.NoBalloon,
			Storage: snapshot.Config.Storage, COWIOMode: snapshot.Config.COWIOMode, DataDisks: snapshot.Config.DataDisks, NICs: snapshot.Config.NICs, NetworkName: snapshot.Config.NetworkName, NetworkPolicy: snapshot.Config.NetworkPolicy.Clone(),
		},
		Size: snapshot.Size, CreatedAt: snapshot.CreatedAt.UTC(), LastAccessedAt: lastAccessed.UTC(),
	}
}

func writeJSON(writer io.Writer, snapshot types.Snapshot) error {
	encoder := json.NewEncoder(writer)
	encoder.SetIndent("", "  ")
	return encoder.Encode(result(snapshot))
}

func writeResult(writer io.Writer, snapshot types.Snapshot, asJSON bool) error {
	if asJSON {
		return writeJSON(writer, snapshot)
	}
	_, err := fmt.Fprintln(writer, snapshot.ID)
	return err
}

func writeListJSON(writer io.Writer, snapshots []types.Snapshot) error {
	results := make([]output, 0, len(snapshots))
	for _, snapshot := range snapshots {
		results = append(results, result(snapshot))
	}
	encoder := json.NewEncoder(writer)
	encoder.SetIndent("", "  ")
	return encoder.Encode(results)
}

func writeTable(writer io.Writer, snapshots []types.Snapshot) error {
	table := tabwriter.NewWriter(writer, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(table, "SNAPSHOT ID\tNAME\tKIND\tSANDBOX ID\tCPUS\tMEMORY\tSIZE\tDESCRIPTION\tCREATED\tLAST ACCESSED"); err != nil {
		return err
	}
	for _, snapshot := range snapshots {
		lastAccessed := snapshot.LastAccessedAt
		if lastAccessed.IsZero() {
			lastAccessed = snapshot.CreatedAt
		}
		if _, err := fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\n",
			snapshot.ID, snapshot.Name, snapshot.EffectiveKind(), snapshot.SandboxID, snapshot.Config.CPUs,
			formatIECBytes(snapshot.Config.Memory), formatIECBytes(snapshot.Size), snapshot.Description,
			snapshot.CreatedAt.UTC().Format(time.RFC3339), lastAccessed.UTC().Format(time.RFC3339),
		); err != nil {
			return err
		}
	}
	return table.Flush()
}

func writePinJSON(writer io.Writer, pin types.SnapshotPin) error {
	encoder := json.NewEncoder(writer)
	encoder.SetIndent("", "  ")
	return encoder.Encode(pin)
}

func writePinListJSON(writer io.Writer, pins []types.SnapshotPin) error {
	if pins == nil {
		pins = []types.SnapshotPin{}
	}
	encoder := json.NewEncoder(writer)
	encoder.SetIndent("", "  ")
	return encoder.Encode(pins)
}

func writePinTable(writer io.Writer, pins []types.SnapshotPin) error {
	table := tabwriter.NewWriter(writer, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(table, "SNAPSHOT ID\tHOLDER\tREASON\tCREATED"); err != nil {
		return err
	}
	for _, pin := range pins {
		if _, err := fmt.Fprintf(table, "%s\t%s\t%s\t%s\n",
			pin.SnapshotID, pin.Holder, pin.Reason, pin.CreatedAt.UTC().Format(time.RFC3339),
		); err != nil {
			return err
		}
	}
	return table.Flush()
}

func formatIECBytes(size int64) string {
	if size < 1024 {
		return fmt.Sprintf("%dB", size)
	}
	value := float64(size)
	for _, unit := range []string{"KiB", "MiB", "GiB", "TiB", "PiB", "EiB"} {
		value /= 1024
		if value < 1024 || unit == "EiB" {
			return fmt.Sprintf("%.1f%s", value, unit)
		}
	}
	return fmt.Sprintf("%dB", size)
}
