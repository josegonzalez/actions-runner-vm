package hide

import (
	"strings"
	"testing"
)

func TestSecrets(t *testing.T) {
	for text, want := range map[string]string{
		"open ghs_0123456789: failed": "open " + Hidden + ": failed",
		"https://bob:x@host/a?key=x":  "https://host/a",
		"/etc/arvm/setup.sh":          "/etc/arvm/setup.sh",
	} {
		if got := Secrets(text); got != want {
			t.Errorf("Expected %q, got %q", want, got)
		}
	}
}

func TestIsPath(t *testing.T) {
	token := strings.Repeat("0123456789", 4)
	for value, want := range map[string]bool{
		"":                         true,
		"/etc/arvm/my setup.sh":    true,
		"setup.sh":                 true,
		"/etc/" + token:            true,
		token:                      false,
		token + "\n":               false,
		"#!/bin/sh":                false,
		"password: x":              false,
		"a\nb":                     false,
		"ghp_0123456789":           false,
		"https://user@example.com": false,
		strings.Repeat("a", 401):   false,
	} {
		if got := IsPath(value); got != want {
			t.Errorf("Expected %t for %q, got %t", want, value, got)
		}
	}
}
