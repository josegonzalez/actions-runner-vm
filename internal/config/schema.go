package config

import (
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
var schemaJSON string

// Schema returns the JSON Schema of the configuration file.
func Schema() []byte {
	return []byte(schemaJSON)
}

// CheckError is returned for a configuration that does not match the schema.
type CheckError struct {
	// Problems has a line for each mistake, which starts with its path. They do
	// not contain values from the file, since those can be secrets.
	Problems []string
	// total counts all of them, since Problems has at most maxProblems and one
	// more line for the rest.
	total int
}

// maxProblems limits the list, since a file can have thousands of mistakes.
const maxProblems = 100

func (e *CheckError) Error() string {
	if len(e.Problems) == 1 {
		return e.Problems[0]
	}
	return fmt.Sprintf("%d problems:\n%s", max(e.total, len(e.Problems)), strings.Join(e.Problems, "\n"))
}

// configSchema is the schema in both forms that the check needs.
type configSchema struct {
	doc      any
	compiled *jsonschema.Schema
}

var loadSchema = sync.OnceValue(func() configSchema {
	const name = "config.schema.json"
	doc, err := jsonschema.UnmarshalJSON(strings.NewReader(schemaJSON))
	if err != nil {
		panic(err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource(name, doc); err != nil {
		panic(err)
	}
	return configSchema{doc: doc, compiled: c.MustCompile(name)}
})

// Values that JSON or the schema's integers cannot hold are replaced by these, which
// no setting accepts, since they are neither whole nor positive. notNumber also stands
// for dates.
const (
	notNumber = -1e-9
	tooLarge  = -2e-9
)

// maxExact is the first whole number that a float64 also uses for another one.
const maxExact = 1 << 53

// normalizeFloat returns a whole number as an integer, and others as they are.
func normalizeFloat(f float64) any {
	switch {
	case math.IsNaN(f):
		return notNumber
	case f != math.Trunc(f):
		return f
	case math.Abs(f) < maxExact:
		return int64(f)
	default:
		return tooLarge
	}
}

// problem is a mistake at a path, whose elements are keys and indexes.
type problem struct {
	path    []any
	message string
	// hidden is set if the last key can be part of a value
	hidden bool
}

// check compares the plain values of a file with the schema. Missing and empty
// settings are left to Validate. If quoted is set, the values of backend
// settings and of variables must be text, since the format does not keep how others are written.
// lineOf returns the line of a key, or 0. It is nil if no line is known.
func check(root map[string]any, quoted bool, lineOf func(path []any) int) error {
	problems := variableNames(root)
	if quoted {
		problems = append(problems, unquotedSettings(root)...)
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

	// Only the first problem of each setting is kept. That is the most helpful
	// one, since the library compares the type first.
	slices.SortStableFunc(problems, func(a, b problem) int {
		return slices.CompareFunc(a.path, b.path, compareElements)
	})
	problems = slices.CompactFunc(problems, func(a, b problem) bool {
		return slices.Equal(a.path, b.path)
	})
	result := &CheckError{total: len(problems)}
	for _, p := range problems[:min(len(problems), maxProblems)] {
		result.Problems = append(result.Problems, p.format(lineOf))
	}
	if more := len(problems) - maxProblems; more > 0 {
		result.Problems = append(result.Problems, fmt.Sprintf("and %d more", more))
	}
	return result
}

// format returns the line for a problem. If the last key can be part of a
// value, it has the path of the section and the line of the key instead.
func (p problem) format(lineOf func(path []any) int) string {
	path, message := p.path, p.message
	if p.hidden {
		path = path[:len(path)-1]
		message += " ("
		if lineOf != nil {
			if line := lineOf(p.path); line > 0 {
				message += fmt.Sprintf("line %d, ", line)
			}
		}
		message += "name not shown)"
	}
	if len(path) == 0 {
		return message
	}
	return formatPath(path) + ": " + message
}

func compareElements(a, b any) int {
	i, aIsIndex := a.(int)
	j, bIsIndex := b.(int)
	if aIsIndex && bIsIndex {
		return i - j
	}
	// The same path has either names or indexes
	first, _ := a.(string)
	second, _ := b.(string)
	return strings.Compare(first, second)
}

// Values can end up in unknown keys, such as the part of a token after a comma
// in a YAML section in braces. So only keys that look like the name of a setting
// are printed, which a short value in lowercase letters does too.
var (
	settingName = regexp.MustCompile(`^[a-z]+([_-][a-z]+)*$`)
	// Backends that pass settings on have names such as limits.cpu
	backendSettingName = regexp.MustCompile(`^[a-z]+([._-][a-z]+)*$`)
	// Without digits, since a part of a token rarely has none
	variableName = regexp.MustCompile(`^[A-Z]+(_[A-Z]+)*$`)
	// safeKey matches the part of a misspelled name that can be printed
	safeKey = regexp.MustCompile(`^[A-Za-z0-9_.$/-]*`)
)

const maxNameLength = 30

// canPrint reports whether the last key of a path, which is not a setting in
// the schema, looks like the name of one.
func canPrint(path []any) bool {
	key, _ := path[len(path)-1].(string)
	pattern := settingName
	if len(path) == 4 && path[0] == "backends" && path[2] == "settings" {
		pattern = backendSettingName
	}
	if len(path) == 5 && path[0] == "pools" && path[3] == "env" {
		pattern = variableName
	}
	return len(key) <= maxNameLength && pattern.MatchString(key)
}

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
	wantNumber  = "must be a number"

	numberTooLarge = "the number is too large or too small"
)

// unquotedSettings returns a problem for each value in the settings of a
// backend and the variables of a pool that is not text. Without a known type of
// the backend, only the type is reported.
func unquotedSettings(root map[string]any) []problem {
	var problems []problem
	add := func(values map[string]any, path ...any) {
		for name, value := range values {
			switch value.(type) {
			case bool, int64, float64:
				path := append(slices.Clone(path), name)
				problems = append(problems, problem{path, wantQuotes, !canPrint(path)})
			}
		}
	}
	for i, backend := range entriesOf(root, "backends") {
		if knownType(backend) {
			settings, _ := backend["settings"].(map[string]any)
			add(settings, "backends", i, "settings")
		}
	}
	for i, pool := range entriesOf(root, "pools") {
		add(envOf(pool), "pools", i, "instance", "env")
	}
	return problems
}

// variableNames returns a problem for each wrong name of a variable of a pool.
func variableNames(root map[string]any) []problem {
	var problems []problem
	for i, pool := range entriesOf(root, "pools") {
		for name := range envOf(pool) {
			if !envName.MatchString(name) {
				problems = append(problems, problem{[]any{"pools", i, "instance", "env", name}, envNameRule, true})
			}
		}
	}
	return problems
}

// entriesOf returns the entries of a list, such as backends, with the settings
// that were found. One that is not a section is nil.
func entriesOf(root map[string]any, name string) []map[string]any {
	list, _ := root[name].([]any)
	entries := make([]map[string]any, len(list))
	for i, entry := range list {
		entries[i], _ = entry.(map[string]any)
	}
	return entries
}

// envOf returns the variables of a pool, or nil.
func envOf(pool map[string]any) map[string]any {
	instance, _ := pool["instance"].(map[string]any)
	env, _ := instance["env"].(map[string]any)
	return env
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
	// The library gives these a wrong path, so that variableNames reports them
	if _, ok := err.ErrorKind.(*kind.PropertyNames); ok {
		return nil
	}
	if len(err.Causes) > 0 {
		var problems []problem
		for _, cause := range err.Causes {
			problems = append(problems, schemaProblems(root, cause)...)
		}
		return problems
	}

	path, value := resolve(root, err.InstanceLocation)
	at := func(message string) []problem {
		// Only the names of settings that are passed on are not in the schema
		passedOn := strings.HasSuffix(err.SchemaURL, "/additionalProperties")
		return []problem{{path, message, passedOn && !canPrint(path)}}
	}
	switch k := err.ErrorKind.(type) {
	// Validate reports these
	case *kind.Required, *kind.MinItems, *kind.UniqueItems, *kind.MinLength, *kind.MaxLength, *kind.Maximum, *kind.Not:
		return nil
	case *kind.AdditionalProperties:
		names := propertyNames(schemaAt(err.SchemaURL))
		var problems []problem
		for _, key := range k.Properties {
			message, keyPath := "unknown setting", append(slices.Clone(path), key)
			name := closest(key, names)
			if name != "" {
				message += ", did you mean " + name + "?"
			}
			problems = append(problems, problem{keyPath, message, name == "" && !canPrint(keyPath)})
		}
		return problems
	case *kind.Type:
		if value == nil {
			return nil
		}
		return at(typeMessage(k.Want, value))
	case *kind.Enum:
		if value == nil || value == "" {
			return nil
		}
		return at(enumMessage(k.Want))
	case *kind.Pattern:
		if strings.HasSuffix(k.Want, resourceName.String()) {
			if value == "" {
				return at("must not be empty")
			}
			return at("must not start with - or contain a colon")
		}
		if schema, ok := schemaAt(err.SchemaURL).(map[string]any); ok {
			if examples, ok := schema["examples"].([]any); ok && len(examples) > 0 {
				return at(fmt.Sprintf("must look like %v", examples[0]))
			}
		}
	case *kind.Minimum:
		switch value {
		case notNumber:
			return at(wantNumber)
		case tooLarge:
			return at(numberTooLarge)
		}
		if k.Want.Sign() == 0 {
			return at("must not be negative")
		}
		return at("must be at least " + k.Want.RatString())
	}
	return at("invalid value")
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
			return numberTooLarge
		}
		return "must be a whole number"
	case slices.Contains(want, "number"):
		return wantNumber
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
// an empty name if they all differ by more than two. Upper and lower case do
// not count.
func closest(key string, names []string) string {
	key = strings.ToLower(key)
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
	for _, backend := range entriesOf(root, "backends") {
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
