package jsonoutput

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"unicode"
)

func TestWrite(t *testing.T) {
	tests := []struct {
		name string
		text string
		want string
	}{
		{"delete", "a\u007fb", `"a\u007fb"`},
		{"first and last of C1", "\u0080\u009f", `"\u0080\u009f"`},
		{"control sequence", "\u009b31m", `"\u009b31m"`},
		{"escape", "\x1b[31m", `"\u001b[31m"`},
		{"line break", "a\nb", `"a\nb"`},
		{"direction", "\u202egpj.exe", `"\u202egpj.exe"`},
		{"isolates and marks", "\u2066\u2069\u200e\u200f\u061c", `"\u2066\u2069\u200e\u200f\u061c"`},
		{"line separator", "\u2028", `"\u2028"`},
		{"after a backslash", "\\\u202e", `"\\\u202e"`},
		{"after two backslashes", "\\\\\u009b", `"\\\\\u009b"`},
		{"text that looks like an escape", `\u202e`, `"\\u202e"`},
		{"after a quote", "\"\u007f", `"\"\u007f"`},
		{"other languages", "é 日本語 עברית", `"é 日本語 עברית"`},
		{"next to the escaped ones", "~\u00a0\u202f", "\"~\u00a0\u202f\""},
		// Its UTF-8 bytes include 0x9f and 0x98, which are no characters here.
		{"emoji", "😀", `"😀"`},
		{"joined emoji", "👩\u200d💻", "\"👩\u200d💻\""},
		{"last character", "\U0010ffff", "\"\U0010ffff\""},
		{"above U+FFFF with the same end", "\U0001202e\U0001009b", "\"\U0001202e\U0001009b\""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			if err := Write(&out, tt.text); err != nil {
				t.Fatal(err)
			}
			if out.String() != tt.want+"\n" {
				t.Errorf("Expected %s, got %s", tt.want, out.String())
			}

			// As a key and a value of an indented object.
			out.Reset()
			value := map[string]any{tt.text: []any{tt.text}}
			if err := Write(&out, value); err != nil {
				t.Fatal(err)
			}
			if want := "{\n  " + tt.want + ": [\n    " + tt.want + "\n  ]\n}\n"; out.String() != want {
				t.Errorf("Expected %s, got %s", want, out.String())
			}
			var got map[string]any
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatalf("Expected JSON, got %q: %v", out.String(), err)
			}
			if !reflect.DeepEqual(got, value) {
				t.Errorf("Expected %q, got %q", value, got)
			}
		})
	}
}

// TestWrite_EveryCharacter checks that the text stays the same, and that no
// control character is left.
func TestWrite_EveryCharacter(t *testing.T) {
	var all strings.Builder
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if r < 0xd800 || r > 0xdfff {
			all.WriteRune(r)
		}
	}
	var out bytes.Buffer
	if err := Write(&out, all.String()); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got != all.String() {
		t.Error("Expected the same text")
	}
	for _, r := range strings.TrimSuffix(out.String(), "\n") {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			t.Errorf("Expected %U to be escaped", r)
		}
	}
}

func TestWrite_Errors(t *testing.T) {
	var out bytes.Buffer
	if err := Write(&out, func() {}); err == nil || out.Len() > 0 {
		t.Errorf("Expected an error and no output, got %v, %q", err, out.String())
	}
	if err := Write(failingWriter{}, "a"); !errors.Is(err, errWrite) {
		t.Errorf("Expected the error of the writer, got %v", err)
	}
}

var errWrite = errors.New("write failed")

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errWrite }
