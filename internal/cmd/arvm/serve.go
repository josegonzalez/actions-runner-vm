package arvm

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/josegonzalez/actions-runner-vm/internal/backend"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/server"
	"github.com/josegonzalez/actions-runner-vm/internal/shell"
	"github.com/mattn/go-isatty"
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
	// First, since this signal ends the program until then. It has a channel of its own,
	// so that it cannot take the place of one that stops arvm. If it is ignored, for
	// example with nohup, it stays so
	hangup, stopSignals := make(chan os.Signal, 1), []os.Signal{syscall.SIGINT, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) {
		if stdinIsTerminal() {
			stopSignals = append(stopSignals, syscall.SIGHUP) // The terminal was closed
		} else {
			signal.Notify(hangup, syscall.SIGHUP)
		}
	}

	started, err := serveConfig(cmd)
	if err != nil {
		return err
	}
	cfg, log := started.cfg, started.log

	// Create context with cancellation
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Handle shutdown signals
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, stopSignals...)

	// Create the user's data directory, if the configuration defaults to it
	if err := cfg.CreateDataDir(); err != nil {
		return err
	}

	// Create and start server
	srv, err := server.New(cfg, log)
	if err != nil {
		return fmt.Errorf("failed to create server: %w", err)
	}

	srv.ReloadOn(hangup, started.loaded, func() (*config.Config, error) { return readConfig(started.path) })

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

// stdinIsTerminal can be replaced in tests.
var stdinIsTerminal = func() bool { return isatty.IsTerminal(os.Stdin.Fd()) }

// readConfig reads the configuration again, and checks it as for the start.
func readConfig(path string) (*config.Config, error) {
	cfg, err := config.Reload(path)
	if err != nil {
		return nil, fmt.Errorf("failed to load config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	return cfg, nil
}

// serveSetup is what the server starts with.
type serveSetup struct {
	cfg    *config.Config
	loaded *config.Config // As it is in the file, without the mode of setAuthMode
	path   string         // Of the file
	log    *logging.Logger
}

// serveConfig returns the configuration of the server and its logger.
func serveConfig(cmd *cobra.Command) (*serveSetup, error) {
	cfg, path, err := loadConfig(cmd)
	if err != nil {
		return nil, err
	}
	// The errors from here on are not about how the command is used
	cmd.SilenceUsage = true
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}

	log := logging.New(cfg.Global.LogLevel)
	log.Info().Str("config", path).Msg("Starting arvm server")
	loaded := *cfg
	setAuthMode(cfg, path, serveOS, log)
	return &serveSetup{cfg, &loaded, path, log}, nil
}

// serveOS can be replaced in tests.
var serveOS = runtime.GOOS

// setAuthMode sets api.auth.mode in cfg if the configuration at path does not have
// it, and logs what follows from jobs that may be able to reach the API.
func setAuthMode(cfg *config.Config, path, goos string, log *logging.Logger) {
	auth := backend.ResolveAuthMode(cfg, goos)
	cfg.API.Auth.Mode = auth.Mode
	if len(auth.Open) == 0 {
		return
	}
	if auth.Default {
		event := log.Warn().Strs("backends", auth.Open)
		how := "arvm token create --scope admin in the directory where arvm is started,"
		if command := createTokenCommand(path, cfg.Database.Path); command != "" {
			event, how = event.Str("command", command), "this command"
		}
		event.Msg("API requests need a token, since jobs of these backends may be able to reach the API on this Mac. If you have none, create one with " + how + " as the user that runs arvm")
	} else if auth.Mode != "required" {
		log.Warn().Strs("backends", auth.Open).Str("mode", auth.Mode).
			Msg("Jobs of these backends may be able to use the API on this Mac without a token, set api.auth.mode: required to prevent that")
	}
}

// createTokenCommand returns a command that creates an admin token. It is empty if the
// log would change it, which quotes some characters.
func createTokenCommand(path, database string) string {
	dir, words := shell.CreateToken(program(), path, database)
	for _, word := range append(words, dir) {
		if strings.Contains(word, "'") || strconv.Quote(word) != `"`+word+`"` {
			return ""
		}
	}
	return shell.In(dir, shell.Join(words...))
}

// program returns the path of this program.
func program() string {
	path, err := os.Executable()
	if err != nil {
		return "arvm"
	}
	return path
}
