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
		{"\ufffe", "line 2: control characters are not allowed"},
		{"\uffff", "line 2: control characters are not allowed"},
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

// The name of a setting can be an alias, which counts as the text it stands for.
func TestParse_AliasesAsNames(t *testing.T) {
	const backend = "\n  - {name: a, type: lxd, settings: {limits.cpu: 1.10}}\n"
	for content, want := range map[string]string{
		"x-k: &k backends\nbackends:" + backend + "*k :" + backend: "line 4: the same key is already in line 2",
		"x-k: &k backends\n*k :" + backend + "backends:" + backend: "line 4: the same key is already in line 2",
		"x-k: &k gitea\ngitea: {unknown: 1}\n*k :\n":               "line 3: the same key is already in line 2",
		"x-k: &k gitea\nx-l: &l gitea\n*k : {unknown: 1}\n*l :\n":  "line 4: the same key is already in line 3",
		"x-k: &x-k gitea\ngitea: {unknown: 1}\n*x-k :\n":           "line 3: the same key is already in line 2",
		"x-k: &k url\ngitea:\n  url: a\n  *k : b\n":                "line 4: the same key is already in line 3",
		// The parser refuses the same alias twice, also if the anchor changes
		"api: {x: &k url, *k : a, y: &k token,\n  *k : b}\n": "line 2: the same key is already in line 1",
	} {
		checkYAMLError(t, content, want)
	}

	checkProblems(t, "x-k: &x-k gitea\n*x-k :\n  unknown: 1\n", "yaml", "gitea.unknown: unknown setting")
	checkProblems(t, "x-k: &x-k gitea\n*x-k :\n  FAKEs3cretTAIL: 1\n", "yaml", "gitea: unknown setting (line 3, name not shown)")
	checkProblems(t, "x-k: &x-p pools\n*x-p : wrong\n", "yaml", "pools: must be a list")
	// The text of an anchor can also be the name of a setting
	mustParse(t, "x-k: &url token\ngitea:\n  url: a\n  *url : b\n", "yaml")
	// An alias can also stand for a name that is not checked
	mustParse(t, "x-k: &k x-other\n*k : {a: 1, a: 1}\n", "yaml")

	cfg := mustParse(t, "x-k: &x-k backends\n*x-k :"+backend, "yaml")
	if len(cfg.Backends) != 1 || cfg.Backends[0].Settings["limits.cpu"] != "1.10" {
		t.Errorf("Expected the backend with its settings, got %+v", cfg.Backends)
	}
}

// A name in base64 would not be noticed as the same one.
func TestParse_BinaryNames(t *testing.T) {
	const message = "a name cannot be !!binary"
	for content, want := range map[string]string{
		"gitea: {unknown: 1}\n!!binary Z2l0ZWE= :\n":                         "line 2: " + message,
		"x-k: &k !!binary Z2l0ZWE=\ngitea: {unknown: 1}\n*k :\n":             "line 3: " + message,
		"gitea:\n  url: a\n  !<tag:yaml.org,2002:binary> dXJs : b\n":         "line 3: " + message,
		"backends:\n- name: a\n  settings: {a: b,\n    !!binary YQ== : c}\n": "line 4: " + message,
	} {
		checkYAMLError(t, content, want)
	}
	// Programs can write this tag for <<
	mustParse(t, "x-k: &k {url: a}\ngitea:\n  !!merge <<: *k\n", "yaml")
}

func TestParse_Documents(t *testing.T) {
	const (
		content = "global: {log_level: debug}\n"
		message = "this is after the end of the first document, and a file can have only one"
		ends    = "the settings end before this, check the indentation and brackets"
	)
	for _, valid := range []string{
		"---\n" + content,
		"# A comment\n---\n" + content,
		"%YAML 1.1\n---\n" + content,
		content + "---\n",
		content + "---",
		content + "...\n",
		content + "...\n---\n# A comment\n",
		content + "---\n...\n",
		"---\r\n" + content + "---\r\n",
		"global:\n  log_level: |-\n    debug\n# ---\n",
	} {
		if got := mustParse(t, valid, "yaml").Global.LogLevel; got != "debug" {
			t.Errorf("Expected the setting of %q, got %q", valid, got)
		}
	}
	for _, empty := range []string{"", "\n", "# A comment\n", "---\n", "---\n---\n"} {
		mustParse(t, empty, "yaml")
	}

	for invalid, want := range map[string]string{
		content + "---\n" + content:                      "line 2: " + message,
		content + "---\nnull\n":                          "line 2: " + message,
		content + "# A comment\n\n--- # Another\n[]\n":   "line 4: " + message,
		content + "--- ''\n":                             "line 2: " + message,
		content + "--- &a\n":                             "line 2: " + message,
		content + "...\n" + content:                      "line 3: " + ends,
		"  api: {}\n" + content:                          "line 2: " + ends,
		"{global: {log_level: debug}}}\n":                "line 1: " + ends,
		content + strings.Repeat("---\n", 100000):        "line 3: " + message, // Many take too long
		content + "---\n---\n" + content:                 "line 3: " + message,
		"---\n---\n" + content:                           "line 2: " + message,
		content + "---\n# *a\na: *a\nb: *a\n":            "line 4: the alias refers to an anchor that does not exist",
		content + "---\n- a\n- [\n":                      "line 4: did not find expected node content",
		"{global: {log_level: debug}}\n# A\npools: []\n": "line 3: " + ends,
		"{} pools\n":                                     "line 1: " + ends,
	} {
		checkYAMLError(t, invalid, want)
	}
}

// The parser's messages for wrong syntax have the line already.
func TestParse_SyntaxErrorLine(t *testing.T) {
	checkYAMLError(t, "api: {}\ngithub: {}\npools: [\n", "line 3: did not find expected node content")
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

// An alias counts with everything that it adds, also through another anchor.
func TestParse_AliasesInAnchors(t *testing.T) {
	// The list takes 65 bytes for each of its values, so 6 more of it are just
	// below 4 MB: one in the second pool, and one for each alias of that
	content := func(aliases int) string {
		return "pools:\n- labels: &l [" + strings.Repeat("v,", 10000) + "]\n- &p {labels: *l}\n" + strings.Repeat("- *p\n", aliases)
	}
	if _, err := Parse([]byte(content(5)), "yaml"); err != nil {
		t.Errorf("Unexpected error below the limit: %v", err)
	}
	checkYAMLError(t, content(6), "line 9: too many aliases, or aliases of large values")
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
