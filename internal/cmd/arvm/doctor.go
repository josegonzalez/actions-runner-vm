package arvm

import (
	"context"
	"fmt"
	"os"
	"runtime"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/doctor"
	"github.com/spf13/cobra"
)

var doctorCmd = &cobra.Command{
	Use:   "doctor",
	Short: "Check the setup of the server",
	Long: `Check the configuration, the data directory, the GitHub App, the backends and
the machine for problems and risks, and print how to fix them.

It changes nothing, and can run while the server does. Only the tool of a backend
can create its own configuration when it runs for the first time. Run it as the
user that runs the server and with the same PATH, or its answers say little.

The output can have names, paths, IDs and addresses, so check it before you post
it publicly.

The exit code is 1 if there is a problem, and 0 otherwise, also with warnings.`,
	Args: cobra.NoArgs,
	RunE: runDoctor,
}

func init() {
	rootCmd.AddCommand(doctorCmd)
}

func runDoctor(cmd *cobra.Command, args []string) error {
	program, err := os.Executable()
	if err != nil {
		program = "arvm"
	}
	problems, err := doctor.Run(context.Background(), doctor.Options{
		Load: func() (*config.Config, string, error) {
			cfg, path, err := loadConfig(cmd)
			if err != nil {
				path = cfgFile
			}
			return cfg, path, err
		},
		Printable: printable,
		Out:       cmd.OutOrStdout(),
		Program:   program,
		GOOS:      runtime.GOOS,
	})
	cmd.SilenceUsage = true
	if err != nil {
		return err
	}
	if problems > 0 {
		// The output already has them
		cmd.SilenceErrors = true
		return fmt.Errorf("doctor found %d problems", problems)
	}
	return nil
}
