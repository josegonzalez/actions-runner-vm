package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestNew(t *testing.T) {
	c := New("http://localhost:8080", "test-token")

	if c == nil {
		t.Fatal("Expected client, got nil")
	}
	if c.baseURL != "http://localhost:8080" {
		t.Errorf("Expected baseURL=http://localhost:8080, got %s", c.baseURL)
	}
	if c.token != "test-token" {
		t.Errorf("Expected token=test-token, got %s", c.token)
	}
	if c.httpClient == nil {
		t.Error("Expected httpClient to be set")
	}
}

func TestListRunners(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/runners" {
			t.Errorf("Unexpected path: %s", r.URL.Path)
		}
		if r.Method != http.MethodGet {
			t.Errorf("Expected GET, got %s", r.Method)
		}

		runners := []Runner{
			{ID: "r1", Name: "runner-1", State: "idle"},
			{ID: "r2", Name: "runner-2", State: "busy"},
		}
		json.NewEncoder(w).Encode(runners)
	}))
	defer server.Close()

	c := New(server.URL, "")
	runners, err := c.ListRunners(context.Background(), "", "")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if len(runners) != 2 {
		t.Errorf("Expected 2 runners, got %d", len(runners))
	}
}

// requestRecorder serves a fixed body and keeps the last request, so that tests
// can check exactly what the client sent.
func requestRecorder(t *testing.T, body string) (*httptest.Server, func() *http.Request) {
	t.Helper()
	var last *http.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		last = r
		w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server, func() *http.Request {
		t.Helper()
		if last == nil {
			t.Fatal("Expected a request, got none")
		}
		return last
	}
}

func checkRequest(t *testing.T, r *http.Request, path string, query url.Values) {
	t.Helper()
	if r.URL.Path != path {
		t.Errorf("Expected path=%s, got %s", path, r.URL.Path)
	}
	if got := r.URL.Query(); !reflect.DeepEqual(got, query) {
		t.Errorf("Expected query=%v, got %v", query, got)
	}
}

func TestListRunnersWithFilters(t *testing.T) {
	tests := []struct {
		name  string
		pool  string
		state string
		query url.Values
	}{
		{"no filters", "", "", url.Values{}},
		{"pool", "test-pool", "", url.Values{"pool": {"test-pool"}}},
		{"state", "", "idle", url.Values{"state": {"idle"}}},
		{"pool and state", "test-pool", "idle", url.Values{"pool": {"test-pool"}, "state": {"idle"}}},
		{"escaped values", "a b&state=busy/100%?#+", "idle", url.Values{"pool": {"a b&state=busy/100%?#+"}, "state": {"idle"}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, last := requestRecorder(t, "[]")

			c := New(server.URL, "")
			if _, err := c.ListRunners(context.Background(), tt.pool, tt.state); err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			checkRequest(t, last(), "/api/v1/runners", tt.query)
		})
	}
}

func TestListJobsQuery(t *testing.T) {
	tests := []struct {
		name  string
		pool  string
		query url.Values
	}{
		{"since", "", url.Values{"since": {"24h0m0s"}}},
		{"since and pool", "test-pool", url.Values{"since": {"24h0m0s"}, "pool": {"test-pool"}}},
		{"escaped pool", "a b&c", url.Values{"since": {"24h0m0s"}, "pool": {"a b&c"}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, last := requestRecorder(t, "[]")

			c := New(server.URL, "")
			if _, err := c.ListJobs(context.Background(), 24*time.Hour, tt.pool); err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			checkRequest(t, last(), "/api/v1/jobs", tt.query)
		})
	}
}

func TestFollowRunnerLogs(t *testing.T) {
	server, last := requestRecorder(t, "")

	c := New(server.URL, "")
	if err := c.FollowRunnerLogs(context.Background(), "r1", io.Discard); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	checkRequest(t, last(), "/api/v1/runners/r1/logs", url.Values{"follow": {"true"}})
}

