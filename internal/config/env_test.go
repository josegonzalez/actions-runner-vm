package config

import (
	"fmt"
	"maps"
	"strings"
	"testing"
)

func withEnv(t *testing.T, env string) string {
	t.Helper()
	content := strings.Replace(parseSample, "{image: ubuntu}", "{image: ubuntu, env: "+env+"}", 1)
	if content == parseSample {
		t.Fatal("The sample has another instance")
	}
	return content
}

func TestInstanceEnv(t *testing.T) {
	for env, want := range map[string]map[string]string{
		`{A_1: "", B: "a=b c", _c: ' "x" $HOME '}`: {"A_1": "", "B": "a=b c", "_c": ` "x" $HOME `},
		// As they are written
		"{A: 010, B: 1.50, C: yes, D: true, E: 2026-01-02, F: , G: 1e3}":                                        {"A": "010", "B": "1.50", "C": "yes", "D": "true", "E": "2026-01-02", "F": "", "G": "1e3"},
		`{BASH_ENV: /x, PATH: /opt/bin, HTTP_PROXY: "http://proxy:3128", RUNNER_TOOL_CACHE: /x, BASHBREW: "1"}`: {"BASH_ENV": "/x", "PATH": "/opt/bin", "HTTP_PROXY": "http://proxy:3128", "RUNNER_TOOL_CACHE": "/x", "BASHBREW": "1"},
		"{}": {},
	} {
		cfg := mustParse(t, withEnv(t, env), "yaml")
		if err := cfg.Validate(); err != nil {
			t.Errorf("%s: %v", env, err)
		}
		if got := cfg.Pools[0].Instance.Env; !maps.Equal(got, want) {
			t.Errorf("%s: expected %q, got %q", env, want, got)
		}
	}
}

func TestInstanceEnv_Anchor(t *testing.T) {
	cfg := mustParse(t, "x-env: &common {A: 1, B: 2}\n"+withEnv(t, "{<<: *common, B: 3}"), "yaml")
	if got := cfg.Pools[0].Instance.Env; !maps.Equal(got, map[string]string{"A": "1", "B": "3"}) {
		t.Errorf("Unexpected variables %q", got)
	}
}

func TestInstanceEnv_Formats(t *testing.T) {
	const (
		tomlSample = "[gitea]\nurl = \"https://gitea.example.com\"\n[[pools]]\nname = \"p\"\n[pools.instance]\nimage = \"x\"\n[pools.instance.env]\nA = %s\n"
		jsonSample = `{"gitea": {"url": "https://gitea.example.com"}, "pools": [{"name": "p", "instance": {"image": "x", "env": {"A": %s}}}]}`
	)
	for format, sample := range map[string]string{"toml": tomlSample, "json": jsonSample} {
		cfg := mustParse(t, fmt.Sprintf(sample, `"a=b \"c\" $D "`), format)
		if got := cfg.Pools[0].Instance.Env["A"]; got != `a=b "c" $D ` {
			t.Errorf("%s: unexpected value %q", format, got)
		}
		// These formats do not keep how it is written
		if _, err := Parse([]byte(fmt.Sprintf(sample, "4711")), format); err == nil || !strings.Contains(err.Error(), "pools[0].instance.env.A: must be text, so put it in quotes") || strings.Contains(err.Error(), "4711") {
			t.Errorf("%s: expected an error without the value, got %v", format, err)
		}
	}
}

