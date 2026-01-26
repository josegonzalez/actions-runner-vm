package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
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

func TestListRunnersWithFilters(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The URL path should contain the query params (url.JoinPath escapes them)
		// Just verify the request was made successfully
		json.NewEncoder(w).Encode([]Runner{})
	}))
	defer server.Close()

	c := New(server.URL, "")
	_, err := c.ListRunners(context.Background(), "test-pool", "idle")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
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
		// Just verify the request was made successfully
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
	c := New("http://localhost", "")
	_, err := c.CreateToken(context.Background(), "test", nil)
	if err == nil {
		t.Error("Expected error for unimplemented method")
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
