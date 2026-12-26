package github

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// Only a clear answer counts, since arvm deletes runners that are offline.
func TestRunnerConnection(t *testing.T) {
	ok := func(body string) answer { return answer{status: 200, body: body} }
	limited := map[string]string{"X-RateLimit-Remaining": "0"}
	for _, tt := range []struct {
		name        string
		answer      answer
		err         error // Instead of an answer
		want        types.Connection
		unavailable bool
	}{
		{name: "online", answer: ok(`{"id":42,"name":"r1","status":"online","busy":false}`), want: types.ConnectionOnline},
		{name: "online and busy", answer: ok(`{"id":42,"name":"r1","status":"online","busy":true}`), want: types.ConnectionOnline},
		{name: "offline", answer: ok(`{"id":42,"name":"r1","status":"offline","busy":false}`), want: types.ConnectionOffline},
		{name: "offline and busy", answer: ok(`{"id":42,"name":"r1","status":"offline","busy":true}`), want: types.ConnectionUnknown},
		{name: "offline without busy", answer: ok(`{"id":42,"name":"r1","status":"offline"}`), want: types.ConnectionUnknown},
		{name: "other status", answer: ok(`{"id":42,"name":"r1","status":"starting","busy":false}`), want: types.ConnectionUnknown},
		{name: "another runner", answer: ok(`{"id":42,"name":"r2","status":"offline","busy":false}`), want: types.ConnectionUnknown},
		{name: "another ID", answer: ok(`{"id":43,"name":"r1","status":"offline","busy":false}`), want: types.ConnectionUnknown},
		{name: "another ID online", answer: ok(`{"id":43,"name":"r1","status":"online","busy":false}`), want: types.ConnectionUnknown},
		{name: "null", answer: ok(`null`), want: types.ConnectionUnknown},
		{name: "not found", answer: answer{status: 404, body: `{"message":"Not Found"}`}, want: types.ConnectionUnknown},
		{name: "invalid", answer: ok(`<html>`), unavailable: true},
		{name: "wrong type", answer: ok(`{"id":"42","name":"r1","status":"offline","busy":false}`), unavailable: true},
		{name: "server error", answer: answer{status: 500, body: `{}`}},
		{name: "unauthorized", answer: answer{status: 401, body: `{}`}, unavailable: true},
		{name: "forbidden", answer: answer{status: 403, body: `{}`}, unavailable: true},
		{name: "too many requests", answer: answer{status: 429, body: `{}`}, unavailable: true},
		{name: "rate limit", answer: answer{status: 403, body: `{}`, header: limited}, unavailable: true},
		{name: "secondary rate limit", answer: answer{status: 403, body: `{"documentation_url":"https://docs.github.com/x#secondary-rate-limits"}`}, unavailable: true},
		{name: "connection error", err: errors.New("connection refused"), unavailable: true},
		{name: "timeout", err: context.DeadlineExceeded, unavailable: true},
	} {
		for scope, path := range map[string]string{"organization": "/orgs/o/actions/runners/42", "repository": "/repos/o/r/actions/runners/42"} {
			t.Run(tt.name+" "+scope, func(t *testing.T) {
				cfg := config.GitHubConfig{AppID: 1, InstallationID: 2, PrivateKey: testPrivateKey(t), Scope: config.ScopeConfig{Type: scope, Name: "o"}}
				if scope == "repository" {
					cfg.Scope.Name = "o/r"
				}
				c, err := newClient(cfg, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					got := answer{status: 201, body: `{"token":"t","expires_at":"2100-01-01T00:00:00Z"}`}
					if !strings.HasSuffix(r.URL.Path, "/access_tokens") {
						if r.URL.Path != path {
							t.Errorf("Expected a request for %s, got %s", path, r.URL.Path)
						}
						if tt.err != nil {
							return nil, tt.err
						}
						got = tt.answer
					}
					header := http.Header{}
					for name, value := range got.header {
						header.Set(name, value)
					}
					return &http.Response{StatusCode: got.status, Body: io.NopCloser(strings.NewReader(got.body)), Header: header, Request: r}, nil
				})}, &http.Client{}, metrics.New(), logging.New("error"))
				if err != nil {
					t.Fatal(err)
				}
				connection, err := c.RunnerConnection(t.Context(), "r1", 42)
				if connection != tt.want || (err != nil) != (tt.want == "") {
					t.Errorf("Expected %q, got %q and %v", tt.want, connection, err)
				}
				if errors.Is(err, types.ErrProviderUnavailable) != tt.unavailable {
					t.Errorf("Expected unavailable=%v, got %v", tt.unavailable, err)
				}
			})
		}
	}
}
