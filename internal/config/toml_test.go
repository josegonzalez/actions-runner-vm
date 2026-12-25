package config

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
)

const tooDeep = "failed to parse TOML config: line %d: names, tables and arrays can be nested at most 32 levels deep"

// nestedTOML returns each form of nesting, with a number of levels.
func nestedTOML(levels int) map[string]string {
	names := strings.Repeat("a.", levels-1) + "a"
	return map[string]string{
		"key":              names + " = 1",
		"quoted key":       strings.ReplaceAll(names, "a", `"a.b"`) + " = 1",
		"key with spaces":  strings.ReplaceAll(names, ".", " . ") + " = 1",
		"table":            "[" + names + "]",
		"array of tables":  "[[" + names + "]]",
		"inline table":     strings.Repeat("a = {", levels) + strings.Repeat("}", levels),
		"array":            "a = " + strings.Repeat("[", levels) + strings.Repeat("]", levels),
		"key in a table":   "[a.b]\n" + names[4:] + " = 1",
		"tables in arrays": strings.Repeat("a = [{", (levels-1)/2) + "a.b = 1"[2*(levels%2):] + strings.Repeat("}]", (levels-1)/2),
	}
}

func TestTOML_Depth(t *testing.T) {
	for name, content := range nestedTOML(maxTOMLDepth) {
		if err := checkTOML([]byte(content)); err != nil {
			t.Errorf("%s with 32 levels: unexpected error: %v", name, err)
		}
		// The setting is not known, but the file is parsed
		if _, err := Parse([]byte(content), "toml"); err == nil || strings.Contains(err.Error(), "failed to parse") {
			t.Errorf("%s with 32 levels: expected an unknown setting, got %v", name, err)
		}
	}
	for name, content := range nestedTOML(maxTOMLDepth + 1) {
		for _, start := range []string{"", "\xef\xbb\xbf"} {
			_, err := Parse([]byte(start+"# Comment\n\n"+content+"\n"), "toml")
			line := 3 + strings.Count(content, "\n")
			if want := fmt.Sprintf(tooDeep, line); err == nil || err.Error() != want {
				t.Errorf("%s with 33 levels: expected %q, got %v", name, want, err)
			}
		}
	}
}

// Text and marks that are easy to read wrongly must not hide what follows.
func TestTOML_DepthAfterText(t *testing.T) {
	deep := strings.Repeat("a.", maxTOMLDepth) + "a = 1"
	for _, start := range []string{
		`x = 'C:\'` + "\n",
		`x = """a\"""b"""` + "\n",
		"\xff\xfe",
		"\xfe\xff",
		"\xef\xbb\xbf",
	} {
		if err := checkTOML([]byte(start + deep)); err == nil {
			t.Errorf("%q: expected an error for the name after it", start)
		}
	}
}

func TestTOML_PathsLimit(t *testing.T) {
	// With 25 bytes for each level and one for each name, the table takes 27
	// bytes less than 1 MB, and each setting in it takes 1 MB
	table := "[" + strings.Repeat("a", 1<<20-53) + "]\n"
	if err := checkTOML([]byte(table + strings.Repeat("a = 1\n", 31))); err != nil {
		t.Errorf("Expected 32 MB to be accepted, got %v", err)
	}
	err := checkTOML([]byte(table + strings.Repeat("a = 1\n", 32)))
	if want := "line 33: too many settings in nested tables or in tables with long names"; err == nil || err.Error() != want {
		t.Errorf("Expected %q for more than 32 MB, got %v", want, err)
	}
}

