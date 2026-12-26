package hide

import "regexp"

// maxKey is longer than the lines of any usual key.
const maxKey = 16 << 10

// Parts of the lines of a key. In a text such as JSON, a line break, a slash or a color
// can be escaped, also more than once.
const (
	keyBreak = `(?:[\r\n]|\\+[nr]|\\+u000[aAdD]|%0[aAdD])`
	keyColor = `(?:\x1b|\\+(?:u001[bB]|x1[bB]|033|e))?\[[0-9;]*m`
	keyQuote = `\\*["'],?(?:[ \t]*\+)?`
	keySpace = `(?:[ \t?]|` + keyBreak + `|` + keyColor + `|` + keyQuote + `)*`
	keyChar  = `(?:[A-Za-z0-9+/=]|\\+/|\\+u00(?:2[bBfF]|3[dD])|%2[bBfF]|%3[dD])`
	anyLabel = `(?:[A-Za-z0-9 +]|-[A-Za-z0-9]|%20|\\+u0020)*`
	// keyPrefix is what can stand before each line, such as the time.
	keyPrefix = `(?:[^\r\n\\]*[ \t])?`
	keyHeader = `(?:Proc-Type|DEK-Info|Comment|Version|Hash|Charset|MessageID): [^\r\n\\"%]*(?:[\r\n]` + keyPrefix + `)?`
	keyLines  = `(?:` + keySpace + keyPrefix + `(?:` + keyHeader + `|` + keyChar + `{20,}))*`
	// keyLast is a shorter line at the end.
	keyLast = keySpace + `(?:` + keyChar + `+|` + keyPrefix + keyChar + `*=)`
	// keyStop is what stands before the next mark or the end of the text. A line that
	// looks like the prefix of a mark is hidden with it.
	keyStop = keySpace + `(?:[\r\n]` + keyPrefix + `)?$`
)

var (
	// The spaces of a mark can be encoded. Small letters and hyphens are only in those of
	// some keys, such as the ones of OpenVPN
	keyMark = regexp.MustCompile(`-----(BEGIN|END)(?:(?:[A-Z0-9 +]|%20|\\+u0020)+|` + anyLabel + `(?i:key)` + anyLabel + `)-----`)
	keyWord = regexp.MustCompile(`(?i)key`)
	// The groups end with the key. A shorter line needs something that ends it
	afterBegin = longest(`^(?:(` + keyLines + keyLast + `)(?:` + keyBreak + `|` + keyQuote + `)|(` + keyLines + `(?:` + keyLast + `)?` + keyStop + `)|(` + keyLines + `))`)
	// Without the word key in the marks, such as around a log, a line as long as this one
	// says that it is a key. The ID of a commit is shorter
	keyLine   = regexp.MustCompile(keyChar + `{41}`)
	beforeEnd = longest(`(?:` + keyPrefix + keyChar + `{20,}` + keySpace + `)+(?:` + keyPrefix + keyChar + `+` + keySpace + `)?` + keyStop)
)

// longest returns a pattern that hides the most if it matches in more than one way.
func longest(pattern string) *regexp.Regexp {
	re := regexp.MustCompile(pattern)
	re.Longest()
	return re
}

// keys finds keys. All between two marks is hidden, unless that is too long for a key or
// normal text between other marks.
// Then, or if a mark is missing, only what looks like a part of a key is. Each part of the
// text between two marks is only read once.
func keys(text string) []part {
	var parts []part
	marks := keyMark.FindAllStringSubmatchIndex(text, -1)
	ends := func(i int) bool { return text[marks[i][2]:marks[i][3]] == "END" }
	end := 0 // The next mark at an end
	done := 0
	for i := 0; i < len(marks); i++ {
		start, after := marks[i][0], marks[i][1]
		if ends(i) {
			// The mark on its own can be part of a command
			if m := beforeEnd.FindStringIndex(text[done:start]); m != nil {
				parts = append(parts, part{done + m[0], after, true})
			}
			done = after
			continue
		}

		for end = max(end, i); end < len(marks) && !ends(end); end++ {
		}
		if end < len(marks) && marks[end][0]-after <= maxKey {
			done = marks[end][1]
			isKey := i+1 < end || keyWord.MatchString(text[start:after]) || keyWord.MatchString(text[marks[end][0]:done])
			if isKey || keyLine.MatchString(text[after:marks[end][0]]) {
				parts = append(parts, part{start, done, true})
			}
			i = end
			continue
		}

		next := len(text)
		if i+1 < len(marks) {
			next = marks[i+1][0]
		}
		m := afterBegin.FindStringSubmatchIndex(text[after:next])
		done = after + max(m[3], m[5], m[7])
		if after+m[1] == next && i+1 == end && end < len(marks) {
			done = marks[end][1]
			i = end
		}
		parts = append(parts, part{start, done, true})
	}
	return parts
}
