// Package hide keeps secrets out of what is printed.
package hide

import (
	"regexp"
	"strings"
	"unicode"
)

// Hidden replaces a secret.
const Hidden = "[hidden]"

// Parts of patterns. A text can have JSON, in which a line break is written as \n, and
// a slash can be written as \/. An address ends at a space or a quote, but not at an
// escaped quote.
const (
	// before is what can stand right before a secret that starts with a word.
	before = `(\b|_|\\[bfnrt]|\\u[0-9a-fA-F]{4})`
	// slashes are those after the scheme of an address.
	slashes = `\\?/\\?/`
	// login is a user name, a password or both in an address.
	login = `(?:[^\s/"'\\]|\\[^\s/])*`
	// user and slashed are a user name and a password with a slash. It should be
	// written as %2F, and is not a port and a path.
	user    = `[^\s/@:"'\\]*`
	slashed = `:[0-9]*[^0-9\s/@"'\\][^\s@"'\\]*`
	// web are schemes whose user names can be tokens, and other ones have names that
	// say something.
	web   = `(?:https?|tcp|unix):` + slashes
	other = `(?:ssh|sftp|ftps?|git|wss?|socks[45][ah]?|postgres(?:ql)?|mysql|mariadb|mongodb(?:\+srv)?|rediss?|amqps?|ldaps?|smtps?):` + slashes
	// rest is what is left of an address.
	rest = `(?:[^\s"\\]|\\\S|\\$)*`
	// line is a character of a key, and space is between its lines.
	line  = `[A-Za-z0-9+/=]`
	space = `(?:\s|\\[nr])+`
)

var secretPatterns = []struct {
	pattern *regexp.Regexp
	with    string
}{
	// Keys, also without their end or their start. A key has no two dashes in a row, so
	// what is between marks that do not belong together stays
	{regexp.MustCompile(`-----BEGIN [A-Z0-9 ]+-----(?:[^-]|-[^-])*-----END [A-Z0-9 ]+-----`), Hidden},
	{regexp.MustCompile(`-----BEGIN [A-Z0-9 ]+-----(?:` + space + line + `{20,})*(?:` + space + line + `*)?`), Hidden},
	{regexp.MustCompile(`(?:` + line + `{20,}` + space + `)+(?:` + line + `+` + space + `)?-----END [A-Z0-9 ]+-----`), Hidden},
	// The tokens of GitHub, and signed ones that start with {" in Base64
	{regexp.MustCompile(before + `(gh[a-z]_|github_pat_|eyJ)[A-Za-z0-9_.=-]{8,}`), "${1}" + Hidden},
	{regexp.MustCompile(`arvm_[0-9a-f]{64}`), Hidden},
	{regexp.MustCompile(`(?i)` + before + `(bearer|token|remoteauth)( +|=)[A-Za-z0-9_.=+/-]{16,}`), "${1}${2} " + Hidden},
	{regexp.MustCompile(`(?i)(authorization\\*["']?\s*[:=]\s*\\*["']?(?:basic|bearer|token) +)[A-Za-z0-9_.=+/-]{6,}`), "${1}" + Hidden},
	// Passwords in addresses, and names in those of the web
	{regexp.MustCompile(`(?i)(` + web + `)` + login + `@`), "${1}"},
	{regexp.MustCompile(`(?i)(` + web + `)` + user + slashed + `@`), "${1}"},
	{regexp.MustCompile(`(?i)(` + other + user + `):` + login + `@`), "${1}@"},
	{regexp.MustCompile(`(?i)(` + other + user + `)` + slashed + `@`), "${1}@"},
	// The query of an address, and what stands after a # if it has values too
	{regexp.MustCompile(`(?i)(https?:` + slashes + `(?:[^\s?"\\]|\\\S)*)\?` + rest), "${1}"},
	{regexp.MustCompile(`(?i)(https?:` + slashes + `(?:[^\s#"\\]|\\\S)*)#(?:[^\s="\\]|\\\S)*=` + rest), "${1}"},
}

// Secrets hides what looks like a secret in a text.
func Secrets(text string) string {
	for _, p := range secretPatterns {
		text = p.pattern.ReplaceAllString(text, p.with)
	}
	return named(text)
}

var (
	// A name, what stands after it, and a value
	namedSecret = regexp.MustCompile(`(?i)(?:token|password|passwd|secret|api[_-]?key)(\\*["']?(?:\s*[:=]\s*|\s+)\\*["']?)((?:[^\s"'\\]|\\[^\s"'bfnrt])+)`)
	flagBefore  = regexp.MustCompile(`(?i)--[a-z0-9-]*$`)
	// These values say something about a secret, or where it is
	harmless = regexp.MustCompile(`(?i)^(?:[$%<*{}\[(=:].*|(?:true|false|null|nil|none|read|write)?[\]}),;.]*)$`)
	digit    = regexp.MustCompile(`[0-9]`)
)

// maxFlag is longer than the start of any flag that someone is likely to use.
const maxFlag = 40

// named hides the values of names such as token or password.
func named(text string) string {
	var clean strings.Builder
	done := 0
	for _, m := range namedSecret.FindAllStringSubmatchIndex(text, -1) {
		between, value := text[m[2]:m[3]], text[m[4]:m[5]]
		assigned := strings.ContainsAny(between, `"'`) || between == "="
		if !strings.ContainsAny(between, ":=") {
			// Only after a flag is a word a value
			if !flagBefore.MatchString(text[max(0, m[0]-maxFlag):m[0]]) {
				continue
			}
		}
		// A sentence can have a word after a colon, such as token: missing
		likely := assigned || len(value) >= 20 || len(value) >= 8 && digit.MatchString(value)
		if !likely || harmless.MatchString(value) {
			continue
		}
		clean.WriteString(text[done:m[4]] + Hidden)
		done = m[5]
	}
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
