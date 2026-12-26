// Package hide keeps secrets out of what is printed.
package hide

import (
	"regexp"
	"strings"
	"unicode"
)

// Hidden replaces a secret.
const Hidden = "[hidden]"

var secretPatterns = []struct {
	pattern *regexp.Regexp
	with    string
}{
	{regexp.MustCompile(`-----BEGIN[\s\S]*?(-----END[^-]*-----|$)`), Hidden},
	// The tokens of GitHub, and signed ones that start with {" in Base64
	{regexp.MustCompile(`\b(gh[a-z]_|github_pat_|eyJ)[A-Za-z0-9_.=-]{8,}`), Hidden},
	{regexp.MustCompile(`\barvm_[0-9a-f]{64}`), Hidden},
	{regexp.MustCompile(`(?i)\b(bearer|token|remoteauth)( +|=)[A-Za-z0-9_.=+/-]{16,}`), "$1 " + Hidden},
	// Passwords in addresses, and names without one, which can be tokens. SSH needs
	// its user names, and does not take tokens
	{regexp.MustCompile(`(ssh://[^\s/@:"']*):[^\s/@"']*@`), "$1@"},
	{regexp.MustCompile(`\b((?:https?|tcp|unix)://)[^\s/@"']*@`), "$1"},
	{regexp.MustCompile(`(https?://[^\s?"']*)\?[^\s"']*`), "$1"},
}

// Secrets hides what looks like a secret in a text.
func Secrets(text string) string {
	for _, p := range secretPatterns {
		text = p.pattern.ReplaceAllString(text, p.with)
	}
	return text
}

var giteaToken = regexp.MustCompile(`^[0-9a-f]{40}$`)

// IsGiteaToken reports whether a value looks like a token that Gitea created. It can
// be set by mistake where a path belongs.
func IsGiteaToken(value string) bool { return giteaToken.MatchString(strings.TrimSpace(value)) }

// maxPath is longer than any path that someone is likely to use.
const maxPath = 400

// IsPath reports whether a value looks like a path, and not like a secret or the
// contents of the file. An empty one is fine.
func IsPath(value string) bool {
	return len(value) <= maxPath && !strings.HasPrefix(value, "#") && !strings.Contains(value, ": ") &&
		!strings.ContainsFunc(value, func(r rune) bool { return !unicode.IsPrint(r) }) &&
		!IsGiteaToken(value) && Secrets(value) == value
}
