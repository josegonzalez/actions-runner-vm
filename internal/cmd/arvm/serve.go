package arvm

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/josegonzalez/actions-runner-vm/internal/backend"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/server"
	"github.com/josegonzalez/actions-runner-vm/internal/shell"
	"github.com/spf13/cobra"
)

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Start the arvm server",
	Long:  `Start the arvm server to orchestrate GitHub Actions runners.`,
	RunE:  runServe,
}

func init() {
	rootCmd.AddCommand(serveCmd)
}

func runServe(cmd *cobra.Command, args []string) error {
	// Load configuration
	cfg, path, err := loadConfig(cmd)
	if err != nil {
		return err
	}
	// The errors from here on are not about how the command is used
	cmd.SilenceUsage = true
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}

	// Initialize logging
	log := logging.New(cfg.Global.LogLevel)
	log.Info().Str("config", path).Msg("Starting arvm server")

	setAuthMode(cfg, path, backend.ThisMachine(), log)

	// Create context with cancellation
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Handle shutdown signals
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	// Create the user's data directory, if the configuration defaults to it
	if err := cfg.CreateDataDir(); err != nil {
		return err
	}

	// Create and start server
	srv, err := server.New(cfg, log)
	if err != nil {
		return fmt.Errorf("failed to create server: %w", err)
	}

	// Start server in goroutine
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Run(ctx)
	}()

	// Wait for shutdown signal or error
	select {
	case sig := <-sigCh:
		log.Info().Str("signal", sig.String()).Msg("Received shutdown signal")
		cancel()
		// Wait for graceful shutdown
		if err := <-errCh; err != nil {
			log.Error().Err(err).Msg("Server error during shutdown")
		}
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("server error: %w", err)
		}
	}

	log.Info().Msg("Server stopped")
	return nil
}

// setAuthMode sets api.auth.mode in cfg if the configuration at path does not have
// it, and logs what follows from jobs that can reach the API.
func setAuthMode(cfg *config.Config, path string, machine backend.Machine, log *logging.Logger) {
	auth := backend.ResolveAuthMode(cfg, machine)
	cfg.API.Auth.Mode = auth.Mode
	if len(auth.Open) == 0 {
		return
	}
	if auth.Default {
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
		log.Info().Strs("backends", auth.Open).
			Str("command", shell.Join("arvm", "token", "create", "--config", path, "--name", "admin", "--scope", "admin")).
			Msg("API requests need a token, since jobs of these backends can reach the API on this Mac. If you have none, create one with this command")
	} else if auth.Mode != "required" {
		log.Warn().Strs("backends", auth.Open).Str("mode", auth.Mode).
			Msg("Jobs of these backends can use the API on this Mac without a token, set api.auth.mode: required to prevent that")
	}
}
