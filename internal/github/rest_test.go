package github

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
)

// endless is an answer that never ends.
type endless struct {
	start io.Reader
	read  int
}

func (e *endless) Read(p []byte) (int, error) {
	n, err := e.start.Read(p)
	if err != nil {
		for n = range p {
			p[n] = 'x'
		}
		n, err = len(p), nil
	}
	e.read += n
	return n, err
}

func TestWatchRunnerVersion_LargeAnswer(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		start  string
	}{
		{"dates", 200, `{"runtime_deprecates_at":"`},
		{"error", 500, `{"message":"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs, body := &syncBuffer{}, &endless{start: strings.NewReader(tt.start)}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cfg := testOrg
			cfg.AppID, cfg.InstallationID, cfg.PrivateKey = 1, 2, testPrivateKey(t)
			c, err := newClient(cfg, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/access_tokens") {
					return &http.Response{StatusCode: 201, Body: io.NopCloser(strings.NewReader(`{"token":"t","expires_at":"2100-01-01T00:00:00Z"}`)), Request: r}, nil
				}
				return &http.Response{StatusCode: tt.status, Body: io.NopCloser(body), Header: http.Header{}, Request: r}, nil
			})}, &http.Client{}, metrics.New(), logging.NewWithOutput("warn", logs))
			if err != nil {
				t.Fatal(err)
			}
			go c.WatchRunnerVersion(ctx, "2.339.1")
			eventually(t, "a warning", func() bool { return strings.Contains(logs.String(), "Failed to ask GitHub") })
			if body.read > maxRESTAnswer {
				t.Errorf("Expected at most %d bytes to be read, got %d", maxRESTAnswer, body.read)
			}
		})
	}
}

// The transport adds the token to every request, also after a redirect.
func TestRedirects(t *testing.T) {
	const github = "https://api.github.com"
	for _, tt := range []struct {
		name, api, to string
		follow        bool
	}{
		{"same host", github, github + "/repositories/1", true},
		{"other spelling", github, "https://API.github.com:443/repositories/1", true},
		{"relative", github, "/repositories/1", true},
		{"another host", github, "https://other.example.com/x", false},
		{"subdomain", github, "https://x.api.github.com/x", false},
		{"another port", github, "https://api.github.com:8443/x", false},
		{"http", github, "http://api.github.com/x", false},
		{"http on the same port", github, "http://api.github.com:443/x", false},
		{"to https", "http://github.example.com/api/v3", "https://github.example.com/api/v3/x", true},
		{"to https from another port", "http://github.example.com:8080/api/v3", "https://github.example.com/api/v3/x", true},
		{"to https on the configured port", "http://github.example.com:8080/api/v3", "https://github.example.com:8080/api/v3/x", true},
		{"to https on another port", "http://github.example.com/api/v3", "https://github.example.com:8443/api/v3/x", false},
		{"to https elsewhere", "http://github.example.com/api/v3", "https://other.example.com/x", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var asked []string
			cfg := testOrg
			cfg.AppID, cfg.InstallationID, cfg.PrivateKey, cfg.APIURL = 1, 2, testPrivateKey(t), tt.api
			c, err := newClient(cfg, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				got := answer{status: 201, body: `{"token":"t","expires_at":"2100-01-01T00:00:00Z"}`}
				header := http.Header{}
				if !strings.HasSuffix(r.URL.Path, "/access_tokens") {
					asked = append(asked, r.URL.String()+" "+r.Header.Get("Authorization"))
					got = answer{status: 200, body: `{"runtime_deprecates_at":"2026-12-30T00:00:00Z"}`}
					if len(asked) == 1 {
						got = answer{status: 301}
						header.Set("Location", tt.to)
					}
				}
				return &http.Response{StatusCode: got.status, Body: io.NopCloser(strings.NewReader(got.body)), Header: header, Request: r}, nil
			})}, &http.Client{}, metrics.New(), logging.New("error"))
			if err != nil {
				t.Fatal(err)
			}
			end, err := c.runnerVersionEnd(t.Context(), "2.339.1")
			if !tt.follow {
				if err == nil || !strings.Contains(err.Error(), "refused a redirect") || len(asked) != 1 {
					t.Errorf("Expected no second request, got %v and %v", asked, err)
				}
				return
			}
			if err != nil || end.IsZero() || len(asked) != 2 || !strings.HasSuffix(asked[1], " token t") {
				t.Errorf("Expected a second request with the token, got %v and %v", asked, err)
			}
		})
	}
}
