package arvmctl

import (
	"errors"
	"fmt"
	"net"

	"github.com/josegonzalez/actions-runner-vm/internal/cmd/jsonoutput"
	"github.com/josegonzalez/actions-runner-vm/internal/duration"
	"github.com/josegonzalez/actions-runner-vm/pkg/client"
	"github.com/spf13/cobra"
)

var jobCmd = &cobra.Command{
	Use:   "job",
	Short: "View job history",
	Long:  `Commands for viewing job history.`,
}

var jobListCmd = &cobra.Command{
	Use:   "list",
	Short: "List jobs",
	RunE:  runJobList,
}

var (
	jobListSince string
	jobListPool  string
)

func init() {
	rootCmd.AddCommand(jobCmd)
	jobCmd.AddCommand(jobListCmd)

	jobListCmd.Flags().StringVarP(&jobListSince, "since", "", "24h", "how far back to look, as a duration such as 90m, 24h, 7d or 1d12h")
	jobListCmd.Flags().StringVarP(&jobListPool, "pool", "p", "", "filter by pool")
}

func runJobList(cmd *cobra.Command, args []string) error {
	since, err := duration.Parse(jobListSince)
	if err != nil {
		return fmt.Errorf("invalid --since: %w", err)
	}

	c := client.New(serverURL, apiToken)
	jobs, err := c.ListJobs(cmd.Context(), since, jobListPool)
	if err != nil {
		return listJobsError(err)
	}

	return jsonoutput.Write(cmd.OutOrStdout(), jobs)
}

func listJobsError(err error) error {
	err = fmt.Errorf("failed to list jobs: %w", err)
	if errors.Is(err, client.ErrAnswerTooLarge) {
		return fmt.Errorf("%w. Use a shorter --since, or --pool for the jobs of one pool", err)
	}
	// It does not say whether the server was reached
	if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
		return fmt.Errorf("%w. If there are many jobs, use a shorter --since, or --pool for the jobs of one pool", err)
	}
	return err
}
