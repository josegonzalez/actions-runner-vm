package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
)

const secret = "secret-value"

// problemsOf returns the lines of the check, or nil if the file passes it. Any
// other error fails the test.
func problemsOf(t *testing.T, content, format string) []string {
	t.Helper()
	_, err := Parse([]byte(content), format)
	if err == nil {
		return nil
	}
	var mismatch *CheckError
	if !errors.As(err, &mismatch) {
		t.Fatalf("Expected no error or a CheckError for %q, got %v", content, err)
	}
	return mismatch.Problems
}

func checkProblems(t *testing.T, content, format string, want ...string) {
	t.Helper()
	if got := problemsOf(t, content, format); !slices.Equal(got, want) {
		t.Errorf("Expected the problems %q for %s:\n%s\ngot %q", want, format, content, got)
	}
}

// mustParse parses a file that has no problems.
func mustParse(t *testing.T, content, format string) *Config {
	t.Helper()
	cfg, err := Parse([]byte(content), format)
	if err != nil {
		t.Fatalf("Unexpected error for %s:\n%s\n%v", format, content, err)
	}
	return cfg
}

// matchesSchema reports whether a file matches the schema as an editor checks
// it, including required settings.
func matchesSchema(t *testing.T, content string) bool {
	t.Helper()
	root, err := decodeYAML([]byte(content))
	if err != nil {
		t.Fatal(err)
	}
	return loadSchema().compiled.Validate(root) == nil
}

// backend returns a configuration with one backend.
func backend(settings string) string {
	return "backends: [{name: b, " + settings + "}]\n"
}

func TestCheck_Minimal(t *testing.T) {
	want := mustParse(t, parseSample, "yaml")
	for format, content := range map[string]string{
		"toml": `
[github]
app_id = 1
installation_id = 2
private_key = "key"
scope = {type = "organization", name = "my-org"}
[[backends]]
name = "docker"
type = "docker"
[[pools]]
name = "linux"
backend = "docker"
labels = ["self-hosted"]
instance = {image = "ubuntu"}
[api.auth]
mode = "required"
`,
		"json": `{
"github": {"app_id": 1, "installation_id": 2, "private_key": "key", "scope": {"type": "organization", "name": "my-org"}},
"backends": [{"name": "docker", "type": "docker"}],
"pools": [{"name": "linux", "backend": "docker", "labels": ["self-hosted"], "instance": {"image": "ubuntu"}}],
"api": {"auth": {"mode": "required"}}
}`,
	} {
		got := mustParse(t, content, format)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: expected %+v, got %+v", format, want, got)
		}
		if err := got.Validate(); err != nil {
			t.Errorf("%s: unexpected error: %v", format, err)
		}
	}
	if !matchesSchema(t, parseSample) {
		t.Error("Expected the sample to match the schema")
	}
}

func TestLoad_Checks(t *testing.T) {
	for name, content := range map[string]string{
		"config.yaml": "databse: {}\n",
		"config.toml": "[databse]\n",
		"config.json": `{"databse": {}}`,
	} {
		path := write(t, content, t.TempDir(), name)
		_, err := Load(path)
		if err == nil || err.Error() != "databse: unknown setting, did you mean database?" {
			t.Errorf("%s: expected an error for the section, got %v", name, err)
		}
	}
}

// commented matches a setting that is commented out, and not prose.
var commented = regexp.MustCompile(`(?m)^( *)# ((?:- )?[a-z_]+:(?: |$)|  +(?:- )?[a-z_]+:(?: |$)|#)`)

