// Package arvmctl implements the arvmctl CLI commands.
package arvmctl

import (
	"fmt"
	"os"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/pkg/version"
	"github.com/spf13/cobra"
)

const (
	defaultServerURL = "http://localhost:8443"
	serverEnv        = "ARVM_SERVER"
	tokenEnv         = "ARVM_TOKEN"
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
	PersistentPreRun: func(cmd *cobra.Command, args []string) {
		applyEnvironment(cmd)
	},
}

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print version information",
	Run: func(cmd *cobra.Command, args []string) {
		fmt.Println(version.Info())
	},
}

func init() {
	addConnectionFlags(rootCmd)
	rootCmd.SetVersionTemplate(fmt.Sprintf("%s\n", version.Info()))
	rootCmd.AddCommand(versionCmd)
}

// addConnectionFlags registers --server and --token. Their defaults never
// come from the environment, so help output cannot show a token.
func addConnectionFlags(cmd *cobra.Command) {
	flags := cmd.PersistentFlags()
	flags.StringVarP(&serverURL, "server", "s", defaultServerURL, "arvm server URL (or set "+serverEnv+")")
	flags.StringVarP(&apiToken, "token", "t", "", "API token for authentication (or set "+tokenEnv+")")
}

// applyEnvironment fills --server and --token from ARVM_SERVER and
// ARVM_TOKEN when the flag was not given. A flag given on the command line
// always wins, even when empty, and an empty variable counts as unset.
func applyEnvironment(cmd *cobra.Command) {
	flags := cmd.Flags()
	if value := os.Getenv(serverEnv); value != "" && !flags.Changed("server") {
		serverURL = value
	}
	if value := os.Getenv(tokenEnv); value != "" && !flags.Changed("token") {
		apiToken = value
	}
}

// Execute runs the root command.
func Execute() error {
	logging.FilterStandardLogger()
	return rootCmd.Execute()
}
