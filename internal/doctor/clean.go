package doctor

import (
	"regexp"
	"slices"
	"strings"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
)

const hidden = "[hidden]"

// minSecret is the length from which a part of a secret is hidden. Shorter ones,
// such as the last line of a key, could be a part of any word.
const minSecret = 8

var secretPatterns = []struct {
	pattern *regexp.Regexp
	with    string
}{
	{regexp.MustCompile(`-----BEGIN[\s\S]*?(-----END[^-]*-----|$)`), hidden},
	// The tokens of GitHub, and signed ones that start with {" in Base64
	{regexp.MustCompile(`\b(gh[a-z]_|github_pat_|eyJ)[A-Za-z0-9_.=-]{8,}`), hidden},
	{regexp.MustCompile(`\barvm_[0-9a-f]{64}`), hidden},
	{regexp.MustCompile(`(?i)\b(bearer|token|remoteauth)( +|=)[A-Za-z0-9_.=+/-]{16,}`), "$1 " + hidden},
	// Passwords in addresses, and names without one, which can be tokens. SSH needs
	// its user names, and does not take tokens
	{regexp.MustCompile(`(ssh://[^\s/@:"']*):[^\s/@"']*@`), "$1@"},
	{regexp.MustCompile(`\b((?:https?|tcp|unix)://)[^\s/@"']*@`), "$1"},
	{regexp.MustCompile(`(https?://[^\s?"']*)\?[^\s"']*`), "$1"},
}

// addSecret hides a text, and each of its lines, in everything that is printed.
func (d *doctor) addSecret(secret string) {
	for _, line := range append([]string{secret}, strings.Split(secret, "\n")...) {
		if line = strings.TrimSpace(line); len(line) >= minSecret {
			d.secrets = append(d.secrets, line)
		}
	}
}

func (d *doctor) addConfigSecrets(cfg *config.Config) {
	d.addSecret(cfg.GitHub.PrivateKey)
	d.addSecret(cfg.Gitea.Token)
	if holdsKey(cfg.GitHub.PrivateKeyPath) {
		d.addSecret(cfg.GitHub.PrivateKeyPath)
	}
}

// holdsKey reports whether a path is a key that was given instead of its path.
func holdsKey(path string) bool {
	return strings.Contains(path, "-----BEGIN") || strings.Contains(path, "\n")
}

// clean returns text as one line without secrets and characters that control a
// terminal.
func (d *doctor) clean(text string) string { return d.Printable(d.oneLine(text)) }

// cleanFix is like clean, but keeps the whole text, since a command that is cut off
// can do something else.
func (d *doctor) cleanFix(text string) string {
	var fix strings.Builder
	for part := range slices.Chunk([]rune(d.oneLine(text)), 100) {
		fix.WriteString(d.Printable(string(part)))
	}
	return fix.String()
}

func (d *doctor) oneLine(text string) string {
	for _, secret := range d.secrets {
		text = strings.ReplaceAll(text, secret, hidden)
	}
	for _, p := range secretPatterns {
		text = p.pattern.ReplaceAllString(text, p.with)
	}

	var lines []string
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	text = strings.ReplaceAll(strings.Join(lines, "; "), ":; ", ": ")
	return strings.ReplaceAll(text, "\t", " ")
}
