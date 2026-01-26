package arvmctl

import (
	"encoding/json"
	"fmt"

	"github.com/josegonzalez/actions-runner-vm/pkg/client"
	"github.com/spf13/cobra"
)

var poolCmd = &cobra.Command{
	Use:   "pool",
	Short: "Manage pools",
	Long:  `Commands for managing runner pools.`,
}

var poolListCmd = &cobra.Command{
	Use:   "list",
	Short: "List pools",
	RunE:  runPoolList,
}

var poolStatusCmd = &cobra.Command{
	Use:   "status <pool-name>",
	Short: "Show pool status",
	Args:  cobra.ExactArgs(1),
	RunE:  runPoolStatus,
}

var poolEnableCmd = &cobra.Command{
	Use:   "enable <pool-name>",
	Short: "Enable a pool",
	Args:  cobra.ExactArgs(1),
	RunE:  runPoolEnable,
}

var poolDisableCmd = &cobra.Command{
	Use:   "disable <pool-name>",
	Short: "Disable a pool",
	Args:  cobra.ExactArgs(1),
	RunE:  runPoolDisable,
}

func init() {
	rootCmd.AddCommand(poolCmd)
	poolCmd.AddCommand(poolListCmd)
	poolCmd.AddCommand(poolStatusCmd)
	poolCmd.AddCommand(poolEnableCmd)
	poolCmd.AddCommand(poolDisableCmd)
}

func runPoolList(cmd *cobra.Command, args []string) error {
	c := client.New(serverURL, apiToken)
	pools, err := c.ListPools(cmd.Context())
	if err != nil {
		return fmt.Errorf("failed to list pools: %w", err)
	}

	output, err := json.MarshalIndent(pools, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(output))
	return nil
}

func runPoolStatus(cmd *cobra.Command, args []string) error {
	c := client.New(serverURL, apiToken)
	status, err := c.GetPoolStatus(cmd.Context(), args[0])
	if err != nil {
		return fmt.Errorf("failed to get pool status: %w", err)
	}

	output, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(output))
	return nil
}

func runPoolEnable(cmd *cobra.Command, args []string) error {
	c := client.New(serverURL, apiToken)
	if err := c.EnablePool(cmd.Context(), args[0]); err != nil {
		return fmt.Errorf("failed to enable pool: %w", err)
	}
	fmt.Printf("Pool %s enabled\n", args[0])
	return nil
}

func runPoolDisable(cmd *cobra.Command, args []string) error {
	c := client.New(serverURL, apiToken)
	if err := c.DisablePool(cmd.Context(), args[0]); err != nil {
		return fmt.Errorf("failed to disable pool: %w", err)
	}
	fmt.Printf("Pool %s disabled\n", args[0])
	return nil
}
