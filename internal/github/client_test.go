package github

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics/metricstest"
)

func TestNewClientNoPrivateKey(t *testing.T) {
	cfg := config.GitHubConfig{
		AppID:          12345,
		InstallationID: 67890,
	}
	log := logging.New("debug")

	_, err := NewClient(cfg, metrics.New(), log)
	if err == nil {
		t.Error("Expected error when no private key provided")
	}
}

func TestNewClientWithInvalidPrivateKey(t *testing.T) {
	cfg := config.GitHubConfig{
		AppID:          12345,
		InstallationID: 67890,
		PrivateKey:     "invalid-private-key",
	}
	log := logging.New("debug")

	_, err := NewClient(cfg, metrics.New(), log)
	if err == nil {
		t.Error("Expected error with invalid private key")
	}
}

func TestNewClientWithInvalidPrivateKeyPath(t *testing.T) {
	cfg := config.GitHubConfig{
		AppID:          12345,
		InstallationID: 67890,
		PrivateKeyPath: "/nonexistent/path/to/key.pem",
	}
	log := logging.New("debug")

	_, err := NewClient(cfg, metrics.New(), log)
	if err == nil {
		t.Error("Expected error with invalid private key path")
	}
}

func TestGetOrgOrganizationScope(t *testing.T) {
	// Create a mock client without real GitHub connection
	c := &Client{
		cfg: config.GitHubConfig{
			Scope: config.ScopeConfig{
				Type: "organization",
				Name: "my-org",
			},
		},
	}

	org := c.GetOrg()
	if org != "my-org" {
		t.Errorf("Expected org=my-org, got %s", org)
	}
}

func TestGetOrgRepositoryScope(t *testing.T) {
	c := &Client{
		cfg: config.GitHubConfig{
			Scope: config.ScopeConfig{
				Type: "repository",
				Name: "owner/repo",
			},
		},
	}

	org := c.GetOrg()
	if org != "" {
		t.Errorf("Expected empty org for repository scope, got %s", org)
	}
}

func TestGetRepoRepositoryScope(t *testing.T) {
	c := &Client{
		cfg: config.GitHubConfig{
			Scope: config.ScopeConfig{
				Type: "repository",
				Name: "owner/repo",
			},
		},
	}

	owner, repo := c.GetRepo()
	if owner != "owner" {
		t.Errorf("Expected owner=owner, got %s", owner)
	}
	if repo != "repo" {
		t.Errorf("Expected repo=repo, got %s", repo)
	}
}

func TestGetRepoOrganizationScope(t *testing.T) {
	c := &Client{
		cfg: config.GitHubConfig{
			Scope: config.ScopeConfig{
				Type: "organization",
				Name: "my-org",
			},
		},
	}

	owner, repo := c.GetRepo()
	if owner != "" {
		t.Errorf("Expected empty owner for org scope, got %s", owner)
	}
	if repo != "" {
		t.Errorf("Expected empty repo for org scope, got %s", repo)
	}
}

func TestGetRepoInvalidFormat(t *testing.T) {
	c := &Client{
		cfg: config.GitHubConfig{
			Scope: config.ScopeConfig{
				Type: "repository",
				Name: "invalid-no-slash",
			},
		},
	}

	owner, repo := c.GetRepo()
	if owner != "" || repo != "" {
		t.Errorf("Expected empty owner/repo for invalid format, got %s/%s", owner, repo)
	}
}

func testPrivateKey(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

// TestNewClientEnterprise checks that the installation token comes from the
// GitHub Enterprise Server in github.api_url, like the API calls that use it.
func TestNewClientEnterprise(t *testing.T) {
	key := testPrivateKey(t)
	for _, suffix := range []string{"", "/", "/api/v3", "/api/v3/"} {
		t.Run("suffix "+suffix, func(t *testing.T) {
			var mu sync.Mutex
			var paths []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				paths = append(paths, r.Method+" "+r.URL.Path)
				mu.Unlock()
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/api/v3/app/installations/2/access_tokens":
					w.WriteHeader(http.StatusCreated)
					_, _ = io.WriteString(w, `{"token":"ghes-token","expires_at":"2100-01-01T00:00:00Z"}`)
				case r.Method == http.MethodDelete && r.URL.Path == "/api/v3/orgs/o/actions/runners/42":
					if got := r.Header.Get("Authorization"); got != "token ghes-token" {
						t.Errorf("Expected the installation token, got %q", got)
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			m := metrics.New()
			c, err := NewClient(config.GitHubConfig{
				AppID:          1,
				InstallationID: 2,
				PrivateKey:     key,
				APIURL:         srv.URL + suffix,
				Scope:          config.ScopeConfig{Type: "organization", Name: "o"},
			}, m, logging.New("error"))
			if err != nil {
				t.Fatal(err)
			}
			if err := c.RemoveRunner(context.Background(), 42); err != nil {
				t.Fatalf("Expected the runner to be removed, got %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			want := []string{"POST /api/v3/app/installations/2/access_tokens", "DELETE /api/v3/orgs/o/actions/runners/42"}
			if !slices.Equal(paths, want) {
				t.Errorf("Expected requests %v, got %v", want, paths)
			}
			metricstest.Gather(t, m).Check(t, "arvm_", metricstest.Series{
				`arvm_github_requests_total{code="201",endpoint="access_token",method="POST"}`: 1,
				`arvm_github_requests_total{code="204",endpoint="runners",method="DELETE"}`:    1,
			})
		})
	}
}

// TestNewClientGitHubCom checks that without github.api_url both the token and
// the API calls go to api.github.com.
func TestNewClientGitHubCom(t *testing.T) {
	var urls []string
	rest := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		urls = append(urls, r.Method+" "+r.URL.String())
		status, body := http.StatusNoContent, ""
		if strings.HasSuffix(r.URL.Path, "/access_tokens") {
			status, body = http.StatusCreated, `{"token":"t","expires_at":"2100-01-01T00:00:00Z"}`
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
	})

	c, err := newClient(config.GitHubConfig{
		AppID:          1,
		InstallationID: 2,
		PrivateKey:     testPrivateKey(t),
		Scope:          config.ScopeConfig{Type: "organization", Name: "o"},
	}, &http.Client{Transport: rest}, &http.Client{}, metrics.New(), logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveRunner(context.Background(), 42); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"POST https://api.github.com/app/installations/2/access_tokens",
		"DELETE https://api.github.com/orgs/o/actions/runners/42",
	}
	if !slices.Equal(urls, want) {
		t.Errorf("Expected requests %v, got %v", want, urls)
	}
}

// The REST client adds /api/v3 to the path unless it recognizes api.github.com.
func TestNewClient_RESTAddress(t *testing.T) {
	key := testPrivateKey(t)
	for api, want := range map[string]string{
		"":                                  "https://api.github.com/",
		"https://api.github.com":            "https://api.github.com/",
		"https://API.github.com:443/":       "https://api.github.com:443/",
		"https://GitHub.example.com/api/v3": "https://github.example.com/api/v3/",
		"https://API.tenant.ghe.com":        "https://api.tenant.ghe.com/",
		"https://user:s3cret@example.com":   "https://example.com/api/v3/",
	} {
		c, err := NewClient(config.GitHubConfig{
			AppID: 1, InstallationID: 2, PrivateKey: key, APIURL: api,
			Scope: config.ScopeConfig{Type: "organization", Name: "o"},
		}, metrics.New(), logging.New("error"))
		if err != nil {
			t.Fatal(err)
		}
		if got := c.client.BaseURL.String(); got != want {
			t.Errorf("Expected %s for %q, got %s", want, api, got)
		}
	}
}
