package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/docker"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/firecracker"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/orbstack"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func TestCommittedSchema(t *testing.T) {
	t.Chdir("..")
	want, err := generate()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range outputs {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s is out of date, run make generate", path)
		}
	}
}

func readSchema(t *testing.T) map[string]any {
	t.Helper()
	var schema map[string]any
	if err := json.Unmarshal(config.Schema(), &schema); err != nil {
		t.Fatal(err)
	}
	return schema
}

func TestSchemaVersion(t *testing.T) {
	schema := readSchema(t)
	if schema["$schema"] != "https://json-schema.org/draft/2020-12/schema" {
		t.Errorf("Expected draft 2020-12, got %v", schema["$schema"])
	}
	if schema["$id"] != schemaID {
		t.Errorf("Expected the ID %s, got %v", schemaID, schema["$id"])
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource(schemaID, schema); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Compile(schemaID); err != nil {
		t.Error(err)
	}
}

// walk calls visit for every setting in the schema, with its path. Lists do
// not appear in the path.
func walk(schema map[string]any, path string, visit func(path string, setting map[string]any)) {
	if items, ok := schema["items"].(map[string]any); ok {
		walk(items, path, visit)
	}
	properties, _ := schema["properties"].(map[string]any)
	for name, value := range properties {
		setting := value.(map[string]any)
		child := strings.TrimPrefix(path+"."+name, ".")
		visit(child, setting)
		walk(setting, child, visit)
	}
}

// backendSettings returns the settings that the schema has for a backend type.
func backendSettings(t *testing.T, schema map[string]any, backendType types.BackendType) map[string]any {
	t.Helper()
	backend := schema["properties"].(map[string]any)["backends"].(map[string]any)["items"].(map[string]any)
	for _, entry := range backend["allOf"].([]any) {
		rule := entry.(map[string]any)
		condition := rule["if"].(map[string]any)["properties"].(map[string]any)["type"].(map[string]any)["enum"].([]any)
		if slices.Contains(condition, any(string(backendType))) {
			return rule["then"].(map[string]any)["properties"].(map[string]any)["settings"].(map[string]any)["properties"].(map[string]any)
		}
	}
	t.Fatalf("no rule for %s", backendType)
	return nil
}

func TestDescriptions(t *testing.T) {
	count := 0
	walk(readSchema(t), "", func(path string, setting map[string]any) {
		count++
		if description, _ := setting["description"].(string); description == "" || strings.Contains(description, "\n") {
			t.Errorf("%s: expected a description of one line, got %q", path, description)
		}
	})
	if count < 50 {
		t.Errorf("Expected to find every setting, got %d", count)
	}
}

// TestFieldTags checks the tags that the generator would read differently
// without an error: it names a setting after a field without a tag, and cuts a
// pattern at a comma.
func TestFieldTags(t *testing.T) {
	name := regexp.MustCompile(`^[a-z]+(_[a-z]+)*$`)
	option := regexp.MustCompile(`^(required|uniqueItems=true|(enum|default|minimum|maximum|minItems|maxLength|pattern|example)=.+)$`)
	fields := 0
	var visit func(reflect.Type)
	visit = func(typ reflect.Type) {
		switch typ.Kind() {
		case reflect.Slice, reflect.Pointer:
			visit(typ.Elem())
			return
		case reflect.Struct:
		default:
			return
		}
		for i := range typ.NumField() {
			field := typ.Field(i)
			if !field.IsExported() {
				continue
			}
			fields++
			tag := field.Tag.Get("json")
			if !name.MatchString(tag) || strings.ReplaceAll(tag, "_", "") != strings.ToLower(field.Name) {
				t.Errorf("%s.%s: expected the json tag to be the field's name in snake case, got %q", typ.Name(), field.Name, tag)
			}
			for _, format := range []string{"yaml", "toml"} {
				if got := field.Tag.Get(format); got != tag {
					t.Errorf("%s.%s: expected the %s tag %q, got %q", typ.Name(), field.Name, format, tag, got)
				}
			}
			if options := field.Tag.Get("jsonschema"); options != "" {
				for part := range strings.SplitSeq(options, ",") {
					if !option.MatchString(part) {
						t.Errorf("%s.%s: unknown schema option %q", typ.Name(), field.Name, part)
					}
					if pattern, ok := strings.CutPrefix(part, "pattern="); ok {
						if _, err := regexp.Compile(pattern); err != nil {
							t.Errorf("%s.%s: %v", typ.Name(), field.Name, err)
						}
					}
				}
			}
			visit(field.Type)
		}
	}
	visit(reflect.TypeFor[config.Config]())
	if fields < 50 {
		t.Errorf("Expected to find every field, got %d", fields)
	}
}

func TestBackendSettings(t *testing.T) {
	schema := readSchema(t)
	for backendType, settings := range map[types.BackendType][]types.BackendSetting{
		types.BackendOrbstack:    orbstack.Settings,
		types.BackendDocker:      docker.Settings,
		types.BackendFirecracker: firecracker.Settings,
	} {
		got := backendSettings(t, schema, backendType)
		if len(got) != len(settings) {
			t.Errorf("%s: expected %d settings, got %d", backendType, len(settings), len(got))
		}
		for _, s := range settings {
			setting, ok := got[s.Name].(map[string]any)
			if !ok {
				t.Errorf("%s: expected the setting %s", backendType, s.Name)
				continue
			}
			if setting["description"] == "" || setting["description"] != s.Description {
				t.Errorf("%s: expected a description for %s, got %v", backendType, s.Name, setting["description"])
			}
			if value, _ := setting["default"].(string); value != s.Default {
				t.Errorf("%s: expected the default %q for %s, got %q", backendType, s.Default, s.Name, value)
			}
		}
	}
	for backendType, want := range map[types.BackendType][]string{
		types.BackendOrbstack:    {"isolate_network", "isolated"},
		types.BackendDocker:      {"runtime"},
		types.BackendFirecracker: {"boot_args", "data_dir", "firecracker", "kernel", "nameserver", "nat", "subnet"},
	} {
		var got []string
		for name := range backendSettings(t, schema, backendType) {
			got = append(got, name)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: expected the settings %q, got %q", backendType, want, got)
		}
	}
}

func TestDefaults(t *testing.T) {
	cfg, err := config.Parse([]byte("backends: [{name: b, type: docker}]\npools: [{name: p}]\n"), "yaml")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	if err := json.Unmarshal(data, &values); err != nil {
		t.Fatal(err)
	}
	// value returns the value at a path, in the first entry of each list.
	value := func(path string) any {
		var v any = values
		for name := range strings.SplitSeq(path, ".") {
			if list, ok := v.([]any); ok {
				v = list[0]
			}
			v = v.(map[string]any)[name]
		}
		return v
	}

	// These depend on something else, as their descriptions say
	computed := []string{"global.data_dir", "database.path", "pools.provider"}
	walk(readSchema(t), "", func(path string, setting map[string]any) {
		want, hasDefault := setting["default"]
		if path == "pools.instance.arch" {
			if want != orbstack.DefaultArch {
				t.Errorf("Expected the default architecture %s, got %v", orbstack.DefaultArch, want)
			}
			return
		}
		if path == "$schema" || path == "backends.name" || path == "backends.type" || path == "pools.name" {
			return
		}
		got := value(path)
		if path == "pools.enabled" {
			// It stays unset, so that a missing value can be told from false
			got = cfg.Pools[0].IsEnabled()
		}
		if hasDefault {
			if got != want {
				t.Errorf("%s: expected the default %v, got %v", path, got, want)
			}
			return
		}
		switch got {
		case nil, "", 0.0:
		default:
			_, isSection := got.(map[string]any)
			_, isList := got.([]any)
			if !isSection && !isList && !slices.Contains(computed, path) {
				t.Errorf("%s: expected a default in the schema, since it is %v", path, fmt.Sprint(got))
			}
		}
	})
}
