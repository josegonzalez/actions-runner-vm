package arvmctl

import (
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

// cleanWriter writes text of the server to w without the characters that
// control a terminal or change the direction of text. Like the server does for
// logs, it keeps line breaks and tabs, and replaces every byte of the others and
// of invalid UTF-8 by a question mark. Close must be called after the last write.
type cleanWriter struct {
	w io.Writer
	// rest is the start of a character whose other bytes are still missing
	rest []byte
}

func (c *cleanWriter) Write(p []byte) (int, error) {
	data := append(c.rest, p...)
	var out strings.Builder
	for len(data) > 0 && utf8.FullRune(data) {
		r, size := utf8.DecodeRune(data)
		switch {
		case r == '\n' || r == '\t':
			out.WriteRune(r)
		case r == '\r':
			out.WriteByte(' ')
		case r == utf8.RuneError && size == 1, unicode.IsControl(r), unicode.Is(unicode.Bidi_Control, r):
			out.WriteString(strings.Repeat("?", size))
		default:
			out.Write(data[:size])
		}
		data = data[size:]
	}
	c.rest = data
	if err := c.write(out.String()); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Close writes what is left of a character that never became complete. It does
// not close w.
func (c *cleanWriter) Close() error {
	rest := strings.Repeat("?", len(c.rest))
	c.rest = nil
	return c.write(rest)
}

// write skips empty text, since even that can wait for a reader.
func (c *cleanWriter) write(text string) error {
	if text == "" {
		return nil
	}
	_, err := io.WriteString(c.w, text)
	return err
}
