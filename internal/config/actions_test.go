package config

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestCachedActions(t *testing.T) {
	const commit = "fbc6f3992d24b796d5a048ff273f7fcc4a7b6c09"
	content := func(entries []string) string {
		data, err := json.Marshal(entries)
		if err != nil {
			t.Fatal(err)
		}
		return "global:\n  cached_actions: " + string(data) + "\n" + parseSample
	}
	valid := []string{"actions/checkout@v5", "Actions/Checkout@V5", "a-b_c/d.e_f-g@releases/v1", "actions/checkout@" + commit, "a/b@x@y"}
	for _, entries := range [][]string{nil, {}, valid} {
		cfg := mustParse(t, content(entries), "yaml")
		if err := cfg.Validate(); err != nil || !matchesSchema(t, content(entries)) {
			t.Errorf("%v: expected no error and a match with the schema, got %v", entries, err)
		}
		actions, err := ParseCachedActions(cfg.Global.CachedActions)
		var got []string
		for _, a := range actions {
			got = append(got, a.String())
		}
		if err != nil || !slices.Equal(got, entries) {
			t.Errorf("Expected %v, got %v, %v", entries, got, err)
		}
	}
	for entry, want := range map[string]string{
		"actions/checkout": "such as", "actions/checkout@": "such as", "a@v1": "such as", "": "such as", "/b@v1": "such as", "a/@v1": "such as",
		"a/..@v1": "such as", "a/.@v1": "such as", "../b@v1": "such as", "a b/c@v1": "such as", "a/b@v 1": "such as", "a/b@v1\n": "such as",
		"docker://alpine:3@x": "such as", "https://github.com/a/b@v1": "such as", "./a@v1": "such as",
		"github/codeql-action/init@v3": "github/codeql-action@v3", "a/b/c/d@v3": "a/b@v3",
		"ACTIONS/checkout@v4": "same action twice", "actions/checkout@v4": "same action twice",
	} {
		cfg := mustParse(t, parseSample, "yaml")
		cfg.Global.CachedActions = []string{"actions/checkout@v4", entry}
		quoted, _ := json.Marshal(entry)
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "global.cached_actions") || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), string(quoted)) {
			t.Errorf("%q: expected an error with %q and the entry, got %v", entry, want, err)
		}
	}
	// The schema leaves this to Validate, which says what to write instead
	if !matchesSchema(t, content([]string{"github/codeql-action/init@v3"})) || matchesSchema(t, content([]string{"actions/checkout"})) {
		t.Error("Expected the schema to refuse only the entry without a reference")
	}
}