func TestTOML_Memory(t *testing.T) {
	// Without the limits, the parser would need gigabytes for the files below
	if _, err := Parse([]byte(nestedTOML(maxTOMLDepth + 1)["key"]), "toml"); err == nil || err.Error() != fmt.Sprintf(tooDeep, 1) {
		t.Fatalf("Expected the limits to apply, got %v", err)
	}
	const size = 1 << 20
	contents := map[string]string{}
	for name, content := range nestedTOML(size / 8) {
		contents[name] = content + strings.Repeat("\n", max(0, size-len(content)))
	}
	repeat := func(start, format string) string {
		var b strings.Builder
		b.WriteString(start)
		for i := 0; b.Len() < size; i++ {
			fmt.Fprintf(&b, format, i)
		}
		return b.String()
	}
	contents["settings in a table with a long name"] = repeat("["+strings.Repeat("a", size/2)+"]\n", "a%d = 1\n")
	contents["array with a long name"] = strings.Repeat("a", size/2) + " = [" + strings.Repeat("[],", size/6) + "]"
	contents["inline tables with a long name"] = strings.Repeat("a", size/2) + " = [" + strings.Repeat("{},", size/6) + "]"
	contents["many keys with 32 levels"] = repeat("", "a%d"+strings.Repeat(".a", 31)+" = 1\n")
	contents["many tables with 32 levels"] = repeat("", "[a%d"+strings.Repeat(".a", 31)+"]\n")

	for name, content := range contents {
		data := []byte(content)
		if checkTOML(data) == nil {
			t.Errorf("%s: expected an error", name)
			continue
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		_, err := Parse(data, "toml")
		elapsed := time.Since(start)
		runtime.ReadMemStats(&after)
		if err == nil || !strings.HasPrefix(err.Error(), "failed to parse TOML config: line ") {
			t.Errorf("%s: expected an error with a line, got %v", name, err)
		}
		if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 100<<20 {
			t.Errorf("%s: expected less than 100 MB of allocations, got %d MB", name, allocated>>20)
		}
		if elapsed > 5*time.Second {
			t.Errorf("%s: expected less than 5 seconds, got %s", name, elapsed)
		}
	}
}

func TestTOML_Dots(t *testing.T) {
	dots := strings.Repeat("a.", 100)
	brackets := strings.Repeat("[", 100) + strings.Repeat("{", 100)
	for name, value := range map[string]string{
		"image name":    `"` + dots + `"`,
		"URL":           `"https://` + dots + `com/` + dots + `"`,
		"literal":       `'` + dots + brackets + `\'`,
		"escaped quote": `"\"` + dots + brackets + `\\"`,
		"lines":         "\"\"\"\n" + dots + "\n\"" + dots + "\"\" = " + brackets + "\\\"\"\"\"\"",
		"literal lines": "'''\n" + dots + "\n''" + brackets + "\\'''''",
		"comment":       `"a" # ` + dots + brackets + `"`,
	} {
		content := fmt.Sprintf(`
# %s
[github]
app_id = 1
installation_id = 1
private_key = "a"
scope = {type = "organization", name = "a"}
[[backends]]
name = "a"
type = "docker"
[[pools]]
name = "a"
backend = "a"
labels = ["a", # %s
]
[pools.instance]
image = "a"
`, dots+brackets, dots+brackets)
		content = strings.Replace(content, `image = "a"`, "image = "+value, 1)
		cfg, err := Parse([]byte(content), "toml")
		if err != nil {
			t.Errorf("%s: unexpected error: %v", name, err)
			continue
		}
		if err := cfg.Validate(); err != nil {
			t.Errorf("%s: unexpected error: %v", name, err)
		}
	}
}

// A mistake in the syntax is reported by the parser, also if what follows
// would be nested too deep.
func TestTOML_SyntaxErrors(t *testing.T) {
	deep := strings.Repeat("a.", 100) + "a = 1"
	for _, content := range []string{
		"a = \"b\n" + deep,
		"a = 'b\n" + deep,
		"a = \"\"\"b\n" + deep,
		"a = '''b\n" + deep,
		"a = ubuntu/b\n" + deep,
		"a = [1 2\n" + deep,
		"a = {b = 1\n" + deep,
		"[a\n" + deep,
		"[[a]\n" + deep,
		"a = 1 b\n" + deep,
		"= 1\n" + deep,
		"a. = 1\n" + deep,
	} {
		_, err := Parse([]byte(content), "toml")
		if err == nil || !strings.Contains(err.Error(), "invalid syntax or value") {
			t.Errorf("%q: expected an error of the parser, got %v", content[:10], err)
		}
	}
}

// The example configuration, and one with thousands of pools.
func TestTOML_NormalFiles(t *testing.T) {
	example, err := os.ReadFile("../../configs/config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	root, _, err := decodeYAML([]byte(commented.ReplaceAllString(string(example), "$1$2")))
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := toml.NewEncoder(&b).Encode(root); err != nil {
		t.Fatal(err)
	}
	mustParse(t, b.String(), "toml")

	sections := map[string]string{
		"sections": `[[pools]]
name = "linux-%d"
backend = "docker"
labels = ["self-hosted", "linux", "ubuntu-24.04"]
max_runners = 4
[pools.instance]
image = "ubuntu:24.04"
cpus = 4
`,
		"dotted": `[[pools]]
name = "linux-%d"
backend = "docker"
labels = ["self-hosted"]
instance.image = "ubuntu:24.04"
instance.cpus = 4
instance.memory_mb = 8192
`,
	}
	for name, section := range sections {
		var b strings.Builder
		for i := 0; b.Len() < 4<<20; i++ {
			fmt.Fprintf(&b, section, i)
		}
		if err := checkTOML([]byte(b.String())); err != nil {
			t.Errorf("%s: unexpected error: %v", name, err)
		}
	}
}

// Whatever the parser accepts must be read to its end, or a file could hide
// names from the limits.
func TestTOML_SameSyntaxAsParser(t *testing.T) {
	pieces := []string{
		"a", "b", "c1", "-", "_", ".", "=", " = ", "=", "[", "]", "[[", "]]", "{", "}", ",", ", ", " ", "\t", "\n", "\n", "\r\n", "\r", "#", "# a\n",
		`"`, `""`, `"""`, `'`, `''`, `'''`, `\`, `\\`, `\"`, `\n`, `\u0041`, "\\\n", "é", "1", "1.5", "+1", "0x1f", "true", "inf", "nan",
		"2026-01-02 03:04:05Z", "07:32:00", `"a"`, `'b'`, `"""a"""`, `'''b'''`, "[1, 2]", "{a = 1}", "\na = ", "\nb = ", "\nc.d = ", "\n[e]\n", "\n[[f]]\n", "\ufeff",
	}
	deep := "\n[" + strings.Repeat("z.", maxTOMLDepth) + "z]"
	random := rand.New(rand.NewPCG(1, 2))
	valid := 0
	for range 100_000 {
		var b strings.Builder
		if random.IntN(2) == 0 {
			b.WriteString("a = ")
		}
		for range 1 + random.IntN(8) {
			b.WriteString(pieces[random.IntN(len(pieces))])
		}
		var root map[string]any
		if toml.Unmarshal([]byte(b.String()), &root) != nil {
			continue
		}
		valid++
		if err := checkTOML([]byte(b.String())); err != nil {
			t.Errorf("%q: unexpected error: %v", b.String(), err)
		}
		if checkTOML([]byte(b.String()+deep)) == nil {
			t.Errorf("%q: expected the scanner to read all of it", b.String())
		}
	}
	if valid < 2000 {
		t.Errorf("Expected more valid files, got %d", valid)
	}
}
