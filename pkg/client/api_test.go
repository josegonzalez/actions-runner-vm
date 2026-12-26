package client_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/api"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/github"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/pkg/client"
)

// setupAPI serves the real API handler, so that these tests fail when the
// client and the server disagree about a request.
func setupAPI(t *testing.T) (*client.Client, *store.Store) {
	t.Helper()
	url, s := serveAPI(t, "none")
	return client.New(url, ""), s
}

// serveAPI returns the address of the API with the given authentication mode.
func serveAPI(t *testing.T, mode string) (string, *store.Store) {
	t.Helper()

	s, err := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	pools := []config.PoolConfig{
		{Name: "linux", Backend: "test-backend", MaxRunners: 10},
		{Name: "big linux", Backend: "test-backend", MaxRunners: 10},
	}
	cfg := config.APIConfig{Auth: config.AuthConfig{Mode: mode}}

	log := logging.New("error")
	poolMgr := pool.NewManager(pools, s, log)
	runnerMgr := runner.NewManager(s, nil, runner.Providers{}, poolMgr, runner.Options{}, log)
	disp := dispatcher.New(100, runnerMgr, poolMgr, log)

	apiServer := api.NewServer(cfg, s, runnerMgr, poolMgr, disp, metrics.New(), log)
	runURL, err := github.RunURLs(config.GitHubConfig{})
	if err != nil {
		t.Fatal(err)
	}
	apiServer.LinkRuns(runURL)
	server := httptest.NewServer(apiServer.Handler())
	t.Cleanup(server.Close)

	return server.URL, s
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

func TestAPI_GetUsage(t *testing.T) {
	c, s := setupAPI(t)
	end := time.Now().Add(-time.Minute)
	if _, err := s.DB().Exec(`INSERT INTO jobs (github_job_id, pool_id, repository, status, started_at, completed_at, result) VALUES (1, 'big linux', 'o/r', 'completed', ?, ?, 'failed')`,
		end.Add(-90*time.Second), end); err != nil {
		t.Fatal(err)
	}
	report, err := c.GetUsage(context.Background(), 24*time.Hour, "big linux")
	want := []client.Usage{{Repository: "o/r", Pool: "big linux", Jobs: 1, Minutes: 1.5, BilledMinutes: 2}}
	if err != nil || !reflect.DeepEqual(report.Usage, want) || report.Since.IsZero() || report.CoveredSince.Before(report.Since) {
		t.Errorf("Expected %+v, got %+v, %v", want, report, err)
	}
	if report, err := c.GetUsage(context.Background(), 24*time.Hour, "linux"); err != nil || len(report.Usage) != 0 {
		t.Errorf("Expected nothing in another pool, got %+v, %v", report, err)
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

func TestAPI_RunnerLogs(t *testing.T) {
	c, s := setupAPI(t)
	if err := s.AddRunnerLog("r1", "setup", "hello from the script", 0); err != nil {
		t.Fatal(err)
	}

	logs, err := c.GetRunnerLogs(context.Background(), "r1")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	var followed strings.Builder
	if err := c.FollowRunnerLogs(context.Background(), "r1", &followed); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if !strings.HasSuffix(logs, "[setup] hello from the script\n") || followed.String() != logs {
		t.Errorf("Unexpected logs: %q and %q", logs, followed.String())
	}

	if _, err := c.GetRunnerLogs(context.Background(), "unknown"); err == nil || !strings.Contains(err.Error(), "Runner not found") {
		t.Errorf("Expected an error for an unknown runner, got %v", err)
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
	if status.Enabled || status.Available == nil || !*status.Available {
		t.Errorf("Expected the pool to be disabled and available, got %+v", status)
	}
	pools, err := c.ListPools(ctx)
	if err != nil || len(pools) != 2 || pools[0].Available == nil || !*pools[0].Available {
		t.Errorf("Expected the pools to be available, got %+v, %v", pools, err)
	}
}

// checkJSON compares the JSON of a decoded response, which is what arvmctl
// prints.
func checkJSON(t *testing.T, got any, want string) {
	t.Helper()
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != want {
		t.Errorf("Expected %s, got %s", want, data)
	}
}

func TestAPI_RunnerFields(t *testing.T) {
	c, s := setupAPI(t)
	ctx := context.Background()

	created := time.Now().UTC().Truncate(time.Second)
	full := store.Runner{ID: "full", Name: "runner-full", PoolID: "linux", BackendType: "test-backend", State: "pending", CreatedAt: created, UpdatedAt: created}
	empty := store.Runner{ID: "empty", Name: "runner-empty", PoolID: "linux", BackendType: "test-backend", State: "pending", CreatedAt: created.Add(-time.Minute), UpdatedAt: created.Add(-time.Minute)}
	for _, r := range []*store.Runner{&full, &empty} {
		if err := s.CreateRunner(r); err != nil {
			t.Fatal(err)
		}
	}
	full.State = "failed"
	full.InstanceID = sql.NullString{String: "instance-1", Valid: true}
	full.GitHubRunnerID = sql.NullInt64{Int64: 42, Valid: true}
	full.CurrentJobID = sql.NullInt64{Int64: 1001, Valid: true}
	full.ErrorMessage = sql.NullString{String: "no space left", Valid: true}
	if err := s.UpdateRunner(&full); err != nil {
		t.Fatal(err)
	}

	runners, err := c.ListRunners(ctx, "", "")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if len(runners) != 2 {
		t.Fatalf("Expected 2 runners, got %d", len(runners))
	}

	// UpdateRunner sets the time of the update itself.
	if !runners[0].UpdatedAt.Equal(full.UpdatedAt) {
		t.Errorf("Expected updated_at=%s, got %s", full.UpdatedAt, runners[0].UpdatedAt)
	}

	wantFull := fmt.Sprintf(`{"id":"full","name":"runner-full","pool_id":"linux","backend_type":"test-backend","provider":"github","instance_id":"instance-1","github_runner_id":42,"state":"failed","current_job_id":1001,"error_message":"no space left","created_at":%q,"updated_at":%q}`,
		created.Format(time.RFC3339), created.Format(time.RFC3339))
	wantEmpty := fmt.Sprintf(`{"id":"empty","name":"runner-empty","pool_id":"linux","backend_type":"test-backend","provider":"github","state":"pending","created_at":%q,"updated_at":%q}`,
		empty.CreatedAt.Format(time.RFC3339), empty.UpdatedAt.Format(time.RFC3339))

	for i, want := range []string{wantFull, wantEmpty} {
		single, err := c.GetRunner(ctx, runners[i].ID)
		if err != nil {
			t.Fatalf("Unexpected error: %v", err)
		}
		if !reflect.DeepEqual(*single, runners[i]) {
			t.Errorf("Expected the same runner from both endpoints, got %+v and %+v", *single, runners[i])
		}
		if i == 0 {
			runners[i].UpdatedAt = created
		}
		checkJSON(t, runners[i], want)
	}
}

func TestAPI_JobFields(t *testing.T) {
	c, s := setupAPI(t)

	jobs, err := c.ListJobs(context.Background(), time.Hour, "")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	checkJSON(t, jobs, "[]")

	queued := time.Now().UTC().Truncate(time.Second)
	at := func(d time.Duration) sql.NullTime {
		return sql.NullTime{Time: queued.Add(d), Valid: true}
	}
	str := func(v string) sql.NullString {
		return sql.NullString{String: v, Valid: true}
	}
	full := store.Job{
		GitHubJobID:  1001,
		GitHubRunID:  sql.NullInt64{Int64: 2002, Valid: true},
		PoolID:       "linux",
		Repository:   str("o/r"),
		WorkflowName: str("o/r/.github/workflows/ci.yml@refs/heads/main"),
		JobName:      str("build"),
		Labels:       str("self-hosted,linux"),
		Status:       "in_progress",
		QueuedAt:     queued,
	}
	empty := store.Job{GitHubJobID: 1002, PoolID: "linux", Status: "in_progress", QueuedAt: queued.Add(-time.Second)}
	for _, j := range []*store.Job{&full, &empty} {
		if err := s.CreateJob(j); err != nil {
			t.Fatal(err)
		}
	}
	full.RunnerID = str("r1")
	full.Status = "completed"
	full.Result = str("succeeded")
	full.AssignedAt = at(time.Second)
	full.StartedAt = at(2 * time.Second)
	full.CompletedAt = at(3 * time.Second)
	if err := s.UpdateJob(&full); err != nil {
		t.Fatal(err)
	}

	if err := s.SetJobUsage("r1", store.JobUsage{
		CPUSeconds:      sql.NullFloat64{Float64: 312.4, Valid: true},
		MemoryPeakBytes: sql.NullInt64{Int64: 2950 << 20, Valid: true},
		DiskUsedBytes:   sql.NullInt64{Valid: true},
		DiskEndBytes:    sql.NullInt64{Int64: 4100 << 20, Valid: true},
	}); err != nil {
		t.Fatal(err)
	}

	jobs, err = c.ListJobs(context.Background(), time.Hour, "")
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if len(jobs) != 2 {
		t.Fatalf("Expected 2 jobs, got %d", len(jobs))
	}
	checkJSON(t, jobs[0], fmt.Sprintf(`{"id":1,"provider":"github","github_job_id":1001,"github_run_id":2002,"run_url":"https://github.com/o/r/actions/runs/2002","runner_id":"r1","pool_id":"linux","repository":"o/r","workflow":"o/r/.github/workflows/ci.yml@refs/heads/main","job_name":"build","labels":["self-hosted","linux"],"status":"completed","result":"succeeded","queued_at":%q,"assigned_at":%q,"started_at":%q,"completed_at":%q,"resources":{"cpu_seconds":312.4,"memory_peak_mb":2950,"disk_used_mb":0,"disk_end_mb":4100}}`,
		queued.Format(time.RFC3339),
		full.AssignedAt.Time.Format(time.RFC3339),
		full.StartedAt.Time.Format(time.RFC3339),
		full.CompletedAt.Time.Format(time.RFC3339)))
	checkJSON(t, jobs[1], fmt.Sprintf(`{"id":2,"provider":"github","github_job_id":1002,"pool_id":"linux","status":"in_progress","queued_at":%q}`,
		empty.QueuedAt.Format(time.RFC3339)))
}

func TestAPI_Providers(t *testing.T) {
	c, s := setupAPI(t)
	ctx := context.Background()

	now := time.Now()
	for i, provider := range []string{"github", "gitea"} {
		id := int64(i)
		r := &store.Runner{ID: provider, Name: provider, PoolID: "linux", Provider: provider, State: "pending", CreatedAt: now, UpdatedAt: now}
		if err := s.CreateRunner(r); err != nil {
			t.Fatal(err)
		}
		r.GitHubRunnerID = sql.NullInt64{Int64: 42 + id, Valid: true}
		if err := s.UpdateRunner(r); err != nil {
			t.Fatal(err)
		}
		// Both providers can give a job the same ID
		j := &store.Job{Provider: provider, GitHubJobID: 7, GitHubRunID: sql.NullInt64{Int64: 100 + id, Valid: true}, PoolID: "linux", Status: "in_progress", QueuedAt: now}
		if err := s.CreateJob(j); err != nil {
			t.Fatal(err)
		}
	}

	runners, err := c.ListRunners(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	runnerIDs := map[string]int64{}
	for _, r := range runners {
		runnerIDs[r.Provider] = r.GitHubRunnerID
		single, err := c.GetRunner(ctx, r.ID)
		if err != nil || single.Provider != r.ID {
			t.Errorf("Expected provider %s, got %+v, %v", r.ID, single, err)
		}
	}
	if want := map[string]int64{"github": 42, "gitea": 43}; !reflect.DeepEqual(runnerIDs, want) {
		t.Errorf("Expected runner IDs %v, got %v", want, runnerIDs)
	}

	jobs, err := c.ListJobs(ctx, time.Hour, "")
	if err != nil {
		t.Fatal(err)
	}
	jobIDs := map[string][2]int64{}
	for _, j := range jobs {
		jobIDs[j.Provider] = [2]int64{j.GitHubJobID, j.GitHubRunID}
	}
	if want := map[string][2]int64{"github": {7, 100}, "gitea": {7, 101}}; !reflect.DeepEqual(jobIDs, want) {
		t.Errorf("Expected job and run IDs %v, got %v", want, jobIDs)
	}
}

func TestAPI_Tokens(t *testing.T) {
	for _, mode := range []string{"none", "optional", "required"} {
		t.Run(mode, func(t *testing.T) {
			url, s := serveAPI(t, mode)
			ctx := context.Background()

			if _, err := client.New(url, "").CreateToken(ctx, "ci", []string{"read"}, 0); err == nil || !strings.Contains(err.Error(), "401") {
				t.Errorf("Expected 401 without a token, got %v", err)
			}
			if _, err := client.New(url, "").ListTokens(ctx); err == nil || !strings.Contains(err.Error(), "401") {
				t.Errorf("Expected 401 without a token, got %v", err)
			}

			// This is what arvm token create does.
			_, secret, err := s.CreateToken("first", []string{"admin"}, 0)
			if err != nil {
				t.Fatal(err)
			}
			admin := client.New(url, secret)

			if _, err := admin.CreateToken(ctx, "ci", []string{"root"}, 0); err == nil || !strings.Contains(err.Error(), `"root" is not one of`) {
				t.Errorf("Expected the server's reason, got %v", err)
			}
			token, err := admin.CreateToken(ctx, "ci", []string{"read"}, 0)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if token.ID == "" || token.Name != "ci" || !reflect.DeepEqual(token.Scopes, []string{"read"}) {
				t.Errorf("Unexpected token with ID %q, name %q and scopes %v", token.ID, token.Name, token.Scopes)
			}

			reader := client.New(url, token.Token)
			if _, err := reader.ListPools(ctx); err != nil {
				t.Errorf("Expected the token to allow reading, got %v", err)
			}
			err = reader.DisablePool(ctx, "linux")
			if mode == "none" && err != nil {
				t.Errorf("Expected tokens to be ignored, got %v", err)
			}
			if mode != "none" && (err == nil || !strings.Contains(err.Error(), "403")) {
				t.Errorf("Expected 403 for a read token, got %v", err)
			}
			if err := reader.RevokeToken(ctx, token.ID); err == nil || !strings.Contains(err.Error(), "needs the admin scope") {
				t.Errorf("Expected a read token not to manage tokens, got %v", err)
			}
			if _, err := reader.ListTokens(ctx); err == nil || !strings.Contains(err.Error(), "403") {
				t.Errorf("Expected 403 for a read token, got %v", err)
			}
			tokens, err := admin.ListTokens(ctx)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if len(tokens) != 2 || tokens[0].Name != "first" || tokens[1].ID != token.ID || tokens[1].Revoked {
				t.Errorf("Expected the admin token and the new token, got %+v", tokens)
			}

			if err := admin.RevokeToken(ctx, token.ID); err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if tokens, err := admin.ListTokens(ctx); err != nil || len(tokens) != 2 || !tokens[1].Revoked {
				t.Errorf("Expected the token to be listed as revoked, got %+v, %v", tokens, err)
			}
			_, err = reader.ListPools(ctx)
			if mode == "none" && err != nil {
				t.Errorf("Expected tokens to be ignored, got %v", err)
			}
			if mode != "none" && (err == nil || !strings.Contains(err.Error(), "401")) {
				t.Errorf("Expected 401 for a revoked token, got %v", err)
			}
			if err := admin.RevokeToken(ctx, "unknown"); err == nil || !strings.Contains(err.Error(), "404") {
				t.Errorf("Expected 404 for an unknown token, got %v", err)
			}
		})
	}
}

// The server does not cut the list of jobs, which can be long on a busy one.
func TestAPI_ListJobs_Large(t *testing.T) {
	c, s := setupAPI(t)
	const count, size = 200, 100 << 10
	for i := range count {
		job := &store.Job{
			GitHubJobID: int64(i + 1), PoolID: "linux", Status: "completed", QueuedAt: time.Now(),
			JobName: sql.NullString{String: strings.Repeat("n", size), Valid: true},
		}
		if err := s.CreateJob(job); err != nil {
			t.Fatal(err)
		}
	}
	jobs, err := c.ListJobs(context.Background(), time.Hour, "")
	if err != nil || len(jobs) != count {
		t.Fatalf("Expected %d jobs, got %d, %v", count, len(jobs), err)
	}
	for _, j := range jobs {
		if len(j.JobName) != size {
			t.Fatalf("Expected whole names, got %d bytes", len(j.JobName))
		}
	}
}
