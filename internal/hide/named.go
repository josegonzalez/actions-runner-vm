package hide

import (
	"regexp"
	"strings"
)

var (
	// A name, what stands between it and its value, and a quote before that
	secretName = regexp.MustCompile(`(?i)(?:token|password|passwd|passphrase|secret(?:[_-]?(?:access[_-]?)?key)?|api[_-]?key|account[_-]?key)` +
		`(\\*["']?(?:\s*[:=]\s*|\s+))(\\*["'])?`)
	// This follows a quote that ends a text, such as in "password=", but a value can
	// start with it too
	afterQuote  = regexp.MustCompile(`^(?:[\s,;)\]}]|\\+[nr])`)
	quoteOrLine = regexp.MustCompile(`\\*["']|[\r\n]`)
	// A value without quotes around it. A quote is a part of it only before a letter
	bareValue  = regexp.MustCompile(`^(?:[^\s"'\\]|(?:'|\\["'])[A-Za-z0-9]|\\[^\s"'bfnrt])+`)
	flagBefore = regexp.MustCompile(`(?i)--[a-z0-9-]*$`)
	// These values say something about a secret, or where it is
	harmless = regexp.MustCompile(`(?i)^(?:true|false|null|nil|none|read|write)?[\]}),;.]*$`)
	// In quotes, only a value that is a reference as a whole does
	harmlessQuoted = regexp.MustCompile(`(?is)^(?:\$[a-z_][a-z0-9_:.]*|\$\{.*\}|\$\(.*\)|%[a-z0-9_]+%|\*+|true|false|null|nil|none|read|write)?$`)
	// The parts of a path are shorter than a secret that happens to start with a slash
	pathValue = regexp.MustCompile(`^(?:\.{1,2}|~)?(?:/[A-Za-z0-9_.@-]{0,29})+[\]}),;:]*$`)
	lineBreak = regexp.MustCompile(`\\[nr]`)
)

const (
	// maxFlag is longer than the start of any flag that someone is likely to use, and
	// than the backslashes of any line break.
	maxFlag = 40
	// publicKey before a token makes it the name of a public value in .NET.
	publicKey = "PublicKey"
	// reference has what a value starts with that is no secret, but refers to one.
	reference = "$%<*{}[(=:"
	// longValue is the length from which on a value is a secret and not a word.
	longValue = 20
)

// named finds the values of names such as token or password. It also looks for names
// inside of a value, but reads each value only once.
func named(text string) []part {
	var parts []part
	hidden, bareEnd := 0, 0 // Where the last hidden value and the last one without quotes end
	open, read := map[string]bool{}, 0
	// inQuotes reports whether a quote in the same line is still open at a position
	inQuotes := func(quote string, at int) bool {
		for _, q := range quoteOrLine.FindAllString(text[read:at], -1) {
			if q == "\n" || q == "\r" {
				clear(open)
			} else {
				open[q] = !open[q]
			}
		}
		read = at
		return open[quote]
	}
	for _, m := range secretName.FindAllStringSubmatchIndex(text, -1) {
		name, value, start := m[0], m[3], m[1] // value has the quote, start does not
		between := text[m[2]:value]
		if start < hidden || name >= len(publicKey) && strings.EqualFold(text[name-len(publicKey):name], publicKey) {
			continue
		}
		// Only after a flag is a word a value
		if !strings.ContainsAny(between, ":=") && !flagBefore.MatchString(text[max(0, name-maxFlag):name]) {
			continue
		}

		if start > value {
			unsure := !strings.ContainsAny(between, `"'`) && afterQuote.MatchString(text[start:min(len(text), start+maxFlag)])
			if unsure && inQuotes(text[value:start], value) {
				continue
			}
			value := quotedValue(text[start:], text[value:start])
			if harmlessQuoted.MatchString(value) || pathValue.MatchString(value) {
				continue
			}
			if unsure {
				// The quote may end a text after all, so names in the value count too
				parts = append(parts, part{start, start + len(value), true})
				continue
			}
			hidden = start + len(value)
		} else {
			if start >= bareEnd {
				bareEnd = start + len(bareValue.FindString(text[start:]))
			}
			value := text[start:bareEnd]
			if value == "" || strings.IndexByte(reference, value[0]) >= 0 || harmless.MatchString(value) || pathValue.MatchString(value) {
				continue
			}
			// A sentence can have a word after a colon, such as token: missing
			if between != "=" && !strings.ContainsAny(between, `"'`) && len(value) < longValue && (len(value) < 8 || !strings.ContainsAny(value, "0123456789")) {
				continue
			}
			hidden = bareEnd
		}
		parts = append(parts, part{start, hidden, true})
	}
	return parts
}

// quotedValue returns the start of a text up to the quote that closes the given one,
// which can be escaped. Without such a quote in the same line, it is the rest of it.
func quotedValue(text, quote string) string {
	// How many strings are around the quoted one
	depth := 0
	for n := len(quote) - 1; n > 0; n /= 2 {
		depth++
	}
	backslashes, end := 0, 0
	for ; end < len(text) && text[end] != '\n' && text[end] != '\r'; end++ {
		if text[end] == '\\' {
			backslashes++
			continue
		}
		if text[end] == quote[len(quote)-1] && closes(backslashes, depth) {
			return text[:end-min(backslashes, len(quote)-1)]
		}
		backslashes = 0
	}
	if m := lineBreak.FindStringIndex(text[:end]); m != nil {
		end = m[0]
	}
	return text[:end]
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
