package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"gopkg.in/yaml.v3"
)

// extensionPrefix starts the top-level keys that are not checked. They are for
// YAML anchors.
const extensionPrefix = "x-"

// decode reads a file into plain values, checks them against the schema, and
// only then creates the configuration. No error contains a value.
func decode(data []byte, format string) (*Config, error) {
	var (
		root any
		err  error
	)
	switch format {
	case "yaml":
		if root, err = decodeYAML(data); err != nil {
			return nil, fmt.Errorf("failed to parse YAML config: %w", err)
		}
	case "toml":
		if root, err = decodeTOML(data); err != nil {
			return nil, fmt.Errorf("failed to parse TOML config: %w", err)
		}
	case "json":
		if root, err = decodeJSON(data); err != nil {
			return nil, fmt.Errorf("failed to parse JSON config: %w", err)
		}
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedFormat, format)
	}

	if root == nil {
		root = map[string]any{}
	}
	settings, ok := root.(map[string]any)
	if !ok {
		return nil, &CheckError{Problems: []string{"the configuration must have sections with settings"}}
	}
	if err := check(settings, format != "yaml"); err != nil {
		return nil, err
	}
	return toConfig(settings)
}

// normalizeRoot converts the values that a parser returned to those of JSON,
// with whole numbers as int64. It leaves out the keys that are not checked.
func normalizeRoot(value any) any {
	if root, ok := value.(map[string]any); ok {
		maps.DeleteFunc(root, func(key string, _ any) bool { return strings.HasPrefix(key, extensionPrefix) })
	}
	return normalize(value)
}

func normalize(value any) any {
	switch v := value.(type) {
	case nil, string, bool, int64:
		return v
	case int:
		return int64(v)
	case uint64:
		return normalizeFloat(float64(v))
	case float64:
		return normalizeFloat(v)
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return i
		}
		// An error means that it is out of range, which gives infinity
		f, _ := v.Float64()
		return normalizeFloat(f)
	case []any:
		list := make([]any, len(v))
		for i := range v {
			list[i] = normalize(v[i])
		}
		return list
	case []map[string]any:
		list := make([]any, len(v))
		for i := range v {
			list[i] = normalize(v[i])
		}
		return list
	case map[string]any:
		object := make(map[string]any, len(v))
		for key := range v {
			object[key] = normalize(v[key])
		}
		return object
	case map[any]any:
		object := make(map[string]any, len(v))
		for key := range v {
			object[fmt.Sprint(key)] = normalize(v[key])
		}
		return object
	default: // A date or time
		return notWhole
	}
}

func decodeTOML(data []byte) (any, error) {
	var root map[string]any
	err := toml.Unmarshal(data, &root)
	if err == nil {
		return normalizeRoot(root), nil
	}
	// The parser's messages quote the file
	var parseErr toml.ParseError
	if !errors.As(err, &parseErr) {
		return nil, errors.New("invalid syntax or value")
	}
	if parseErr.LastKey != "" && knownSetting(parseErr.LastKey) {
		return nil, fmt.Errorf("line %d: invalid syntax or value in or right after %s", parseErr.Position.Line, parseErr.LastKey)
	}
	return nil, fmt.Errorf("line %d: invalid syntax or value", parseErr.Position.Line)
}

func decodeJSON(data []byte) (any, error) {
	var raw json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		offset := int64(len(data))
		var syntaxErr *json.SyntaxError
		if errors.As(err, &syntaxErr) {
			offset = min(offset, syntaxErr.Offset)
		}
		return nil, fmt.Errorf("line %d: invalid syntax", 1+bytes.Count(data[:offset], []byte("\n")))
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	root, err := readJSON(d, nil)
	if err != nil {
		return nil, errors.New("invalid syntax")
	}
	return normalizeRoot(root), nil
}

// readJSON reads the next value. If a key is repeated, previous is its earlier
// value. Like encoding/json, it then merges sections, ignores null and takes
// the last one of other values, so that every part of the file is checked.
func readJSON(d *json.Decoder, previous any) (any, error) {
	token, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case nil:
		return previous, nil
	case json.Delim('['):
		list := []any{}
		for d.More() {
			value, err := readJSON(d, nil)
			if err != nil {
				return nil, err
			}
			list = append(list, value)
		}
		_, err := d.Token()
		return list, err
	case json.Delim('{'):
		object, ok := previous.(map[string]any)
		if !ok {
			object = map[string]any{}
		}
		for d.More() {
			token, err := d.Token()
			if err != nil {
				return nil, err
			}
			key, ok := token.(string)
			if !ok {
				return nil, io.ErrUnexpectedEOF
			}
			if object[key], err = readJSON(d, object[key]); err != nil {
				return nil, err
			}
		}
		_, err := d.Token()
		return object, err
	default:
		return token, nil
	}
}

