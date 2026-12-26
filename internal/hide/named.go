package hide

import (
	"regexp"
	"strings"
)

var (
	// A name and what stands between it and its value, which can start with a quote
	secretName = regexp.MustCompile(`(?i)(?:token|password|passwd|passphrase|secret(?:[_-]?(?:access[_-]?)?key)?|api[_-]?key|account[_-]?key)` +
		`(\\*["']?(?:\s*[:=]\s*|\s+)(\\*["'])?)`)
	// A value without quotes around it. A quote is a part of it only before a letter
	bareValue  = regexp.MustCompile(`^(?:[^\s"'\\]|(?:'|\\["'])[A-Za-z0-9]|\\[^\s"'bfnrt])+`)
	flagBefore = regexp.MustCompile(`(?i)--[a-z0-9-]*$`)
	digit      = regexp.MustCompile(`[0-9]`)
	// These values say something about a secret, or where it is
	harmless = regexp.MustCompile(`(?i)^(?:[$%<*{}\[(=:].*|(?:true|false|null|nil|none|read|write)?[\]}),;.]*)$`)
	// In quotes, only a value that is a reference as a whole does
	harmlessQuoted = regexp.MustCompile(`(?is)^(?:\$[a-z_][a-z0-9_:.]*|\$\{.*\}|\$\(.*\)|%[a-z0-9_]+%|\*+|true|false|null|nil|none|read|write)?$`)
	// The parts of a path are shorter than a secret that happens to start with a slash
	pathValue = regexp.MustCompile(`^(?:\.{1,2}|~)?(?:/[A-Za-z0-9_.@-]{0,29})+[\]}),;:]*$`)
	lineBreak = regexp.MustCompile(`[\r\n]|\\[nr]`)
)

const (
	// maxFlag is longer than the start of any flag that someone is likely to use.
	maxFlag = 40
	// publicKey before a token makes it the name of a public value in .NET.
	publicKey = "PublicKey"
)

// named finds the values of names such as token or password.
func named(text string) []part {
	var parts []part
	for next := 0; ; {
		m := secretName.FindStringSubmatchIndex(text[next:])
		if m == nil {
			return parts
		}
		name, start, between := next+m[0], next+m[1], text[next+m[2]:next+m[3]]
		next = start
		if name >= len(publicKey) && strings.EqualFold(text[name-len(publicKey):name], publicKey) {
			continue
		}
		// Only after a flag is a word a value
		if !strings.ContainsAny(between, ":=") && !flagBefore.MatchString(text[max(0, name-maxFlag):name]) {
			continue
		}

		var value string
		if m[4] >= 0 {
			value = quotedValue(text[start:], text[start-(m[5]-m[4]):start])
			if harmlessQuoted.MatchString(value) || pathValue.MatchString(value) {
				continue
			}
		} else {
			value = bareValue.FindString(text[start:])
			next += len(value)
			// A sentence can have a word after a colon, such as token: missing
			likely := strings.ContainsAny(between, `"'`) || between == "=" || len(value) >= 20 || len(value) >= 8 && digit.MatchString(value)
			if !likely || harmless.MatchString(value) || pathValue.MatchString(value) {
				continue
			}
		}
		next = start + len(value)
		parts = append(parts, part{start, next, true})
	}
}

// quotedValue returns the start of a text up to the quote that closes the given one,
// which can be escaped. Without such a quote in the same line, it is the rest of it.
func quotedValue(text, quote string) string {
	if end := strings.IndexAny(text, "\r\n"); end >= 0 {
		text = text[:end]
	}
	// How many strings are around the quoted one
	depth := 0
	for n := len(quote) - 1; n > 0; n /= 2 {
		depth++
	}
	backslashes := 0
	for i := range len(text) {
		if text[i] == '\\' {
			backslashes++
			continue
		}
		if text[i] == quote[len(quote)-1] && closes(backslashes, depth) {
			return text[:i-min(backslashes, len(quote)-1)]
		}
		backslashes = 0
	}
	if end := lineBreak.FindStringIndex(text); end != nil {
		return text[:end[0]]
	}
	return text
}

// closes reports whether a quote after some backslashes ends a string within a number of
// other strings, or one of those.
func closes(backslashes, depth int) bool {
	for ; backslashes%2 != 0; backslashes /= 2 {
		if depth == 0 {
			return false
		}
		depth--
	}
	return true
}
