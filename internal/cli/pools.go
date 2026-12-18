package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/kumabox/kumabox/internal/client"
	"github.com/kumabox/kumabox/internal/config"
)

func newPoolsCommand(configuration func() config.Config) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use: "pools", Short: "inspect resource inventory and counters since daemon startup", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) (returnErr error) {
			s, err := client.OpenSandbox(cmd.Context(), configuration(), nil)
			if err != nil {
				return err
			}
			defer func() { returnErr = errors.Join(returnErr, s.Close()) }()
			rows, err := s.Pools(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(rows)
			}
			out := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			if _, err := fmt.Fprintln(out, "POOL\tREADY/CAP\tHITS\tMISSES\tHIT %\tREFILLS\tFAILED\tAVG MS\tLAST MS"); err != nil {
				return err
			}
			for _, r := range rows {
				if _, err := fmt.Fprintf(out, "%s\t%d/%d\t%d\t%d\t%.1f\t%d\t%d\t%.3f\t%.3f\n", r.Name, r.Ready, r.Capacity, r.Hits, r.Misses, 100*r.HitRate, r.Refills, r.Failures, r.MeanRefillMS, r.LastRefillMS); err != nil {
					return err
				}
			}
			return out.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print pool counters as JSON")
	return cmd
}