func decodeYAML(data []byte) (any, error) {
	var document yaml.Node
	root, err := decodeYAMLValues(data, &document)
	if err != nil {
		return nil, hideYAMLValues(data, err)
	}

	// Backend settings are text, which can be written like a number, boolean or
	// date. Plain values do not keep how it was written.
	var texts struct{ Backends yamlBackends }
	if document.Kind != 0 {
		// Anything that is not text is an error in the plain values already
		_ = document.Decode(&texts)
	}
	if object, ok := root.(map[string]any); ok {
		for i, backend := range backendsOf(object) {
			if _, ok := backend["settings"].(map[string]any); ok && i < len(texts.Backends) {
				backend["settings"] = texts.Backends[i]
			}
		}
	}
	return root, nil
}

// decodeYAMLValues parses a file and returns its plain values.
func decodeYAMLValues(data []byte, document *yaml.Node) (any, error) {
	if err := yaml.Unmarshal(data, document); err != nil {
		return nil, err
	}
	if document.Kind == 0 {
		return nil, nil // The file is empty
	}
	// Aliases still refer to anchors in the parts that this removes
	if len(document.Content) == 1 && document.Content[0].Kind == yaml.MappingNode {
		mapping := document.Content[0]
		var kept []*yaml.Node
		for i := 0; i+1 < len(mapping.Content); i += 2 {
			if !strings.HasPrefix(mapping.Content[i].Value, extensionPrefix) {
				kept = append(kept, mapping.Content[i], mapping.Content[i+1])
			}
		}
		mapping.Content = kept
	}
	var root any
	if err := document.Decode(&root); err != nil {
		return nil, err
	}
	if object, ok := root.(map[any]any); ok { // A top-level key is not text
		converted := make(map[string]any, len(object))
		for key, value := range object {
			converted[fmt.Sprint(key)] = value
		}
		root = converted
	}
	return normalizeRoot(root), nil
}

// yamlBackends has the settings of each backend, as they are written.
type yamlBackends []map[string]any

func (b *yamlBackends) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.SequenceNode {
		return nil
	}
	for _, entry := range node.Content {
		var backend struct {
			Settings map[string]yamlText `yaml:"settings"`
		}
		// Anything that is not text is an error in the plain values already
		_ = entry.Decode(&backend)
		settings := make(map[string]any, len(backend.Settings))
		for name, text := range backend.Settings {
			settings[name] = text.value
		}
		*b = append(*b, settings)
	}
	return nil
}

// yamlText is the text of a value, nil if it has none, or a list if the value
// cannot be text.
type yamlText struct{ value any }

func (t *yamlText) UnmarshalYAML(node *yaml.Node) error {
	var text string
	if node.Kind != yaml.ScalarNode || node.Decode(&text) != nil {
		t.value = []any{}
		return nil
	}
	t.value = text
	return nil
}

var (
	yamlLine      = regexp.MustCompile(`^yaml: line (\d+): `)
	yamlDuplicate = regexp.MustCompile(`(?s)^line (\d+): mapping key .* already defined at line (\d+)$`)
	yamlTypeLine  = regexp.MustCompile(`^line (\d+): `)
)

// hideYAMLValues replaces the errors that quote the file, and adds the line
// number to those without one.
func hideYAMLValues(data []byte, err error) error {
	var typeErr *yaml.TypeError
	if errors.As(err, &typeErr) {
		var messages []string
		for _, message := range typeErr.Errors {
			if m := yamlDuplicate.FindStringSubmatch(message); m != nil {
				messages = append(messages, fmt.Sprintf("line %s: the same key is already in line %s", m[1], m[2]))
			} else if m := yamlTypeLine.FindStringSubmatch(message); m != nil {
				messages = append(messages, fmt.Sprintf("line %s: invalid value", m[1]))
			} else {
				messages = append(messages, "invalid value")
			}
		}
		return errors.New(strings.Join(messages, "\n"))
	}

	text := err.Error()
	if yamlLine.MatchString(text) {
		// Only syntax errors have a line number, and those do not quote the file
		return errors.New(strings.TrimPrefix(text, "yaml: "))
	}
	message := "invalid syntax or value"
	switch {
	case strings.Contains(text, "unknown anchor"):
		message = "the alias refers to an anchor that does not exist"
	case strings.Contains(text, "contains itself"):
		message = "the anchor contains itself"
	case strings.Contains(text, "excessive aliasing"):
		message = "too many aliases"
	}
	return errors.New("line " + strconv.Itoa(yamlErrorLine(data, text)) + ": " + message)
}

// yamlErrorLine returns the first line after which the file has the error.
func yamlErrorLine(data []byte, text string) int {
	lines := bytes.SplitAfter(data, []byte("\n"))
	if len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	ends := make([]int, len(lines))
	end := 0
	for i, line := range lines {
		end += len(line)
		ends[i] = end
	}
	i := sort.Search(len(ends)-1, func(i int) bool {
		var document yaml.Node
		_, err := decodeYAMLValues(data[:ends[i]:ends[i]], &document)
		return err != nil && err.Error() == text
	})
	return i + 1
}
