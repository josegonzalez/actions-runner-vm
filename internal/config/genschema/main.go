// Command genschema writes the JSON Schema of the configuration file. It runs
// in internal/config, through go generate.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/invopop/jsonschema"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/docker"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/firecracker"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/orbstack"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

const (
	schemaID   = "https://raw.githubusercontent.com/josegonzalez/actions-runner-vm/main/configs/config.schema.json"
	configPath = "github.com/josegonzalez/actions-runner-vm/internal/config"
)

// outputs are the copies of the schema. Only files below a package can be
// embedded in it, so the published one is separate.
var outputs = []string{"config.schema.json", "../../configs/config.schema.json"}

func main() {
	data, err := generate()
	if err == nil {
		for _, path := range outputs {
			if err = os.WriteFile(path, data, 0o644); err != nil {
				break
			}
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "genschema:", err)
		os.Exit(1)
	}
}

// generate returns the schema. The working directory must be internal/config,
// since the descriptions are the comments of the fields there.
func generate() ([]byte, error) {
	r := &jsonschema.Reflector{
		Anonymous:                  true,
		DoNotReference:             true,
		ExpandedStruct:             true,
		RequiredFromJSONSchemaTags: true,
	}
	if err := r.AddGoComments(configPath, "."); err != nil {
		return nil, err
	}
	root := r.Reflect(&config.Config{})
	finish(root)

	root.ID = schemaID
	root.Title = "arvm configuration"
	root.Properties.Set("$schema", nullable(&jsonschema.Schema{
		Type:        "string",
		Description: "Address of this schema, for editors. arvm ignores it.",
	}))
	root.PatternProperties = map[string]*jsonschema.Schema{"^x-": jsonschema.TrueSchema}
	addProviders(root)
	addBackends(root)

	pools := property(root, "pools").Items
	instance := property(pools, "instance")
	property(instance, "arch").Default = orbstack.DefaultArch
	env := property(instance, "env")
	env.AdditionalProperties = anyText()
	env.PropertyNames = &jsonschema.Schema{Pattern: "^[A-Za-z_][A-Za-z0-9_]*$"}
	logs := property(root, "logging")
	property(property(logs, "runner_logs"), "retention_days").Default = 7
	property(property(logs, "job_history"), "retention_days").Default = 30

	data, err := json.MarshalIndent(root, "", "  ")
	return append(data, '\n'), err
}

func property(s *jsonschema.Schema, name string) *jsonschema.Schema {
	p, ok := s.Properties.Get(name)
	if !ok {
		panic("no property " + name)
	}
	return p
}

// finish makes the descriptions of all settings sentences, lets optional
// settings be empty and requires a value for the others.
func finish(s *jsonschema.Schema) {
	s.Description = "" // The comment of the type, which is about the code
	if s.Items != nil {
		finish(s.Items)
	}
	if s.Properties == nil {
		return
	}
	for p := s.Properties.Oldest(); p != nil; p = p.Next() {
		description := strings.ReplaceAll(p.Value.Description, "\n", " ")
		finish(p.Value)
		if description != "" {
			p.Value.Description = strings.TrimSuffix(description, ".") + "."
		}
		if !slices.Contains(s.Required, p.Key) {
			nullable(p.Value)
		} else if p.Value.Type == "string" && p.Value.Enum == nil {
			p.Value.MinLength = one()
		}
	}
}

func one() *uint64 {
	n := uint64(1)
	return &n
}

// nullable lets a setting be null, and text also be empty.
func nullable(s *jsonschema.Schema) *jsonschema.Schema {
	if s.Type == "string" {
		if s.Enum != nil {
			s.Enum = append(s.Enum, "", nil)
		}
		if s.Pattern != "" {
			s.Pattern = "^$|" + s.Pattern
		}
	}
	setTypes(s, s.Type, "null")
	return s
}

func setTypes(s *jsonschema.Schema, names ...string) {
	s.Type = ""
	if s.Extras == nil {
		s.Extras = map[string]any{}
	}
	s.Extras["type"] = names
}

