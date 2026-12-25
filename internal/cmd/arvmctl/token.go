package arvmctl

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/cmd/jsonoutput"
	"github.com/josegonzalez/actions-runner-vm/internal/duration"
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
	tokenName      string
	tokenScopes    []string
	tokenExpiresIn string
)

func init() {
	rootCmd.AddCommand(tokenCmd)
	tokenCmd.AddCommand(tokenCreateCmd)
	tokenCmd.AddCommand(tokenListCmd)
	tokenCmd.AddCommand(tokenRevokeCmd)

	tokenCreateCmd.Flags().StringVarP(&tokenName, "name", "n", "", "token name")
	tokenCreateCmd.Flags().StringSliceVarP(&tokenScopes, "scope", "", []string{"read"}, "token scopes (read, write, admin)")
	tokenCreateCmd.Flags().StringVar(&tokenExpiresIn, "expires-in", "", "how long the token is valid, as a duration such as 90m, 12h, 7d or 1d12h (default forever)")
}

func runTokenCreate(cmd *cobra.Command, args []string) (err error) {
	// An empty value, such as from an unset variable, must not create a token
	// that never expires.
	var expiresIn time.Duration
	if cmd.Flags().Changed("expires-in") {
		expiresIn, err = duration.ParseLifetime(tokenExpiresIn)
		if err != nil {
			return fmt.Errorf("invalid --expires-in: %w", err)
		}
	}

	c := client.New(serverURL, apiToken)
	token, err := c.CreateToken(cmd.Context(), tokenName, tokenScopes, expiresIn)
	if errors.Is(err, client.ErrTokenMayExist) {
		cmd.SilenceUsage = true // It would hide the hint
		return fmt.Errorf("failed to create token: %w; if arvmctl token list shows it, revoke it", err)
	}
	if err != nil {
		return fmt.Errorf("failed to create token: %w", err)
	}

	if !printableASCII(token.ID) || !printableASCII(token.Token) {
		return errors.New("the server sent an ID or token with characters that cannot be printed, so the token is not shown; find it with arvmctl token list and revoke it")
	}

	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "Token ID: %s\n", token.ID)
	if expiresIn > 0 && token.ExpiresAt.IsZero() {
		cmd.SilenceUsage = true // It would hide the ID
		return errors.New("the server created a token without an end, so the token is not shown: revoke it by its ID with arvmctl token revoke")
	}
	fmt.Fprintf(out, "Token: %s\n", token.Token)
	if !token.ExpiresAt.IsZero() {
		fmt.Fprintf(out, "Expires: %s\n", token.ExpiresAt.UTC().Format(time.RFC3339))
	}
	fmt.Fprintln(out, "Save this token - it will not be shown again.")
	return nil
}

func printableASCII(text string) bool {
	return !strings.ContainsFunc(text, func(r rune) bool { return r < ' ' || r > '~' })
}

func runTokenList(cmd *cobra.Command, args []string) error {
	c := client.New(serverURL, apiToken)
	tokens, err := c.ListTokens(cmd.Context())
	if err != nil {
		return fmt.Errorf("failed to list tokens: %w", err)
	}

	return jsonoutput.Write(cmd.OutOrStdout(), tokens)
}

func runTokenRevoke(cmd *cobra.Command, args []string) error {
	c := client.New(serverURL, apiToken)
	if err := c.RevokeToken(cmd.Context(), args[0]); err != nil {
		return fmt.Errorf("failed to revoke token: %w", err)
	}
	fmt.Printf("Token %s revoked\n", args[0])
	return nil
}
