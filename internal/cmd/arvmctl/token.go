package arvmctl

import (
	"encoding/json"
	"fmt"

	"github.com/josegonzalez/actions-runner-vm/pkg/client"
	"github.com/spf13/cobra"
)

var tokenCmd = &cobra.Command{
	Use:   "token",
	Short: "Manage API tokens",
	Long: `Commands for managing API tokens. They need a token with the admin scope.
Create the first one with "arvm token create" on the host of the server.`,
}

var tokenCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a new API token",
	Args:  cobra.NoArgs,
	RunE:  runTokenCreate,
}

var tokenListCmd = &cobra.Command{
	Use:   "list",
	Short: "List API tokens",
	Long: `List every API token, oldest first, with its ID, name, scopes, creation,
last use, expiry and whether it is revoked. The tokens themselves are never
shown.`,
	Args: cobra.NoArgs,
	RunE: runTokenList,
}

var tokenRevokeCmd = &cobra.Command{
	Use:   "revoke <token-id>",
	Short: "Revoke an API token",
	Args:  cobra.ExactArgs(1),
	RunE:  runTokenRevoke,
}

var (
	tokenName   string
	tokenScopes []string
)

func init() {
	rootCmd.AddCommand(tokenCmd)
	tokenCmd.AddCommand(tokenCreateCmd)
	tokenCmd.AddCommand(tokenListCmd)
	tokenCmd.AddCommand(tokenRevokeCmd)

	tokenCreateCmd.Flags().StringVarP(&tokenName, "name", "n", "", "token name")
	tokenCreateCmd.Flags().StringSliceVarP(&tokenScopes, "scope", "", []string{"read"}, "token scopes (read, write, admin)")
}

func runTokenCreate(cmd *cobra.Command, args []string) error {
	c := client.New(serverURL, apiToken)
	token, err := c.CreateToken(cmd.Context(), tokenName, tokenScopes)
	if err != nil {
		return fmt.Errorf("failed to create token: %w", err)
	}

	fmt.Printf("Token ID: %s\n", token.ID)
	fmt.Printf("Token: %s\n", token.Token)
	fmt.Println("Save this token - it will not be shown again.")
	return nil
}

func runTokenList(cmd *cobra.Command, args []string) error {
	c := client.New(serverURL, apiToken)
	tokens, err := c.ListTokens(cmd.Context())
	if err != nil {
		return fmt.Errorf("failed to list tokens: %w", err)
	}

	output, err := json.MarshalIndent(tokens, "", "  ")
	if err != nil {
		return err
	}
	fmt.Fprintln(cmd.OutOrStdout(), string(output))
	return nil
}

func runTokenRevoke(cmd *cobra.Command, args []string) error {
	c := client.New(serverURL, apiToken)
	if err := c.RevokeToken(cmd.Context(), args[0]); err != nil {
		return fmt.Errorf("failed to revoke token: %w", err)
	}
	fmt.Printf("Token %s revoked\n", args[0])
	return nil
}
