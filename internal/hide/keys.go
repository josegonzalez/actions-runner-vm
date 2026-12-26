package hide

import (
	"cmp"
	"regexp"
	"strings"
)

// Parts of a key. In a text such as JSON, a line break or a slash can be escaped, also
// more than once.
const (
	keyBreak = `(?:[\r\n]|\\+[nr]|%0[aAdD])`
	keySpace = `(?:[ \t]|` + keyBreak + `)*`
	keyChar  = `(?:[A-Za-z0-9+/=]|\\+/|\\+u00(?:2[bBfF]|3[dD]))`
	keyEnd   = `-----END [A-Z0-9 ]+-----`
)

var (
	beginMark = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]+-----`)
	endMark   = regexp.MustCompile(keyEnd)
	// What can follow the first mark or a part of a key: the other mark, a header, a whole
	// line, and a shorter one that has nothing else in its line
	keyFinish = regexp.MustCompile(`^` + keySpace + keyEnd)
	keyHeader = regexp.MustCompile(`^` + keySpace + `(?:Proc-Type|DEK-Info|Comment|Version|Hash|Charset|MessageID): [^\r\n\\"%]*`)
	keyLine   = regexp.MustCompile(`^` + keySpace + keyChar + `{20,}`)
	keyRest   = regexp.MustCompile(`^(` + keySpace + keyChar + `+)(?:$|[ \t]*` + keyBreak + `|\\*["']|` + keySpace + `-----END)`)
	// The lines before the second mark of a key whose start is missing
	keyBefore = regexp.MustCompile(`(?:` + keyChar + `{20,}` + keySpace + `)+(?:` + keyChar + `+` + keySpace + `)?$`)
	keyWhole  = regexp.MustCompile(`^[A-Za-z0-9+/=]+[ \t\r]*$`)
)

// keys finds keys, also without their start or their end. What stands between two marks
// and does not look like a key stays.
func keys(text string) []part {
	var parts []part
	for done := 0; ; {
		begin, end := beginMark.FindStringIndex(text[done:]), endMark.FindStringIndex(text[done:])
		switch {
		case begin == nil && end == nil:
			return parts
		case begin != nil && (end == nil || begin[0] < end[0]):
			start := done + begin[0]
			done += begin[1]
			done += keyLength(text[done:], lastLine(text[:start]))
			parts = append(parts, part{start, done, true})
		default:
			// The mark on its own can be part of a command
			if start := keyStart(text[done : done+end[0]]); start < end[0] {
				parts = append(parts, part{done + start, done + end[1], true})
			}
			done += end[1]
		}
	}
}

// keyLength returns how much of a text after the first mark belongs to the key. prefix is
// what stands before that mark, such as the time, and can be before the other lines too.
func keyLength(text, prefix string) int {
	length := 0
	for {
		start := length + skipPrefix(text[length:], prefix)
		rest := text[start:]
		if m := keyFinish.FindString(rest); m != "" {
			return start + len(m)
		}
		m := keyHeader.FindString(rest)
		if m == "" {
			m = keyLine.FindString(rest)
		}
		// After a prefix, the line after the headers is empty
		empty := strings.TrimRight(firstLine(rest), "\n")
		if m != "" || start > length && strings.TrimSpace(empty) == "" {
			length = start + len(cmp.Or(m, empty))
			continue
		}
		if m := keyRest.FindStringSubmatch(rest); m != nil {
			length = start + len(m[1])
			start = length + skipPrefix(text[length:], prefix)
			if m := keyFinish.FindString(text[start:]); m != "" {
				return start + len(m)
			}
		}
		return length
	}
}

// keyStart returns where the key starts whose second mark follows a text.
func keyStart(text string) int {
	start := len(text)
	if m := keyBefore.FindStringIndex(text); m != nil {
		start = m[0]
	}
	prefix := lastLine(text)
	if prefix == "" {
		return start
	}
	for line := len(text) - len(prefix); line > 0; {
		before := text[:line-1]
		line = len(before) - len(lastLine(before))
		if !samePrefix(before[line:], prefix) || !keyWhole.MatchString(before[line+len(prefix):]) {
			break
		}
		start = min(start, line+len(prefix))
	}
	return start
}

func firstLine(text string) string {
	if end := strings.IndexByte(text, '\n'); end >= 0 {
		return text[:end+1]
	}
	return text
}

func lastLine(text string) string { return text[strings.LastIndexByte(text, '\n')+1:] }

// skipPrefix returns the length of a line break and the prefix after it, or 0 if a text
// does not start with them.
func skipPrefix(text, prefix string) int {
	line := firstLine(text)
	if prefix == "" || !strings.HasSuffix(line, "\n") || strings.TrimSpace(line) != "" || !samePrefix(text[len(line):], prefix) {
		return 0
	}
	return len(line) + len(prefix)
}

// samePrefix reports whether a line starts like another one, apart from its digits.
func samePrefix(line, prefix string) bool {
	if len(line) < len(prefix) {
		return false
	}
	for i := range len(prefix) {
		a, b := line[i], prefix[i]
		if a != b && (a < '0' || a > '9' || b < '0' || b > '9') {
			return false
		}
	}
	return true
}
