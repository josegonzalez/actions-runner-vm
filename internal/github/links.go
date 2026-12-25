package github

import (
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// RunURLs returns a function for the address of a job's run at the configured
// server. The result is empty for a job of another provider, and without a run ID
// or a valid repository.
func RunURLs(cfg config.GitHubConfig) (func(*store.Job) string, error) {
	web, err := webURL(cfg)
	if err != nil {
		return nil, err
	}
	if web.Scheme != "https" && web.Scheme != "http" {
		return func(*store.Job) string { return "" }, nil
	}
	server := web.String()
	return func(j *store.Job) string {
		owner, name, _ := strings.Cut(j.Repository.String, "/")
		if j.Provider != config.ProviderGitHub || j.GitHubRunID.Int64 <= 0 || !isPathPart(owner) || !isPathPart(name) {
			return ""
		}
		return server + "/" + url.PathEscape(owner) + "/" + url.PathEscape(name) +
			"/actions/runs/" + strconv.FormatInt(j.GitHubRunID.Int64, 10)
	}, nil
}

// isPathPart reports whether a name from GitHub can be a part of a path. Names
// that could lead to another page are refused, although they would be escaped.
func isPathPart(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsFunc(name, func(r rune) bool {
		return strings.ContainsRune(`/\?#`, r) || unicode.IsControl(r)
	})
}
