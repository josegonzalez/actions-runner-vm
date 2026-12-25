package config

import (
	"bytes"
	"fmt"
)

const (
	// maxTOMLDepth limits how deep names, tables and arrays are nested.
	maxTOMLDepth = 32
	// maxTOMLPaths limits the total size of the paths of all settings, since
	// the parser keeps a path for each one. Each level also counts as
	// tomlLevelSize.
	maxTOMLPaths  = 32 << 20
	tomlLevelSize = 25
)

// tomlPath is where a value is: how many levels deep, and the size of the
// names that lead to it.
type tomlPath struct{ depth, size int }

// tomlScanner finds what would take the parser too much memory. It only knows
// as much of the syntax as it needs to find the names, tables and arrays. Its
// methods return false where it stops: at a limit, which sets err, or at a
// mistake, which the parser reports.
type tomlScanner struct {
	data  []byte
	pos   int
	paths int
	err   error
}

// checkTOML returns an error if a file is over the limits. It returns nil for
// a file with invalid syntax that is within them up to its first mistake.
func checkTOML(data []byte) error {
	// The parser ignores these too
	for _, mark := range []string{"\xff\xfe", "\xfe\xff", "\xef\xbb\xbf"} {
		if rest, ok := bytes.CutPrefix(data, []byte(mark)); ok {
			data = rest
			break
		}
	}
	s := tomlScanner{data: data}
	s.file()
	return s.err
}

func (s *tomlScanner) file() {
	var table tomlPath
	for {
		s.skipSpace()
		if s.pos >= len(s.data) {
			return
		}
		var ok bool
		if s.accept('[') {
			list := s.accept('[')
			table, ok = s.key(tomlPath{}, ']')
			ok = ok && (!list || s.accept(']'))
		} else {
			ok = s.setting(table)
		}
		if !ok || !s.lineEnd() {
			return
		}
	}
}

// add counts a path that the parser stores or creates.
func (s *tomlScanner) add(path tomlPath) bool {
	s.paths += path.size + path.depth*tomlLevelSize
	switch {
	case path.depth > maxTOMLDepth:
		s.fail(fmt.Sprintf("names, tables and arrays can be nested at most %d levels deep", maxTOMLDepth))
	case s.paths > maxTOMLPaths:
		s.fail("too many settings in nested tables or in tables with long names")
	}
	return s.err == nil
}

func (s *tomlScanner) fail(message string) {
	s.err = fmt.Errorf("line %d: %s", 1+bytes.Count(s.data[:s.pos], []byte("\n")), message)
}

func (s *tomlScanner) setting(table tomlPath) bool {
	path, ok := s.key(table, '=')
	return ok && s.value(path)
}

// key reads a name with all its parts, and the character after it.
func (s *tomlScanner) key(path tomlPath, end byte) (tomlPath, bool) {
	for {
		s.skipBlanks()
		start := s.pos
		if c := s.peek(); c == '"' || c == '\'' {
			if !s.text() {
				return path, false
			}
		} else {
			s.skip(isTOMLNameChar)
		}
		if s.pos == start {
			return path, false
		}
		path.depth++
		path.size += s.pos - start + 1
		if !s.add(path) {
			return path, false
		}
		s.skipBlanks()
		if s.accept(end) {
			return path, true
		}
		if !s.accept('.') {
			return path, false
		}
	}
}

func (s *tomlScanner) value(path tomlPath) bool {
	s.skipBlanks()
	switch c := s.peek(); {
	case c == '[':
		element := path
		element.depth++
		return s.list(path, ']', func() bool { return s.value(element) })
	case c == '{':
		return s.list(path, '}', func() bool { return s.setting(path) })
	case s.hasPrefix(`"""`), s.hasPrefix(`'''`):
		return s.longText()
	case c == '"', c == '\'':
		return s.text()
	default:
		return s.word()
	}
}

// word reads a number, a boolean, or a date and time, which can have a blank
// before the time.
func (s *tomlScanner) word() bool {
	start := s.pos
	for {
		s.skip(func(c byte) bool { return isTOMLNameChar(c) || c == '+' || c == '.' || c == ':' })
		if s.pos == start {
			return false
		}
		s.skipBlanks()
		if c := s.peek(); c < '0' || c > '9' {
			return true
		}
	}
}

// list reads an array or an inline table. The depth limits the recursion.
func (s *tomlScanner) list(path tomlPath, end byte, entry func() bool) bool {
	if !s.add(path) {
		return false
	}
	s.pos++
	for {
		s.skipSpace()
		if s.accept(end) {
			return true
		}
		if !entry() {
			return false
		}
		s.skipSpace()
		if s.accept(end) {
			return true
		}
		if !s.accept(',') {
			return false
		}
	}
}

// text reads a text in one line.
func (s *tomlScanner) text() bool {
	quote := s.data[s.pos]
	for s.pos++; s.pos < len(s.data); s.pos++ {
		switch c := s.data[s.pos]; {
		case c == quote:
			s.pos++
			return true
		case c == '\n':
			return false
		case c == '\\' && quote == '"':
			s.pos++
		}
	}
	return false
}

// longText reads a text over several lines. It can end with one or two quotes
// of its own, before the three that close it.
func (s *tomlScanner) longText() bool {
	quote := s.data[s.pos]
	for s.pos += 3; s.pos < len(s.data); {
		switch c := s.data[s.pos]; {
		case c == quote:
			start := s.pos
			s.skip(func(c byte) bool { return c == quote })
			if s.pos-start >= 3 {
				return true
			}
		case c == '\\' && quote == '"':
			s.pos += 2
		default:
			s.pos++
		}
	}
	return false
}

// lineEnd reports whether nothing but a comment follows in the line.
func (s *tomlScanner) lineEnd() bool {
	s.skipBlanks()
	c := s.peek()
	return s.pos >= len(s.data) || c == '#' || c == '\n' || c == '\r'
}

// skipSpace skips blanks, line ends and comments.
func (s *tomlScanner) skipSpace() {
	for {
		s.skip(func(c byte) bool { return isBlank(c) || c == '\n' || c == '\r' })
		if s.peek() != '#' {
			return
		}
		s.skip(func(c byte) bool { return c != '\n' })
	}
}

func (s *tomlScanner) skipBlanks() { s.skip(isBlank) }

func (s *tomlScanner) skip(match func(c byte) bool) {
	for s.pos < len(s.data) && match(s.data[s.pos]) {
		s.pos++
	}
}

// peek returns the next character, or 0 at the end of the file.
func (s *tomlScanner) peek() byte {
	if s.pos >= len(s.data) {
		return 0
	}
	return s.data[s.pos]
}

func (s *tomlScanner) accept(c byte) bool {
	if s.pos >= len(s.data) || s.data[s.pos] != c {
		return false
	}
	s.pos++
	return true
}

func (s *tomlScanner) hasPrefix(prefix string) bool {
	return s.pos < len(s.data) && bytes.HasPrefix(s.data[s.pos:], []byte(prefix))
}

func isBlank(c byte) bool { return c == ' ' || c == '\t' }

func isTOMLNameChar(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-'
}
