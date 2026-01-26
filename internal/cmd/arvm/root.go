// Package arvm implements the arvm daemon CLI commands.
package arvm

import (
	"fmt"

	"github.com/josegonzalez/actions-runner-vm/pkg/version"
	"github.com/spf13/cobra"
)

var (
	cfgFile string
)

var rootCmd = &cobra.Command{
	Use:   "arvm",
	Short: "GitHub Actions runner orchestrator",
	Long: `arvm is a GitHub Actions runner orchestrator for non-Kubernetes environments.
It supports multiple backends including Incus VMs, Incus System Containers,
Orbstack Machines, and LXD Clusters.`,
	Version: version.Version,
}

func init() {
	rootCmd.PersistentFlags().StringVarP(&cfgFile, "config", "c", "", "config file path")
	rootCmd.SetVersionTemplate(fmt.Sprintf("%s\n", version.Info()))
}

// Execute runs the root command.
func Execute() error {
	return rootCmd.Execute()
}
