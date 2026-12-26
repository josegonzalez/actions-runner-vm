package arvm

import (
	"errors"
	"fmt"

	"github.com/josegonzalez/actions-runner-vm/internal/notify"
	"github.com/spf13/cobra"
)

var webhookCmd = &cobra.Command{
	Use:   "webhook",
	Short: "Test the webhook for messages about problems",
}

var webhookTestCmd = &cobra.Command{
	Use:   "test",
	Short: "Send one test message to the webhook",
	Long: `Send one test message to notifications.webhook_url in the configuration, in the
same way as the server. The server may be running. If that fails, the error does
not contain the address, since it is a secret.`,
	Args: cobra.NoArgs,
	RunE: runWebhookTest,
}

func init() {
	webhookCmd.AddCommand(webhookTestCmd)
	rootCmd.AddCommand(webhookCmd)
}

func runWebhookTest(cmd *cobra.Command, _ []string) error {
	cfg, _, err := loadConfig(cmd)
	if err != nil {
		return err
	}
	cmd.SilenceUsage = true // The errors from here on are not about how the command is used
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}
	if cfg.Notifications.WebhookURL == "" {
		return errors.New("notifications.webhook_url is not set, so arvm sends no messages")
	}
	if text := cfg.Notifications.Warning(); text != "" {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Warning: "+text)
	}
	if err := notify.Send(cmd.Context(), cfg.Notifications.WebhookURL, notify.Message([]string{"This is a test message."})); err != nil {
		return fmt.Errorf("failed to send the message: %w", err)
	}
	_, err = fmt.Fprintln(cmd.OutOrStdout(), "The webhook accepted a test message. Look whether it arrived.")
	return err
}
