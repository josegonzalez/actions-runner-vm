package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
)

const reloadBase = `
github: {app_id: 1, installation_id: 2, private_key: secret-1, scope: {type: organization, name: o}}
backends:
  - {name: b1, type: docker}
  - {name: b2, type: orbstack, settings: {isolated: "true"}}
pools:
  - {name: linux, backend: b1, labels: [linux, x64], instance: {image: a}}
  - {name: mac, backend: b2, labels: [mac], instance: {image: b}, max_runners: 3, min_runners: 1}
`

func parse(t *testing.T, text string) *Config {
	t.Helper()
	cfg, err := Parse([]byte(text), "yaml")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestCompare(t *testing.T) {
	for _, tt := range []struct {
		name     string
		old, new string // What to replace in the file, or what to add without old
		changes  []string
		restart  []string
	}{
		{name: "the same"},
		{name: "defaults written out", old: "image: a}", new: "image: a, user: runner}, max_runners: 10, enabled: true, provider: github"},
		{name: "global default written out", new: "global: {max_concurrent_runners: 50, log_level: info, fast_refill: true}\nlogging: {runner_logs: {retention_days: 7}}\n"},
		{name: "limits", old: "max_runners: 3, min_runners: 1", new: "max_runners: 4, min_runners: 2", changes: []string{"pools[mac].max_runners: 3 to 4", "pools[mac].min_runners: 1 to 2"}},
		{name: "numbers of the server", new: "global: {max_concurrent_runners: 5, log_level: debug}\nlogging: {runner_logs: {retention_days: 1}, job_history: {retention_days: 2}}\n",
			changes: []string{"global.log_level: info to debug", "global.max_concurrent_runners: 50 to 5", "logging.runner_logs.retention_days: 7 to 1", "logging.job_history.retention_days: 30 to 2"}},
		{name: "both kinds", old: "image: b}, max_runners: 3", new: "image: c}, max_runners: 4", changes: []string{"pools[mac].max_runners: 3 to 4"}, restart: []string{"pools[mac].instance.image"}},
		{name: "disabled", old: "image: a}", new: "image: a}, enabled: false", restart: []string{"pools[linux].enabled"}},
		{name: "a secret", old: "secret-1", new: "secret-2", restart: []string{"github.private_key"}},
		{name: "a backend's settings", old: `{isolated: "true"}`, new: `{isolated: "false"}`, restart: []string{"backends[b2].settings"}},
		{name: "a pool's name", old: "name: linux", new: "name: other", restart: []string{"pools[linux]", "pools[other]"}},
		{name: "another pool", new: "  - {name: more, backend: b1, labels: [more], instance: {image: a}}\n", restart: []string{"pools[more]"}},
		{name: "a pool less", old: "  - {name: linux, backend: b1, labels: [linux, x64], instance: {image: a}}\n", restart: []string{"pools[linux]"}},
		{name: "a default from elsewhere", new: "global: {runner_version: 2.339.1}\n", restart: []string{"global.runner_version"}},
		{name: "a new section", new: "gitea: {url: 'https://gitea.example.com', token: t, scope: {type: organization, name: o}}\n", restart: []string{"gitea.url", "gitea.token", "gitea.scope.type", "gitea.scope.name"}},
	} {
		text := reloadBase + tt.new
		if tt.old != "" {
			text = strings.Replace(reloadBase, tt.old, tt.new, 1)
		}
		changes, restart := Compare(parse(t, reloadBase), parse(t, text))
		var got []string
		for _, c := range changes {
			got = append(got, fmt.Sprintf("%s: %v to %v", c.Name, c.Old, c.New))
		}
		if !slices.Equal(got, tt.changes) || !slices.Equal(restart, tt.restart) {
			t.Errorf("%s: expected %v and %v, got %v and %v", tt.name, tt.changes, tt.restart, got, restart)
		}
	}
}

func TestCompare_Order(t *testing.T) {
	from, to := parse(t, reloadBase), parse(t, reloadBase)
	slices.Reverse(to.Pools)
	slices.Reverse(to.Backends)
	if changes, restart := Compare(from, to); len(changes)+len(restart) != 0 {
		t.Errorf("Expected no change, got %v and %v", changes, restart)
	}
}

// Every setting must count, also one that is added later. One with the tag must also be
// in Server.Reload, and in the list of the documentation.
func TestCompare_EverySetting(t *testing.T) {
	var reloadable []string
	settings := 0
	var walk func(section string, find func(cfg *Config) reflect.Value)
	walk = func(section string, find func(cfg *Config) reflect.Value) {
		for i := range find(parse(t, reloadBase)).NumField() {
			field := find(parse(t, reloadBase)).Type().Field(i)
			at := func(cfg *Config) reflect.Value { return find(cfg).Field(i) }
			name := section + field.Tag.Get("yaml")
			switch {
			case !field.IsExported():
				continue
			case field.Type.Kind() == reflect.Struct:
				walk(name+".", at)
				continue
			case field.Type.Kind() == reflect.Slice && field.Type.Elem().Kind() == reflect.Struct:
				first := func(cfg *Config) reflect.Value { return at(cfg).Index(0) }
				walk(fmt.Sprintf("%s[%s].", name, first(parse(t, reloadBase)).FieldByName("Name")), first)
				continue
			case section != "" && name == section+"name" && strings.Contains(section, "["):
				continue // Another name is another pool or backend
			}
			settings++

			to := parse(t, reloadBase)
			value := at(to)
			switch value.Kind() {
			case reflect.String:
				value.SetString("changed")
			case reflect.Int, reflect.Int64:
				value.SetInt(value.Int() + 1)
			case reflect.Bool:
				value.SetBool(!value.Bool())
			case reflect.Slice:
				value.Set(reflect.ValueOf([]string{"changed"}))
			case reflect.Map:
				value.Set(reflect.ValueOf(map[string]string{"changed": "x"}))
			case reflect.Pointer:
				value.Set(reflect.New(value.Type().Elem()))
			default:
				t.Fatalf("Add %s to this test", value.Kind())
			}
			changes, restart := Compare(parse(t, reloadBase), to)
			if len(changes) == 1 && changes[0].Name == name && len(restart) == 0 {
				reloadable = append(reloadable, name)
			} else if len(changes) != 0 || !slices.Equal(restart, []string{name}) {
				t.Errorf("Expected a change of %s, got %v and %v", name, changes, restart)
			}
		}
	}
	walk("", func(cfg *Config) reflect.Value { return reflect.ValueOf(cfg).Elem() })

	want := []string{
		"global.log_level", "global.max_concurrent_runners", "global.fast_refill", "pools[linux].max_runners", "pools[linux].min_runners", "pools[linux].keep_failed", "pools[linux].price_per_minute",
		"logging.runner_logs.retention_days", "logging.job_history.retention_days",
	}
	if !slices.Equal(reloadable, want) {
		t.Errorf("Expected that %v can be reloaded, got %v", want, reloadable)
	}
	if settings < 40 {
		t.Errorf("Expected more settings, got %d", settings)
	}
}

func TestLoad_Files(t *testing.T) {
	dir := t.TempDir()
	file := func(name string, size int) string {
		path := filepath.Join(dir, name)
		data := parseSample + "#" + strings.Repeat("x", size-len(parseSample)-1)
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	largest, tooLarge := file("largest.yaml", 1<<20), file("large.yaml", 1<<20+1)
	link := filepath.Join(dir, "link.yaml")
	if err := os.Symlink(largest, link); err != nil {
		t.Fatal(err)
	}
	pipe := filepath.Join(dir, "pipe.yaml")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(dir, "folder.yaml")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}

	for _, load := range []func(string) (*Config, error){Load, Reload} {
		for _, path := range []string{largest, link} {
			if _, err := load(path); err != nil {
				t.Errorf("%s: %v", path, err)
			}
		}
		if _, err := load(tooLarge); err == nil || !strings.Contains(err.Error(), "large.yaml is larger than 1 MiB") {
			t.Errorf("Expected an error about the size, got %v", err)
		}
	}
	for _, path := range []string{pipe, folder} {
		if _, err := Reload(path); err == nil || !strings.Contains(err.Error(), "is not a regular file, so it can only be read when arvm starts") {
			t.Errorf("%s: expected an error about the kind of file, got %v", path, err)
		}
	}

	written := make(chan error, 1)
	go func() { written <- os.WriteFile(pipe, []byte(parseSample), 0o600) }()
	if cfg, err := Load(pipe); err != nil || len(cfg.Pools) != 1 {
		t.Errorf("Expected the pipe to work at the start, got %v", err)
	}
	if err := <-written; err != nil {
		t.Error(err)
	}
}
