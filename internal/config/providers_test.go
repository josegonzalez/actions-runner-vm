package config

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The errors for GitHub are the ones from before arvm supported other
// providers.
func TestValidate_GitHubErrors(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*Config)
		want   string
	}{
		{"valid", func(c *Config) {}, ""},
		{"no app_id", func(c *Config) { c.GitHub.AppID = 0 }, "github.app_id is required"},
		{"only app_id", func(c *Config) { c.GitHub = GitHubConfig{AppID: 1} }, "github.installation_id is required"},
		{"only api_url", func(c *Config) { c.GitHub = GitHubConfig{APIURL: "https://github.example.com"} }, "github.app_id is required"},
		{"only scope.name", func(c *Config) { c.GitHub = GitHubConfig{Scope: ScopeConfig{Name: "o"}} }, "github.app_id is required"},
		{"no key", func(c *Config) { c.GitHub.PrivateKey = "" }, "github.private_key_path or github.private_key is required"},
		{"no scope.type", func(c *Config) { c.GitHub.Scope.Type = "" }, "github.scope.type is required"},
		{"instance scope", func(c *Config) { c.GitHub.Scope.Type = "instance" }, "github.scope.type must be 'organization' or 'repository'"},
		{"no scope.name", func(c *Config) { c.GitHub.Scope.Name = "" }, "github.scope.name is required"},
		{"several errors", func(c *Config) { c.GitHub.InstallationID = 0; c.Pools = nil }, "github.installation_id is required"},
		{"no labels", func(c *Config) { c.Pools[0].Labels = nil }, `pool "linux" must have at least one label`},
		{"label with a colon", func(c *Config) { c.Pools[0].Labels = []string{"ubuntu:24.04"} }, ""},
	} {
		cfg, err := Parse([]byte(parseSample), "yaml")
		if err != nil {
			t.Fatal(err)
		}
		tt.change(cfg)
		got := ""
		if err := cfg.Validate(); err != nil {
			got = err.Error()
		}
		if got != tt.want {
			t.Errorf("%s: expected error %q, got %q", tt.name, tt.want, got)
		}
	}
}

const (
	githubSection = "github: {app_id: 1, installation_id: 2, private_key: key, scope: {type: organization, name: o}}\n"
	giteaToken    = "abcdef0123456789abcdef0123456789abcdef01"
	giteaSection  = "gitea: {url: 'http://gitea.internal:3000', token: " + giteaToken + ", scope: {type: organization, name: o}}\n"
)

// parseProviders parses a configuration with one pool.
func parseProviders(t *testing.T, sections, pool string) *Config {
	t.Helper()
	cfg, err := Parse([]byte(sections+`
backends: [{name: b1, type: docker}]
pools: [{name: p1, backend: b1, instance: {image: i}, `+pool+`}]
`), "yaml")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// checkValidate checks that the error contains want, or that there is none if
// want is empty. No error may contain the token.
func checkValidate(t *testing.T, cfg *Config, want string) {
	t.Helper()
	err := cfg.Validate()
	switch {
	case want == "" && err != nil:
		t.Errorf("Unexpected error: %v", err)
	case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
		t.Errorf("Expected an error with %q, got %v", want, err)
	}
	if err != nil && strings.Contains(err.Error(), giteaToken) {
		t.Errorf("Expected no token in the error, got %v", err)
	}
}

func TestProviders(t *testing.T) {
	for _, tt := range []struct {
		name, sections, pool string
		provider             string
		want                 string
	}{
		{"only GitHub", githubSection, "labels: [linux]", "github", ""},
		{"only Gitea", giteaSection, "labels: [linux]", "gitea", ""},
		{"both", githubSection + giteaSection, "labels: [linux]", "github", ""},
		{"both, Gitea pool", githubSection + giteaSection, "provider: gitea, labels: [linux]", "gitea", ""},
		{"neither", "", "labels: [linux]", "github", "a github or gitea section is required"},
		{"only settings with defaults", "github: {scale_set_prefix: x}\ngitea: {poll_interval: 5s}\n", "labels: [linux]", "github", "a github or gitea section is required"},
		{"Gitea and a GitHub prefix", "github: {scale_set_prefix: x}\n" + giteaSection, "labels: [linux]", "gitea", ""},
		{"GitHub and a poll interval", githubSection + "gitea: {poll_interval: 5s}\n", "labels: [linux]", "github", ""},
		{"GitHub with only app_id", "github: {app_id: 1}\n", "labels: [linux]", "github", "github.installation_id"},
		{"Gitea and GitHub with only app_id", "github: {app_id: 1}\n" + giteaSection, "labels: [linux]", "github", "github.installation_id"},
		{"Gitea pool without a section", githubSection, "provider: gitea, labels: [linux]", "gitea", `pool "p1" uses the provider gitea`},
		{"GitHub pool without a section", giteaSection, "provider: github, labels: [linux]", "github", `pool "p1" uses the provider github`},
		{"label with a colon on Gitea", giteaSection, "labels: ['ubuntu:24.04']", "gitea", `pool "p1" has the label "ubuntu:24.04"`},
		{"label with a colon on GitHub", githubSection + giteaSection, "labels: ['ubuntu:24.04']", "github", ""},
		{"label with a comma on Gitea", giteaSection, "labels: ['a,b']", "gitea", `pool "p1" has the label "a,b"`},
		{"label with a comma on GitHub", githubSection + giteaSection, "labels: ['a,b']", "github", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := parseProviders(t, tt.sections, tt.pool)
			if got := cfg.Pools[0].Provider; got != tt.provider {
				t.Errorf("Expected provider %q, got %q", tt.provider, got)
			}
			checkValidate(t, cfg, tt.want)
		})
	}
}

