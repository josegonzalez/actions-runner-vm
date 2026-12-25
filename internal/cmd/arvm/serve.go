package arvm

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/server"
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