func TestExampleConfig(t *testing.T) {
	data, err := os.ReadFile("../../configs/config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	uncommented := commented.ReplaceAllString(string(data), "$1$2")
	for _, text := range []string{"base_max_age", "kernel", "runtime", "private_key"} {
		if !regexp.MustCompile(`(?m)^ *` + text + `:`).MatchString(uncommented) {
			t.Errorf("Expected %s to be uncommented", text)
		}
	}
	for name, content := range map[string]string{"as it is": string(data), "with all settings": uncommented} {
		cfg := mustParse(t, content, "yaml")
		if err := cfg.Validate(); err != nil {
			t.Errorf("%s: unexpected error: %v", name, err)
		}
		if !matchesSchema(t, content) {
			t.Errorf("%s: expected the example to match the schema", name)
		}
	}
}

// Every example in the docs that has a section of the configuration is
// checked, and the complete ones also by Validate.
func TestDocsExamples(t *testing.T) {
	paths, err := filepath.Glob("../../docs/*.md")
	if err != nil {
		t.Fatal(err)
	}
	paths = append(paths, "../../README.md")
	block := regexp.MustCompile("(?ms)^ *```(yaml|toml|json)\n(.*?)^ *```$")
	sections := propertyNames(loadSchema().doc)

	checked, complete := 0, 0
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range block.FindAllStringSubmatch(string(data), -1) {
			format, content := m[1], m[2]
			var keys map[string]any
			switch format {
			case "yaml":
				err = yaml.Unmarshal([]byte(content), &keys)
			case "json":
				err = json.Unmarshal([]byte(content), &keys)
			default:
				_, err = Parse([]byte(content), format)
			}
			if err != nil {
				t.Errorf("%s: cannot read the example, %v:\n%s", path, err, content)
				continue
			}
			found := 0
			for _, name := range []string{"github", "backends", "pools"} {
				if _, ok := keys[name]; ok {
					found++
				}
			}
			if !slices.ContainsFunc(sections, func(name string) bool { _, ok := keys[name]; return ok }) {
				continue
			}
			checked++
			cfg, err := Parse([]byte(content), format)
			if err != nil {
				t.Errorf("%s: %v:\n%s", path, err, content)
				continue
			}
			if found < 3 {
				continue
			}
			complete++
			if err := cfg.Validate(); err != nil {
				t.Errorf("%s: %v:\n%s", path, err, content)
			}
			if !matchesSchema(t, content) {
				t.Errorf("%s: expected the example to match the schema:\n%s", path, content)
			}
		}
	}
	if checked < 15 || complete < 1 {
		t.Errorf("Expected to find the examples, got %d and %d complete ones", checked, complete)
	}
}

func TestCheck_ListsEveryProblem(t *testing.T) {
	checkProblems(t, "pools: [{max_runners: two, max_runner: 2}]\n", "yaml",
		"pools[0].max_runner: unknown setting, did you mean max_runners?",
		"pools[0].max_runners: must be a whole number")
}

