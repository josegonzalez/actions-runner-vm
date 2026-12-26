package arvmctl

import (
	"fmt"

	"github.com/josegonzalez/actions-runner-vm/internal/cmd/jsonoutput"
	"github.com/josegonzalez/actions-runner-vm/internal/duration"
	"github.com/josegonzalez/actions-runner-vm/pkg/client"
	"github.com/spf13/cobra"
)

var usageCmd = &cobra.Command{
	Use:   "usage",
	Short: "Show the minutes that each repository used",
	Args:  cobra.NoArgs,
	RunE:  runUsage,
}

var (
	usageSince string
	usagePool  string
)

func init() {
	rootCmd.AddCommand(usageCmd)

	usageCmd.Flags().StringVarP(&usageSince, "since", "", "30d", "how far back to look, as a duration such as 24h, 7d or 1d12h")
	usageCmd.Flags().StringVarP(&usagePool, "pool", "p", "", "filter by pool")
}

func runUsage(cmd *cobra.Command, _ []string) error {
	since, err := duration.Parse(usageSince)
	if err != nil {
		return fmt.Errorf("invalid --since: %w", err)
	}
	report, err := client.New(serverURL, apiToken).GetUsage(cmd.Context(), since, usagePool)
	if err != nil {
		return fmt.Errorf("failed to get the usage: %w", err)
	}
	return jsonoutput.Write(cmd.OutOrStdout(), report)
}
