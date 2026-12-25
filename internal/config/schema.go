package config

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"

	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

//go:embed config.schema.json
var schemaJSON []byte

// Schema returns the JSON Schema of the configuration file.
func Schema() []byte {
	return bytes.Clone(schemaJSON)
}

// CheckError is returned for a configuration that does not match the schema.
type CheckError struct {
	// Problems has a line for each mistake, which starts with its path. They do
	// not contain values from the file, since those can be secrets.
	Problems []string
}

func (e *CheckError) Error() string {
	if len(e.Problems) == 1 {
		return e.Problems[0]
	}
	return fmt.Sprintf("%d problems:\n%s", len(e.Problems), strings.Join(e.Problems, "\n"))
}

// configSchema is the schema in both forms that the check needs.
type configSchema struct {
	doc      any
	compiled *jsonschema.Schema
}

// noLoader keeps the schema library from reading anything by itself.
type noLoader struct{}

func (noLoader) Load(string) (any, error) {
	return nil, errors.New("not part of the configuration schema")
}

var loadSchema = sync.OnceValue(func() configSchema {
	const name = "config.schema.json"
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaJSON))
	if err != nil {
		panic(err)
	}
	c := jsonschema.NewCompiler()
	c.UseLoader(noLoader{})
	if err := c.AddResource(name, doc); err != nil {
		panic(err)
	}
	return configSchema{doc: doc, compiled: c.MustCompile(name)}
})

// Numbers that the schema's integers cannot hold are replaced by these, which
// no setting accepts. That includes dates, which JSON does not have.
const (
	notWhole = 0.5
	tooLarge = 1.5
)

// normalizeFloat returns a whole number as an integer.
func normalizeFloat(f float64) any {
	switch {
	case math.IsNaN(f) || f != math.Trunc(f) && !math.IsInf(f, 0):
		return notWhole
	case f >= -(1<<63) && f < 1<<63:
		return int64(f)
	default:
		return tooLarge
	}
}

// problem is a mistake at a path, whose elements are keys and indexes.
type problem struct {
	path    []any
	message string
	rank    int
}

// The rank of a problem. Only the lowest one of each path is reported.
const (
	rankFormat = iota
	rankType
	rankValue
)

// check compares the plain values of a file with the schema. Missing and empty
// settings are left to Validate. If quoted is set, the values of backend
// settings must be text, since the format does not keep how others are written.
func check(root map[string]any, quoted bool) error {
	var problems []problem
	if quoted {
		problems = unquotedSettings(root)
	}

	var invalid *jsonschema.ValidationError
	if err := loadSchema().compiled.Validate(root); errors.As(err, &invalid) {
		problems = append(problems, schemaProblems(root, invalid)...)
	} else if err != nil {
		return errors.New("the configuration cannot be compared with its schema")
	}
	if len(problems) == 0 {
		return nil
	}

	slices.SortStableFunc(problems, func(a, b problem) int {
		if c := slices.CompareFunc(a.path, b.path, compareElements); c != 0 {
			return c
		}
		return a.rank - b.rank
	})
	problems = slices.CompactFunc(problems, func(a, b problem) bool {
		return slices.Equal(a.path, b.path)
	})
	result := &CheckError{}
	for _, p := range problems {
		line := p.message
		if len(p.path) > 0 {
			line = formatPath(p.path) + ": " + p.message
		}
		result.Problems = append(result.Problems, line)
	}
	return result
}

func compareElements(a, b any) int {
	i, aIsIndex := a.(int)
	j, bIsIndex := b.(int)
	if aIsIndex && bIsIndex {
		return i - j
	}
	return strings.Compare(fmt.Sprint(a), fmt.Sprint(b))
}

// safeKey matches the part of a key that can be printed. A missing space after
// a colon makes the value part of the key.
var safeKey = regexp.MustCompile(`^[A-Za-z0-9_.$/-]*`)