func TestCheck_RequiredSettings(t *testing.T) {
	const (
		app   = "github: {app_id: 1, installation_id: 2, private_key: key, scope: {type: organization, name: o}}\n"
		gitea = "gitea: {url: 'http://g', token: t, scope: {type: organization, name: o}}\n"
		b     = "backends: [{name: b, type: docker}]\n"
		p     = "pools: [{name: p, backend: b, labels: [l], instance: {image: i}}]\n"
	)
	for _, content := range []string{app + b + p, gitea + b + p, app + gitea + b + p,
		gitea + "github: {scale_set_prefix: x}\n" + b + p,
		app + "gitea: {poll_interval: 5s}\n" + b + p,
		strings.Replace(gitea, "organization, name: o", "instance", 1) + b + p,
		app + strings.Replace(b, "docker", "firecracker, settings: {kernel: k}", 1) + p,
	} {
		if err := mustParse(t, content, "yaml").Validate(); err != nil {
			t.Errorf("Unexpected error for %s: %v", content, err)
		}
		if !matchesSchema(t, content) {
			t.Errorf("Expected a match with the schema for %s", content)
		}
	}

	// Each one changes the text old in the valid configuration
	for _, tt := range []struct{ base, old, new, want string }{
		{app, app, "", "a github or gitea section is required"},
		{app, app, "github:\n", "a github or gitea section is required"},
		{app, app, "github: {scale_set_prefix: x}\n", "a github or gitea section is required"},
		{app, "app_id: 1, ", "", "github.app_id"},
		{app, "app_id: 1, ", "app_id: , ", "github.app_id"},
		{app, "installation_id: 2, ", "", "github.installation_id"},
		{app, "private_key: key, ", "", "github.private_key_path or github.private_key"},
		{app, ", scope: {type: organization, name: o}", "", "github.scope.type"},
		{app, "type: organization, ", "", "github.scope.type"},
		{app, "type: organization, ", "type: , ", "github.scope.type"},
		{app, "type: organization, ", "type: '', ", "github.scope.type"},
		{app, ", name: o", "", "github.scope.name"},
		{gitea, "url: 'http://g', ", "", "gitea.url"},
		{gitea, "token: t, ", "", "gitea.token_path or gitea.token"},
		{gitea, "type: organization, ", "", "gitea.scope.type"},
		{gitea, ", name: o", "", "gitea.scope.name"},
		{app, b, "", "at least one backend"},
		{app, b, "backends: []\n", "at least one backend"},
		{app, "[{name: b, type", "[{type", "backend name"},
		{app, ", type: docker", "", "backend type"},
		{app, "type: docker", "type: ''", "backend type"},
		{app, "type: docker", "type: ", "backend type"},
		{app, "type: docker", "type: firecracker", "settings.kernel"},
		{app, "type: docker", "type: firecracker, settings: {nat: false}", "settings.kernel"},
		{app, "type: docker", "type: firecracker, settings: {kernel: ''}", "settings.kernel"},
		{app, p, "", "at least one pool"},
		{app, p, "pools:\n", "at least one pool"},
		{app, "name: p, ", "", "pool name"},
		{app, "name: p, ", "name: , ", "pool name"},
		{app, "name: p, ", "name: '', ", "pool name"},
		{app, "backend: b, ", "", "pool backend"},
		{app, "labels: [l], ", "", "at least one label"},
		{app, "labels: [l], ", "labels: [], ", "at least one label"},
		{app, "labels: [l], ", "labels: , ", "at least one label"},
		{app, ", instance: {image: i}", "", "instance.image"},
		{app, "image: i", "", "instance.image"},
		{app, "image: i", "image: ''", "instance.image"},
	} {
		content := strings.Replace(tt.base+b+p, tt.old, tt.new, 1)
		if content == tt.base+b+p {
			t.Fatalf("Expected %q to be replaced", tt.old)
		}
		path := write(t, content, t.TempDir(), "config.yaml")
		cfg, err := Load(path)
		if err != nil {
			t.Errorf("Unexpected error for %s: %v", content, err)
			continue
		}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("Expected an error with %q for %s, got %v", tt.want, content, err)
		}
		if matchesSchema(t, content) {
			t.Errorf("Expected no match with the schema for %s", content)
		}
	}
}

func TestCheck_UnknownKeys(t *testing.T) {
	checkProblems(t, "databse: {}\npools: [{max_runner: 1, instance: {cpu: 1}, x-defaults: {}}]\n1: a\n", "yaml",
		"1: unknown setting",
		"databse: unknown setting, did you mean database?",
		"pools[0].instance.cpu: unknown setting, did you mean cpus?",
		"pools[0].max_runner: unknown setting, did you mean max_runners?",
		"pools[0].x-defaults: unknown setting")

	cfg := mustParse(t, `
$schema: https://example.com/schema.json
x-defaults: &defaults
  2024-01-01: .nan
  1: 2024-01-01
  ? {a: b}
  : c
x-pool: &pool
  labels: [linux]
  max_runners: 3
  instance: &instance {image: ubuntu, cpus: 2}
pools:
  - <<: *pool
    name: a
    max_runners: 4
  - name: b
    instance: *instance
`, "yaml")
	if p := cfg.Pools[0]; p.Name != "a" || p.MaxRunners != 4 || p.Instance.CPUs != 2 || !slices.Equal(p.Labels, []string{"linux"}) {
		t.Errorf("Expected the settings of the anchor, got %+v", p)
	}
	if p := cfg.Pools[1]; p.Instance.Image != "ubuntu" {
		t.Errorf("Expected the instance of the anchor, got %+v", p)
	}
	mustParse(t, "\"$schema\" = \"x\"\n[x-defaults]\na = 2024-01-01\nb = nan\n", "toml")
	mustParse(t, `{"$schema": "x", "x-defaults": {"a": 1e999}}`, "json")
}

