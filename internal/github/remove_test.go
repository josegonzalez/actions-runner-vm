package github

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// answer is a response of the scale set API.
type answer struct {
	status int
	body   string
	header map[string]string
}

func (a answer) write(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	for name, value := range a.header {
		w.Header().Set(name, value)
	}
	w.WriteHeader(a.status)
	_, _ = io.WriteString(w, a.body)
}

// newScaleSetMux returns a server that answers requests for tokens. It gives its
// own address for the scale set API, which starts with /tenant.
func newScaleSetMux() *http.ServeMux {
	encode := base64.RawURLEncoding.EncodeToString
	token := encode([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." +
		encode(fmt.Appendf(nil, `{"exp":%d}`, time.Now().Add(time.Hour).Unix())) + "." + encode([]byte("x"))

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v3/", func(w http.ResponseWriter, r *http.Request) {
		answer{status: http.StatusCreated, body: `{"token":"t","expires_at":"2100-01-01T00:00:00Z"}`}.write(w)
	})
	mux.HandleFunc("POST /api/v3/actions/runner-registration", func(w http.ResponseWriter, r *http.Request) {
		answer{status: http.StatusOK, body: fmt.Sprintf(`{"url":%q,"token":%q}`, serverURL(r)+"/tenant", token)}.write(w)
	})
	return mux
}

// serverURL returns the address that the client used for a request.
func serverURL(r *http.Request) string {
	if r.TLS != nil {
		return "https://" + r.Host
	}
	return "http://" + r.Host
}

// testConfig returns the configuration for a server at url.
func testConfig(t *testing.T, url string) config.GitHubConfig {
	t.Helper()
	return config.GitHubConfig{
		AppID:          1,
		InstallationID: 2,
		PrivateKey:     testPrivateKey(t),
		APIURL:         url + "/api/v3",
		Scope:          config.ScopeConfig{Type: "organization", Name: "o"},
	}
}

// newScaleSetClient returns a client of a server that answers requests for
// runners with handler.
func newScaleSetClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	mux := newScaleSetMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/tenant/_apis/distributedtask/pools/0/agents", handler)
	mux.HandleFunc("/tenant/_apis/distributedtask/pools/0/agents/{id}", handler)

	c, err := NewClient(testConfig(t, srv.URL), metrics.New(), logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRemoveUnlessBusy(t *testing.T) {
	found := answer{status: http.StatusOK, body: `{"count":1,"value":[{"id":42,"name":"r1"}]}`}
	tests := []struct {
		name            string
		lookup, removal answer
		want            types.Removal
		unavailable     bool
		deletes         int
	}{
		{name: "removed", lookup: found, removal: answer{status: 204}, want: types.RemovalDone, deletes: 1},
		{name: "has a job", lookup: found, removal: answer{status: 400, body: `{"typeName":"GitHub.DistributedTask.WebApi.JobStillRunningException, GitHub.DistributedTask.WebApi","message":"busy"}`}, want: types.RemovalHasJob, deletes: 1},
		{name: "not found while removing", lookup: found, removal: answer{status: 404, body: `{"typeName":"AgentNotFoundException","message":"gone"}`}, want: types.RemovalUnknown, deletes: 1},
		{name: "404 without a reason", lookup: found, removal: answer{status: 404, body: `{}`}, deletes: 1},
		// 501 is not retried, unlike 500
		{name: "server error", lookup: found, removal: answer{status: 501, body: `{}`}, deletes: 1},
		{name: "no such name", lookup: answer{status: 200, body: `{"count":0,"value":[]}`}, want: types.RemovalUnknown},
		{name: "another ID", lookup: answer{status: 200, body: `{"count":1,"value":[{"id":43,"name":"r1"}]}`}, want: types.RemovalUnknown},
		{name: "lookup fails", lookup: answer{status: 501, body: `{}`}},
		{name: "empty list", lookup: answer{status: 200, body: `{"count":1,"value":[]}`}},
		{name: "null", lookup: answer{status: 200, body: `null`}},
		{name: "no ID", lookup: answer{status: 200, body: `{"count":1,"value":[{}]}`}},
		{name: "unauthorized", lookup: answer{status: 401, body: `{}`}, unavailable: true},
		{name: "forbidden", lookup: answer{status: 403, body: `{}`}, unavailable: true},
		{name: "rate limit", lookup: found, removal: answer{status: 403, body: `{}`, header: map[string]string{"X-RateLimit-Remaining": "0"}}, unavailable: true, deletes: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deletes := 0
			c := newScaleSetClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					deletes++
					if r.PathValue("id") != "42" {
						t.Errorf("Unexpected ID: %s", r.PathValue("id"))
					}
					tt.removal.write(w)
					return
				}
				if got := r.URL.Query().Get("agentName"); got != "r1" {
					t.Errorf("Unexpected name: %s", got)
				}
				tt.lookup.write(w)
			})
			got, err := c.RemoveUnlessBusy(context.Background(), "r1", 42)
			if got != tt.want || (err != nil) != (tt.want == "") {
				t.Errorf("Expected %q, got %q and %v", tt.want, got, err)
			}
			if errors.Is(err, types.ErrProviderUnavailable) != tt.unavailable {
				t.Errorf("Expected unavailable=%v, got %v", tt.unavailable, err)
			}
			if deletes != tt.deletes {
				t.Errorf("Expected %d requests to remove it, got %d", tt.deletes, deletes)
			}
		})
	}
}

// A server error is retried, but not for longer than the limit.
func TestRemoveUnlessBusy_LimitIncludesRetries(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"500":           func(w http.ResponseWriter, r *http.Request) { answer{status: 500, body: `{}`}.write(w) },
		"never answers": func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
	} {
		t.Run(name, func(t *testing.T) {
			c := newScaleSetClient(t, handler)
			if c.removeTimeout != 10*time.Second {
				t.Errorf("Expected a limit of 10 seconds, got %s", c.removeTimeout)
			}
			c.removeTimeout = 2500 * time.Millisecond
			start := time.Now()
			got, err := c.RemoveUnlessBusy(context.Background(), "r1", 42)
			if got != "" || err == nil {
				t.Errorf("Expected an error, got %q", got)
			}
			if elapsed := time.Since(start); elapsed > 10*time.Second {
				t.Errorf("Expected an answer within the limit, took %s", elapsed)
			}
			if errors.Is(err, types.ErrProviderUnavailable) != (name == "never answers") {
				t.Errorf("Unexpected error: %v", err)
			}
		})
	}
}

func TestRunnerExists_Unavailable(t *testing.T) {
	c := newScaleSetClient(t, func(w http.ResponseWriter, r *http.Request) { answer{status: 401, body: `{}`}.write(w) })
	if _, err := c.RunnerExists(context.Background(), "r1"); !errors.Is(err, types.ErrProviderUnavailable) {
		t.Errorf("Expected ErrProviderUnavailable, got %v", err)
	}
}

func TestRunnerExists_MalformedAnswer(t *testing.T) {
	for _, body := range []string{`{"count":1,"value":[]}`, `null`, `{"count":1,"value":[{}]}`} {
		c := newScaleSetClient(t, func(w http.ResponseWriter, r *http.Request) { answer{status: 200, body: body}.write(w) })
		if exists, err := c.RunnerExists(context.Background(), "r1"); err == nil {
			t.Errorf("Expected an error for %s, got %v", body, exists)
		}
	}
}
