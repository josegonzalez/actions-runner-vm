// Package hide keeps secrets out of what is printed.
package hide

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// Hidden replaces a secret.
const Hidden = "[hidden]"

// Parts of patterns. A text can have JSON, in which a line break is written as \n, and
// a slash can be written as \/. An address ends at a space or a quote, but not at an
// escaped quote.
const (
	// before is what can stand right before a secret that starts with a word, such as
	// the end of a color or of an escaped character.
	before = `(\b|_|\\[bfnrt]|\\u[0-9a-fA-F]{4}|%[0-9a-fA-F]{2}|\[[0-9;:]*[A-Za-z])`
	// slashes are those after the scheme of an address.
	slashes = `\\?/\\?/`
	// login is a user name, a password or both in an address.
	login = `(?:[^\s/"'\\]|\\[^\s/])*`
	// user and slashed are a user name and a password with a slash. It should be
	// written as %2F, and is not a port and a path.
	user    = `[^\s/@:"'\\[]*`
	slashed = `:[0-9]*[^0-9\s/@"'\\][^\s@"'\\]*`
	// web are schemes whose user names can be tokens, and other ones have names that
	// say something.
	web   = `(?:https?|tcp|unix):` + slashes
	other = `(?:ssh|sftp|ftps?|git|wss?|socks[45][ah]?|postgres(?:ql)?|mysql|mariadb|mongodb(?:\+srv)?|rediss?|amqps?|ldaps?|smtps?):` + slashes
	word  = `(?:bearer|token|remoteauth)(?: +|=)`
	value = `[A-Za-z0-9_.=+/-]{16,}`
	// rest is what is left of an address.
	rest = `(?:[^\s"\\]|\\\S|\\$)*`
)

// Each pattern hides what follows its first group, up to the end of the match or up to
// its second group.
var (
	addressPatterns = []*regexp.Regexp{
		// Passwords, and names in addresses of the web
		regexp.MustCompile(`(?i)(` + web + `)` + login + `\\?@`),
		regexp.MustCompile(`(?i)(` + web + `)` + user + slashed + `\\?@`),
		regexp.MustCompile(`(?i)(` + other + user + `):` + login + `\\?(@)`),
		regexp.MustCompile(`(?i)(` + other + user + `)` + slashed + `\\?(@)`),
		// The query, and what stands after a # if it has values too
		regexp.MustCompile(`(?i)(https?:` + slashes + `(?:[^\s?"\\]|\\[^\s?])*\\?)\?` + rest),
		regexp.MustCompile(`(?i)(https?:` + slashes + `(?:[^\s#"\\]|\\\S)*)#(?:[^\s="\\]|\\\S)*=` + rest),
	}
	tokenPatterns = []*regexp.Regexp{
		// The tokens of GitHub, which are found after any character if they are long enough
		regexp.MustCompile(`()(?:gh[a-z]_|github_pat_)[A-Za-z0-9_.=-]*[A-Za-z0-9]{20}[A-Za-z0-9_.=-]*`),
		// Shorter ones, and signed ones that start with {" in Base64
		regexp.MustCompile(before + `(?:gh[a-z]_|github_pat_|eyJ)[A-Za-z0-9_.=-]{8,}`),
		regexp.MustCompile(`()arvm_[0-9a-f]{64}`),
		// A value can end with the next of these words
		longest(`(?i)(` + before + word + `)` + value + `(?:` + word + value + `)*`),
		regexp.MustCompile(`(?i)(authorization\\*["']?\s*[:=]\s*\\*["']?(?:basic|bearer|token) +)[A-Za-z0-9_.=+/-]{6,}`),
	}
)

// part is a part of a text that is hidden. Without a mark, nothing replaces it.
type part struct {
	start, end int
	mark       bool
}

// Secrets hides what looks like a secret in a text. All of it is searched for in the same
// text, since a secret that is hidden first could be what another one is recognized by.
func Secrets(text string) string {
	parts := append(keys(text), named(text)...)
	add := func(patterns []*regexp.Regexp, mark bool) {
		for _, pattern := range patterns {
			for _, m := range pattern.FindAllStringSubmatchIndex(text, -1) {
				end := m[1]
				if !mark && len(m) > 4 {
					end = m[4]
				}
				parts = append(parts, part{m[3], end, mark})
			}
		}
	}
	add(addressPatterns, false)
	add(tokenPatterns, true)
	if len(parts) == 0 {
		return text
	}

	slices.SortFunc(parts, func(a, b part) int { return cmp.Or(a.start-b.start, b.end-a.end) })
	var clean strings.Builder
	done := 0
	write := func(p part) {
		clean.WriteString(text[done:p.start])
		if p.mark {
			clean.WriteString(Hidden)
		}
		done = p.end
	}
	current := parts[0]
	for _, p := range parts[1:] {
		switch {
		case p.start >= current.end:
			write(current)
			current = p
		case p.end > current.end:
			current.end = p.end
			current.mark = current.mark || p.mark
		}
	}
	write(current)
	return clean.String() + text[done:]
}

var giteaToken = regexp.MustCompile(`^[0-9a-f]{40}$`)

// IsGiteaToken reports whether a value looks like a token that Gitea created. It can
// be set by mistake where a path belongs.
func IsGiteaToken(value string) bool { return giteaToken.MatchString(strings.TrimSpace(value)) }

// maxPath is longer than any path that someone is likely to use.
const maxPath = 400

// notPath matches secrets that are given instead of a path. It is stricter than
// Secrets, which may hide a part of an unusual path.
var notPath = regexp.MustCompile(`-----BEGIN|\b(?:gh[a-z]_|github_pat_|eyJ)[A-Za-z0-9_.=-]{8}|\barvm_[0-9a-f]{64}|` +
	`(?i:\b(?:bearer|token|remoteauth)(?: +|=)[A-Za-z0-9_.=+/-]{16}|(?:https?|tcp|unix)://[^\s/]*@|ssh://[^\s/@:]*:[^\s/]*@|https?://\S*\?)`)

// IsPath reports whether a value looks like a path, and not like a secret or the
// contents of the file. An empty one is fine.
func IsPath(value string) bool {
	return len(value) <= maxPath && !strings.HasPrefix(value, "#") && !strings.Contains(value, ": ") &&
		!strings.ContainsFunc(value, func(r rune) bool { return !unicode.IsPrint(r) }) &&
		!IsGiteaToken(value) && !notPath.MatchString(value)
}