func TestCheck_PassedOnSettings(t *testing.T) {
	const settings = "settings: {limits.kernel.nofile: \"1024\", 1: a}"
	for _, name := range []string{"lxd", "incus-vm", "incus-container"} {
		cfg := mustParse(t, backend("type: "+name+", "+settings), "yaml")
		want := map[string]string{"limits.kernel.nofile": "1024", "1": "a"}
		if got := cfg.Backends[0].Settings; !reflect.DeepEqual(got, want) {
			t.Errorf("Expected %v, got %v", want, got)
		}
		checkProblems(t, backend("type: "+name+", settings: {a: [1], b: {c: d}}"), "yaml",
			"backends[0].settings.a: must be text", "backends[0].settings.b: must be text")
	}
	checkProblems(t, backend("type: docker, settings: {limits.kernel.nofile: \"1024\"}"), "yaml",
		"backends[0].settings.limits.kernel.nofile: unknown setting")
}

func TestCheck_KeySpelling(t *testing.T) {
	const want = "GitHub: unknown setting, did you mean github?"
	checkProblems(t, `{"GitHub": {"app_id": 1}}`, "json", want)
	checkProblems(t, "[GitHub]\napp_id = 1\n", "toml", want)
}

func TestCheck_EmptyValues(t *testing.T) {
	const content = `
global: {data_dir: , log_level: "", runner_version: ""}
backends: [{name: b, type: docker, remote: , settings: }]
pools: [{name: p, provider: "", max_runners: , instance: }]
api: {auth: {mode: ""}, tls: }
database:
`
	cfg := mustParse(t, content, "yaml")
	want := mustParse(t, "backends: [{name: b, type: docker}]\npools: [{name: p}]\n", "yaml")
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("Expected the defaults %+v, got %+v", want, cfg)
	}
	mustParse(t, "", "yaml")
	mustParse(t, "# only a comment\n", "yaml")
	mustParse(t, "", "toml")
	mustParse(t, "null", "json")

	const complete = parseSample + "global: {log_level: , runner_version: ''}\ndatabase:\n"
	if !matchesSchema(t, complete) {
		t.Error("Expected the schema to allow empty optional settings")
	}

	// An entry without a value counts as not set too
	if cfg := mustParse(t, "pools: [null, {name: p, labels: [a, null]}]\n", "yaml"); len(cfg.Pools) != 1 || len(cfg.Pools[0].Labels) != 1 {
		t.Errorf("Expected empty entries to be ignored, got %+v", cfg.Pools)
	}
}