// Validate must also work for configurations that Parse did not create.
func TestProviders_WithoutParse(t *testing.T) {
	cfg := &Config{
		Gitea:    GiteaConfig{URL: "http://gitea.internal", Token: giteaToken, Scope: ScopeConfig{Type: "instance"}},
		Backends: []BackendConfig{{Name: "b1", Type: "docker"}},
		Pools:    []PoolConfig{{Name: "p1", Provider: ProviderGitea, Backend: "b1", Labels: []string{"linux"}, Instance: InstanceConfig{Image: "i"}}},
		API:      APIConfig{Auth: AuthConfig{Mode: "none"}},
	}
	checkValidate(t, cfg, "")
	if d, err := cfg.Gitea.Interval(); err != nil || d != 10*time.Second {
		t.Errorf("Expected the default interval of 10s, got %s and %v", d, err)
	}

	// An empty provider means github, whatever is configured
	cfg.Pools[0].Provider = ""
	checkValidate(t, cfg, `pool "p1" uses the provider github`)
}

func TestValidate_Gitea(t *testing.T) {
	const (
		url   = "url: 'https://gitea.example.com'"
		token = "token: " + giteaToken
		scope = "scope: {type: organization, name: o}"
	)
	missing := filepath.Join(t.TempDir(), "missing")

	for _, tt := range []struct{ settings, want string }{
		{url, "gitea.token_path or gitea.token is required"},
		{token, "gitea.url is required"},
		{url + ", " + scope + ", token_path: '" + missing + "'", ""},

		{url + ", " + token, "gitea.scope.type is required"},
		{url + ", " + token + ", scope: {type: instance}", ""},
		{url + ", " + token + ", scope: {type: instance, name: o}", "gitea.scope.name must not be set"},
		{url + ", " + token + ", scope: {type: organization}", "gitea.scope.name is required"},
		{url + ", " + token + ", scope: {type: repository}", "gitea.scope.name is required"},
		{url + ", " + token + ", scope: {type: repository, name: o/r}", ""},

		{url + ", " + token + ", " + scope + ", runner_version: 6.2.1", ""},

		{"url: gitea.example.com, " + token + ", " + scope, "gitea.url must look like"},
		{"url: 'ftp://gitea.example.com', " + token + ", " + scope, "gitea.url must look like"},
		{"url: 'http://:3000', " + token + ", " + scope, "gitea.url must look like"},
		{"url: " + giteaToken + ", " + token + ", " + scope, "gitea.url must look like"},
		{"url: 'http://user:" + giteaToken + "@[::1', " + token + ", " + scope, "gitea.url must look like"},
		{"url: 'https://" + giteaToken + "@gitea.example.com', " + scope, "gitea.url must not contain credentials"},
		{"url: 'https://gitea.example.com?access_token=" + giteaToken + "', " + token + ", " + scope, "gitea.url must not contain a query"},
		{"url: 'https://gitea.example.com?token=" + giteaToken + "', " + token + ", " + scope, "gitea.url must not contain a query"},
		{"url: 'https://gitea.example.com?', " + token + ", " + scope, "gitea.url must not contain a query"},
		{"url: 'https://gitea.example.com#" + giteaToken + "', " + token + ", " + scope, "gitea.url must not contain a query"},
		{"url: 'https://gitea.example.com#', " + token + ", " + scope, "gitea.url must not contain a query"},
		{"url: 'https://example.com/gitea/', " + token + ", " + scope, ""},
	} {
		t.Run(tt.settings, func(t *testing.T) {
			checkValidate(t, parseProviders(t, "gitea: {"+tt.settings+"}\n", "labels: [linux]"), tt.want)
		})
	}
}