func TestInstanceEnv_Invalid(t *testing.T) {
	for _, tc := range []struct{ name, value, want string }{
		{"1A", "s3cret", "name not shown"}, // It can be a part of a value
		{"A.B", "s3cret", `"A.B"`},
		{"A-B", "s3cret", `"A-B"`},
		{"", "s3cret", `""`},
		{"A=s3cret", "s3cret", "name not shown"},
		{"A\n", "s3cret", "name not shown"},
		{"A", "s3cret\nx", "line break or NUL character for the variable A"},
		{"A", "s3cret\x00", "line break or NUL character for the variable A"},
		{"A", "s3cret" + strings.Repeat("x", 100<<10), "more than 100 KiB for the variable A"},
		{"actions_runner_input_url", "s3cret", "arvm starts the runner with it"},
		{"Actions_Runner_Hook_Job_Started", "s3cret", "instance.job_started_hook sets it"},
		{"UID", "s3cret", "the variable UID"},
		{"RANDOM", "s3cret", "the variable RANDOM"},
		{"BASH_VERSINFO", "s3cret", "bash sets it itself"},
		{"HOME", "s3cret", "instance.user"},
		{"SHELL", "s3cret", "instance.user"},
		{"ACTIONS_RUNNER_INPUT_JITCONFIG", "s3cret", "arvm starts the runner with it"},
		{"ACTIONS_RUNNER_INPUT_URL", "s3cret", "arvm starts the runner with it"},
		{"RUNNER_ALLOW_RUNASROOT", "s3cret", "arvm starts the runner with it"},
		{"ACTIONS_RUNNER_HOOK_JOB_STARTED", "s3cret", "instance.job_started_hook sets it"},
		{"ACTIONS_RUNNER_HOOK_JOB_COMPLETED", "s3cret", "instance.job_completed_hook sets it"},
		{"ACTIONS_RUNNER_HOOK_OTHER", "s3cret", "instance.job_started_hook and"},
	} {
		cfg := mustParse(t, parseSample, "yaml")
		cfg.Pools[0].Instance.Env = map[string]string{tc.name: tc.value}
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), `"linux"`) || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%q: expected an error with %q and without the value, got %v", tc.name, tc.want, err)
		}
	}
}

func TestInstanceEnv_Size(t *testing.T) {
	p := PoolConfig{Name: "p", Instance: InstanceConfig{Env: map[string]string{}}}
	for i := range 10 {
		p.Instance.Env[fmt.Sprintf("A%d", i)] = strings.Repeat("x", 100<<10)
	}
	if err := p.validateEnv(); err != nil {
		t.Error(err)
	}
	p.Instance.Env["B"] = strings.Repeat("x", 100<<10)
	if err := p.validateEnv(); err == nil || err.Error() != `pool "p" has variables of more than 1 MiB in instance.env` {
		t.Errorf("Unexpected error %v", err)
	}
}

func TestInstanceEnv_InvalidNames(t *testing.T) {
	for env, want := range map[string]string{
		"{\"\": 5}":          "name not shown",
		"{A: foo,1s3cret: }": "name not shown",
		"{A-B: s3cret}":      "name not shown",
	} {
		_, err := Parse([]byte(withEnv(t, env)), "yaml")
		if err == nil || !strings.Contains(err.Error(), "pools[0].instance.env: "+envNameRule+" (line ") || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: expected an error with the line and without the name, got %v", env, err)
		}
	}
}

func TestInstanceEnv_NoName(t *testing.T) {
	_, err := Parse([]byte(withEnv(t, "{~: 4711}")), "yaml")
	if err == nil || err.Error() != "pools[0].instance.env: "+envNameRule+" (name not shown)" {
		t.Errorf("Unexpected error %v", err)
	}
}

func TestInstanceHooks_Provider(t *testing.T) {
	for _, set := range []func(*InstanceConfig){
		func(c *InstanceConfig) { c.JobStartedHook = "/x" },
		func(c *InstanceConfig) { c.JobCompletedHook = "/x" },
	} {
		for provider, valid := range map[string]bool{ProviderGitHub: true, ProviderGitea: false} {
			p := PoolConfig{Name: "p", Provider: provider}
			set(&p.Instance)
			if err := p.validateEnv(); (err == nil) != valid {
				t.Errorf("%s: expected hooks to be valid: %v, got %v", provider, valid, err)
			}
		}
	}
	if err := (PoolConfig{Provider: ProviderGitea, Instance: InstanceConfig{Env: map[string]string{"A": "1"}}}).validateEnv(); err != nil {
		t.Errorf("Expected variables to work with Gitea, got %v", err)
	}
}
