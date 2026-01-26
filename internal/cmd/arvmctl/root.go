// Package arvmctl implements the arvmctl CLI commands.
package arvmctl

import (
	"fmt"

	"github.com/josegonzalez/actions-runner-vm/pkg/version"
	"github.com/spf13/cobra"
)

var (
	serverURL string
	apiToken  string
)

var rootCmd = &cobra.Command{
	Use:   "arvmctl",
	Short: "CLI for managing arvm",
	Long: `arvmctl is a command-line tool for managing the arvm
GitHub Actions runner orchestrator.`,
	Version: version.Version,
}

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print version information",
	Run: func(cmd *cobra.Command, args []string) {
		fmt.Println(version.Info())
	},
}

func init() {
	rootCmd.PersistentFlags().StringVarP(&serverURL, "server", "s", "http://localhost:8443", "arvm server URL")
	rootCmd.PersistentFlags().StringVarP(&apiToken, "token", "t", "", "API token for authentication")
	rootCmd.SetVersionTemplate(fmt.Sprintf("%s\n", version.Info()))
	rootCmd.AddCommand(versionCmd)
}

// Execute runs the root command.
func Execute() error {
	return rootCmd.Execute()
}
