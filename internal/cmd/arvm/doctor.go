package arvm

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"slices"
	"syscall"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/doctor"
	"github.com/spf13/cobra"
)

var doctorCmd = &cobra.Command{
	Use:   "doctor",
	Short: "Check the setup of the server",
	Long: `Check the configuration, the data directory, the GitHub App, the Gitea server,
the backends and the machine for problems and risks, and print how to fix them.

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
	// The checks delete their temporary files when they are stopped. A second signal
	// ends the program at once
	ctx, stop := signal.NotifyContext(context.Background(), stopSignals()...)
	defer stop()
	context.AfterFunc(ctx, stop)

	problems, err := doctor.Run(ctx, doctor.Options{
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

// stopSignals returns the signals that stop the checks. A program such as nohup can
// ignore some of them, which stays so.
func stopSignals() []os.Signal {
	return slices.DeleteFunc([]os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}, signal.Ignored)
}
