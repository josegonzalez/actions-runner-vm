package config

import (
	"strings"
	"testing"
)

func TestWebhookURL(t *testing.T) {
	for _, tt := range []struct {
		value          string
		valid, warning bool
	}{
		{"", true, false},
		{"https://hooks.example.com/XXXX", true, false},
		{"HTTPS://hooks.example.com/XXXX?a=b", true, false},
		{"http://hooks.example.com/XXXX", true, true},
		{"http://192.168.1.2:8080/XXXX", true, true},
		{"http://localhost.example.com/XXXX", true, true},
		{"http://localhost:8080/XXXX", true, false},
		{"http://LOCALHOST./XXXX", true, false},
		{"http://127.0.0.2/XXXX", true, false},
		{"http://[::1]:80/XXXX", true, false},
		{"hooks.example.com/XXXX", false, false},
		{"ftp://hooks.example.com/XXXX", false, false},
		{"https:///XXXX", false, false},
		{"https://:443/XXXX", false, false},
		{" https://hooks.example.com/XXXX", false, false},
		{"https://hooks.example.com/XXXX\n", false, false},
		{"https://hooks.example.com:XXXX/", false, false},
	} {
		cfg := parse(t, reloadBase)
		cfg.Notifications.WebhookURL = tt.value
		err := cfg.Validate()
		if (err == nil) != tt.valid {
			t.Errorf("%q: unexpected result %v", tt.value, err)
		}
		if err != nil && (!strings.Contains(err.Error(), "notifications.webhook_url") || strings.Contains(err.Error(), "XXXX") || strings.Contains(err.Error(), "example.com")) {
			t.Errorf("%q: expected an error with the setting and without its value, got %v", tt.value, err)
		}
		if got := cfg.Notifications.Warning(); (got != "") != tt.warning || strings.Contains(got, "XXXX") || strings.Contains(got, "example.com") {
			t.Errorf("%q: unexpected warning %q", tt.value, got)
		}
	}
}
