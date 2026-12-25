// Package arvm implements the arvm daemon CLI commands.
package arvm

import (
	"fmt"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/pkg/version"
	"github.com/spf13/cobra"
)

var (
	cfgFile string

	// systemConfigDir can be replaced in tests.
	systemConfigDir = config.SystemConfigDir
)

var rootCmd = &cobra.Command{
	Use:   "arvm",
	Short: "GitHub Actions runner orchestrator",
	Long: `arvm is a GitHub Actions runner orchestrator for non-Kubernetes environments.
It supports multiple backends including Incus VMs, Incus System Containers,
Orbstack Machines, and LXD Clusters.`,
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
	rootCmd.PersistentFlags().StringVarP(&cfgFile, "config", "c", "", "config file path (default: the config file in $XDG_CONFIG_HOME/arvm, then in "+config.SystemConfigDir+")")
	rootCmd.SetVersionTemplate(fmt.Sprintf("%s\n", version.Info()))
	rootCmd.AddCommand(versionCmd)
}

// loadConfig reads the file given with --config, or looks for one if the flag
// is not given. It also returns the path of the file.
func loadConfig(cmd *cobra.Command) (*config.Config, string, error) {
	path := cfgFile
	if !cmd.Flag("config").Changed {
		var err error
		if path, err = config.Find(systemConfigDir); err != nil {
			return nil, "", fmt.Errorf("failed to find config: %w", err)
		}
	}
	cfg, err := config.Load(path)
	if err != nil {
		cmd.SilenceUsage = true
		return nil, "", fmt.Errorf("failed to load config: %w", err)
	}
	return cfg, path, nil
}

// Execute runs the root command.
func Execute() error {
	logging.FilterStandardLogger()
	return rootCmd.Execute()
}
