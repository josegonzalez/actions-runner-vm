package client_test

import (
	"context"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/api"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/pkg/client"
)

// setupAPI serves the real API handler, so that these tests fail when the
// client and the server disagree about a request.
func setupAPI(t *testing.T) (*client.Client, *store.Store) {
	t.Helper()

	s, err := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	pools := []config.PoolConfig{
		{Name: "linux", Backend: "test-backend", MaxRunners: 10, Enabled: true},
		{Name: "big linux", Backend: "test-backend", MaxRunners: 10, Enabled: true},
	}
	cfg := config.APIConfig{Auth: config.AuthConfig{Mode: "none"}}

	log := logging.New("error")
	poolMgr := pool.NewManager(pools, s, log)
	runnerMgr := runner.NewManager(s, nil, nil, poolMgr, runner.Options{}, log)
	disp := dispatcher.New(100, runnerMgr, poolMgr, log)

	server := httptest.NewServer(api.NewServer(cfg, s, runnerMgr, poolMgr, disp, log).Handler())
	t.Cleanup(server.Close)

	return client.New(server.URL, ""), s
}

func TestAPI_ListRunners(t *testing.T) {
	c, s := setupAPI(t)

	now := time.Now()
	for i, r := range []store.Runner{
		{ID: "r1", PoolID: "linux", State: "idle"},
		{ID: "r2", PoolID: "linux", State: "busy"},
		{ID: "r3", PoolID: "big linux", State: "idle"},
	} {
		r.Name = "runner-" + r.ID
		r.BackendType = "test-backend"
		// Runners are listed newest first.
		r.CreatedAt = now.Add(-time.Duration(i) * time.Minute)
		r.UpdatedAt = r.CreatedAt
		if err := s.CreateRunner(&r); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		name  string
		pool  string
		state string
		want  []string
	}{
		{"no filters", "", "", []string{"r1", "r2", "r3"}},
		{"pool", "linux", "", []string{"r1", "r2"}},
		{"pool with a space", "big linux", "", []string{"r3"}},
		{"state", "", "idle", []string{"r1", "r3"}},
		{"pool and state", "linux", "busy", []string{"r2"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runners, err := c.ListRunners(context.Background(), tt.pool, tt.state)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			var got []string
			for _, r := range runners {
				got = append(got, r.ID)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Expected runners %v, got %v", tt.want, got)
			}
		})
	}
}

func TestAPI_ListJobs(t *testing.T) {
	c, s := setupAPI(t)

	now := time.Now()
	for _, j := range []store.Job{
		{GitHubJobID: 1, PoolID: "linux", QueuedAt: now.Add(-time.Minute)},
		{GitHubJobID: 2, PoolID: "big linux", QueuedAt: now.Add(-2 * time.Minute)},
		{GitHubJobID: 3, PoolID: "linux", QueuedAt: now.Add(-48 * time.Hour)},
	} {
		j.Status = "completed"
		if err := s.CreateJob(&j); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		name  string
		since time.Duration
		pool  string
		want  []int64
	}{
		{"last day", 24 * time.Hour, "", []int64{1, 2}},
		{"last week", 168 * time.Hour, "", []int64{1, 2, 3}},
		{"pool", 168 * time.Hour, "linux", []int64{1, 3}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jobs, err := c.ListJobs(context.Background(), tt.since, tt.pool)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			var got []int64
			for _, j := range jobs {
				// The store numbers jobs from 1, in the order they were added.
				got = append(got, j.ID)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Expected jobs %v, got %v", tt.want, got)
			}
		})
	}
}

func TestAPI_FollowRunnerLogs(t *testing.T) {
	c, s := setupAPI(t)
	if err := s.AddRunnerLog("r1", "info", "hello from the runner"); err != nil {
		t.Fatal(err)
	}

	// FollowRunnerLogs prints to standard output.
	out, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	stdout := os.Stdout
	os.Stdout = out
	err = c.FollowRunnerLogs(context.Background(), "r1")
	os.Stdout = stdout
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	if _, err := out.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "hello from the runner") {
		t.Errorf("Expected the stored log, got %q", got)
	}
}

func TestAPI_PoolNameWithSpace(t *testing.T) {
	c, _ := setupAPI(t)
	ctx := context.Background()

	if err := c.DisablePool(ctx, "big linux"); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	status, err := c.GetPoolStatus(ctx, "big linux")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if status.Enabled {
		t.Error("Expected the pool to be disabled")
	}
}
