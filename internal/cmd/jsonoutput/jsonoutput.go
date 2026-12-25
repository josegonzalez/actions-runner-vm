// Package jsonoutput prints JSON for arvm and arvmctl.
package jsonoutput

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode"
)

// Write prints v as indented JSON. Characters that control a terminal or change
// the direction of text are written as \uXXXX, which is the same JSON, since
// names and labels can come from other programs.
func Write(w io.Writer, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}

	// Outside of strings, JSON is ASCII, and the encoder already escaped the
	// characters below U+0020 inside of them. It also wrote every backslash as
	// an escape sequence of its own, so none can combine with the ones added
	// here.
	var out strings.Builder
	for _, r := range string(data) {
		if mustEscape(r) {
			// All of these are below U+10000 and need no surrogate pair.
			fmt.Fprintf(&out, `\u%04x`, r)
			continue
		}
		out.WriteRune(r)
	}
	_, err = fmt.Fprintln(w, out.String())
	return err
}

// mustEscape leaves out other invisible characters, such as the joiners that emoji
// and some languages need.
func mustEscape(r rune) bool {
	return r >= 0x7f && r <= 0x9f || unicode.Is(unicode.Bidi_Control, r)
}
