package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"

	"github.com/BurntSushi/toml"
)

// extensionPrefix starts the top-level keys that are not checked. They are for
// YAML anchors.
const extensionPrefix = "x-"

// decode reads a file into plain values, checks them against the schema, and
// only then creates the configuration. No error contains a value.
func decode(data []byte, format string) (*Config, error) {
	var (
		root   any
		lineOf func(path []any) int
		err    error
	)
	switch format {
	case "yaml":
		if root, lineOf, err = decodeYAML(data); err != nil {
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
	if err := check(settings, format != "yaml", lineOf); err != nil {
		return nil, err
	}
	return toConfig(settings)
}

// normalizeRoot converts the values that a parser returned to those of JSON,
// with whole numbers as int64. It leaves out the keys that are not checked.
func normalizeRoot(value any) any {
	value = normalize(value)
	if root, ok := value.(map[string]any); ok {
		maps.DeleteFunc(root, func(key string, _ any) bool { return strings.HasPrefix(key, extensionPrefix) })
	}
	return value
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
		return notNumber
	}
}

func decodeTOML(data []byte) (any, error) {
	if err := checkTOML(data); err != nil {
		return nil, err
	}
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