func formatPath(path []any) string {
	var b strings.Builder
	for _, element := range path {
		key, ok := element.(string)
		if !ok {
			fmt.Fprintf(&b, "[%d]", element)
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('.')
		}
		safe := safeKey.FindString(key)
		b.WriteString(safe)
		if safe != key || key == "" {
			b.WriteString("...")
		}
	}
	return b.String()
}

const (
	wantText    = "must be text"
	wantQuotes  = "must be text, so put it in quotes"
	wantBoolean = "must be true or false"
)

// unquotedSettings returns a problem for each value in the settings of a
// backend that is not text. Without a known type, only the type is reported.
func unquotedSettings(root map[string]any) []problem {
	var problems []problem
	for i, backend := range backendsOf(root) {
		if !knownType(backend) {
			continue
		}
		settings, _ := backend["settings"].(map[string]any)
		for name, value := range settings {
			switch value.(type) {
			case bool, int64, float64:
				problems = append(problems, problem{[]any{"backends", i, "settings", name}, wantQuotes, rankFormat})
			}
		}
	}
	return problems
}

// backendsOf returns the backends with the settings that were found. One that
// is not a section is nil.
func backendsOf(root map[string]any) []map[string]any {
	list, _ := root["backends"].([]any)
	backends := make([]map[string]any, len(list))
	for i, entry := range list {
		backends[i], _ = entry.(map[string]any)
	}
	return backends
}

func knownType(backend map[string]any) bool {
	name, _ := backend["type"].(string)
	switch types.BackendType(name) {
	case types.BackendOrbstack, types.BackendIncusVM, types.BackendIncusContainer, types.BackendLXD, types.BackendDocker, types.BackendFirecracker:
		return true
	default:
		return false
	}
}

// schemaProblems translates the errors of the schema library, whose own
// messages contain values.
func schemaProblems(root map[string]any, err *jsonschema.ValidationError) []problem {
	if len(err.Causes) > 0 {
		var problems []problem
		for _, cause := range err.Causes {
			problems = append(problems, schemaProblems(root, cause)...)
		}
		return problems
	}

	path, value := resolve(root, err.InstanceLocation)
	at := func(message string, rank int) []problem {
		return []problem{{path, message, rank}}
	}
	switch k := err.ErrorKind.(type) {
	case *kind.Required, *kind.MinItems, *kind.MinLength:
		return nil
	case *kind.AdditionalProperties:
		names := propertyNames(schemaAt(err.SchemaURL))
		var problems []problem
		for _, key := range k.Properties {
			message := "unknown setting"
			if name := closest(key, names); name != "" {
				message += ", did you mean " + name + "?"
			}
			problems = append(problems, problem{append(slices.Clone(path), key), message, rankValue})
		}
		return problems
	case *kind.Type:
		if value == nil {
			return nil
		}
		return at(typeMessage(k.Want, value), rankType)
	case *kind.Enum:
		if value == nil || value == "" {
			return nil
		}
		return at(enumMessage(k.Want), rankValue)
	case *kind.Pattern:
		if schema, ok := schemaAt(err.SchemaURL).(map[string]any); ok {
			if examples, ok := schema["examples"].([]any); ok && len(examples) > 0 {
				return at(fmt.Sprintf("must look like %v", examples[0]), rankValue)
			}
		}
	case *kind.Minimum:
		if k.Want.Sign() == 0 {
			return at("must not be negative", rankValue)
		}
		return at("must be at least "+k.Want.RatString(), rankValue)
	}
	return at("invalid value", rankValue)
}

// resolve returns the path and the value at a location of the library.
func resolve(value any, location []string) ([]any, any) {
	path := make([]any, 0, len(location))
	for _, token := range location {
		switch v := value.(type) {
		case []any:
			i := 0
			for _, digit := range token {
				i = i*10 + int(digit-'0')
			}
			path = append(path, i)
			value = v[i]
		case map[string]any:
			path = append(path, token)
			value = v[token]
		}
	}
	return path, value
}

