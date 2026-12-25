package config

import (
	"fmt"
	"strings"
	"testing"
)

// checkYAMLError expects an error of the YAML parser, without its prefix.
func checkYAMLError(t *testing.T, content, want string) {
	t.Helper()
	_, err := Parse([]byte(content), "yaml")
	if err == nil || err.Error() != "failed to parse YAML config: "+want {
		t.Errorf("Expected %q for:\n%.200q\ngot %v", want, content, err)
	}
}

// The parser does not give a line for these characters.
func TestParse_InvalidCharacterLines(t *testing.T) {
	for _, tt := range []struct{ character, want string }{
		{"\xff", "line 2: invalid leading UTF-8 octet"},
		{"\xc3", "line 2: invalid trailing UTF-8 octet"},
		{"\u007f", "line 2: control characters are not allowed"},
		{"\u0080", "line 2: control characters are not allowed"},
		{"\u009f", "line 2: control characters are not allowed"},
	} {
		// Line 1 has characters that are allowed
		checkYAMLError(t, "api: {} # \t\u00a0\u00e9\ufffd\u0085\r\ngithub: \""+tt.character+"\"\npools: []\n", tt.want)
	}
}

// A name that is not shown needs the line, also if it is not in the section
// itself.
func TestCheck_LinesOfHiddenKeys(t *testing.T) {
	const name = "FAKEs3cretTAIL"
	for _, tt := range []struct{ content, want string }{
		{"x-a: &a {url: a}\nx-b: &b\n  " + name + ": 1\ngitea:\n  <<: [*a, *b]\n", "gitea: unknown setting (line 3, name not shown)"},
		{"x-a: &a\n  " + name + ": 1\nx-b: &b\n  " + name + ": 1\ngitea:\n  <<: [*a, *b]\n", "gitea: unknown setting (line 2, name not shown)"},
		{"x-i: &instance\n  " + name + ": 1\npools:\n  - instance: *instance\n", "pools[0].instance: unknown setting (line 2, name not shown)"},
		{"x-p: &pools\n  - " + name + ": 1\npools: *pools\n", "pools[0]: unknown setting (line 2, name not shown)"},
		{"x-a: &a\n  " + name + ": 1\ngitea:\n  <<: *a\n  " + name + ": 1\n", "gitea: unknown setting (line 5, name not shown)"},
		{"x-k: &k " + name + "\ngitea:\n  *k : 1\n", "gitea: unknown setting (line 3, name not shown)"},
	} {
		checkProblems(t, tt.content, "yaml", tt.want)
	}
}

// Short values take much more memory than their text.
func TestParse_AliasesOfShortValues(t *testing.T) {
	var settings strings.Builder
	for i := range 500 {
		fmt.Fprintf(&settings, "k%03d: v, ", i)
	}
	// Each alias adds 1001 values of 64 bytes and 2500 bytes of text, and 63
	// of them are just below 4 MB
	content := func(aliases int) string {
		return "backends:\n- {type: lxd, settings: &s {" + settings.String() + "}}\n" + strings.Repeat("- {type: lxd, settings: *s}\n", aliases)
	}
	if _, err := Parse([]byte(content(63)), "yaml"); err != nil {
		t.Errorf("Unexpected error below the limit: %v", err)
	}
	checkYAMLError(t, content(64), "line 66: too many aliases, or aliases of large values")
}

// Finding the first of many aliases parses the file again, which takes too
// long for a large one.
func TestParse_UnknownAliasInLargeFile(t *testing.T) {
	const (
		message = "the alias refers to an anchor that does not exist"
		many    = "# *a\napi: *a\npools: [*a, *a]\ngitea: *a\n"
		one     = "api: {}\ngithub: *a\n"
	)
	// padded adds a comment until the file has the size
	padded := func(content string, size int) string {
		return content + "#" + strings.Repeat("x", size-len(content)-1)
	}
	checkYAMLError(t, padded(many, 64<<10), "line 2: "+message)
	checkYAMLError(t, padded(many, 64<<10+1), message)
	checkYAMLError(t, padded(one, 64<<10+1), "line 2: "+message)
}
