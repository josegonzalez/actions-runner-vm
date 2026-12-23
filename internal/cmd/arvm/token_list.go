package arvm

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/josegonzalez/actions-runner-vm/internal/api"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/spf13/cobra"
)

var tokenListCmd = &cobra.Command{
	Use:   "list",
	Short: "List API tokens",
	Long: `List every API token in the database of the server, oldest first, without
using the API. The server may be running.

The output is the same JSON as GET /api/v1/tokens: the ID, name, scopes,
creation, last use, expiry and whether the token is revoked. The tokens
themselves are never shown.`,
	Args: cobra.NoArgs,
	RunE: runTokenList,
}

func init() {
	tokenCmd.AddCommand(tokenListCmd)
}

func runTokenList(cmd *cobra.Command, args []string) (err error) {
	// Only the database path is used, so the configuration is not validated.
	cfg, err := config.Load(cfgFile)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	// Listing must not create a database, which could belong to the wrong user.
	if _, err := os.Stat(cfg.Database.Path); err != nil {
		return fmt.Errorf("failed to open %s: %w", cfg.Database.Path, err)
	}
	// Opening it can still create -wal and -shm files.
	files, err := databaseOwnership.prepare(cfg.Database.Path)
	if err != nil {
		return err
	}
	defer func() {
		if ferr := files.finish(); ferr != nil {
			err = errors.Join(err, ferr)
		}
	}()

	s, err := store.New(cfg.Database.Path)
	if err != nil {
		return fmt.Errorf("failed to open %s: %w", cfg.Database.Path, err)
	}
	defer s.Close()

	tokens, err := s.ListTokens()
	if err != nil {
		return fmt.Errorf("failed to list tokens: %w", err)
	}

	output, err := json.MarshalIndent(api.NewTokenInfos(tokens), "", "  ")
	if err != nil {
		return err
	}
	fmt.Fprintln(cmd.OutOrStdout(), string(output))
	return nil
}
