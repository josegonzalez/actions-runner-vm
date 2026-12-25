package arvmctl

import (
	"encoding/json"
	"errors"
	"fmt"
	"os/signal"
	"syscall"

	"github.com/josegonzalez/actions-runner-vm/pkg/client"
	"github.com/spf13/cobra"
)

var runnerCmd = &cobra.Command{
	Use:   "runner",
	Short: "Manage runners",
	Long:  `Commands for managing GitHub Actions runners.`,
}

var runnerListCmd = &cobra.Command{
	Use:   "list",
	Short: "List runners",
	RunE:  runRunnerList,
}

var runnerLogsCmd = &cobra.Command{
	Use:   "logs <runner-id>",
	Short: "View runner logs",
	Args:  cobra.ExactArgs(1),
	RunE:  runRunnerLogs,
}

var runnerDeleteCmd = &cobra.Command{
	Use:   "delete <runner-id>",
	Short: "Force terminate a runner",
	Args:  cobra.ExactArgs(1),
	RunE:  runRunnerDelete,
}

var (
	runnerListPool   string
	runnerListState  string
	runnerLogsFollow bool
)

func init() {
	rootCmd.AddCommand(runnerCmd)
	runnerCmd.AddCommand(runnerListCmd)
	runnerCmd.AddCommand(runnerLogsCmd)
	runnerCmd.AddCommand(runnerDeleteCmd)

	runnerListCmd.Flags().StringVarP(&runnerListPool, "pool", "p", "", "filter by pool")
	runnerListCmd.Flags().StringVarP(&runnerListState, "state", "", "", "filter by state")
	runnerLogsCmd.Flags().BoolVarP(&runnerLogsFollow, "follow", "f", false, "follow log output")
}

func runRunnerList(cmd *cobra.Command, args []string) error {
	c := client.New(serverURL, apiToken)
	runners, err := c.ListRunners(cmd.Context(), runnerListPool, runnerListState)
	if err != nil {
		return fmt.Errorf("failed to list runners: %w", err)
	}

	output, err := json.MarshalIndent(runners, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(output))
	return nil
}

func runRunnerLogs(cmd *cobra.Command, args []string) error {
	c := client.New(serverURL, apiToken)
	if runnerLogsFollow {
		// Ctrl-C is the normal way to stop following
		ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if err := c.FollowRunnerLogs(ctx, args[0], cmd.OutOrStdout()); err != nil && ctx.Err() == nil {
			return fmt.Errorf("failed to follow runner logs: %w", err)
		}
		return nil
	}
	logs, err := c.GetRunnerLogs(cmd.Context(), args[0])
	if err != nil {
		return fmt.Errorf("failed to get runner logs: %w", err)
	}
	fmt.Print(logs)
	return nil
}

func runRunnerDelete(cmd *cobra.Command, args []string) error {
	c := client.New(serverURL, apiToken)
	err := c.DeleteRunner(cmd.Context(), args[0])
	if errors.Is(err, client.ErrDeleting) {
		fmt.Printf("Runner %s is being deleted\n", args[0])
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to delete runner: %w", err)
	}
	fmt.Printf("Runner %s deleted\n", args[0])
	return nil
}