func typeMessage(want []string, value any) string {
	switch {
	case slices.Contains(want, "string"):
		switch value.(type) {
		case bool, int64, float64:
			return wantQuotes
		}
		return wantText
	case slices.Contains(want, "boolean"):
		return wantBoolean
	case slices.Contains(want, "integer"):
		if value == tooLarge {
			return "the number is too large or too small"
		}
		return "must be a whole number"
	case slices.Contains(want, "array"):
		return "must be a list"
	default:
		return "must be a section with settings"
	}
}

func enumMessage(want []any) string {
	var names []string
	for _, value := range want {
		switch value {
		case true:
			return wantBoolean
		case nil, "":
		default:
			names = append(names, fmt.Sprint(value))
		}
	}
	return "must be one of " + strings.Join(names, ", ")
}

// schemaAt returns the part of the schema that the URL's fragment points to.
func schemaAt(schemaURL string) any {
	_, fragment, _ := strings.Cut(schemaURL, "#")
	fragment, err := url.PathUnescape(fragment)
	if err != nil {
		return nil
	}
	value := loadSchema().doc
	for token := range strings.SplitSeq(strings.TrimPrefix(fragment, "/"), "/") {
		if token == "" {
			continue
		}
		_, value = resolve(value, []string{strings.NewReplacer("~1", "/", "~0", "~").Replace(token)})
	}
	return value
}

func propertyNames(schema any) []string {
	object, _ := schema.(map[string]any)
	properties, _ := object["properties"].(map[string]any)
	names := make([]string, 0, len(properties))
	for name := range properties {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// knownSetting reports whether a dotted path without indexes names a setting.
func knownSetting(path string) bool {
	schema := loadSchema().doc
	for name := range strings.SplitSeq(path, ".") {
		object, _ := schema.(map[string]any)
		if items, ok := object["items"].(map[string]any); ok {
			object = items
		}
		properties, _ := object["properties"].(map[string]any)
		next, ok := properties[name]
		if !ok {
			return false
		}
		schema = next
	}
	return true
}

// closest returns the name that differs from key by the fewest characters, or
// an empty name if they all differ by more than two.
func closest(key string, names []string) string {
	best, result := 3, ""
	for _, name := range names {
		if diff := len(key) - len(name); diff > 2 || diff < -2 {
			continue
		}
		if d := distance(key, name); d < best && d < len(key) {
			best, result = d, name
		}
	}
	return result
}

// distance is the number of characters to insert, delete or replace to get
// from a to b.
func distance(a, b string) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := range len(a) {
		diagonal := row[0]
		row[0] = i + 1
		for j := range len(b) {
			cost := diagonal
			if a[i] != b[j] {
				cost = 1 + min(diagonal, row[j], row[j+1])
			}
			diagonal, row[j+1] = row[j+1], cost
		}
	}
	return row[len(b)]
}

// toConfig decodes plain values that passed the check.
func toConfig(root map[string]any) (*Config, error) {
	// Empty list entries count as not set
	for _, name := range []string{"backends", "pools"} {
		root[name] = withoutEmpty(root[name])
	}
	pools, _ := root["pools"].([]any)
	for _, entry := range pools {
		if pool, ok := entry.(map[string]any); ok {
			pool["labels"] = withoutEmpty(pool["labels"])
		}
	}
	// These were not checked, so they may not be text
	for _, backend := range backendsOf(root) {
		if !knownType(backend) {
			delete(backend, "settings")
		}
	}

	data, err := json.Marshal(root)
	if err != nil {
		return nil, errors.New("failed to read the settings")
	}
	cfg := &Config{}
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, errors.New("failed to read the settings")
	}
	return cfg, nil
}

func withoutEmpty(value any) any {
	list, ok := value.([]any)
	if !ok {
		return value
	}
	return slices.DeleteFunc(list, func(entry any) bool { return entry == nil })
}