func TestCheck_Types(t *testing.T) {
	const quote = ": must be text, so put it in quotes"
	checkProblems(t, "pools: [{name: 1, labels: [24.04, true, 2024-01-01, yes, '1'], instance: {image: 22.04}}]\n", "yaml",
		"pools[0].instance.image"+quote, "pools[0].labels[0]"+quote, "pools[0].labels[1]"+quote, "pools[0].labels[2]"+quote, "pools[0].name"+quote)
	checkProblems(t, "[[pools]]\nlabels = [24.04, 2024-01-01]\n", "toml", "pools[0].labels[0]"+quote, "pools[0].labels[1]"+quote)

	for _, value := range []string{"yes", "no", "on", "off", "y", "n", "'true'", "1"} {
		checkProblems(t, "pools: [{instance: {nested: "+value+"}}]\n", "yaml", "pools[0].instance.nested: must be true or false")
	}

	for _, value := range []string{"2.5", "two", "'2'", "2024-01-01", ".nan", "true", "''"} {
		checkProblems(t, "pools: [{max_runners: "+value+"}]\n", "yaml", "pools[0].max_runners: must be a whole number")
	}
	for _, value := range []string{"99999999999999999999", "9223372036854775808", "-1e30", ".inf"} {
		checkProblems(t, "github: {app_id: "+value+"}\n", "yaml", "github.app_id: the number is too large or too small")
	}
	for _, value := range []string{"2", "2.0", "0x2", "0b10"} {
		if cfg := mustParse(t, "pools: [{max_runners: "+value+"}]\n", "yaml"); cfg.Pools[0].MaxRunners != 2 {
			t.Errorf("Expected %s to be 2, got %d", value, cfg.Pools[0].MaxRunners)
		}
	}
	if cfg := mustParse(t, `{"github": {"app_id": 9223372036854775807}}`, "json"); cfg.GitHub.AppID != 9223372036854775807 {
		t.Errorf("Expected the exact number, got %d", cfg.GitHub.AppID)
	}

	checkProblems(t, "global: []\npools: {}\nbackends: [a]\ngithub: {scope: ''}\n", "yaml",
		"backends[0]: must be a section with settings", "github.scope: must be a section with settings",
		"global: must be a section with settings", "pools: must be a list")
	for format, content := range map[string]string{"yaml": "[a]", "json": `"a"`} {
		checkProblems(t, content, format, "the configuration must have sections with settings")
	}
}

func TestCheck_BackendSettings(t *testing.T) {
	const wantBool = "must be true or false"
	for _, value := range []string{"false", `"false"`, `"0"`, `""`, "", "1", "True", "t"} {
		cfg := mustParse(t, backend("type: orbstack, settings: {isolated: "+value+"}"), "yaml")
		if got, want := cfg.Backends[0].Settings["isolated"], strings.Trim(value, `"`); got != want {
			t.Errorf("Expected the text %q, got %q", want, got)
		}
	}
	for _, value := range []string{"maybe", "yes", "2", "01", "2024-01-01", "[]"} {
		checkProblems(t, backend("type: orbstack, settings: {isolated: "+value+"}"), "yaml", "backends[0].settings.isolated: "+wantBool)
	}
	checkProblems(t, backend("type: firecracker, settings: {nat: maybe}"), "yaml", "backends[0].settings.nat: "+wantBool)

	const quote = ": must be text, so put it in quotes"
	checkProblems(t, "[[backends]]\ntype = \"orbstack\"\nsettings = {isolated = false}\n", "toml", "backends[0].settings.isolated"+quote)
	checkProblems(t, `{"backends": [{"type": "orbstack", "settings": {"isolated": false}}]}`, "json", "backends[0].settings.isolated"+quote)
	mustParse(t, `{"backends": [{"type": "orbstack", "settings": {"isolated": "false"}}]}`, "json")

	cfg := mustParse(t, backend("type: lxd, settings: {limits.cpu: 4, user.built: 2024-01-01, version: 1.10, hex: 0x1F}"), "yaml")
	want := map[string]string{"limits.cpu": "4", "user.built": "2024-01-01", "version": "1.10", "hex": "0x1F"}
	if got := cfg.Backends[0].Settings; !reflect.DeepEqual(got, want) {
		t.Errorf("Expected %v, got %v", want, got)
	}
	checkProblems(t, "[[backends]]\ntype = \"lxd\"\n[backends.settings]\n\"limits.cpu\" = 4\n\"user.built\" = 2024-01-01\n", "toml",
		"backends[0].settings.limits.cpu"+quote, "backends[0].settings.user.built"+quote)

	checkProblems(t, backend("type: orbstack, settings: {isolate: false}"), "yaml",
		"backends[0].settings.isolate: unknown setting, did you mean isolated?")

	// Each backend keeps its own settings, also after an entry without one
	cfg = mustParse(t, "backends: [{type: docker}, null, {type: lxd, settings: {a: 1}}]\n", "yaml")
	if got := cfg.Backends[1].Settings["a"]; got != "1" {
		t.Errorf("Expected the settings of the backend, got %+v", cfg.Backends)
	}
	checkProblems(t, "backends: [a, {type: docker, settings: {b: 1}}]\n", "yaml",
		"backends[0]: must be a section with settings", "backends[1].settings.b: unknown setting")

	// Aliases and merges work in settings
	cfg = mustParse(t, "x-a: &a {settings: &s {limits.cpu: 4}}\nbackends: [{<<: *a, type: lxd}, {type: lxd, settings: {<<: *s, b: 1}}]\n", "yaml")
	if got := cfg.Backends; got[0].Settings["limits.cpu"] != "4" || got[1].Settings["limits.cpu"] != "4" || got[1].Settings["b"] != "1" {
		t.Errorf("Expected the settings of the anchor, got %+v", got)
	}
}