func TestValidate_PollInterval(t *testing.T) {
	formats := map[string]string{
		"yaml": `
gitea: {url: "http://g", token: t, scope: {type: instance}, poll_interval: %s}
backends: [{name: b1, type: docker}]
pools: [{name: p1, backend: b1, labels: [linux], instance: {image: i}}]
`,
		"toml": `
[gitea]
url = "http://g"
token = "t"
scope = {type = "instance"}
poll_interval = "%s"
[[backends]]
name = "b1"
type = "docker"
[[pools]]
name = "p1"
backend = "b1"
labels = ["linux"]
instance = {image = "i"}
`,
		"json": `{
"gitea": {"url": "http://g", "token": "t", "scope": {"type": "instance"}, "poll_interval": "%s"},
"backends": [{"name": "b1", "type": "docker"}],
"pools": [{"name": "p1", "backend": "b1", "labels": ["linux"], "instance": {"image": "i"}}]
}`,
	}
	for format, content := range formats {
		for value, want := range map[string]string{"10s": "", "0s": "gitea.poll_interval", "x": "gitea.poll_interval"} {
			t.Run(format+" "+value, func(t *testing.T) {
				cfg, err := Parse(fmt.Appendf(nil, content, value), format)
				if err != nil {
					t.Fatal(err)
				}
				checkValidate(t, cfg, want)
			})
		}
	}
}

// The schema finds these in a file, but Validate must too.
func TestValidate_InvalidProviderValues(t *testing.T) {
	for _, tt := range []struct {
		change func(*Config)
		want   string
	}{
		{func(c *Config) { c.Pools[0].Provider = "gitlab" }, `pool "p1" has an unknown provider`},
		{func(c *Config) { c.Gitea.Scope.Type = "user" }, "gitea.scope.type must be"},
		{func(c *Config) { c.Gitea.RunnerVersion = "latest" }, "gitea.runner_version"},
	} {
		cfg := parseProviders(t, giteaSection, "labels: [linux]")
		tt.change(cfg)
		checkValidate(t, cfg, tt.want)
	}
}

// A secret can be in the wrong setting, and a name can have control characters.
func TestValidate_HidesDurations(t *testing.T) {
	for _, value := range []string{"FAKEs3cret", "'-FAKEs3cret'", "0h", "-5h"} {
		for _, content := range []string{
			strings.Replace(giteaSection, "scope:", "poll_interval: "+value+", scope:", 1) + "backends: [{name: b1, type: docker}]\n",
			giteaSection + "backends: [{name: b1, type: docker, clone: {base_max_age: " + value + "}}]\n",
		} {
			err := mustParse(t, content+"pools: [{name: p1, backend: b1, labels: [l], instance: {image: i}}]\n", "yaml").Validate()
			if err == nil || !strings.Contains(err.Error(), "must be a duration above zero") || strings.Contains(err.Error(), strings.Trim(value, "'")) {
				t.Errorf("Expected an error without the value %s, got %v", value, err)
			}
		}
	}
}

