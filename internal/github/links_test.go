package github

import (
	"database/sql"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

func linkedJob(repository string, runID int64) *store.Job {
	return &store.Job{
		Provider:    config.ProviderGitHub,
		Repository:  sql.NullString{String: repository, Valid: true},
		GitHubRunID: sql.NullInt64{Int64: runID, Valid: runID != 0},
	}
}

func TestRunURLs_Server(t *testing.T) {
	const path = "/me/app/actions/runs/42"
	for api, want := range map[string]string{
		"":                                   "https://github.com" + path,
		"https://api.github.com/":            "https://github.com" + path,
		"https://api.octo.ghe.com":           "https://octo.ghe.com" + path,
		"https://API.Octo.GHE.com:443/":      "https://octo.ghe.com" + path,
		"https://ghe.example.com/api/v3":     "https://ghe.example.com" + path,
		"https://ghe.example.com:8443/api/3": "https://ghe.example.com:8443" + path,
		"http://ghe.example.com:80/api/v3":   "http://ghe.example.com" + path,
		"http://[::1]:8080/api/v3":           "http://[::1]:8080" + path,
		"https://user:s3cret@ghe.example.com/api/v3?token=s3cret#s3cret": "https://ghe.example.com" + path,
		"javascript://ghe.example.com/%0aalert(1)":                       "",
		"ftp://ghe.example.com":                                          "",
	} {
		runURL, err := RunURLs(config.GitHubConfig{APIURL: api})
		if err != nil {
			t.Errorf("Unexpected error for %q: %v", api, err)
			continue
		}
		if got := runURL(linkedJob("me/app", 42)); got != want {
			t.Errorf("Expected %q for %q, got %q", want, api, got)
		}
	}
	if _, err := RunURLs(config.GitHubConfig{APIURL: "ghe.example.com"}); err == nil {
		t.Error("Expected an error for an invalid address")
	}
}

func TestRunURLs_Job(t *testing.T) {
	runURL, err := RunURLs(config.GitHubConfig{})
	if err != nil {
		t.Fatal(err)
	}
	const server = "https://github.com/"
	for repository, want := range map[string]string{
		"My-Org/my_repo.go":         server + "My-Org/my_repo.go/actions/runs/42",
		"me/.github":                server + "me/.github/actions/runs/42",
		`me/app"><script>`:          server + "me/app%22%3E%3Cscript%3E/actions/runs/42",
		`"m e%2f/app`:               server + "%22m%20e%252f/app/actions/runs/42",
		"me/a b%2f..":               server + "me/a%20b%252f../actions/runs/42",
		"evil.example@x/javascript": server + "evil.example@x/javascript/actions/runs/42",
		"":                          "",
		"/":                         "",
		"/app":                      "",
		"me/":                       "",
		"me":                        "",
		"//app":                     "",
		"me/app/settings":           "",
		"../app":                    "",
		"me/..":                     "",
		"./app":                     "",
		"me/.":                      "",
		`me/..\..`:                  "",
		"me/app?x":                  "",
		"me/app#x":                  "",
		"me?x/app":                  "",
		"me/app\n":                  "",
		"me/a\x00pp":                "",
		"me/app\x1b[31m":            "",
		"m\u0085e/app":              "",
	} {
		if got := runURL(linkedJob(repository, 42)); got != want {
			t.Errorf("Expected %q for %q, got %q", want, repository, got)
		}
	}

	for name, job := range map[string]*store.Job{
		"no run ID":       linkedJob("me/app", 0),
		"negative run ID": linkedJob("me/app", -42),
		"another provider": {
			Provider: config.ProviderGitea, Repository: sql.NullString{String: "me/app", Valid: true}, GitHubRunID: sql.NullInt64{Int64: 42, Valid: true},
		},
	} {
		if got := runURL(job); got != "" {
			t.Errorf("Expected no address with %s, got %q", name, got)
		}
	}
}