func TestCheck_UnknownBackendType(t *testing.T) {
	for _, content := range []string{
		"github: {app_id: 1, installation_id: 2, private_key: k, scope: {type: organization, name: o}}\nbackends: [{name: b, settings: {isolated: false, a: [1]}}]\n",
		"github: {app_id: 1, installation_id: 2, private_key: k, scope: {type: organization, name: o}}\nbackends: [{name: b, type: '', settings: {isolated: false}}]\n",
	} {
		if err := mustParse(t, content, "yaml").Validate(); err == nil || !strings.Contains(err.Error(), "backend type is required") {
			t.Errorf("Expected an error for the type, got %v", err)
		}
	}
	mustParse(t, `{"backends": [{"name": "b", "settings": {"isolated": false}}]}`, "json")
	checkProblems(t, backend("type: dokcer, settings: {runtime: x}"), "yaml",
		"backends[0].type: must be one of orbstack, incus-vm, incus-container, lxd, docker, firecracker")
	checkProblems(t, `{"backends": [{"type": "dokcer", "settings": {"runtime": 1}}]}`, "json",
		"backends[0].type: must be one of orbstack, incus-vm, incus-container, lxd, docker, firecracker")
	checkProblems(t, backend("type: 5"), "yaml", "backends[0].type: must be text, so put it in quotes")
}

func TestCheck_Values(t *testing.T) {
	for _, tt := range []struct{ content, want string }{
		{"global: {log_level: loud}", "global.log_level: must be one of trace, debug, info, warn, warning, error, fatal"},
		{"global: {log_level: INFO}", "global.log_level: must be one of trace, debug, info, warn, warning, error, fatal"},
		{"api: {auth: {mode: maybe}}", "api.auth.mode: must be one of none, optional, required"},
		{"github: {scope: {type: user}}", "github.scope.type: must be one of organization, repository"},
		{"github: {scope: {type: instance}}", "github.scope.type: must be one of organization, repository"},
		{"gitea: {scope: {type: user}}", "gitea.scope.type: must be one of instance, organization, repository"},
		{"global: {runner_version: latest}", "global.runner_version: must look like 2.339.1"},
		{"gitea: {runner_version: v6.2.1}", "gitea.runner_version: must look like 6.2.1"},
		{"pools: [{provider: gitlab}]", "pools[0].provider: must be one of github, gitea"},
	} {
		checkProblems(t, tt.content, "yaml", tt.want)
	}

	for path, content := range map[string]string{
		"pools[0].instance.cpus":             "pools: [{instance: {cpus: %d}}]",
		"pools[0].instance.memory_mb":        "pools: [{instance: {memory_mb: %d}}]",
		"pools[0].instance.disk_gb":          "pools: [{instance: {disk_gb: %d}}]",
		"pools[0].max_runners":               "pools: [{max_runners: %d}]",
		"pools[0].min_runners":               "pools: [{min_runners: %d}]",
		"global.max_concurrent_runners":      "global: {max_concurrent_runners: %d}",
		"global.dispatch_concurrency":        "global: {dispatch_concurrency: %d}",
		"logging.runner_logs.retention_days": "logging: {runner_logs: {retention_days: %d}}",
		"logging.job_history.retention_days": "logging: {job_history: {retention_days: %d}}",
	} {
		checkProblems(t, fmt.Sprintf(content, -1), "yaml", path+": must not be negative")
		mustParse(t, fmt.Sprintf(content, 0), "yaml")
	}
}