func TestBaseURLWithPathPrefix(t *testing.T) {
	for _, suffix := range []string{"/arvm", "/arvm/"} {
		t.Run(suffix, func(t *testing.T) {
			server, last := requestRecorder(t, "[]")

			c := New(server.URL+suffix, "")
			if _, err := c.ListRunners(context.Background(), "test-pool", ""); err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			checkRequest(t, last(), "/arvm/api/v1/runners", url.Values{"pool": {"test-pool"}})
		})
	}
}

func TestPathEscaping(t *testing.T) {
	const id = "a b/c?d=e#100%25"
	const escaped = "a%20b%2Fc%3Fd=e%23100%2525"

	tests := []struct {
		name string
		call func(c *Client) error
		path string
	}{
		{"GetRunner", func(c *Client) error { _, err := c.GetRunner(context.Background(), id); return err }, "/api/v1/runners/" + escaped},
		{"GetRunnerLogs", func(c *Client) error { _, err := c.GetRunnerLogs(context.Background(), id); return err }, "/api/v1/runners/" + escaped + "/logs"},
		{"FollowRunnerLogs", func(c *Client) error { return c.FollowRunnerLogs(context.Background(), id, io.Discard) }, "/api/v1/runners/" + escaped + "/logs?follow=true"},
		{"DeleteRunner", func(c *Client) error { return c.DeleteRunner(context.Background(), id) }, "/api/v1/runners/" + escaped},
		{"GetPoolStatus", func(c *Client) error { _, err := c.GetPoolStatus(context.Background(), id); return err }, "/api/v1/pools/" + escaped + "/status"},
		{"EnablePool", func(c *Client) error { return c.EnablePool(context.Background(), id) }, "/api/v1/pools/" + escaped + "/enable"},
		{"DisablePool", func(c *Client) error { return c.DisablePool(context.Background(), id) }, "/api/v1/pools/" + escaped + "/disable"},
		{"RevokeToken", func(c *Client) error { return c.RevokeToken(context.Background(), id) }, "/api/v1/tokens/" + escaped},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, last := requestRecorder(t, "{}")

			if err := tt.call(New(server.URL, "")); err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if got := last().RequestURI; got != tt.path {
				t.Errorf("Expected request for %s, got %s", tt.path, got)
			}
		})
	}
}

func TestListRunnersError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	c := New(server.URL, "")
	_, err := c.ListRunners(context.Background(), "", "")
	if err == nil {
		t.Error("Expected error")
	}
}

func TestGetRunner(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		runner := Runner{ID: "r1", Name: "runner-1", State: "idle"}
		json.NewEncoder(w).Encode(runner)
	}))
	defer server.Close()

	c := New(server.URL, "")
	runner, err := c.GetRunner(context.Background(), "r1")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if runner.ID != "r1" {
		t.Errorf("Expected ID=r1, got %s", runner.ID)
	}
}

func TestGetRunnerLogs(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("log line 1\nlog line 2"))
	}))
	defer server.Close()

	c := New(server.URL, "")
	logs, err := c.GetRunnerLogs(context.Background(), "r1")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if logs != "log line 1\nlog line 2" {
		t.Errorf("Unexpected logs: %s", logs)
	}
}

func TestDeleteRunner(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("Expected DELETE, got %s", r.Method)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	c := New(server.URL, "")
	err := c.DeleteRunner(context.Background(), "r1")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
}

func TestDeleteRunner_Answers(t *testing.T) {
	status := http.StatusAccepted
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		if status != http.StatusAccepted {
			_, _ = w.Write([]byte(`{"error": "failed to delete instance: no route to host"}`))
		}
	}))
	defer server.Close()

	c := New(server.URL, "")
	if err := c.DeleteRunner(context.Background(), "r1"); !errors.Is(err, ErrDeleting) {
		t.Errorf("Expected ErrDeleting, got %v", err)
	}
	status = http.StatusInternalServerError
	if err := c.DeleteRunner(context.Background(), "r1"); err == nil || !strings.Contains(err.Error(), "no route to host") {
		t.Errorf("Expected the server's error, got %v", err)
	}
}

func TestListPools(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pools := []Pool{
			{Name: "pool-1", Backend: "orbstack", Labels: []string{"linux"}, Enabled: true},
		}
		json.NewEncoder(w).Encode(pools)
	}))
	defer server.Close()

	c := New(server.URL, "")
	pools, err := c.ListPools(context.Background())
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if len(pools) != 1 {
		t.Errorf("Expected 1 pool, got %d", len(pools))
	}
}

func TestGetPoolStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status := PoolStatus{
			Name:           "pool-1",
			Enabled:        true,
			TotalRunners:   5,
			IdleRunners:    3,
			BusyRunners:    2,
			PendingRunners: 0,
		}
		json.NewEncoder(w).Encode(status)
	}))
	defer server.Close()

	c := New(server.URL, "")
	status, err := c.GetPoolStatus(context.Background(), "pool-1")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if status.TotalRunners != 5 {
		t.Errorf("Expected 5 total runners, got %d", status.TotalRunners)
	}
}

func TestEnablePool(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("Expected POST, got %s", r.Method)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	c := New(server.URL, "")
	err := c.EnablePool(context.Background(), "pool-1")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
}

func TestDisablePool(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	c := New(server.URL, "")
	err := c.DisablePool(context.Background(), "pool-1")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
}

func TestListJobs(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		jobs := []Job{
			{ID: 1, GitHubJobID: 12345, Status: "completed"},
		}
		json.NewEncoder(w).Encode(jobs)
	}))
	defer server.Close()

	c := New(server.URL, "")
	jobs, err := c.ListJobs(context.Background(), 24*time.Hour, "")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if len(jobs) != 1 {
		t.Errorf("Expected 1 job, got %d", len(jobs))
	}
}

func TestCreateToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/tokens" {
			t.Errorf("Expected POST /api/v1/tokens, got %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id":"token-id","name":"ci","scopes":["read"],"token":"arvm_secret"}`))
	}))
	defer server.Close()

	token, err := New(server.URL, "").CreateToken(context.Background(), "ci", []string{"read"}, 0)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	want := &Token{ID: "token-id", Name: "ci", Scopes: []string{"read"}, Token: "arvm_secret"}
	if !reflect.DeepEqual(token, want) {
		t.Errorf("Expected %+v, got %+v", want, token)
	}
}

func TestCreateToken_ExpiresIn(t *testing.T) {
	tests := []struct {
		expiresIn time.Duration
		body      string
	}{
		{0, `{"name":"ci","scopes":["read"]}`},
		{36 * time.Hour, `{"expires_in":"36h0m0s","name":"ci","scopes":["read"]}`},
		// The server refuses it.
		{-time.Hour, `{"expires_in":"-1h0m0s","name":"ci","scopes":["read"]}`},
	}
	for _, tt := range tests {
		t.Run(tt.expiresIn.String(), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if body, err := io.ReadAll(r.Body); err != nil || string(body) != tt.body {
					t.Errorf("Expected the request %s, got %s, %v", tt.body, body, err)
				}
				w.WriteHeader(http.StatusCreated)
				w.Write([]byte(`{"id":"token-id","token":"arvm_secret","expires_at":"2026-02-01T00:00:00Z"}`))
			}))
			defer server.Close()
			token, err := New(server.URL, "").CreateToken(context.Background(), "ci", []string{"read"}, tt.expiresIn)
			if err != nil {
				t.Fatal(err)
			}
			if want := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC); !token.ExpiresAt.Equal(want) {
				t.Errorf("Expected the end %s, got %s", want, token.ExpiresAt)
			}
		})
	}
}

func TestListTokens(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/tokens" {
			t.Errorf("Expected GET /api/v1/tokens, got %s %s", r.Method, r.URL.Path)
		}
		w.Write([]byte(`[{"id":"t1","name":"ci","scopes":["read","write"],"created_at":"2026-01-01T00:00:00Z","last_used_at":"2026-01-02T00:00:00Z","expires_at":"2026-02-01T00:00:00Z","revoked":true},{"id":"t2","scopes":["admin"],"created_at":"2026-01-03T00:00:00Z","revoked":false}]`))
	}))
	defer server.Close()

	tokens, err := New(server.URL, "").ListTokens(context.Background())
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	day := func(d int) time.Time { return time.Date(2026, 1, d, 0, 0, 0, 0, time.UTC) }
	want := []TokenInfo{
		{ID: "t1", Name: "ci", Scopes: []string{"read", "write"}, CreatedAt: day(1), LastUsedAt: day(2), ExpiresAt: day(32), Revoked: true},
		{ID: "t2", Scopes: []string{"admin"}, CreatedAt: day(3)},
	}
	if !reflect.DeepEqual(tokens, want) {
		t.Errorf("Expected %+v, got %+v", want, tokens)
	}

	// Fields without a value are left out.
	data, err := json.Marshal(tokens[1])
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); got != `{"id":"t2","scopes":["admin"],"created_at":"2026-01-03T00:00:00Z","revoked":false}` {
		t.Errorf("Unexpected JSON %s", got)
	}
}

func TestTokenErrors(t *testing.T) {
	tests := []struct {
		body string
		want string
	}{
		{`{"error":"Invalid token"}`, "unexpected status: 401 Unauthorized: Invalid token"},
		{"proxy error", "unexpected status: 401 Unauthorized"},
	}
	for _, tt := range tests {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(tt.body))
		}))
		c := New(server.URL, "")
		_, createErr := c.CreateToken(context.Background(), "ci", []string{"read"}, 0)
		_, listErr := c.ListTokens(context.Background())
		revokeErr := c.RevokeToken(context.Background(), "token-id")
		server.Close()
		for _, err := range []error{createErr, listErr, revokeErr} {
			if err == nil || err.Error() != tt.want {
				t.Errorf("Expected %q, got %v", tt.want, err)
			}
		}
	}
}

func TestRevokeToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("Expected DELETE, got %s", r.Method)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	c := New(server.URL, "")
	err := c.RevokeToken(context.Background(), "token-id")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
}

func TestAuthHeader(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth != "Bearer test-token" {
			t.Errorf("Expected Bearer test-token, got %s", auth)
		}
		json.NewEncoder(w).Encode([]Runner{})
	}))
	defer server.Close()

	c := New(server.URL, "test-token")
	_, err := c.ListRunners(context.Background(), "", "")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
}

func TestRunnerStruct(t *testing.T) {
	r := Runner{
		ID:             "r1",
		Name:           "runner-1",
		PoolID:         "pool-1",
		BackendType:    "orbstack",
		InstanceID:     "inst-1",
		GitHubRunnerID: 12345,
		State:          "idle",
		CurrentJobID:   0,
		CreatedAt:      time.Now(),
		UpdatedAt:      time.Now(),
	}

	if r.ID != "r1" {
		t.Errorf("Expected ID=r1, got %s", r.ID)
	}
}

func TestPoolStruct(t *testing.T) {
	p := Pool{
		Name:       "pool-1",
		Backend:    "orbstack",
		Labels:     []string{"linux", "x64"},
		MaxRunners: 10,
		Enabled:    true,
	}

	if p.MaxRunners != 10 {
		t.Errorf("Expected MaxRunners=10, got %d", p.MaxRunners)
	}
}

func TestJobStruct(t *testing.T) {
	j := Job{
		ID:          1,
		GitHubJobID: 12345,
		RunnerID:    "r1",
		PoolID:      "pool-1",
		Status:      "completed",
		StartedAt:   time.Now(),
		CompletedAt: time.Now(),
	}

	if j.GitHubJobID != 12345 {
		t.Errorf("Expected GitHubJobID=12345, got %d", j.GitHubJobID)
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

// Servers of older versions do not say whether a pool is available. That must not look
// like an outage.
func TestPool_AvailableOfOldServer(t *testing.T) {
	for _, value := range []any{&Pool{}, &PoolStatus{}} {
		for _, sent := range []string{`{"name":"p"}`, `{"name":"p","available":false}`, `{"name":"p","available":true}`} {
			if err := json.Unmarshal([]byte(sent), value); err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			_, want, known := strings.Cut(sent, `"available":`)
			if known != strings.Contains(string(data), "available") || (known && !strings.Contains(string(data), `"available":`+strings.TrimSuffix(want, "}"))) {
				t.Errorf("Expected the value of %s, got %s", sent, data)
			}
		}
	}
}
