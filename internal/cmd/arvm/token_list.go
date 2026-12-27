package arvm

import (
	"errors"
	"fmt"

	"github.com/josegonzalez/actions-runner-vm/internal/api"
	"github.com/josegonzalez/actions-runner-vm/internal/cmd/jsonoutput"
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
	cfg, _, err := loadConfig(cmd)
	if err != nil {
		return err
	}

	s, closeStore, err := openExisting(cfg.Database.Path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, closeStore()) }()

	tokens, err := s.ListTokens()
	if err != nil {
		return fmt.Errorf("failed to list tokens: %w", err)
	}

	return jsonoutput.Write(cmd.OutOrStdout(), api.NewTokenInfos(tokens))
}
