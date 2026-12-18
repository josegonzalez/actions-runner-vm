package version

import (
	"regexp"
	"testing"
)

func TestDefault(t *testing.T) {
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(Default) {
		t.Errorf("Expected a semantic version, got %q", Default)
	}
}

func TestParseWithDigest(t *testing.T) {
	got := parse("# comment\nFROM ghcr.io/actions/actions-runner:2.400.0@sha256:abc\n")
	if got != "2.400.0" {
		t.Errorf("Expected 2.400.0, got %q", got)
	}
}
