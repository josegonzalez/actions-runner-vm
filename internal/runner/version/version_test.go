package version

import (
	"regexp"
	"testing"
)

func TestDefault(t *testing.T) {
	for _, version := range []string{Default, Gitea} {
		if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(version) {
			t.Errorf("Expected a semantic version, got %q", version)
		}
	}
}

func TestParseWithDigest(t *testing.T) {
	for image, contents := range map[string]string{
		image:      "# comment\nFROM ghcr.io/actions/actions-runner:2.400.0@sha256:abc\n",
		giteaImage: "# comment\nFROM docker.io/gitea/runner:2.400.0@sha256:abc\n",
	} {
		if got := parse(contents, image); got != "2.400.0" {
			t.Errorf("Expected 2.400.0 for %s, got %q", image, got)
		}
	}
}