// enumAt returns the values of a setting in the schema, except for the empty
// ones.
func enumAt(pointer string) []string {
	var values []string
	for _, value := range schemaAt("#" + pointer).(map[string]any)["enum"].([]any) {
		if value != nil && value != "" {
			values = append(values, value.(string))
		}
	}
	slices.Sort(values)
	return values
}

func TestSchema_Enums(t *testing.T) {
	levels := slices.Sorted(slices.Values(logging.Levels))
	if got := enumAt("/properties/global/properties/log_level"); !slices.Equal(got, levels) {
		t.Errorf("Expected the log levels %q, got %q", levels, got)
	}

	// The constants are read from the source, so that a new one is noticed
	file, err := parser.ParseFile(token.NewFileSet(), "../types/backend.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var backendTypes []string
	ast.Inspect(file, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		if name, ok := spec.Type.(*ast.Ident); ok && name.Name == "BackendType" {
			value, err := strconv.Unquote(spec.Values[0].(*ast.BasicLit).Value)
			if err != nil {
				t.Fatal(err)
			}
			backendTypes = append(backendTypes, value)
		}
		return true
	})
	slices.Sort(backendTypes)
	if got := enumAt("/properties/backends/items/properties/type"); len(got) == 0 || !slices.Equal(got, backendTypes) {
		t.Errorf("Expected the backend types %q, got %q", backendTypes, got)
	}
	for _, name := range backendTypes {
		if !knownType(map[string]any{"type": name}) {
			t.Errorf("Expected %s to be a known type", name)
		}
	}
	for _, section := range []string{"global", "gitea"} {
		schema := schemaAt("#/properties/" + section + "/properties/runner_version").(map[string]any)
		if got, want := schema["pattern"], "^$|"+runnerVersionPattern.String(); got != want {
			t.Errorf("Expected the pattern %q of Validate, got %q", want, got)
		}
	}
}

func TestCheck_Order(t *testing.T) {
	pools := strings.Repeat("  - {}\n", 2) + "  - {max_runner: 1}\n" + strings.Repeat("  - {}\n", 7) + "  - {max_runner: 1}\n"
	content := "pools:\n" + pools + "backends: [{type: dokcer}]\n"
	want := []string{
		"backends[0].type: must be one of orbstack, incus-vm, incus-container, lxd, docker, firecracker",
		"pools[2].max_runner: unknown setting, did you mean max_runners?",
		"pools[10].max_runner: unknown setting, did you mean max_runners?",
	}
	checkProblems(t, content, "yaml", want...)
	_, err := Parse([]byte(content), "yaml")
	if got := err.Error(); got != "3 problems:\n"+strings.Join(want, "\n") {
		t.Errorf("Expected one line for each problem, got %q", got)
	}

	checkProblems(t, "api: {auth: {mod: none}}", "yaml", "api.auth.mod: unknown setting, did you mean mode?")
	checkProblems(t, "api: {tls: {ip: 1, certificate: 1}}", "yaml",
		"api.tls.certificate: unknown setting", "api.tls.ip: unknown setting")
}

