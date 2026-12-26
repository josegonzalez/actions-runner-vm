package config

import (
	"errors"
	"net"
	"net/url"
	"strings"
)

// NotificationsConfig contains settings for messages about problems.
type NotificationsConfig struct {
	// The http or https address that gets the messages as JSON, such as an incoming webhook
	// of Slack. Treat it as a secret. arvm sends nothing if it is not set. A change needs a
	// restart
	WebhookURL string `yaml:"webhook_url" toml:"webhook_url" json:"webhook_url"`
}

// parse returns the address, or nil without one. The error does not contain it, since
// anyone who knows it can send messages.
func (c NotificationsConfig) parse() (*url.URL, error) {
	if c.WebhookURL == "" {
		return nil, nil
	}
	u, err := url.Parse(c.WebhookURL)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" {
		return nil, errors.New("notifications.webhook_url must be a complete address that starts with https:// or http://")
	}
	return u, nil
}

// Warning returns a text if the address leaves this machine without encryption, and
// nothing otherwise. The address must be valid.
func (c NotificationsConfig) Warning() string {
	u, err := c.parse()
	if err != nil || u == nil || u.Scheme != "http" {
		return ""
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if ip := net.ParseIP(host); host == "localhost" || ip != nil && ip.IsLoopback() {
		return ""
	}
	return "notifications.webhook_url starts with http://, so others in the network can read the address and the messages"
}