// addProviders adds the rules of the sections github and gitea.
func addProviders(root *jsonschema.Schema) {
	github, gitea := property(root, "github"), property(root, "gitea")

	scope := property(github, "scope")
	setEnum(property(scope, "type"), "organization", "repository")
	github.AnyOf = []*jsonschema.Schema{notEmpty("private_key_path"), notEmpty("private_key")}
	for _, name := range []string{"app_id", "installation_id"} {
		property(github, name).Not = &jsonschema.Schema{Const: 0}
	}

	scope = property(gitea, "scope")
	setEnum(property(scope, "type"), "instance", "organization", "repository")
	name := property(scope, "name")
	name.Description = "The organization's name, or owner/repo for a repository. Not used for an instance."
	name.MinLength = nil
	nullable(name)
	scope.Required = []string{"type"}
	scope.If = matching("type", "organization", "repository")
	scope.Then = notEmpty("name")
	noText := uint64(0)
	scope.AllOf = []*jsonschema.Schema{{
		If:   matching("type", "instance"),
		Then: properties("name", &jsonschema.Schema{MaxLength: &noText}),
	}}
	gitea.AnyOf = []*jsonschema.Schema{notEmpty("token_path"), notEmpty("token")}

	// A section that only has settings with a default counts as missing, as in
	// GitHubConfig.Configured and GiteaConfig.Configured.
	var anyProvider []*jsonschema.Schema
	for _, p := range []struct {
		section     *jsonschema.Schema
		name        string
		withDefault string
	}{
		{github, "github", "scale_set_prefix"},
		{gitea, "gitea", "poll_interval"},
	} {
		onlyDefaults := &jsonschema.Schema{PropertyNames: &jsonschema.Schema{Enum: []any{p.withDefault}}}
		p.section.If = onlyDefaults
		p.section.Then = jsonschema.TrueSchema
		p.section.Else = &jsonschema.Schema{Required: p.section.Required, AnyOf: p.section.AnyOf}

		configured := properties(p.name, &jsonschema.Schema{Type: "object", Required: p.section.Required})
		configured.Required = []string{p.name}
		anyProvider = append(anyProvider, configured)
		p.section.Required, p.section.AnyOf = nil, nil
	}
	root.AnyOf = anyProvider
}

func setEnum(s *jsonschema.Schema, values ...any) {
	s.Enum, s.MinLength = values, nil
}

// notEmpty returns a schema that requires a setting with text.
func notEmpty(name string) *jsonschema.Schema {
	s := properties(name, &jsonschema.Schema{Type: "string", MinLength: one()})
	s.Required = []string{name}
	return s
}

// matching returns a condition for a property that has one of the values.
func matching(name string, values ...any) *jsonschema.Schema {
	s := properties(name, &jsonschema.Schema{Enum: values})
	s.Required = []string{name}
	return s
}

func properties(name string, value *jsonschema.Schema) *jsonschema.Schema {
	s := &jsonschema.Schema{Properties: jsonschema.NewProperties()}
	s.Properties.Set(name, value)
	return s
}

// addBackends adds the settings of each backend type.
func addBackends(root *jsonschema.Schema) {
	backend := property(root, "backends").Items
	// Without a known type, only the type is an error
	property(backend, "settings").AdditionalProperties = nil

	for _, b := range []struct {
		backendType types.BackendType
		settings    []types.BackendSetting
	}{
		{types.BackendOrbstack, orbstack.Settings},
		{types.BackendDocker, docker.Settings},
		{types.BackendFirecracker, firecracker.Settings},
	} {
		settings := &jsonschema.Schema{Properties: jsonschema.NewProperties(), AdditionalProperties: jsonschema.FalseSchema}
		for _, s := range b.settings {
			settings.Properties.Set(s.Name, backendSetting(s))
			if s.Required {
				settings.Required = append(settings.Required, s.Name)
			}
		}
		then := properties("settings", settings)
		if len(settings.Required) > 0 {
			settings.Type = "object"
			then.Required = []string{"settings"}
		}
		backend.AllOf = append(backend.AllOf, &jsonschema.Schema{If: matching("type", string(b.backendType)), Then: then})
	}

	backend.AllOf = append(backend.AllOf, &jsonschema.Schema{
		If:   matching("type", string(types.BackendIncusVM), string(types.BackendIncusContainer), string(types.BackendLXD)),
		Then: properties("settings", &jsonschema.Schema{AdditionalProperties: anyText()}),
	})
}

// anyText returns the schema of a text that YAML files can have without quotes.
func anyText() *jsonschema.Schema {
	s := &jsonschema.Schema{}
	setTypes(s, "string", "number", "boolean", "null")
	return s
}

// backendSetting returns the schema of a setting. All of them are text, but
// YAML files need no quotes.
func backendSetting(s types.BackendSetting) *jsonschema.Schema {
	schema := &jsonschema.Schema{Description: s.Description}
	if s.Default != "" {
		schema.Default = s.Default
	}
	switch {
	case s.Bool:
		// What strconv.ParseBool accepts
		schema.Enum = []any{
			"true", "false", "True", "False", "TRUE", "FALSE", "t", "f", "T", "F", "1", "0",
			true, false, 1, 0, "", nil,
		}
	case s.Required:
		setTypes(schema, "string", "number", "boolean")
		schema.MinLength = one()
	default:
		setTypes(schema, "string", "number", "boolean", "null")
	}
	return schema
}