func TestCheck_HidesValues(t *testing.T) {
	for _, tt := range []struct{ format, content, want string }{
		{"yaml", "github: secret-value", "github: "},
		{"yaml", "github: {app_id: secret-value}", "github.app_id: "},
		{"yaml", "github: {private_key: [secret-value]}", "github.private_key: "},
		{"yaml", "global: {log_level: secret-value}", "global.log_level: "},
		{"yaml", "global: {runner_version: secret-value}", "global.runner_version: "},
		{"yaml", "github: {app_id: 1, private_key:secret-value}", "github.private_key...: unknown setting"},
		{"yaml", "secret-value", "the configuration must have"},
		{"yaml", backend("type: orbstack, settings: {isolated: secret-value}"), "backends[0].settings.isolated: "},
		{"json", `{"github": {"app_id": 99999999999999999999}}`, "github.app_id: "},

		{"toml", "[github]\nprivate_key = secret-value", "line 2: "},
		{"toml", "[github]\nprivate_kye = secret-value", "line 2: "},
		{"toml", "a = 1\n\n[github]\napp_id = 99999999999999999999", "line 4: "},
		{"yaml", "github:\n  app_id: 1\n  private_key: *secret-value\napi: {}\n", "line 3: "},
		{"yaml", "github: *secret-value", "line 1: "},
		{"yaml", "github:\n  secret-value: 1\n  secret-value: 2\n", "line 3: "},
		{"yaml", "api: {}\ngithub: &secret-value\n  scope: *secret-value\n", "line "},
		{"yaml", "github:\n  app_id: !!int secret-value\n", "line 2: "},
		{"yaml", "github:\n  {secret-value: 1}: 2\n", "line 2: "},
		{"yaml", "api: {}\ngithub:\n  private_key: \"secret-value", "line "},
		{"yaml", "private_key: secret-value: x", "line 1: "},
		{"yaml", "github:\n  <<: secret-value\n", "line 2: "},
		{"json", "{\"github\":\n{\"private_key\": secret-value}}", "line 2: "},
		{"json", "", "line 1: "},
		{"json", "{} secret-value", "line 1: "},
	} {
		_, err := Parse([]byte(tt.content), tt.format)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("Expected an error with %q for %q, got %v", tt.want, tt.content, err)
			continue
		}
		for _, value := range []string{secret, "secret", "99999999999999999999", "1e+20"} {
			if strings.Contains(err.Error(), value) {
				t.Errorf("Expected no value in the error for %q, got %v", tt.content, err)
			}
		}
	}
}

// An alias can make a small file very large.
func TestParse_ExcessiveAliases(t *testing.T) {
	content := "x-a: &a [x, x, x, x, x, x, x, x, x, x]\n"
	for _, name := range []string{"b", "c", "d", "e", "f", "g"} {
		previous := string(name[0] - 1)
		content += "x-" + name + ": &" + name + " [" + strings.Repeat("*"+previous+", ", 10) + "]\n"
	}
	_, err := Parse([]byte(content+"pools: *g\n"), "yaml")
	if err == nil || !strings.Contains(err.Error(), "too many aliases") {
		t.Errorf("Expected an error for the aliases, got %v", err)
	}
}

// encoding/json merges the sections of a repeated key.
func TestParse_RepeatedJSONKeys(t *testing.T) {
	cfg := mustParse(t, `{"api": {"auth": {"mode": "required"}}, "api": {"listen": ":1"}, "api": null, "github": {"app_id": 1, "app_id": 2}}`, "json")
	if cfg.API.Auth.Mode != "required" || cfg.API.Listen != ":1" || cfg.GitHub.AppID != 2 {
		t.Errorf("Expected the merged sections, got %+v", cfg)
	}
	checkProblems(t, `{"api": {"auht": {}}, "api": {}}`, "json", "api.auht: unknown setting, did you mean auth?")
}

func TestCheck_NoNetwork(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests++ }))
	defer server.Close()
	mustParse(t, "$schema: "+server.URL+"\n"+parseSample, "yaml")
	mustParse(t, "\"$schema\" = \""+server.URL+"\"\n", "toml")
	mustParse(t, `{"$schema": "`+server.URL+`"}`, "json")
	if requests != 0 {
		t.Errorf("Expected no request, got %d", requests)
	}
}