func TestValidate_QuotesNames(t *testing.T) {
	const name = "\x1b[2Jb"
	valid := func() *Config { return parseProviders(t, githubSection, "labels: [linux]") }
	for i, change := range []func(*Config){
		func(c *Config) {
			c.Backends = append(c.Backends, BackendConfig{Name: name, Type: "docker"}, BackendConfig{Name: name})
		},
		func(c *Config) { c.Backends[0] = BackendConfig{Name: name} },
		func(c *Config) { c.Backends[0] = BackendConfig{Name: name, Type: "firecracker"} },
		func(c *Config) {
			c.Backends[0] = BackendConfig{Name: name, Type: "docker", Clone: CloneConfig{BaseMaxAge: "x"}}
		},
		func(c *Config) {
			c.Backends[0] = BackendConfig{Name: name, Type: "docker", Clone: CloneConfig{Enabled: true}}
		},
		func(c *Config) { c.Pools[0] = PoolConfig{Name: name} },
		func(c *Config) { c.Pools[0].Backend = name },
		func(c *Config) { c.Pools[0].Name = name },
	} {
		cfg := valid()
		change(cfg)
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), `\x1b[2Jb`) || strings.Contains(err.Error(), name) {
			t.Errorf("%d: expected an error with the quoted name, got %q", i, err)
		}
	}
}

// The TOML parser quotes values it cannot read.
func TestParse_TOMLErrorHidesValues(t *testing.T) {
	const (
		number = "1234567890123456789012345678901234567890"
		text   = "invalid syntax or value"
		at     = text + " in or right after "
	)
	for _, tt := range []struct {
		content string
		line    int
		want    string
	}{
		{"[gitea]\ntoken = " + giteaToken, 2, at + "gitea.token"},
		{"[gitea]\ntoken = " + number, 2, at + "gitea.token"},
		{"[Gitea]\nToken = " + giteaToken, 2, text},
		{"[gitea]\ntokn = " + giteaToken, 2, text},
		{"[gitea]\n[gitea.scope]\ntoken = " + giteaToken, 3, text},
		{"gitea = " + giteaToken, 1, at + "gitea"},
		{"gitea = {token = " + giteaToken + "}", 1, at + "gitea.token"},
		{"[gitea]\ntoken = \"" + giteaToken + "\"\ntoken = \"" + giteaToken + "\"", 3, at + "gitea.token"},
		{"[gitea]\ntoken = \"" + giteaToken + "\\q\"", 2, at + "gitea.token"},
		{"[github]\nprivate_key = " + giteaToken, 2, at + "github.private_key"},
		{"[[backends]]\nremote = " + giteaToken, 2, at + "backends.remote"},
		{"[secret]\n\nkey = " + giteaToken, 3, text},
		{giteaToken + " = 1\n" + giteaToken + " = 1", 2, text},
	} {
		_, err := Parse([]byte(tt.content), "toml")
		want := fmt.Sprintf("failed to parse TOML config: line %d: %s", tt.line, tt.want)
		if err == nil || err.Error() != want {
			t.Errorf("Expected error %q for %q, got %v", want, tt.content, err)
		}
	}
}

func TestGitHubServer(t *testing.T) {
	for api, want := range map[string]string{
		"":                                       "github.com",
		"https://api.github.com":                 "github.com",
		"https://API.github.com:443/":            "github.com",
		"http://api.github.com":                  "github.com",
		"https://GitHub.example.com/api/v3":      "github.example.com",
		"http://github.example.com:80":           "github.example.com",
		"https://github.example.com:":            "github.example.com",
		"https://github.example.com:8443/api":    "github.example.com:8443",
		"https://github.example.com:80":          "github.example.com:80",
		"http://github.example.com:443":          "github.example.com:443",
		"https://api.example.com/api/v3":         "api.example.com",
		"https://api.tenant.ghe.com":             "tenant.ghe.com",
		"https://API.Tenant.GHE.com:443/":        "tenant.ghe.com",
		"https://user:s3cret@github.example.com": "github.example.com",
		"https://[2001:DB8::1]/api/v3":           "[2001:db8::1]",
		"https://[2001:db8::1]:8443":             "[2001:db8::1]:8443",
	} {
		if got, err := (GitHubConfig{APIURL: api}).Server(); got != want || err != nil {
			t.Errorf("Expected %q for %q, got %q and %v", want, api, got, err)
		}
	}
	for _, api := range []string{"not a url", "github.example.com", "https://", "https://:443", "https://user:s3cret@", "https://user:s3cret@host:port"} {
		got, err := GitHubConfig{APIURL: api}.Server()
		if err == nil || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("Expected an error without the value for %q, got %q and %v", api, got, err)
		}
	}
}
