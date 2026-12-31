package arvm

import (
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/cmd/tokenoutput"
	"github.com/josegonzalez/actions-runner-vm/internal/duration"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/spf13/cobra"
)

var tokenCmd = &cobra.Command{
	Use:   "token",
	Short: "Manage API tokens",
	Long:  `Commands for managing API tokens on the host of the server.`,
}

var tokenCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a new API token",
	Long: `Create an API token in the database of the server, without using the API.
Use it to create the first admin token. The server may be running.

Run it as the user that runs the server. When it runs as root, it gives the
database files it creates to the owner of the directory that holds the
database, and that directory must already exist.`,
	Args: cobra.NoArgs,
	RunE: runTokenCreate,
}

var (
	tokenName      string
	tokenScopes    []string
	tokenExpiresIn string
)

func init() {
	rootCmd.AddCommand(tokenCmd)
	tokenCmd.AddCommand(tokenCreateCmd)

	tokenCreateCmd.Flags().StringVarP(&tokenName, "name", "n", "", "token name")
	tokenCreateCmd.Flags().StringSliceVar(&tokenScopes, "scope", []string{store.ScopeRead}, "token scopes (read, write, admin)")
	tokenCreateCmd.Flags().StringVar(&tokenExpiresIn, "expires-in", "", "how long the token is valid, as a duration such as 90m, 12h, 7d or 1d12h (default forever)")
}

func runTokenCreate(cmd *cobra.Command, args []string) (err error) {
	// An empty value, such as from an unset variable, must not create a token
	// that never expires.
	var lifetime time.Duration
	if cmd.Flags().Changed("expires-in") {
		lifetime, err = duration.ParseLifetime(tokenExpiresIn)
		if err != nil {
			return fmt.Errorf("invalid --expires-in: %w", err)
		}
	}

	if err := tokenoutput.Prepare(cmd.OutOrStdout()); err != nil {
		return err
	}

	// Only the database path is used, so the configuration is not validated.
	cfg, _, err := loadConfig(cmd)
	if err != nil {
		return err
	}
	// As root, the owner of a directory that the command creates would be wrong.
	if databaseOwnership.geteuid() != 0 {
		if err := cfg.CreateDataDir(); err != nil {
			return err
		}
	}

	files, err := databaseOwnership.prepare(cfg.Database.Path)
	if err != nil {
		return err
	}
	defer func() {
		if ferr := files.finish(); ferr != nil {
			err = errors.Join(err, ferr)
		}
	}()

	s, err := store.NewUnlocked(cfg.Database.Path)
	if err != nil {
		cmd.SilenceUsage = true // The error is not about how the command is used
		return fmt.Errorf("failed to open %s: %w", cfg.Database.Path, err)
	}
	created := false
	defer func() {
		closeErr := s.Close()
		if closeErr != nil && created {
			closeErr = fmt.Errorf("the token was created, but closing the database failed: %w", closeErr)
		}
		err = errors.Join(err, closeErr)
	}()

	token, secret, err := s.CreateToken(tokenName, tokenScopes, lifetime)
	if err != nil {
		return fmt.Errorf("failed to create token: %w", err)
	}
	created = true

	// It depends on the environment, which can be another one than that of the server
	if database, err := store.FilePath(cfg.Database.Path); err == nil && database != "" {
		if path, err := filepath.Abs(database); err == nil {
			database = path
		}
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Database: %s\n", cleanText(database))
	}

	if err := tokenoutput.Write(cmd.OutOrStdout(), token.ID, secret, token.ExpiresAt.Time); err != nil {
		cmd.SilenceUsage = true // It would hide the ID
		return err
	}
	return nil
}
